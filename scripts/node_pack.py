"""Build a staged ComfyUI node and publish its exact ZIP to a private Registry."""

import argparse
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import tempfile
import tomllib
import unicodedata
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urlsplit
from urllib.request import Request, urlopen
from zipfile import ZIP_DEFLATED, ZipFile, ZipInfo


def pack_identity(config):
    project = config["project"]
    name, version = project["name"], project["version"]
    if len(name) > 100 or not re.fullmatch(r"[a-zA-Z0-9](?:[a-zA-Z0-9._-]*[a-zA-Z0-9])?", name):
        raise ValueError("invalid Registry node ID in project.name")
    if not re.fullmatch(r"(?:0|[1-9][0-9]*)(?:\.(?:0|[1-9][0-9]*)){2}", version):
        raise ValueError("project.version must be an explicit Registry version (x.y.z)")
    # Manager normalizes project.name when it records the installed Registry ID.
    return name.lower(), version


def build(source, out):
    source, out = source.resolve(), out.resolve()
    if out.is_relative_to(source):
        raise ValueError("the artifact directory must be outside the staged node")
    if not (source / "__init__.py").is_file():
        raise ValueError("staged node needs __init__.py at the ZIP root")
    if (source / "install.py").exists():
        raise ValueError("move install.py steps to the build: Manager runs it even with --no-deps")
    with (source / "pyproject.toml").open("rb") as metadata:
        name, version = pack_identity(tomllib.load(metadata))
    out.mkdir(parents=True, exist_ok=True)
    target = out / f"{name}-{version}.zip"
    # Build in the output filesystem so interruptions never publish a partial ZIP.
    with tempfile.TemporaryDirectory(dir=out) as tmp:
        archive = Path(tmp) / target.name
        with ZipFile(archive, "w") as package:
            for directory, dirs, files in os.walk(source, onerror=raise_error):
                root = Path(directory)
                dirs[:] = sorted(d for d in dirs if d not in {".git", ".venv", "__pycache__"})
                for dirname in dirs:
                    if (root / dirname).is_symlink():
                        raise ValueError(f"stage a real directory instead of a link: {root / dirname}")
                for filename in sorted(files):
                    if filename.endswith(".pyc") or filename in {".git", ".DS_Store", ".tracking"}:
                        continue
                    path = root / filename
                    mode = path.lstat().st_mode
                    if not stat.S_ISREG(mode):
                        raise ValueError(f"stage real files instead of links or special files: {path}")
                    member = path.relative_to(source).as_posix()
                    if "\\" in member or ":" in member:
                        raise ValueError(f"nonportable ZIP member: {member}")
                    info = ZipInfo(member)  # fixed ZIP epoch, independent of source mtime
                    info.create_system = 3
                    info.external_attr = (stat.S_IFREG | (0o755 if mode & 0o111 else 0o644)) << 16
                    info.compress_type = ZIP_DEFLATED
                    info.file_size = path.stat().st_size
                    with path.open("rb") as src, package.open(info, "w") as dst:
                        shutil.copyfileobj(src, dst)
        with archive.open("rb") as data:
            digest = hashlib.file_digest(data, "sha256").hexdigest()
        checksum = archive.with_suffix(".zip.sha256")
        checksum.write_text(f"{digest}  {target.name}\n", encoding="ascii")
        try:
            os.link(archive, target)
        except FileExistsError:
            with target.open("rb") as existing:
                if hashlib.file_digest(existing, "sha256").hexdigest() != digest:
                    raise ValueError(f"{target.name} already exists with different contents; bump project.version")
        checksum.replace(out / checksum.name)
    return target, digest


def raise_error(error):
    raise error


def http_url(url):
    parsed = urlsplit(url)
    if not parsed.hostname or parsed.username or parsed.password or parsed.fragment:
        raise ValueError("invalid Registry or storage URL")
    if parsed.scheme != "https" and not (
        parsed.scheme == "http" and parsed.hostname in {"localhost", "127.0.0.1", "::1"}
    ):
        raise ValueError("use HTTPS for the Registry and signed storage URLs outside loopback")
    return url


