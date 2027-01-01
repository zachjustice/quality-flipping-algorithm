"""Packs a release tree so that equal files give equal bytes.

    python3 -I pack.py TREE OUTPUT_DIR

Adds SHA256SUMS to TREE and writes release.tar.gz and RELEASE_ID. The id is the
start of the checksum of SHA256SUMS, in the form deploy-release.sh wants for the
name of a release. Two builds of one commit must not share a name there, since a
deploy of the name that is already serving keeps the flip it finds.
"""

import gzip
import hashlib
import os
from pathlib import Path
import stat
import sys
import tarfile


def main(tree, output):
    sums = tree / "SHA256SUMS"
    sums.unlink(missing_ok=True)
    paths = sorted(tree.rglob("*"), key=lambda path: path.relative_to(tree).as_posix())
    for path in paths:
        # A link or a device would be followed or recreated by root on the host.
        if not (path.is_dir() or path.is_file()) or path.is_symlink():
            raise SystemExit(f"pack: not a regular file: {path}")
    lines = [f"{hashlib.sha256(path.read_bytes()).hexdigest()}  {path.relative_to(tree).as_posix()}\n"
             for path in paths if path.is_file()]
    sums.write_text("".join(lines), encoding="utf-8")

    archive = output / "release.tar.gz"
    with archive.open("wb") as raw, \
            gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0) as packed, \
            tarfile.open(fileobj=packed, mode="w", format=tarfile.USTAR_FORMAT) as release:
        for path in paths + [sums]:
            member = tarfile.TarInfo(path.relative_to(tree).as_posix())
            if path.is_dir():
                member.type, member.mode = tarfile.DIRTYPE, 0o755
                release.addfile(member)
                continue
            # The checkout's umask must not decide what a service may read.
            member.mode = 0o755 if path.stat().st_mode & stat.S_IXUSR else 0o644
            member.size = path.stat().st_size
            with path.open("rb") as stream:
                release.addfile(member, stream)
    identity = hashlib.sha256(sums.read_bytes()).hexdigest()[:40]
    (output / "RELEASE_ID").write_text(identity + "\n", encoding="utf-8")


if __name__ == "__main__":
    if len(sys.argv) != 3:
        raise SystemExit("usage: pack.py TREE OUTPUT_DIR")
    os.umask(0o022)
    main(Path(sys.argv[1]), Path(sys.argv[2]))
