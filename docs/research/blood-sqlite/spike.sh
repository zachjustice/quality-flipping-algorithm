#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd -P)
cache="$here/../../../.scratch/blood-sqlite"
mkdir -p "$cache"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
tmp=$(cd "$tmp" && pwd -P)
get() {
    local file="$cache/$1"
    if [[ ! -f "$file" ]]; then
        curl -fsSL --retry 3 "$2" -o "$tmp/download"
        mv "$tmp/download" "$file"
    fi
    printf '%s  %s\n' "$3" "$file" | shasum -a 256 -c -
}
case "$(uname -sm)" in
    'Darwin arm64') os=macos-arm64; ext=dylib; hash=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    'Linux x86_64') os=linux-x86_64; ext=so; hash=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
    *) echo 'Need Darwin arm64 or Linux amd64' >&2; exit 1 ;;
esac
asset="blood-0.0.25-$os.tar.gz"
get "$asset" "https://github.com/anomalyco/blood/releases/download/v0.0.25/$asset" "$hash"
get driver.tar.gz https://codeload.github.com/cajasmota/bloody-sqlite/tar.gz/a2a4a360babb37e6cf5af8cf574471c9108d0306 1b6dff29f63ec7134e401cd4bb8032d9134d2fe61abea687388bf897e7045e05
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN
export GOWORK=off
export GOCACHE="$here/../../../.scratch/blood-sqlite/go-cache"
cd "$tmp"
mkdir driver tool
tar -xzf "$cache/$asset" -C tool
tar -xzf "$cache/driver.tar.gz" --strip-components=1 -C driver
cp -R "$here/spike" .
echo 'Workspace { members: ["driver", "spike"] }' > workspace.blood
export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
compiler=(tool/blood)
if [[ -n "${BLOOD_EMULATOR:-}" ]]; then compiler=("$BLOOD_EMULATOR" -cpu max tool/blood); fi
"${compiler[@]}" build spike --cdylib --emit-header smoke.h -o "$tmp/libsmoke.$ext"
cp spike/main.go.txt main.go
go mod init example.com/qfa-smoke
CGO_ENABLED=1 go run .
