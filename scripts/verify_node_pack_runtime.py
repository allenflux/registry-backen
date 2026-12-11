"""Verify a pre-reviewed node ZIP in an isolated, trusted ComfyUI target runtime."""

import argparse
import asyncio
from collections import Counter
import copy
from contextlib import ExitStack
import hashlib
import json
import logging
import os
import selectors
from pathlib import Path
import resource
import signal
import stat
import subprocess
import sys
import tempfile
import time
import tomllib
from types import SimpleNamespace
from zipfile import BadZipFile, ZIP_DEFLATED, ZIP_STORED, ZipFile

# The worker runs with -I, so its trusted sibling helper is not on sys.path.
sys.path.insert(0, str(Path(__file__).resolve().parent))
from node_pack import (  # noqa: E402
    MAX_MANIFEST_NODES,
    MAX_NODE_MANIFEST_BYTES,
    MAX_NODE_SCHEMA_BYTES,
    check_manifest_schema,
    encode_manifest_json,
    pack_identity,
    unique_json_object,
    valid_node_label,
)

ARCHIVE_LIMIT = 512 << 20
UNPACKED_LIMIT = 2 << 30
ZIP_ENTRY_LIMIT = 20000
TOML_LIMIT = 256 << 10
CHUNK_BYTES = 1 << 20
WORKER_LOG_BYTES = 16 << 10
MANIFEST_FILENAME = "comfy-nodes.json"
DESCRIPTIVE_SCHEMA_FIELDS = {
    "category",
    "description",
    "display_name",
    "essentials_category",
    "output_tooltips",
    "python_module",
    "search_aliases",
}


def snapshot_zip(source, snapshot):
    if not stat.S_ISREG(source.stat().st_mode):
        raise ValueError("node ZIP input must be a regular file")
    digest = hashlib.sha256()
    size = 0
    descriptor = os.open(source, os.O_RDONLY | os.O_NONBLOCK)
    try:
        if not stat.S_ISREG(os.fstat(descriptor).st_mode):
            raise ValueError("node ZIP input must be a regular file")
        with os.fdopen(descriptor, "rb", closefd=False) as original, snapshot.open("xb") as copy_file:
            while data := original.read(CHUNK_BYTES):
                size += len(data)
                if size > ARCHIVE_LIMIT:
                    raise ValueError("node ZIP exceeds the 512 MiB size limit")
                digest.update(data)
                copy_file.write(data)
    finally:
        os.close(descriptor)
    return digest.hexdigest()


def extract_zip(snapshot, destination):
    with ZipFile(snapshot) as archive:
        infos = archive.infolist()
        if len(infos) > ZIP_ENTRY_LIMIT:
            raise ValueError("node ZIP contains too many entries")

        entries = {}
        total_bytes = 0
        for item in infos:
            path = item.filename.removesuffix("/")
            parts = path.split("/")
            if (
                item.orig_filename != item.filename
                or any(part in {"", ".", ".."} for part in parts)
                or any(character in path for character in "\\:\x00")
            ):
                raise ValueError(f"unsafe ZIP path {item.filename!r}")
            if path in entries:
                raise ValueError(f"duplicate ZIP path {path!r}")
            mode = stat.S_IFMT(item.external_attr >> 16) if item.create_system == 3 else 0
            if mode not in (0, stat.S_IFDIR if item.is_dir() else stat.S_IFREG):
                raise ValueError(f"unsupported ZIP member type {path!r}")
            if item.flag_bits & 1 or item.compress_type not in (ZIP_STORED, ZIP_DEFLATED):
                raise ValueError(f"unsupported ZIP encoding for {path!r}")
            if item.is_dir() and item.file_size:
                raise ValueError(f"directory ZIP entry has content: {path!r}")
            total_bytes += item.file_size
            if total_bytes > UNPACKED_LIMIT:
                raise ValueError("node ZIP exceeds the 2 GiB unpacked size limit")
            entries[path] = item

        if "install.py" in entries:
            raise ValueError("the ZIP root must not contain an install.py hook")
        for required in ("__init__.py", "pyproject.toml"):
            if required not in entries or entries[required].is_dir():
                raise ValueError(f"ZIP root must contain a regular {required} file")

        for path, limit in (("pyproject.toml", TOML_LIMIT), (MANIFEST_FILENAME, MAX_NODE_MANIFEST_BYTES)):
            item = entries.get(path)
            if item is not None and (item.is_dir() or item.file_size > limit):
                raise ValueError(f"{path} is not a regular file within the size limit")

        for path in entries:
            ancestor = path.rpartition("/")[0]
            while ancestor:
                if ancestor in entries and not entries[ancestor].is_dir():
                    raise ValueError(f"ZIP entry is nested under a file: {path!r}")
                ancestor = ancestor.rpartition("/")[0]

        for path, item in entries.items():
            target = destination.joinpath(*path.split("/"))
            if item.is_dir():
                target.mkdir(parents=True, exist_ok=True)
                continue
            target.parent.mkdir(parents=True, exist_ok=True)
            remaining = item.file_size
            with archive.open(item) as input_file, target.open("xb") as output:
                while remaining:
                    chunk = input_file.read(min(CHUNK_BYTES, remaining))
                    if not chunk:
                        raise ValueError(f"truncated ZIP entry {path!r}")
                    output.write(chunk)
                    remaining -= len(chunk)
                if input_file.read(1):
                    raise ValueError(f"oversized ZIP entry {path!r}")


