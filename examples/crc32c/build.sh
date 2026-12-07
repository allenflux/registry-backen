#!/bin/sh
set -eu

if [ "$#" -ne 1 ]; then
    echo "usage: sh examples/crc32c/build.sh OUTPUT_DIRECTORY" >&2
    exit 2
fi

example_dir=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
cp "$example_dir/node/__init__.py" "$example_dir/node/pyproject.toml" "$stage/"
# A relative output name also keeps the temporary path out of macOS dylib IDs.
(cd "$stage" && rustc --edition=2021 --crate-type=cdylib -O "$example_dir/crc32c.rs" -o _crc32c.so)
# The standard CRC-32C test vector exercises the native code before packaging.
PYTHONDONTWRITEBYTECODE=1 python3 - "$stage" <<'PY'
import runpy
import sys
from pathlib import Path

node = runpy.run_path(str(Path(sys.argv[1]) / "__init__.py"))["RegistryCRC32C"]()
if node.checksum("123456789") != ("e3069283",):
    raise SystemExit("CRC-32C self-test failed")
PY
python3 "$example_dir/../../scripts/node_pack.py" build "$stage" --out "$1"
