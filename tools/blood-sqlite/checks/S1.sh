#!/usr/bin/env bash
# From repo root. Requires Go per go.mod, curl, tar, shasum, nm and a C compiler.
# Darwin arm64: Xcode CLI tools and Docker with amd64 emulation and Debian access.
# --linux-only diagnostic: Linux amd64 v3 build CPU, clang/lld 16 and binutils.
set -euo pipefail
if (( $# > 1 )) || [[ $# == 1 && $1 != --linux-only ]]; then
    echo "Usage: bash $0 [--linux-only]" >&2
    exit 2
fi
root=$(pwd -P)
cache=$root/.scratch/blood-sqlite
mkdir -p "$cache/S1"
work=$(mktemp -d "$cache/S1/run.XXXXXXXX")
trap 'rm -rf "$work"' EXIT

fetch() {
    local file=$cache/$1
    if [[ ! -f $file ]]; then
        curl -fsSL --retry 3 "$2" -o "$work/download"
        mv "$work/download" "$file"
    fi
    cp "$file" "$dir/"
    printf '%s  %s\n' "$3" "$dir/$1" | shasum -a 256 -c -
}

prepare() {
    dir=$work/$1
    mkdir "$dir"
    cp -R docs/research/blood-sqlite/spike "$dir/"
    cp tools/blood-sqlite/checks/s1/probe.blood "$dir/spike/"
    cp tools/blood-sqlite/checks/s1/{*.sh,main.go.txt} "$dir/"
    local asset=blood-0.0.25-$1.tar.gz
    fetch "$asset" "https://github.com/anomalyco/blood/releases/download/v0.0.25/$asset" "$2"
    fetch driver.tar.gz https://codeload.github.com/cajasmota/bloody-sqlite/tar.gz/a2a4a360babb37e6cf5af8cf574471c9108d0306 1b6dff29f63ec7134e401cd4bb8032d9134d2fe61abea687388bf897e7045e05
}

native() (
    export GOTOOLCHAIN="$(go env GOVERSION)" GOCACHE="$cache/go-cache" CC="${CC:-cc}"
    cd "$dir"
    bash build.sh
    bash link.sh
    bash run.sh
)

container() {
    docker run --rm --platform "linux/$1" -v "$dir:/work" -w /work \
        golang:1.26.12-bookworm bash -euc "$2"
}

linux_hash=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84
case "$(uname -sm)" in
    'Linux x86_64')
        if (( $# == 0 )); then
            echo 'Full S1 requires Darwin arm64 with Docker to cover both targets. Use --linux-only for a partial check.' >&2
            exit 1
        fi
        echo 'Partial S1 check on Linux amd64 only' >&2
        prepare linux-x86_64 "$linux_hash"
        native
        ;;
    'Darwin arm64')
        if (( $# != 0 )); then
            echo '--linux-only requires Linux amd64' >&2
            exit 1
        fi
        prepare macos-arm64 d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566
        native
        prepare linux-x86_64 "$linux_hash"
        # Only the compiler needs v3. Run the resulting binary under Docker's
        # default amd64 emulation, with Go compiled on the native arm64 VM.
        container arm64 '
            apt-get update -qq
            cd /tmp
            apt-get download qemu-user-static
            dpkg-deb -x qemu-user-static*.deb qemu
            cp qemu/usr/bin/qemu-x86_64-static /work/'
        container amd64 '
            apt-get update -qq
            apt-get install -y --no-install-recommends clang-16 lld-16 >/dev/null
            bash build.sh'
        container arm64 '
            apt-get update -qq
            apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross >/dev/null
            export GOOS=linux GOARCH=amd64 CC=x86_64-linux-gnu-gcc
            bash link.sh'
        container amd64 'bash run.sh'
        ;;
    *) echo 'Need Darwin arm64 or Linux amd64' >&2; exit 1 ;;
esac