def strict_json(data):
    def reject_constant(value):
        raise ValueError(f"invalid JSON number {value}")

    return json.loads(data.decode("utf-8"), object_pairs_hook=unique_json_object,
                      parse_constant=reject_constant)


def validated_manifest(data):
    if not isinstance(data, dict) or set(data) != {"version", "nodes"} or type(data["version"]) is not int or data["version"] != 1:
        raise ValueError("node manifest must use version 1 with version and nodes fields")
    if not isinstance(data["nodes"], list) or len(data["nodes"]) > MAX_MANIFEST_NODES:
        raise ValueError("node manifest must contain at most 512 entries")
    by_id = {}
    for entry in data["nodes"]:
        if not isinstance(entry, dict) or set(entry) - {"id", "name", "category", "schema"}:
            raise ValueError("invalid node manifest record")
        node_id = entry.get("id")
        if not valid_node_label(node_id, 256) or not node_id.strip() or node_id in by_id:
            raise ValueError(f"invalid or duplicate node ID {node_id!r}")
        for optional in ("name", "category"):
            if optional in entry and not valid_node_label(entry[optional], 512):
                raise ValueError(f"invalid {optional} for node {node_id!r}")
        if "schema" in entry:
            schema = entry["schema"]
            if not isinstance(schema, dict) or schema.get("name") != node_id:
                raise ValueError(f"object_info schema.name does not match {node_id!r}")
            check_manifest_schema(schema)
            if len(encode_manifest_json(schema)) > MAX_NODE_SCHEMA_BYTES:
                raise ValueError(f"object_info schema exceeds 256 KiB for {node_id!r}")
        by_id[node_id] = entry
    if len(encode_manifest_json(data)) + 1 > MAX_NODE_MANIFEST_BYTES:
        raise ValueError("node manifest exceeds the 2 MiB size limit")
    return by_id


def stable_schema(schema, dynamic_fields):
    contract = {key: value for key, value in copy.deepcopy(schema).items() if key not in DESCRIPTIVE_SCHEMA_FIELDS}
    for section, key in dynamic_fields:
        inputs = contract.get("input")
        group = inputs.get(section) if isinstance(inputs, dict) else None
        port = group.get(key) if isinstance(group, dict) else None
        if isinstance(port, list) and port:
            if isinstance(port[0], list):
                port[0] = []
                continue
            if (port[0] == "COMBO" and len(port) > 1 and isinstance(port[1], dict)
                    and isinstance(port[1].get("options"), list)):
                port[1]["options"] = []
                continue
        raise ValueError(f"{section}.{key} is not an eligible choice input")
    return contract


