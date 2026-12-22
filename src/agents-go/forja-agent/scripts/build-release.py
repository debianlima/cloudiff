#!/usr/bin/env python3
"""Build the forja-agent cutover package (Linux amd64, static binaries).

The package is self-contained for the production host: it carries both
binaries (forja-agent and contract-replay), the operator scripts, the
read-only contract transcript and the module documents. It does not need a Go
toolchain on the host.

    python3 scripts/build-release.py --version 0.2.0

Outputs:
    dist/forja-agent-go-0.2.0/            unpacked release tree
    dist/forja-agent-go-0.2.0.tar.gz      tarball to copy to the host
    dist/forja-agent-go-0.2.0.tar.gz.sha256
"""
from __future__ import annotations

import argparse
import hashlib
import os
import shutil
import subprocess
import sys
import tarfile
import tempfile
import time

DOCS = (
    "CONTRACT.md",
    "CUTOVER.md",
    "MIGRATION.md",
    "README.md",
    "STATUS.md",
    "VALIDATION.md",
)
SCRIPTS = (
    "record-contract.sh",
    "verify-cutover.sh",
    "verify-rollback.sh",
    "import-fileops.py",
)
EXECUTABLES = {
    "forja-agent",
    "contract-replay",
    "scripts/record-contract.sh",
    "scripts/verify-cutover.sh",
    "scripts/verify-rollback.sh",
    "scripts/import-fileops.py",
}


def sha256_file(path: str) -> str:
    digest = hashlib.sha256()
    with open(path, "rb") as stream:
        for chunk in iter(lambda: stream.read(1 << 20), b""):
            digest.update(chunk)
    return digest.hexdigest()


def run_build(repo: str, binary_name: str, source: str, version: str | None) -> None:
    env = os.environ.copy()
    env.update({"CGO_ENABLED": "0", "GOOS": "linux", "GOARCH": "amd64"})
    out = os.path.join(repo, "bin", binary_name)
    os.makedirs(os.path.dirname(out), exist_ok=True)
    ldflags = "-s -w"
    if version is not None:
        ldflags += " -X cloudiff.local/agents/forja-agent/internal/config.Version=" + version
    command = ["go", "build", "-trimpath", "-ldflags", ldflags, "-o", out, source]
    print("+", " ".join(command))
    subprocess.run(command, cwd=repo, env=env, check=True)


def go_version(repo: str) -> str:
    try:
        proc = subprocess.run(["go", "version"], cwd=repo, capture_output=True, text=True, check=True)
        return proc.stdout.strip()
    except Exception:
        return "unknown"


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("--version", default=os.environ.get("VERSION", "0.2.0"), help="release version (default 0.2.0)")
    parser.add_argument("--out-dir", default="dist", help="output directory relative to the module (default dist)")
    parser.add_argument("--skip-build", action="store_true", help="reuse bin/ binaries already built")
    args = parser.parse_args()

    repo = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    version = args.version
    release_name = "forja-agent-go-" + version
    out_dir = os.path.join(repo, args.out_dir)
    staging = os.path.join(out_dir, release_name)

    if not args.skip_build:
        run_build(repo, "forja-agent", "./cmd/forja-agent", version)
        run_build(repo, "contract-replay", "./cmd/contract-replay", None)

    binaries = {
        "forja-agent": os.path.join(repo, "bin", "forja-agent"),
        "contract-replay": os.path.join(repo, "bin", "contract-replay"),
    }
    for name, path in binaries.items():
        if not os.path.exists(path):
            raise SystemExit("missing built binary: " + path)
        with open(path, "rb") as handle:
            if handle.read(4) != b"\x7fELF":
                raise SystemExit("%s is not a static Linux ELF binary" % path)

    if os.path.exists(staging):
        shutil.rmtree(staging)
    os.makedirs(os.path.join(staging, "scripts"))
    os.makedirs(os.path.join(staging, "testdata"))

    for name, path in binaries.items():
        shutil.copy2(path, os.path.join(staging, name))
    for name in SCRIPTS:
        source = os.path.join(repo, "scripts", name)
        if not os.path.exists(source):
            raise SystemExit("missing script: " + source)
        shutil.copy2(source, os.path.join(staging, "scripts", name))
    transcript = os.path.join(repo, "testdata", "contract-readonly.jsonl")
    shutil.copy2(transcript, os.path.join(staging, "testdata", "contract-readonly.jsonl"))
    for name in DOCS:
        source = os.path.join(repo, name)
        if not os.path.exists(source):
            raise SystemExit("missing document: " + source)
        shutil.copy2(source, os.path.join(staging, name))

    info = [
        "name=" + release_name,
        "version=" + version,
        "go=" + go_version(repo),
        "built_at=" + time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        "platform=linux/amd64",
        "cgo=0",
    ]
    with open(os.path.join(staging, "RELEASE.txt"), "w", encoding="utf-8", newline="\n") as handle:
        handle.write("\n".join(info) + "\n")

    files = []
    for root, dirs, names in os.walk(staging):
        dirs.sort()
        for name in sorted(names):
            full = os.path.join(root, name)
            rel = os.path.relpath(full, staging).replace(os.sep, "/")
            if rel == "SHA256SUMS":
                continue
            files.append((rel, full))
    files.sort()
    with open(os.path.join(staging, "SHA256SUMS"), "w", encoding="utf-8", newline="\n") as handle:
        for rel, full in files:
            handle.write("%s  %s\n" % (sha256_file(full), rel))

    tar_path = os.path.join(out_dir, release_name + ".tar.gz")
    if os.path.exists(tar_path):
        os.unlink(tar_path)

    def normalize(member: tarfile.TarInfo) -> tarfile.TarInfo:
        rel = member.name.split("/", 1)[1] if "/" in member.name else ""
        if rel in EXECUTABLES:
            member.mode = 0o755
        elif member.isfile():
            member.mode = 0o644
        member.uid = 0
        member.gid = 0
        member.uname = "root"
        member.gname = "root"
        return member

    with tarfile.open(tar_path, "w:gz") as archive:
        archive.add(staging, arcname=release_name, filter=normalize)
    digest = sha256_file(tar_path)
    with open(tar_path + ".sha256", "w", encoding="utf-8", newline="\n") as handle:
        handle.write("%s  %s\n" % (digest, os.path.basename(tar_path)))

    print("package: " + staging)
    print("tarball: " + tar_path)
    print("sha256: " + digest)
    for rel, full in files:
        print("%s  %s" % (sha256_file(full), rel))
    return 0


if __name__ == "__main__":
    sys.exit(main())