MAX_NODE_MANIFEST_BYTES = 2 << 20
MAX_NODE_SCHEMA_BYTES = 256 << 10
MAX_OBJECT_INFO_BYTES = 32 << 20
MAX_MANIFEST_NODES = 512


def unique_json_object(pairs):
    result = {}
    for key, value in pairs:
        if key in result:
            raise ValueError("duplicate key in object_info JSON")
        result[key] = value
    return result


def load_object_info(reader, limit):
    payload = reader.read(limit + 1)
    if len(payload) > limit:
        raise ValueError("object_info response exceeds its size limit")
    data = json.loads(payload.decode("utf-8"), object_pairs_hook=unique_json_object)
    if not isinstance(data, dict):
        raise ValueError("object_info must be a JSON object keyed by node ID")
    return data


def encode_manifest_json(value):
    return json.dumps(value, ensure_ascii=False, allow_nan=False, separators=(",", ":")).encode("utf-8")


def valid_node_label(value, limit):
    return (
        isinstance(value, str)
        and len(value.encode("utf-8")) <= limit
        and all(unicodedata.category(character) != "Cc" for character in value)
    )


def check_manifest_schema(value, depth=3):
    # The schema is one object inside a nodes entry inside the manifest.
    if depth > 64:
        raise ValueError("object_info schema exceeds the manifest nesting limit")
    if isinstance(value, dict):
        for key, child in value.items():
            if "\0" in key:
                raise ValueError("object_info contains a NUL in a JSON key")
            check_manifest_schema(child, depth + 1)
    elif isinstance(value, list):
        for child in value:
            check_manifest_schema(child, depth + 1)
    elif isinstance(value, str) and "\0" in value:
        raise ValueError("object_info contains a NUL in a JSON string")
    elif type(value) is int and len(str(value)) > 128:
        raise ValueError("object_info contains a number outside the manifest limit")


def write_node_manifest(out, node_ids, object_info_file=None, comfy_url=None):
    if not node_ids or len(node_ids) > MAX_MANIFEST_NODES or len(set(node_ids)) != len(node_ids):
        raise ValueError("pass between 1 and 512 distinct --node-id arguments")
    for node_id in node_ids:
        if not valid_node_label(node_id, 256) or not node_id.strip():
            raise ValueError(f"invalid ComfyUI node ID: {node_id!r}")

    if (object_info_file is None) == (comfy_url is None):
        raise ValueError("choose either an object_info file or a trusted ComfyUI URL")
    if object_info_file is not None:
        with object_info_file.open("rb") as reader:
            snapshot = load_object_info(reader, MAX_OBJECT_INFO_BYTES)
    else:
        base = http_url(comfy_url).rstrip("/")
        if urlsplit(base).query:
            raise ValueError("ComfyUI URL must be a base URL")

    nodes = []
    for node_id in node_ids:
        if object_info_file is None:
            request = Request(f"{base}/object_info/{quote(node_id, safe='')}",
                              headers={"Accept": "application/json"})
            with urlopen(request, timeout=15) as reader:
                snapshot = load_object_info(reader, MAX_NODE_SCHEMA_BYTES + 2048)
        schema = snapshot.get(node_id)
        if not isinstance(schema, dict) or schema.get("name") != node_id:
            raise ValueError(f"object_info did not contain a matching schema for {node_id!r}")
        check_manifest_schema(schema)
        if len(encode_manifest_json(schema)) > MAX_NODE_SCHEMA_BYTES:
            raise ValueError(f"object_info schema exceeds 256 KiB for {node_id!r}")
        entry = {"id": node_id}
        for target, source in (("name", "display_name"), ("category", "category")):
            label = schema.get(source)
            if label and valid_node_label(label, 512):
                entry[target] = label
        entry["schema"] = schema
        nodes.append(entry)

    payload = encode_manifest_json({"version": 1, "nodes": nodes}) + b"\n"
    if len(payload) > MAX_NODE_MANIFEST_BYTES:
        raise ValueError("manifest exceeds 2 MiB")
    with tempfile.TemporaryDirectory(dir=out.parent) as staging:
        pending = Path(staging) / out.name
        pending.write_bytes(payload)
        pending.replace(out)
    return len(nodes)