def compare_manifests(declared, observed, dynamic_choices):
    actual = validated_manifest(observed)
    dynamic_fields = {}
    for node_id, section, name in dynamic_choices:
        if section not in {"required", "optional", "hidden"}:
            raise ValueError("dynamic-choice section must be required, optional or hidden")
        dynamic_fields.setdefault(node_id, set()).add((section, name))

    if declared is None:
        if dynamic_choices:
            raise ValueError("dynamic-choice rules require an embedded manifest for comparison")
        return "observed_only"
    expected = validated_manifest(declared)
    missing, extra = sorted(expected.keys() - actual.keys()), sorted(actual.keys() - expected.keys())
    if missing or extra:
        raise ValueError(f"node ID mismatch: missing={missing!r}, unexpected={extra!r}")

    for node_id in dynamic_fields:
        if node_id not in expected or "schema" not in expected[node_id]:
            raise ValueError(f"dynamic-choice rule has no declared schema for {node_id!r}")
    for node_id, entry in expected.items():
        for label in ("name", "category"):
            if label in entry and actual[node_id].get(label) != entry[label]:
                raise ValueError(f"runtime {label} does not match the declared value for {node_id!r}")
        if "schema" not in entry:
            continue
        if "schema" not in actual[node_id]:
            raise ValueError(f"runtime did not report object_info for {node_id!r}")
        try:
            expected_schema = stable_schema(entry["schema"], dynamic_fields.get(node_id, ()))
            actual_schema = stable_schema(actual[node_id]["schema"], dynamic_fields.get(node_id, ()))
        except ValueError as error:
            raise ValueError(f"invalid schema comparison for {node_id!r}: {error}") from error
        # Sorted JSON gives strict value types and ignores dictionary key order.
        for field in sorted(expected_schema.keys() | actual_schema.keys()):
            if (field not in expected_schema or field not in actual_schema
                    or json.dumps(expected_schema[field], sort_keys=True) != json.dumps(actual_schema[field], sort_keys=True)):
                raise ValueError(f"stable object_info mismatch for {node_id!r} at {field!r}")
    return "declared_schemas_matched" if any("schema" in entry for entry in expected.values()) else "ids_matched"


class TrackedMappings(dict):
    def __init__(self, original):
        super().__init__(original)
        self.assignments = Counter()

    def __setitem__(self, name, implementation):
        self.assignments[name] += 1
        super().__setitem__(name, implementation)


async def load_observed_nodes(nodes, original_loader, package, parent):
    original = nodes.NODE_CLASS_MAPPINGS
    baseline = dict(original)
    tracked = TrackedMappings(baseline)
    nodes.NODE_CLASS_MAPPINGS = tracked
    try:
        # Normal loading ignores built-in IDs. Allow assignments inside this
        # disposable process so collision handling can reject them explicitly.
        loaded = await original_loader(str(package), ignore=set(), module_parent=parent)
        if loaded is not True:
            raise ValueError("ComfyUI failed to import or register the node pack")
        if nodes.NODE_CLASS_MAPPINGS is not tracked:
            raise ValueError("node pack replaced ComfyUI's node registry while loading")
        if any(not valid_node_label(name, 256) or not name.strip() for name in tracked.assignments):
            raise ValueError("node pack registered an invalid node ID")
        collision = sorted(name for name, count in tracked.assignments.items() if name in baseline or count > 1)
        if collision:
            raise ValueError(f"duplicate registered node ID or collision with a built-in: {collision!r}")
        if any(name not in tracked or tracked[name] is not implementation for name, implementation in baseline.items()):
            raise ValueError("node pack modified previously registered ComfyUI nodes")
        new_ids = set(tracked) - set(baseline)
        if new_ids != set(tracked.assignments) or any(not isinstance(tracked[name], type) for name in new_ids):
            raise ValueError("node pack did not register classes through ComfyUI's loader")
        original.update((name, tracked[name]) for name in new_ids)
        return new_ids
    finally:
        nodes.NODE_CLASS_MAPPINGS = original


