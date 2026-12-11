import hashlib
import io
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import tempfile
from threading import Thread
import unittest
from unittest.mock import patch
from zipfile import ZipFile

import node_pack


class NodePackTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.source = Path(tmp.name) / "stage"
        self.source.mkdir()
        self.out = Path(tmp.name) / "dist"
        (self.source / "__init__.py").write_text("from ._native import decode\n")
        (self.source / "_native.so").write_bytes(b"prebuilt binary fixture")
        (self.source / "pyproject.toml").write_text(
            '[project]\nname="mask-codec"\nversion="1.0.0"\nlicense="MIT"\n'
            '[project.urls]\nRepository="https://example.invalid/mask-codec"\n'
            '[tool.comfy]\nPublisherId="demo"\nDisplayName="Mask Codec"\n'
        )

    def test_immutable_build_and_root_layout(self):
        manifest = self.source / "pyproject.toml"
        manifest.write_text(manifest.read_text().replace('name="mask-codec"', 'name="Mask-Codec"'))
        package, digest = node_pack.build(self.source, self.out)
        self.assertEqual(package.name, "mask-codec-1.0.0.zip")
        with ZipFile(package) as archive:
            self.assertEqual(archive.namelist(), ["__init__.py", "_native.so", "pyproject.toml"])
            self.assertEqual(archive.read("_native.so"), b"prebuilt binary fixture")
        self.assertEqual(hashlib.sha256(package.read_bytes()).hexdigest(), digest)
        os.utime(self.source / "__init__.py", (1000, 1000))
        self.assertEqual(node_pack.build(self.source, self.out), (package, digest))
        (self.source / "_native.so").write_bytes(b"another build")
        with self.assertRaisesRegex(ValueError, "bump project.version"):
            node_pack.build(self.source, self.out)

    def test_rejects_install_hook_and_link(self):
        hook = self.source / "install.py"
        hook.touch()
        with self.assertRaisesRegex(ValueError, "install.py"):
            node_pack.build(self.source, self.out)
        hook.unlink()
        (self.source / "linked").symlink_to(self.out)
        with self.assertRaisesRegex(ValueError, "link"):
            node_pack.build(self.source, self.out)

    def test_registry_publish_and_retry_signed_put(self):
        package, digest = node_pack.build(self.source, self.out)
        requests = []

        class Registry(BaseHTTPRequestHandler):
            def do_POST(self):
                requests.append((self.path, json.loads(self.read_payload())))
                self.send_response(201)
                self.end_headers()
                self.wfile.write(json.dumps({"signedUrl": base + "/storage/upload?signature=test"}).encode())

            def read_payload(self):
                return self.rfile.read(int(self.headers["Content-Length"]))

            def do_PUT(self):
                requests.append((self.path, self.read_payload(), self.headers["Content-Type"]))
                self.send_response(503 if len(requests) == 2 else 200)
                self.end_headers()

            def log_message(self, *args):
                pass

        with HTTPServer(("127.0.0.1", 0), Registry) as server:
            base = f"http://127.0.0.1:{server.server_port}"
            thread = Thread(target=server.serve_forever)
            thread.start()
            try:
                self.assertEqual(node_pack.publish(package, base, "test-token"), ("mask-codec", "1.0.0", digest))
            finally:
                server.shutdown()
                thread.join()
        self.assertEqual(requests[0][0], "/publishers/demo/nodes/mask-codec/versions")
        self.assertEqual(requests[0][1]["personal_access_token"], "test-token")
        self.assertEqual(requests[0][1]["node_version"], {"version": "1.0.0", "dependencies": []})
        self.assertEqual(requests[1], ("/storage/upload?signature=test", package.read_bytes(), "application/zip"))
        self.assertEqual(requests[2], requests[1])

    def test_manifest_preserves_explicit_object_info_and_is_built_into_zip(self):
        schema = {
            "name": "MaskCodec",
            "display_name": "遮罩编解码器",
            "category": "mask/codec",
            "input": {"required": {"seed": ["INT", {"max": 2**64 - 1}]}},
            "future_field": ["extension", {"nullable": None}],
        }
        snapshot = self.source.parent / "object-info.json"
        snapshot.write_text(json.dumps({"Unrelated": {"name": "Unrelated"}, "MaskCodec": schema}))
        manifest = self.source / "comfy-nodes.json"
        count = node_pack.write_node_manifest(manifest, ["MaskCodec"], object_info_file=snapshot)
        self.assertEqual(count, 1)
        expected = {
            "version": 1,
            "nodes": [
                {"id": "MaskCodec", "name": "遮罩编解码器", "category": "mask/codec", "schema": schema},
            ],
        }
        self.assertEqual(json.loads(manifest.read_text()), expected)
        package, _ = node_pack.build(self.source, self.out)
        with ZipFile(package) as archive:
            self.assertEqual(json.loads(archive.read(manifest.name)), expected)

    def test_manifest_requests_only_selected_class_from_trusted_comfy(self):
        node_id = " Node/Family\\Class (β) "
        manifest = self.source / "comfy-nodes.json"
        payload = {node_id: {"name": node_id, "output": ["IMAGE"]}}
        with patch.object(node_pack, "urlopen", return_value=io.BytesIO(json.dumps(payload).encode())) as get:
            node_pack.write_node_manifest(manifest, [node_id], comfy_url="https://comfy.example.test")
        request = get.call_args.args[0]
        self.assertEqual(request.full_url, "https://comfy.example.test/object_info/%20Node%2FFamily%5CClass%20%28%CE%B2%29%20")
        self.assertEqual(request.get_method(), "GET")
        self.assertEqual(json.loads(manifest.read_text())["nodes"][0]["schema"], payload[node_id])

    def test_manifest_rejects_missing_invalid_and_mismatched_nodes(self):
        snapshot = self.source.parent / "object-info.json"
        snapshot.write_text(json.dumps({"WrongKey": {"name": "OtherNode"}}))
        manifest = self.source / "comfy-nodes.json"
        for node_ids in (["Missing"], ["WrongKey"], ["   "], ["Node", "Node"]):
            with self.subTest(node_ids=node_ids), self.assertRaises(ValueError):
                node_pack.write_node_manifest(manifest, node_ids, object_info_file=snapshot)
        snapshot.write_text(json.dumps({"Node": {"name": "Node", "description": "\0"}}))
        with self.assertRaisesRegex(ValueError, "NUL"):
            node_pack.write_node_manifest(manifest, ["Node"], object_info_file=snapshot)
        self.assertFalse(manifest.exists())

    def test_modified_zip_is_rejected_before_publication(self):
        package, _ = node_pack.build(self.source, self.out)
        package.write_bytes(b"modified")
        with self.assertRaisesRegex(ValueError, "checksum"):
            node_pack.publish(package, "https://example.invalid", "test-token")


if __name__ == "__main__":
    unittest.main()
