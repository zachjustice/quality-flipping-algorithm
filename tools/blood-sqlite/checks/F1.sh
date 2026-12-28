#!/usr/bin/env bash
# Full gate on Darwin arm64 with Docker. See DECISIONS.md for compiler archives.
set -euo pipefail
cd "$(dirname "$0")/../../.."
if [[ $(uname -sm) != 'Darwin arm64' ]]; then
    echo 'F1 requires macOS arm64 and Docker. Run S2.sh for host-only coverage.' >&2
    exit 1
fi
bash tools/blood-sqlite/checks/S2.sh

# Give the containers only the build inputs. The compiler needs x86-64-v3.
cache=$PWD/.scratch/blood-sqlite
mkdir -p "$cache/F1"
work=$(mktemp -d "$cache/F1/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
mkdir -p "$work"/{tools/blood-sqlite/checks,third_party,.scratch/blood-sqlite,emulator}
cp tools/blood-sqlite/checks/S2.sh "$work/tools/blood-sqlite/checks/"
cp tools/blood-sqlite/{fork,upstream}.sha256 "$work/tools/blood-sqlite/"
cp -R third_party/bloody-sqlite "$work/third_party/"
cp "$cache/blood-0.0.25-linux-x86_64.tar.gz" "$work/.scratch/blood-sqlite/"
docker run --rm --platform linux/arm64 -v "$work/emulator:/out" debian:bookworm bash -euc '
    apt-get update -qq
    cd /tmp
    apt-get download qemu-user-static
    dpkg-deb -x qemu-user-static*.deb qemu
    cp qemu/usr/bin/qemu-x86_64-static /out/'
docker run --rm --platform linux/amd64 -v "$work:/work:ro" -w /work \
    golang:1.26.12-bookworm bash -euc '
    apt-get update -qq
    apt-get install -y --no-install-recommends clang-16 lld-16 >/dev/null
    install -D emulator/qemu-x86_64-static /opt/qfa/qemu-x86_64-static
    export PATH=/usr/lib/llvm-16/bin:$PATH
    bash tools/blood-sqlite/checks/S2.sh'
