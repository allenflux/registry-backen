"""Submit a report from a trusted ComfyUI runtime verifier."""

import argparse
import hashlib
import hmac
import ipaddress
import json
import os
from pathlib import Path
import re
import stat
from urllib.error import HTTPError
from urllib.parse import quote, urlsplit
from urllib.request import HTTPRedirectHandler, ProxyHandler, Request, build_opener


MAX_MANIFEST_BYTES = 2 << 20
MAX_REPORT_BYTES = 8 << 20
SUBMISSION_TIMEOUT_SECONDS = 60
VERIFIER_KEY_ENV = "REGISTRY_NODE_VERIFIER_KEY"
SIGNATURE_DOMAIN = "registry-comfy-verification-v1"


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def registry_url(value):
    if any(character.isspace() or ord(character) < 32 or ord(character) == 127 for character in value):
        raise ValueError("invalid Registry URL")
    parsed = urlsplit(value)
    if (
        not parsed.hostname
        or parsed.username is not None
        or parsed.password is not None
        or "?" in value
        or "#" in value
        or "\\" in value
    ):
        raise ValueError("Registry URL must omit credentials, query and fragment")
    if parsed.port == 0:
        raise ValueError("invalid Registry port")
    if parsed.scheme != "https":
        try:
            loopback = ipaddress.ip_address(parsed.hostname).is_loopback
        except ValueError:
            loopback = parsed.hostname == "localhost"
        if parsed.scheme != "http" or not loopback:
            raise ValueError("use HTTPS for the Registry outside loopback")
    return value.rstrip("/")


def unique_json_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("verification JSON contains a duplicate property")
        result[key] = value
    return result


def reject_nonfinite(_value):
    raise ValueError("verification JSON numbers must be finite")


def parse_json(value):
    return json.loads(value, object_pairs_hook=unique_json_object, parse_constant=reject_nonfinite)


def route_component(value, field):
    if (
        not isinstance(value, str)
        or not value.strip()
        or value in {".", ".."}
        or "/" in value
        or "\\" in value
        or any(ord(character) < 32 or ord(character) == 127 for character in value)
    ):
        raise ValueError(f"invalid {field} in verifier report")
    return value


def read_report(path):
    # Opening a FIFO without O_NONBLOCK would wait for another process before fstat.
    descriptor = os.open(path, os.O_RDONLY | getattr(os, "O_NONBLOCK", 0))
    try:
        if not stat.S_ISREG(os.fstat(descriptor).st_mode):
            raise ValueError("verifier report must be a regular file")
        with open(descriptor, "rb", closefd=False) as report_file:
            raw_report = report_file.read(MAX_REPORT_BYTES + 1)
    finally:
        os.close(descriptor)
    if len(raw_report) > MAX_REPORT_BYTES:
        raise ValueError("verifier report exceeds the 8 MiB size limit")
    report = parse_json(raw_report.decode("utf-8"))
    required = {"archive_sha256", "manifest", "node_id", "version"}
    if not isinstance(report, dict) or not required.issubset(report):
        raise ValueError("verifier report must contain archive_sha256, manifest, node_id and version")
    if "schema_check" in report and report["schema_check"] not in (
        "observed_only", "ids_matched", "declared_schemas_matched"
    ):
        raise ValueError("verifier report does not indicate a successful runtime check")

    digest = report["archive_sha256"]
    if not isinstance(digest, str) or not re.fullmatch(r"[0-9a-fA-F]{64}", digest):
        raise ValueError("archive_sha256 must be a SHA-256 hex digest")
    node_id = route_component(report["node_id"], "node_id")
    version = route_component(report["version"], "version")
    manifest = report["manifest"]
    if isinstance(manifest, str):
        body = manifest.encode("utf-8")
    elif isinstance(manifest, dict):
        body = json.dumps(manifest, ensure_ascii=False, allow_nan=False, separators=(",", ":")).encode("utf-8")
    else:
        raise ValueError("manifest must be a JSON object")
    if len(body) > MAX_MANIFEST_BYTES:
        raise ValueError("manifest exceeds the 2 MiB size limit")
    if isinstance(manifest, str) and not isinstance(parse_json(manifest), dict):
        raise ValueError("manifest must be a JSON object")
    return node_id, version, digest.lower(), body


def submit(report_path, registry, key):
    if len(key) < 32:
        raise ValueError(f"{VERIFIER_KEY_ENV} must be at least 32 bytes")
    registry = registry_url(registry)
    node_id, version, digest, body = read_report(report_path)
    manifest_digest = hashlib.sha256(body).hexdigest()
    message = "\x00".join((SIGNATURE_DOMAIN, node_id, version, digest, manifest_digest)).encode("utf-8")
    signature = hmac.digest(key, message, "sha256").hex()
    endpoint = (
        f"{registry}/selfhosted/admin/nodes/{quote(node_id, safe='')}"
        f"/versions/{quote(version, safe='')}/comfy-nodes"
    )
    request = Request(endpoint, data=body, method="POST", headers={
        "Content-Type": "application/json",
        "X-Node-Pack-SHA256": digest,
        "X-Node-Pack-Verification": signature,
    })
    handlers = [NoRedirect()]
    if urlsplit(registry).scheme == "http":
        handlers.append(ProxyHandler({}))
    with build_opener(*handlers).open(request, timeout=SUBMISSION_TIMEOUT_SECONDS) as response:
        if response.status != 204:
            raise ValueError(f"Registry returned HTTP {response.status}, expected 204")
    return node_id, version


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("report", type=Path, help="trusted runtime verifier report")
    parser.add_argument("--registry", required=True, help="Registry API base URL")
    args = parser.parse_args()
    try:
        key = os.environ.get(VERIFIER_KEY_ENV, "").encode("utf-8")
        node_id, version = submit(args.report, args.registry, key)
    except HTTPError as error:
        status = error.code
        error.close()
        parser.exit(1, f"Registry verification submission failed (HTTP {status})\n")
    except (OSError, ValueError, RecursionError) as error:
        parser.exit(1, f"Registry verification submission failed: {error}\n")
    print(f"Submitted runtime verification for {node_id}@{version}")


if __name__ == "__main__":
    main()
