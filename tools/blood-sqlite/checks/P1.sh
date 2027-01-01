#!/usr/bin/env bash
# The candidate and fallback releases for Linux amd64: two builds from separate
# copies of the sources match byte for byte, the driver and the packaged flips
# work on Ubuntu 24.04, and deploy-release.sh installs either and goes back.
#   Linux amd64     runs everything here. Needs what build.sh needs, binutils,
#                   Node 22, Python 3 and qemu-user-static, as an unprivileged user.
#   Darwin arm64    runs the Linux steps in Docker. Needs Python 3, and access to
#                   Docker Hub, Debian and npm.
#   --host          On Darwin only, without Docker: the same steps for macOS
#                   bundles. It says nothing about Linux.
# Both need the Linux amd64 release of Blood staged (DECISIONS.md, S2) and a filled
# module cache. The releases stay in .scratch/blood-sqlite/P1/releases-*.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
cache=$root/.scratch/blood-sqlite
umask 022
case "$(uname -sm) ${1:-}" in
    'Linux x86_64 ')
        mode=native
        EMULATOR=$(command -v qemu-x86_64-static || command -v qemu-x86_64) || { echo 'P1 needs qemu-user-static' >&2; exit 1; }
        export EMULATOR ;;
    'Darwin arm64 ')
        mode=docker
        docker info > /dev/null || { echo 'NOT RUN: Linux amd64. P1 needs Docker on macOS.' >&2; exit 1; } ;;
    'Darwin arm64 --host') mode=host ;;
    *) echo "usage: P1.sh, or P1.sh --host on Darwin arm64" >&2; exit 2 ;;
esac

# Choosing the candidate for production is a step of the maintainer.
if grep -rnE 'bloodsqlite|blood-sqlite|bsqlite' deploy .github/workflows/{deploy,release,pr-ci}.yml; then
    echo 'The deployment must not know the candidate' >&2
    exit 1
fi

mkdir -p "$cache/P1"
work=$(mktemp -d "$cache/P1/run.XXXXXXXX")
trap 'chmod -R u+w "$work" || true; rm -rf "$work"' EXIT
platform=linux-x86_64
if [[ $mode == host ]]; then platform=macos-arm64; fi
cp "$cache/blood-0.0.25-$platform.tar.gz" "$work/blood.tar.gz"
# What a checkout holds, with the changes under review and without ignored files.
git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' file; do
    if [[ -e $file || -L $file ]]; then printf '%s\0' "$file"; fi
done > "$work/files"
for build in first another/place; do
    mkdir -p "$work/$build/source"
    COPYFILE_DISABLE=1 tar --null -T "$work/files" -cf - | tar -C "$work/$build/source" -xf -
done
chmod -R u+rwX,go+rX "$work"
SOURCE_COMMIT=$(git rev-parse HEAD)
if [[ -n $(git status --porcelain) ]]; then SOURCE_COMMIT+=-dirty; fi
export SOURCE_COMMIT
steps=first/source/tools/blood-sqlite/checks/p1/steps.sh

if [[ $mode == docker ]]; then
    modules=$(go env GOMODCACHE)
    container() {
        local arch=$1 image=$2
        shift 2
        docker run --rm --platform "linux/$arch" -v "$work:/work" -v "$modules:/go/pkg/mod:ro" -w /work \
            -e DEBIAN_FRONTEND=noninteractive "$image" bash -euo pipefail -c "$@"
    }
    # The Blood compiler needs x86-64-v3, which Docker's emulation lacks. The
    # amd64 Go compiler crashes under emulation, so Go is compiled on arm64.
    container arm64 golang:1.26.12-bookworm '
        apt-get update -qq
        cd /tmp
        apt-get download qemu-user-static
        dpkg-deb -x qemu-user-static*.deb qemu
        install -m 0755 qemu/usr/bin/qemu-x86_64-static /work/'
    container amd64 golang:1.26.12-bookworm "
        apt-get update -qq
        apt-get install -y --no-install-recommends clang-16 lld-16 > /dev/null
        export PATH=/usr/lib/llvm-16/bin:\$PATH BLOOD_EMULATOR=/work/qemu-x86_64-static
        bash $steps blood /work"
    container arm64 node:22-bookworm-slim "bash $steps web /work"
    container arm64 golang:1.26.12-bookworm "
        apt-get update -qq
        apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross > /dev/null
        export GOTOOLCHAIN=local GOOS=linux GOARCH=amd64 CC=x86_64-linux-gnu-gcc
        bash $steps go /work"
    bash "$work/$steps" pack "$work"
    container arm64 golang:1.26.12-bookworm "bash $steps inspect /work"
    # The production system, without a compiler or any package added. Nobody can
    # write to the release there either. QEMU reports a program that a signal ends,
    # unless it tried to write its core and failed. So it must not try.
    docker run --rm --network none --platform linux/amd64 --ulimit core=0 -v "$work:/work:ro" -w /work \
        -e EMULATOR=/work/qemu-x86_64-static -e EMULATED=1 ubuntu:24.04 bash -euo pipefail -c "
        bash $steps install /work /opt/p1
        install -d -o nobody -g nogroup -m 0700 /tmp/nobody
        HOME=/tmp/nobody TMPDIR=/tmp/nobody setpriv --reuid=nobody --regid=nogroup --clear-groups --no-new-privs \
            bash $steps run /work /opt/p1"
else
    [[ $(id -u) != 0 ]] || { echo 'Run P1 as an unprivileged user' >&2; exit 1; }
    GOTOOLCHAIN=$(go env GOVERSION)
    export GOTOOLCHAIN
    for step in blood web go pack; do bash "$work/$steps" "$step" "$work"; done
    if [[ $mode == native ]]; then bash "$work/$steps" inspect "$work"; fi
    bash "$work/$steps" install "$work" "$work/opt"
    bash "$work/$steps" run "$work" "$work/opt"
fi
bash "$work/first/source/tools/blood-sqlite/checks/p1/deploy.sh" "$work/first/out"

releases=$cache/P1/releases-$platform
rm -rf "$releases"
mkdir "$releases"
cp -R "$work/first/out/candidate" "$work/first/out/fallback" "$releases/"
if [[ $mode == host ]]; then
    echo 'P1 passed for macOS arm64 bundles only. NOT RUN: Linux amd64.'
else
    echo "P1 passed on Linux amd64 ($mode). The releases are in $releases."
fi