def publish(archive, registry, token):
    registry = http_url(registry).rstrip("/")
    if urlsplit(registry).query:
        raise ValueError("Registry URL must be a base URL")
    if not token:
        raise ValueError("set COMFY_REGISTRY_TOKEN to the publisher personal access token")
    # Verify and upload using the same open file, including if the path gets replaced.
    with archive.open("rb") as data:
        digest = hashlib.file_digest(data, "sha256").hexdigest()
        checksum = archive.with_suffix(".zip.sha256")
        if checksum.read_text(encoding="ascii").strip() != f"{digest}  {archive.name}":
            raise ValueError("ZIP does not match its build checksum")
        with ZipFile(data) as package:
            config = tomllib.loads(package.read("pyproject.toml").decode("utf-8"))
        name, version = pack_identity(config)
        project = config["project"]
        comfy = config["tool"]["comfy"]
        publisher = comfy["PublisherId"]
        if not publisher or publisher in {".", ".."}:
            raise ValueError("missing or invalid tool.comfy.PublisherId")
        license_info = project["license"]
        if isinstance(license_info, str):
            license_info = {"text": license_info}
        node = {
            "id": name,
            "name": comfy.get("DisplayName") or name,
            "license": json.dumps(license_info),
            "repository": project["urls"]["Repository"],
        }
        if "description" in project:
            node["description"] = project["description"]
        payload = {
            "personal_access_token": token,
            "node": node,
            "node_version": {"version": version, "dependencies": project.get("dependencies", [])},
        }
        endpoint = f"{registry}/publishers/{quote(publisher, safe='')}/nodes/{name}/versions"
        request = Request(endpoint, method="POST", data=json.dumps(payload).encode(),
                          headers={"Content-Type": "application/json"})
        with urlopen(request, timeout=60) as response:
            if response.status != 201:
                raise ValueError(f"Registry returned HTTP {response.status}, expected 201")
            signed_url = http_url(json.load(response)["signedUrl"])
        # A version is reserved by POST. Retry the same PUT instead of creating
        # another version if the connection to object storage drops.
        for attempt in range(3):
            data.seek(0)
            upload = Request(signed_url, method="PUT", data=data, headers={
                "Content-Type": "application/zip", "Content-Length": str(os.fstat(data.fileno()).st_size),
            })
            try:
                with urlopen(upload, timeout=120):
                    return name, version, digest
            except HTTPError as exc:
                if attempt == 2 or exc.code < 500:
                    raise
            except (URLError, TimeoutError, ConnectionError):
                if attempt == 2:
                    raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    builder = commands.add_parser("build", help="package the contents of a prepared node directory")
    builder.add_argument("source", type=Path)
    builder.add_argument("--out", required=True, type=Path)
    manifest = commands.add_parser("manifest", help="capture explicit node schemas from trusted ComfyUI")
    source = manifest.add_mutually_exclusive_group(required=True)
    source.add_argument("--object-info-file", type=Path, help="saved ComfyUI /object_info JSON")
    source.add_argument("--comfy-url", help="trusted ComfyUI base URL")
    manifest.add_argument("--node-id", action="append", required=True, help="exact node class ID; repeat for each node")
    manifest.add_argument("--out", type=Path, required=True, help="write the staged root comfy-nodes.json")
    publisher = commands.add_parser("publish", help="upload an existing ZIP using COMFY_REGISTRY_TOKEN")
    publisher.add_argument("archive", type=Path)
    publisher.add_argument("--registry", required=True, help="private Registry API base URL")
    args = parser.parse_args()
    try:
        if args.command == "build":
            path, digest = build(args.source, args.out)
            print(f"{digest}  {path}")
        elif args.command == "manifest":
            count = write_node_manifest(args.out, args.node_id, args.object_info_file, args.comfy_url)
            print(f"Captured {count} node schemas in {args.out}")
        else:
            name, version, digest = publish(args.archive, args.registry, os.getenv("COMFY_REGISTRY_TOKEN"))
            print(f"Uploaded {name}@{version}  SHA-256 {digest}")
    except HTTPError as exc:
        parser.exit(1, f"HTTP {exc.code} {exc.reason}\n")
    except (KeyError, OSError, ValueError) as exc:
        parser.exit(1, f"{exc}\n")


if __name__ == "__main__":
    main()
