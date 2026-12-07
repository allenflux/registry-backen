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
    publisher = commands.add_parser("publish", help="upload an existing ZIP using COMFY_REGISTRY_TOKEN")
    publisher.add_argument("archive", type=Path)
    publisher.add_argument("--registry", required=True, help="private Registry API base URL")
    args = parser.parse_args()
    try:
        if args.command == "build":
            path, digest = build(args.source, args.out)
            print(f"{digest}  {path}")
        else:
            name, version, digest = publish(args.archive, args.registry, os.getenv("COMFY_REGISTRY_TOKEN"))
            print(f"Uploaded {name}@{version}  SHA-256 {digest}")
    except HTTPError as exc:
        parser.exit(1, f"HTTP {exc.code} {exc.reason}\n")
    except (KeyError, OSError, ValueError) as exc:
        parser.exit(1, f"{exc}\n")


if __name__ == "__main__":
    main()