async def capture_object_info(prompt_server, node_ids):
    route = next(
        route for route in prompt_server.routes
        if route.method == "GET" and route.path == "/object_info/{node_class}"
    )
    entries = []
    bytes_left = MAX_NODE_MANIFEST_BYTES - len(b'{"version":1,"nodes":[]}\n')
    for node_id in sorted(node_ids):
        if not valid_node_label(node_id, 256) or not node_id.strip():
            raise ValueError(f"runtime registered an invalid node ID {node_id!r}")
        response = await route.handler(SimpleNamespace(match_info={"node_class": node_id}))
        if len(response.body) > MAX_NODE_SCHEMA_BYTES + 2048:
            raise ValueError(f"runtime object_info schema exceeds 256 KiB for {node_id!r}")
        payload = strict_json(response.body)
        if not isinstance(payload, dict) or set(payload) != {node_id}:
            raise ValueError(f"invalid runtime object_info response for {node_id!r}")
        schema = payload[node_id]
        if not isinstance(schema, dict):
            raise ValueError(f"invalid runtime object_info schema for {node_id!r}")
        entry = {"id": node_id}
        for target, field in (("name", "display_name"), ("category", "category")):
            value = schema.get(field)
            if value and valid_node_label(value, 512):
                entry[target] = value
        check_manifest_schema(schema)
        if len(encode_manifest_json(schema)) > MAX_NODE_SCHEMA_BYTES:
            raise ValueError(f"runtime object_info schema exceeds 256 KiB for {node_id!r}")
        entry["schema"] = schema
        bytes_left -= len(encode_manifest_json(entry)) + bool(entries)
        if bytes_left < 0:
            raise ValueError("runtime manifest exceeds the 2 MiB size limit")
        entries.append(entry)
    return {"version": 1, "nodes": entries}


def observe_runtime(comfy_root, package, runtime_base, device):
    sys.path.insert(0, str(comfy_root))
    sys.argv = [
        str(comfy_root / "main.py"), "--offline", "--disable-auto-launch",
        "--disable-all-custom-nodes", "--base-directory", str(runtime_base),
    ]
    if device == "cpu":
        sys.argv.append("--cpu")

    import main
    import nodes
    import folder_paths

    # Importing main above skips all custom startup hooks. Restrict discovery
    # before letting ComfyUI run the reviewed pack's normal startup hook.
    folder_paths.folder_names_and_paths["custom_nodes"] = ([str(package.parent)], set())
    main.args.whitelist_custom_nodes = [package.name]
    if (package / "prestartup_script.py").is_file():
        startup_mapping = dict(nodes.NODE_CLASS_MAPPINGS)
        errors = []

        class StartupErrors(logging.Handler):
            def emit(self, record):
                if "Failed to execute startup-script" in record.getMessage():
                    errors.append(record.getMessage())

        handler = StartupErrors()
        logger = logging.getLogger()
        logger.addHandler(handler)
        try:
            main.execute_prestartup_script()
        finally:
            logger.removeHandler(handler)
        if errors:
            raise ValueError("ComfyUI failed to load the pack's prestartup script")
        if nodes.NODE_CLASS_MAPPINGS != startup_mapping:
            raise ValueError("pack registered nodes outside the ComfyUI loader during prestartup")

    original_loader = nodes.load_custom_node
    observations = []

    async def observe_one_pack(module_path, ignore=None, module_parent="custom_nodes"):
        if module_parent != "custom_nodes":
            return await original_loader(module_path, ignore=ignore or set(), module_parent=module_parent)
        if Path(module_path).resolve() != package:
            return False
        if observations:
            raise ValueError("ComfyUI tried to load the same node pack more than once")
        observations.append(await load_observed_nodes(nodes, original_loader, package, module_parent))
        return True

    nodes.load_custom_node = observe_one_pack
    try:
        loop, prompt_server, _ = main.start_comfyui()
    finally:
        nodes.load_custom_node = original_loader

    try:
        if not observations:
            raise ValueError("ComfyUI did not load the extracted node pack")
        if len(observations[0]) > MAX_MANIFEST_NODES:
            raise ValueError("runtime registered more than 512 nodes")
        return loop.run_until_complete(capture_object_info(prompt_server, observations[0]))
    finally:
        asset_manager = getattr(prompt_server, "asset_manager", None)
        if asset_manager is not None:
            asset_manager.shutdown()
        loop.close()


def worker_environment(home):
    allowed = {
        "PATH", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "LD_LIBRARY_PATH",
        "NVIDIA_VISIBLE_DEVICES", "CUDA_VISIBLE_DEVICES", "HIP_VISIBLE_DEVICES",
    }
    env = {key: value for key, value in os.environ.items() if key in allowed}
    env.update(
        HOME=str(home),
        XDG_CACHE_HOME=str(home / ".cache"),
        HF_HUB_OFFLINE="1",
        TRANSFORMERS_OFFLINE="1",
        PIP_NO_INDEX="1",
        UV_OFFLINE="1",
        OMP_NUM_THREADS="2",
    )
    return env


