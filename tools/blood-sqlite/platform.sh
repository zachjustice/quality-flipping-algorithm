# shellcheck shell=bash disable=SC2034
# Sourced by build.sh and bundle.sh after they set root. Names the platform and
# the pinned Blood release for it. An arm64 Linux host can compile only the Go
# parts, and those for amd64 (see DECISIONS.md, P1).
platform='' sha=''
case "$(uname -sm)" in
    'Darwin arm64') ext=dylib; here=@loader_path; platform=macos-arm64; sha=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    'Linux x86_64') ext=so; here='$ORIGIN'; platform=linux-x86_64; sha=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
    'Linux aarch64')
        [[ ${GOARCH:-} == amd64 && -n ${CC:-} ]] || { echo 'Set GOARCH=amd64 and CC to an amd64 cross compiler' >&2; exit 1; }
        ext=so; here='$ORIGIN' ;;
    *) echo 'Need Darwin arm64 or Linux amd64' >&2; exit 1 ;;
esac

# Unpacks the verified compiler into the new directory $1/tool and sets blood,
# the command that runs it. BLOOD_ARCHIVE names the release if it is not staged.
# BLOOD_EMULATOR names a static qemu-x86_64 for a CPU without x86-64-v3.
unpack_blood() {
    [[ -n $platform ]] || { echo 'The Blood compiler needs Darwin arm64 or Linux amd64' >&2; return 1; }
    local archive=${BLOOD_ARCHIVE:-$root/.scratch/blood-sqlite/blood-0.0.25-$platform.tar.gz}
    printf '%s  %s\n' "$sha" "$archive" | shasum -a 256 -c - >&2 || return 1
    mkdir "$1/tool" "$1/home" || return 1
    tar -xzf "$archive" -C "$1/tool" || return 1
    blood=("$1/tool/blood")
    if [[ -n ${BLOOD_EMULATOR:-} ]]; then blood=("$BLOOD_EMULATOR" -cpu max "$1/tool/blood"); fi
}

# For the subshell that runs the compiler: no download, no shared cache, and code
# for the baseline CPU.
isolate_blood() {
    export HOME=$1/home XDG_CACHE_HOME=$1/home/.cache BLOOD_CACHE_DIR=$1/home/blood
    export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
}
