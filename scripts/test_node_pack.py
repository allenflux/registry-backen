import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import json
import os
from pathlib import Path
import tempfile
from threading import Thread
import unittest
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

    def test_modified_zip_is_rejected_before_publication(self):
        package, _ = node_pack.build(self.source, self.out)
        package.write_bytes(b"modified")
        with self.assertRaisesRegex(ValueError, "checksum"):
            node_pack.publish(package, "https://example.invalid", "test-token")


if __name__ == "__main__":
    unittest.main()