def stop_worker_group(process):
    try:
        os.killpg(process.pid, signal.SIGKILL)
    except ProcessLookupError:
        pass
    except PermissionError:
        # A reaped leader with no live descendants can yield EPERM rather than
        # ESRCH on macOS. Do not hide its result or original failure.
        if sys.platform != "darwin" or process.returncode is None:
            raise
    if process.returncode is None:
        try:
            process.wait(timeout=3)
        except subprocess.TimeoutExpired:
            # The enclosing container also owns its process lifecycle.
            pass


def read_worker_response(process, timeout):
    deadline = time.monotonic() + timeout
    observations = bytearray()
    diagnostics = bytearray()
    succeeded = False
    cleaned = False
    try:
        with selectors.DefaultSelector() as selector:
            selector.register(process.stdout, selectors.EVENT_READ)
            selector.register(process.stderr, selectors.EVENT_READ)
            while selector.get_map():
                remaining = deadline - time.monotonic()
                if remaining <= 0:
                    raise subprocess.TimeoutExpired(process.args, timeout)
                ready = selector.select(remaining)
                if not ready:
                    raise subprocess.TimeoutExpired(process.args, timeout)
                for source, _ in ready:
                    data = os.read(source.fd, 64 << 10)
                    if not data:
                        selector.unregister(source.fileobj)
                    elif source.fileobj is process.stdout:
                        if len(observations) + len(data) > MAX_NODE_MANIFEST_BYTES:
                            raise ValueError("runtime response exceeds the 2 MiB size limit")
                        observations.extend(data)
                    else:
                        diagnostics.extend(data)
                        del diagnostics[:max(0, len(diagnostics) - WORKER_LOG_BYTES)]
        code = process.wait(timeout=max(0, deadline - time.monotonic()))
        cleaned = True
        stop_worker_group(process)
        if code:
            raise ValueError(f"ComfyUI verifier worker exited with status {code}")
        try:
            result = strict_json(observations)
        except (ValueError, RecursionError) as error:
            raise ValueError("ComfyUI verifier worker returned malformed JSON") from error
        succeeded = True
        return result
    except subprocess.TimeoutExpired as error:
        raise ValueError(f"ComfyUI verification exceeded {timeout} seconds") from error
    finally:
        try:
            if not cleaned:
                stop_worker_group(process)
        finally:
            if not succeeded and diagnostics:
                diagnostic = diagnostics.decode("utf-8", errors="replace").rstrip()
                print(f"ComfyUI worker diagnostics (last {WORKER_LOG_BYTES // 1024} KiB):\n{diagnostic}", file=sys.stderr)
            process.stdout.close()
            process.stderr.close()


def run_worker(python, comfy_root, package, runtime_base, device, timeout):
    home = runtime_base / "home"
    home.mkdir()
    command = [
        str(python), "-I", "-B", str(Path(__file__).resolve()), "--_worker",
        str(comfy_root), str(package), str(runtime_base), device,
    ]
    process = subprocess.Popen(
        command, cwd=comfy_root, env=worker_environment(home), stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE, stderr=subprocess.PIPE, start_new_session=True,
    )
    return read_worker_response(process, timeout)


