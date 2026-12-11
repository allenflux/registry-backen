import hashlib
import hmac
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest
from email.message import Message
from io import BytesIO
from unittest.mock import MagicMock, patch
from urllib.error import HTTPError
from urllib.request import HTTPHandler, build_opener
from urllib.response import addinfourl

import submit_node_verification as signer


class SubmitNodeVerificationTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.report_path = Path(directory.name) / "verification.json"
        self.key = b"test-only-runtime-verifier-key-value"
        self.manifest = {"version": 1, "nodes": [{"id": "测试+Node"}]}
        self.report = {
            "archive_sha256": "AB" * 32,
            "manifest": self.manifest,
            "node_id": "legacy-pack",
            "version": "1.0.0+runtime",
        }
        self.write_report()

    def write_report(self):
        self.report_path.write_text(json.dumps(self.report, ensure_ascii=False), encoding="utf-8")

    def test_post_signs_exact_utf8_manifest_and_unencoded_identity(self):
        opener = MagicMock()
        opener.open.return_value.__enter__.return_value.status = 204
        with patch.object(signer, "build_opener", return_value=opener):
            self.assertEqual(
                signer.submit(self.report_path, "https://registry.example.test/api/", self.key),
                ("legacy-pack", "1.0.0+runtime"),
            )
        request = opener.open.call_args.args[0]
        self.assertEqual(opener.open.call_args.kwargs["timeout"], 60)
        headers = {name.lower(): value for name, value in request.header_items()}
        body = '{"version":1,"nodes":[{"id":"测试+Node"}]}'.encode("utf-8")
        digest = b"ab" * 32
        message = (
            b"registry-comfy-verification-v1\x00legacy-pack\x001.0.0+runtime\x00"
            + digest
            + b"\x00"
            + hashlib.sha256(body).hexdigest().encode("ascii")
        )
        self.assertEqual(request.get_method(), "POST")
        self.assertEqual(
            request.full_url,
            "https://registry.example.test/api/selfhosted/admin/nodes/legacy-pack/versions/1.0.0%2Bruntime/comfy-nodes",
        )
        self.assertEqual(request.data, body)
        self.assertEqual(headers["content-type"], "application/json")
        self.assertEqual(headers["x-node-pack-sha256"], digest.decode("ascii"))
        self.assertEqual(headers["x-node-pack-verification"], hmac.new(self.key, message, hashlib.sha256).hexdigest())

    def test_preserves_raw_json_manifest_and_caps_sizes(self):
        self.report["manifest"] = ' { "version": 1, "nodes": [{"id":"测试+Node"}] }\n'
        self.write_report()
        self.assertEqual(signer.read_report(self.report_path)[3], self.report["manifest"].encode("utf-8"))

        self.report["manifest"] = {"nodes": [{"id": "x" * signer.MAX_MANIFEST_BYTES}]}
        self.write_report()
        with self.assertRaisesRegex(ValueError, "2 MiB"):
            signer.read_report(self.report_path)

        with self.report_path.open("wb") as stream:
            stream.truncate(signer.MAX_REPORT_BYTES + 1)
        with self.assertRaisesRegex(ValueError, "8 MiB"):
            signer.read_report(self.report_path)

    def test_accepts_runtime_report_metadata_with_successful_check(self):
        self.report.update({
            "embedded_manifest": True,
            "schema_check": "declared_schemas_matched",
            "dynamic_choices": [{"id": "测试+Node", "section": "required", "input": "model"}],
        })
        self.write_report()
        node_id, version, digest, body = signer.read_report(self.report_path)
        self.assertEqual((node_id, version, digest), ("legacy-pack", "1.0.0+runtime", "ab" * 32))
        self.assertEqual(json.loads(body), self.manifest)

        self.report.update({"embedded_manifest": False, "schema_check": "observed_only", "dynamic_choices": []})
        self.write_report()
        self.assertEqual(json.loads(signer.read_report(self.report_path)[3]), self.manifest)

        self.report["schema_check"] = "failed"
        self.write_report()
        with self.assertRaisesRegex(ValueError, "successful runtime check"):
            signer.read_report(self.report_path)

    @unittest.skipUnless(hasattr(os, "mkfifo"), "requires POSIX named pipes")
    def test_rejects_named_pipe_without_blocking(self):
        self.report_path.unlink()
        os.mkfifo(self.report_path)
        result = subprocess.run(
            [
                sys.executable, signer.__file__, str(self.report_path),
                "--registry", "https://registry.example.test",
            ],
            env={**os.environ, signer.VERIFIER_KEY_ENV: self.key.decode("ascii")},
            capture_output=True,
            text=True,
            timeout=5,
        )
        self.assertEqual(result.returncode, 1)
        self.assertIn("verifier report must be a regular file", result.stderr)

    def test_rejects_short_key_and_unsafe_urls_before_network(self):
        with patch.object(signer, "build_opener") as opener:
            with self.assertRaisesRegex(ValueError, "32 bytes"):
                signer.submit(self.report_path, "https://registry.example.test", b"x" * 31)
            for url in (
                "http://registry.example.test",
                "http://localhost.registry.example.test",
                "https://user:password@registry.example.test",
                "https://registry.example.test?token=anything",
                "https://registry.example.test#fragment",
            ):
                with self.subTest(url=url), self.assertRaises(ValueError):
                    signer.submit(self.report_path, url, self.key)
            opener.assert_not_called()
        self.assertEqual(signer.registry_url("http://127.0.0.1:8188/"), "http://127.0.0.1:8188")
        self.assertEqual(signer.registry_url("http://[::1]:8188"), "http://[::1]:8188")

    def test_never_follows_redirect_from_signed_post(self):
        requests = []

        class RedirectingTransport(HTTPHandler):
            def http_open(self, request):
                requests.append(request)
                headers = Message()
                headers["Location"] = "http://127.0.0.1/target"
                response = addinfourl(BytesIO(), headers, request.full_url, 302)
                response.msg = "Found"
                return response

        with patch.object(
            signer, "build_opener", side_effect=lambda *handlers: build_opener(*handlers, RedirectingTransport())
        ):
            with self.assertRaises(HTTPError) as caught:
                signer.submit(self.report_path, "http://127.0.0.1", self.key)
            self.assertEqual(caught.exception.code, 302)
            caught.exception.close()
        self.assertEqual(len(requests), 1)
        self.assertEqual(requests[0].get_method(), "POST")


if __name__ == "__main__":
    unittest.main()
