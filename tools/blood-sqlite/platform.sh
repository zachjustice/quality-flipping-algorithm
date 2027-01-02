# shellcheck shell=bash disable=SC2034
# Sourced after setting root. The compiler runs on the host, even when
# build.sh --flip targets a different architecture.
platform='' sha=''
case "$(uname -sm)" in
    'Darwin arm64') ext=dylib; here=@loader_path; platform=macos-arm64; sha=d480f13c805a11a829297fd5dcc9cb0cef71fbcbbacae87725dd3edaabdbe566 ;;
    'Linux x86_64') ext=so; here='$ORIGIN'; platform=linux-x86_64; sha=0c5e90877eda2a174500dbe02f37b35b0c5e771a7e60919b3eb42cb517fd7e84 ;;
    'Linux aarch64') ext=so; here='$ORIGIN'; platform=linux-arm64; sha=68a0dd09f4386ee8a39c4120857e015fc94afa1830ca98341bb7a0fb294b2249 ;;
    *) echo 'Blood SQLite needs macOS arm64, Linux arm64 or Linux amd64' >&2; exit 1 ;;
esac
asset=blood-0.0.25-$platform.tar.gz
staged_archive=$root/.scratch/blood-sqlite/$asset
blood_archive=${BLOOD_ARCHIVE:-$staged_archive}
if [[ -z ${BLOOD_ARCHIVE:-} && ! -f $blood_archive && -f /opt/blood/$asset ]]; then
    blood_archive=/opt/blood/$asset
fi

verify_blood() {
    printf '%s  %s\n' "$sha" "$1" | shasum -a 256 -c - >&2
}

# Fetch atomically so concurrent setup commands never unpack a partial archive.
fetch_blood() (
    local dest=$1 tmp
    mkdir -p "$(dirname "$dest")" || return 1
    tmp=$(mktemp "$dest.XXXXXX") || return 1
    trap 'rm -f "$tmp"' EXIT
    curl --fail --silent --show-error --location --retry 3 --output "$tmp" \
        "https://github.com/anomalyco/blood/releases/download/v0.0.25/$asset" || return 1
    verify_blood "$tmp" || return 1
    mv -f "$tmp" "$dest"
)

blood_go_tags() {
    local tags=bloodsqlite
    # Use the pure-Go resolver and user lookup even with cgo enabled, as on
    # the production build. The unit tests also run with sockets forbidden.
    if [[ $(go env GOOS) == linux ]]; then tags+=,netgo,osusergo; fi
    printf '%s\n' "$tags${BLOOD_GO_TAGS:+,$BLOOD_GO_TAGS}"
}

# Unpacks the verified compiler into the new directory $1/tool and sets blood,
# the command that runs it. BLOOD_ARCHIVE names the release if it is not staged.
# BLOOD_EMULATOR names a static qemu-x86_64 for a CPU without x86-64-v3.
unpack_blood() {
    [[ -f $blood_archive ]] || {
        echo "Missing Blood compiler archive at $blood_archive. Run tools/blood-sqlite/setup.sh." >&2
        return 1
    }
    verify_blood "$blood_archive" || return 1
    mkdir "$1/tool" "$1/home" || return 1
    tar -xzf "$blood_archive" -C "$1/tool" || return 1
    blood=("$1/tool/blood")
    if [[ -n ${BLOOD_EMULATOR:-} ]]; then blood=("$BLOOD_EMULATOR" -cpu max "$1/tool/blood"); fi
}

# For the subshell that runs the compiler: no download, no shared cache, and code
# for the baseline CPU.
isolate_blood() {
    export HOME=$1/home XDG_CACHE_HOME=$1/home/.cache BLOOD_CACHE_DIR=$1/home/blood
    export BLOOD_TOOLCHAIN=local BLOOD_OFFLINE=1 BLOOD_CPU=generic
}
