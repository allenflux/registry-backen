import asyncio
import copy
from contextlib import redirect_stderr
import hashlib
import io
import json
import os
import signal
from pathlib import Path
import stat
import subprocess
import sys
import tempfile
import time
from types import SimpleNamespace
import unittest
from unittest.mock import patch
from zipfile import ZipFile, ZipInfo

import verify_node_pack_runtime as verifier


TOML = '''[project]
name = "Test-Pack"
version = "1.2.3"
'''
BASE_SCHEMA = {
    "name": "NodeA",
    "display_name": "Node A",
    "category": "image/ops",
    "input": {"required": {"model": [["a", "b"], {"default": "a"}]}},
    "input_order": {"required": ["model"]},
    "output": ["IMAGE"],
    "output_is_list": [False],
}


def manifest(*records):
    return {"version": 1, "nodes": list(records)}


class NodePackVerifierTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        self.archive = self.root / "node.zip"

    def make_zip(self, payload, extras=(), declared=None):
        with ZipFile(self.archive, "w") as archive:
            archive.writestr("__init__.py", payload)
            archive.writestr("pyproject.toml", TOML)
            if declared is not None:
                archive.writestr(verifier.MANIFEST_FILENAME, json.dumps(declared))
            for path, data in extras:
                archive.writestr(path, data)

    def test_strict_zip_extraction(self):
        link = ZipInfo("link")
        link.create_system = 3
        link.external_attr = (stat.S_IFLNK | 0o777) << 16
        for extras in (
            ((link, "target"),),
            (("../escape", "invalid"),),
            (("/escape", "invalid"),),
            (("directory//file", "invalid"),),
            (("directory\\file", "invalid"),),
            (("install.py", "must never run"),),
            (("parent", "file"), ("parent/child", "collision")),
            (("comfy-nodes.json/", ""),),
        ):
            with self.subTest(extras=extras):
                self.make_zip("raise AssertionError('never import during extraction')", extras)
                destination = Path(tempfile.mkdtemp(dir=self.root))
                with self.assertRaises(ValueError):
                    verifier.extract_zip(self.archive, destination)
                self.assertEqual(list(destination.iterdir()), [])

    def test_digest_and_required_manifest_fail_before_spawning(self):
        self.make_zip("raise AssertionError('must not run')")
        with patch.object(verifier, "run_worker") as worker:
            args = self.archive, self.root, Path(sys.executable)
            with self.assertRaisesRegex(ValueError, "SHA-256"):
                verifier.verify_archive(*args, "0" * 64, [], "cpu", 30)
            with self.assertRaisesRegex(ValueError, "comfy-nodes.json"):
                verifier.verify_archive(*args, None, [], "cpu", 30, require_manifest=True)
            worker.assert_not_called()

    def test_exact_ids_schema_and_explicit_dynamic_choice_policy(self):
        copy_schema = copy.deepcopy(BASE_SCHEMA)
        expected = manifest({"id": "NodeA", "schema": BASE_SCHEMA})
        observed = manifest({"id": "NodeA", "schema": copy_schema})
        self.assertEqual(verifier.compare_manifests(expected, observed, []), "declared_schemas_matched")
        copy_schema["input"]["required"]["model"][0] = ["a", "c"]
        with self.assertRaisesRegex(ValueError, "input"):
            verifier.compare_manifests(expected, observed, [])
        rule = [("NodeA", "required", "model")]
        self.assertEqual(verifier.compare_manifests(expected, observed, rule), "declared_schemas_matched")
        copy_schema["input"]["required"]["model"][1]["default"] = "c"
        with self.assertRaisesRegex(ValueError, "input"):
            verifier.compare_manifests(expected, observed, rule)
        with self.assertRaisesRegex(ValueError, "unexpected=.*NodeA"):
            verifier.compare_manifests(manifest(), observed, [])
        with self.assertRaisesRegex(ValueError, "missing=.*NodeA"):
            verifier.compare_manifests(expected, manifest(), [])
        with self.assertRaisesRegex(ValueError, "has no declared schema"):
            verifier.compare_manifests(manifest({"id": "NodeA"}), observed, rule)
        self.assertEqual(verifier.compare_manifests(None, observed, []), "observed_only")
        with self.assertRaisesRegex(ValueError, "runtime name"):
            verifier.compare_manifests(
                manifest({"id": "NodeA", "name": "Stale"}),
                manifest({"id": "NodeA", "name": "Current"}),
                [],
            )
        with self.assertRaisesRegex(ValueError, "runtime category"):
            verifier.compare_manifests(
                manifest({"id": "NodeA", "category": "old/category"}),
                manifest({"id": "NodeA", "category": "new/category"}),
                [],
            )

    def test_current_combo_encoding_keeps_shape_and_defaults(self):
        schema = {"name": "NodeA", "input": {"optional": {"model": ["COMBO", {"options": ["a"]}]}}}
        loaded = copy.deepcopy(schema)
        loaded["input"]["optional"]["model"][1]["options"] = ["new"]
        rule = [("optional", "model")]
        self.assertEqual(verifier.stable_schema(schema, rule), verifier.stable_schema(loaded, rule))
        loaded["input"]["optional"]["model"][0] = "INT"
        with self.assertRaisesRegex(ValueError, "eligible choice input"):
            verifier.stable_schema(loaded, rule)

    def test_loader_detects_collisions_duplicate_writes_and_failures(self):
        builtin = type("Builtin", (), {})
        original = {"Builtin": builtin}
        fake_nodes = SimpleNamespace(NODE_CLASS_MAPPINGS=original)
        for name, assigned, success, error in (
            ("built-in", ["Builtin"], True, "collision"),
            ("duplicate V3", ["Node", "Node"], True, "duplicate"),
            ("failed", ["Node"], False, "failed to import"),
        ):
            with self.subTest(name=name):
                async def loader(path, ignore, module_parent):
                    self.assertEqual(ignore, set())
                    for key in assigned:
                        fake_nodes.NODE_CLASS_MAPPINGS[key] = type("Candidate", (), {})
                    return success

                with self.assertRaisesRegex(ValueError, error):
                    asyncio.run(verifier.load_observed_nodes(fake_nodes, loader, self.root, "custom_nodes"))
                self.assertIs(fake_nodes.NODE_CLASS_MAPPINGS, original)
                self.assertEqual(original, {"Builtin": builtin})

    def spawn_worker(self, program):
        return subprocess.Popen(
            [sys.executable, "-c", program], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
            stderr=subprocess.PIPE, start_new_session=True,
        )

    def test_worker_timeout_kills_process_group(self):
        child_file = self.root / "spawned-child"
        heartbeat = self.root / "child-heartbeat"
        child_program = f"""
from pathlib import Path
import time
while True:
    Path({str(heartbeat)!r}).write_text(str(time.monotonic_ns()))
    time.sleep(0.025)
"""
        process = self.spawn_worker(f"""
import pathlib, subprocess, sys, time
child = subprocess.Popen([sys.executable, "-c", {child_program!r}])
pathlib.Path({str(child_file)!r}).write_text(str(child.pid))
time.sleep(60)
""")
        started = time.monotonic()
        with self.assertRaisesRegex(ValueError, "exceeded 2 seconds"):
            verifier.read_worker_response(process, 2)
        self.assertLess(time.monotonic() - started, 7)
        self.assertEqual(process.returncode, -signal.SIGKILL)
        child = int(child_file.read_text())
        try:
            last = heartbeat.stat().st_mtime_ns
            time.sleep(0.3)
            self.assertEqual(heartbeat.stat().st_mtime_ns, last, "worker descendant survived its group timeout")
        finally:
            try:
                os.kill(child, signal.SIGKILL)
            except ProcessLookupError:
                pass

    def test_success_cleans_descendant_even_without_inherited_output_pipes(self):
        child_file = self.root / "successful-child"
        heartbeat = self.root / "success-heartbeat"
        child_program = f"""
from pathlib import Path
import time
while True:
    Path({str(heartbeat)!r}).write_text(str(time.monotonic_ns()))
    time.sleep(0.025)
"""
        process = self.spawn_worker(f"""
import pathlib, subprocess, sys, time
child = subprocess.Popen(
    [sys.executable, "-c", {child_program!r}],
    stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
)
pathlib.Path({str(child_file)!r}).write_text(str(child.pid))
heartbeat = pathlib.Path({str(heartbeat)!r})
for attempt in range(100):
    if heartbeat.exists():
        break
    time.sleep(0.01)
print('{{"ok": true}}')
""")
        self.assertEqual(verifier.read_worker_response(process, 5), {"ok": True})
        self.assertEqual(process.returncode, 0)
        child = int(child_file.read_text())
        try:
            last = heartbeat.stat().st_mtime_ns
            time.sleep(0.3)
            self.assertEqual(heartbeat.stat().st_mtime_ns, last, "successful worker leaked a descendant")
        finally:
            try:
                os.kill(child, signal.SIGKILL)
            except ProcessLookupError:
                pass

    def test_bounds_worker_diagnostics_and_rejects_nonzero_or_malformed_output(self):
        failures = (
            ("import os, resource, signal; resource.setrlimit(resource.RLIMIT_CORE, (0, 0)); "    + "os.kill(os.getpid(), signal.SIGSEGV)", "status -11"),
            ("import sys; sys.stderr.write('x' * 65536 + 'LAST LOG'); sys.exit(7)", "status 7"),
            ("print('invalid json')", "malformed JSON"),
            (f"print('x' * {verifier.MAX_NODE_MANIFEST_BYTES + 1})", "response exceeds"),
        )
        for program, message in failures:
            with self.subTest(message=message):
                process = self.spawn_worker(program)
                diagnostics = io.StringIO()
                with redirect_stderr(diagnostics), self.assertRaisesRegex(ValueError, message):
                    verifier.read_worker_response(process, 5)
                if message == "status 7":
                    self.assertIn("LAST LOG", diagnostics.getvalue())
                    self.assertLess(len(diagnostics.getvalue()), verifier.WORKER_LOG_BYTES + 128)

    def test_failed_runtime_leaves_no_output_files(self):
        core = self.make_fixture_core()
        self.make_zip("raise RuntimeError('fixture startup failed')")
        manifest_out = self.root / "observed.json"
        report_out = self.root / "report.json"
        completed = subprocess.run(
            [sys.executable, verifier.__file__, self.archive, "--comfy-root", core,
             "--manifest-out", manifest_out, "--result-out", report_out],
            capture_output=True, text=True, timeout=30,
        )
        self.assertNotEqual(completed.returncode, 0)
        self.assertIn("fixture startup failed", completed.stderr)
        self.assertFalse(manifest_out.exists())
        self.assertFalse(report_out.exists())

    def test_fifo_and_existing_report_fail_promptly_without_writes(self):
        fifo = self.root / "blocked.zip"
        os.mkfifo(fifo)
        output = self.root / "report.json"
        base = [sys.executable, verifier.__file__]
        completed = subprocess.run(base + [fifo, "--comfy-root", self.root, "--result-out", output],
                                   capture_output=True, text=True, timeout=5)
        self.assertNotEqual(completed.returncode, 0)
        self.assertIn("must be a regular file", completed.stderr)
        self.assertFalse(output.exists())

        output.write_text("existing report")
        completed = subprocess.run(base + [fifo, "--comfy-root", self.root, "--result-out", output],
                                   capture_output=True, text=True, timeout=5)
        self.assertNotEqual(completed.returncode, 0)
        self.assertIn("output already exists", completed.stderr)
        self.assertEqual(output.read_text(), "existing report")

    def make_fixture_core(self):
        # A minimal Comfy-shaped fixture drives the actual child-process boundary.
        core = self.root / "fixture_core"
        core.mkdir()
        (core / "folder_paths.py").write_text("folder_names_and_paths = {}\n")
        (core / "nodes.py").write_text('''
import runpy
from pathlib import Path
NODE_CLASS_MAPPINGS = {}
async def load_custom_node(path, ignore, module_parent):
    package = runpy.run_path(str(Path(path) / "__init__.py"))
    for node_id, cls in package["NODE_CLASS_MAPPINGS"].items():
        if node_id not in ignore:
            NODE_CLASS_MAPPINGS[node_id] = cls
    return True
''')
        (core / "main.py").write_text('''
import asyncio
import json
from pathlib import Path
from types import SimpleNamespace
import folder_paths
import nodes
args = SimpleNamespace(whitelist_custom_nodes=[])
def start_comfyui():
    loop = asyncio.new_event_loop()
    candidate = Path(folder_paths.folder_names_and_paths["custom_nodes"][0][0]) / args.whitelist_custom_nodes[0]
    loop.run_until_complete(nodes.load_custom_node(candidate, set(), "custom_nodes"))
    async def node_route(request):
        node = request.match_info["node_class"]
        return SimpleNamespace(body=json.dumps({node: nodes.NODE_CLASS_MAPPINGS[node].SCHEMA}).encode())
    routes = [SimpleNamespace(method="GET", path="/object_info/{node_class}", handler=node_route)]
    return loop, SimpleNamespace(routes=routes), None
''')
        return core

    def test_real_subprocess_transport_does_not_forward_proof_key(self):
        core = self.make_fixture_core()
        self.make_zip(f'''
import os
import signal
print("node startup diagnostics on stdout")
assert "REGISTRY_NODE_VERIFIER_KEY" not in os.environ
class NodeA:
    SCHEMA = {BASE_SCHEMA!r}
NODE_CLASS_MAPPINGS = {{"NodeA": NodeA}}
''', declared=manifest({"id": "NodeA", "schema": BASE_SCHEMA}))
        output = self.root / "report.json"
        with patch.dict(os.environ, {"REGISTRY_NODE_VERIFIER_KEY": "test-proof-secret"}):
            completed = subprocess.run(
                [sys.executable, verifier.__file__, self.archive, "--comfy-root", core,
                 "--require-manifest", "--result-out", output],
                capture_output=True, text=True, timeout=30,
            )
        self.assertEqual(completed.returncode, 0, completed.stderr)
        report = json.loads(completed.stdout)
        self.assertEqual(json.loads(output.read_text()), report)
        self.assertEqual(report["archive_sha256"], hashlib.sha256(self.archive.read_bytes()).hexdigest())
        self.assertEqual(report["node_id"], "test-pack")
        self.assertEqual(report["version"], "1.2.3")
        self.assertTrue(report["embedded_manifest"])
        self.assertEqual(report["manifest"]["nodes"][0]["schema"], BASE_SCHEMA)
        self.assertNotIn("node startup diagnostics", completed.stderr)
        self.assertNotIn("test-proof-secret", completed.stdout + completed.stderr)


if __name__ == "__main__":
    unittest.main()