def verify_archive(zip_path, comfy_root, python, expected_sha, dynamic_choices, device, timeout, require_manifest=False):
    # Package review and network/filesystem isolation are the caller's responsibility.
    with tempfile.TemporaryDirectory(prefix="comfy-node-verifier-") as directory:
        work = Path(directory).resolve()
        snapshot = work / "reviewed.zip"
        digest = snapshot_zip(zip_path, snapshot)
        if expected_sha is not None and digest != expected_sha.lower():
            raise ValueError("node ZIP SHA-256 does not match the expected digest")
        runtime_base = work / "runtime"
        runtime_base.mkdir()
        packages = runtime_base / "custom_nodes"
        packages.mkdir()
        unpacked = work / "unpacked"
        unpacked.mkdir()
        extract_zip(snapshot, unpacked)

        with (unpacked / "pyproject.toml").open("rb") as file:
            node_id, version = pack_identity(tomllib.load(file))
        sidecar = unpacked / MANIFEST_FILENAME
        embedded = sidecar.exists()
        if require_manifest and not embedded:
            raise ValueError(f"the release ZIP must contain {MANIFEST_FILENAME}")
        declared = strict_json(sidecar.read_bytes()) if embedded else None
        if embedded:
            validated_manifest(declared)
        candidate = packages / node_id
        unpacked.rename(candidate)
        observed = run_worker(python, comfy_root, candidate, runtime_base, device, timeout)
        comparison = compare_manifests(declared, observed, dynamic_choices)

    return {
        "archive_sha256": digest,
        "node_id": node_id,
        "version": version,
        "manifest": observed,
        "embedded_manifest": embedded,
        "schema_check": comparison,
        "dynamic_choices": [
            {"id": node, "section": section, "input": name}
            for node, section, name in sorted(set(map(tuple, dynamic_choices)))
        ],
    }


def write_outputs(outputs):
    with ExitStack() as cleanups:
        linked = []
        try:
            for path, value in outputs:
                directory = cleanups.enter_context(tempfile.TemporaryDirectory(dir=path.parent))
                staged = Path(directory) / path.name
                staged.write_bytes(encode_manifest_json(value) + b"\n")
                os.link(staged, path)
                linked.append((path, staged))
        except OSError:
            for path, staged in reversed(linked):
                if os.path.lexists(path) and os.path.samestat(path.lstat(), staged.stat()):
                    path.unlink()
            raise


def main():
    if sys.argv[1:2] == ["--_worker"]:
        resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
        # Package diagnostics belong on stderr, including extension writes to fd 1.
        # The only success message on the inherited observation channel is JSON.
        with os.fdopen(os.dup(sys.stdout.fileno()), "wb") as output:
            os.dup2(sys.stderr.fileno(), sys.stdout.fileno())
            root, package, base, device = sys.argv[2:]
            result = observe_runtime(Path(root), Path(package), Path(base), device)
            output.write(encode_manifest_json(result))
        return

    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("archive", type=Path, help="pre-reviewed node ZIP")
    parser.add_argument("--comfy-root", required=True, type=Path, help="trusted ComfyUI source inside the target")
    parser.add_argument("--python", type=Path, default=Path(sys.executable), help="Python interpreter in the target environment")
    parser.add_argument("--sha256", help="expected digest of the reviewed ZIP")
    parser.add_argument("--require-manifest", action="store_true", help="require embedded comfy-nodes.json")
    parser.add_argument("--device", choices=("cpu", "default"), default="cpu")
    parser.add_argument("--timeout", type=int, default=120, help="runtime worker deadline in seconds")
    parser.add_argument("--manifest-out", type=Path, help="save exact observed comfy-nodes.json after success")
    parser.add_argument("--result-out", type=Path, help="save the complete successful verification report")
    parser.add_argument("--dynamic-choice", action="append", nargs=3, default=[],
                        metavar=("NODE_ID", "SECTION", "INPUT"),
                        help="permit changing choice values for this explicit combo input")
    args = parser.parse_args()
    if args.timeout <= 0:
        parser.error("--timeout must be positive")
    if args.manifest_out and args.result_out and args.manifest_out.resolve() == args.result_out.resolve():
        parser.error("manifest and result output paths must be distinct")
    output_paths = [path for path in (args.manifest_out, args.result_out) if path is not None]
    for path in output_paths:
        if os.path.lexists(path):
            parser.error(f"output already exists: {path}")

    try:
        result = verify_archive(
            args.archive, args.comfy_root.resolve(), args.python.absolute(), args.sha256,
            args.dynamic_choice, args.device, args.timeout, args.require_manifest,
        )
        write_outputs([
            (path, content)
            for path, content in ((args.manifest_out, result["manifest"]), (args.result_out, result))
            if path is not None
        ])
        print(encode_manifest_json(result).decode("utf-8"))
    except (BadZipFile, OSError, ValueError, KeyError, TypeError, RecursionError) as error:
        parser.exit(1, f"verification failed: {error}\n")


if __name__ == "__main__":
    main()
