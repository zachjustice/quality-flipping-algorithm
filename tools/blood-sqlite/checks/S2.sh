#!/usr/bin/env bash
# Offline. Stage the pinned Blood release as described in DECISIONS.md.
set -euo pipefail
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
cache="$root/.scratch/blood-sqlite"
case "$(uname -sm)" in
    'Darwin arm64') platform=macos-arm64; sha=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    'Linux x86_64') platform=linux-x86_64; sha=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
    *) echo 'Need Darwin arm64 or Linux amd64' >&2; exit 1 ;;
esac
archive="$cache/blood-0.0.25-$platform.tar.gz"
printf '%s  %s\n' "$sha" "$archive" | shasum -a 256 -c -
# Blood refuses cache directories inside a Git checkout.
tmp=$(mktemp -d)
tmp=$(cd "$tmp" && pwd -P)
trap 'rm -rf "$tmp"' EXIT
mkdir "$tmp/tool"
tar -xzf "$archive" -C "$tmp/tool"

# Preserve the import manifest. The fork pins changed and added files.
awk 'seen[FILENAME,$2]++ {exit 1} {files[$2]=$0} END {for (p in files) print files[p]}' \
    tools/blood-sqlite/{upstream,fork}.sha256 | LC_ALL=C sort -k2 > "$tmp/expected"
compiler=("$tmp/tool/blood")
if [[ $platform == linux-x86_64 && -x /opt/qfa/qemu-x86_64-static ]]; then
    compiler=(/opt/qfa/qemu-x86_64-static -cpu max "$tmp/tool/blood")
fi

verify() (
    # cp -R can preserve a root symlink that find would miss after cd.
    [[ ! -L "$1" ]] || { echo "Refusing symlink root: $1" >&2; exit 1; }
    cd "$1" || exit 1
    # Include dotfiles and reject symlinks and unexpected build inputs.
    find . ! -type d ! -type f > "$tmp/special" || exit 1
    [[ ! -s "$tmp/special" && -x tools/check.sh && -x bench/run.sh ]] || exit 1
    find . -type f -print0 | xargs -0 shasum -a 256 | LC_ALL=C sort -k2 > "$tmp/hashes" || exit 1
    diff -u "$tmp/expected" "$tmp/hashes"
)

cp -R third_party/bloody-sqlite "$tmp/driver"
verify "$tmp/driver"
ln -s "$tmp/driver" "$tmp/linked"
if verify "$tmp/linked" 2>"$tmp/link-error"; then
    echo 'Symlink to verified wrapper passed integrity check' >&2
    exit 1
fi
cp -R "$tmp/driver" "$tmp/repeat"
verify "$tmp/repeat"
echo '// provenance negative control' >> "$tmp/repeat/db.blood"
if verify "$tmp/repeat" > "$tmp/mismatch"; then
    echo 'Modified wrapper passed integrity check' >&2
    exit 1
fi
grep -q ' ./db.blood$' "$tmp/mismatch"
cp "$tmp/driver/db.blood" "$tmp/repeat/"
verify "$tmp/repeat"
export BLOOD_TOOLCHAIN=local BLOOD_CPU=generic BLOOD_OFFLINE=1 BLOOD_NO_VERDICT_CACHE=1
for run in driver repeat; do
    cd "$tmp/$run"
    export HOME="$tmp/home-$run" TMPDIR="$tmp/temp-$run"
    export XDG_CACHE_HOME="$HOME/.cache" BLOOD_CACHE_DIR="$HOME/blood"
    mkdir -p "$HOME" "$TMPDIR"
    if [[ $run == driver ]]; then
        "${compiler[@]}" check
        "${compiler[@]}" test 2>&1 | tee "$tmp/tests"
        grep -Fxq 'ok listed=0 picked=37 executed=37 passed=37 failed=0 skipped=0 refused=0' "$tmp/tests"
    fi
    "${compiler[@]}" build bloody_sqlite.example.main -o "$HOME/example"
    "$HOME/example" > "$tmp/$run.out"
    cmp example/expected.txt "$tmp/$run.out"
done
cmp "$tmp/home-driver/example" "$tmp/home-repeat/example"
echo 'Two offline builds matched and both examples passed.'
