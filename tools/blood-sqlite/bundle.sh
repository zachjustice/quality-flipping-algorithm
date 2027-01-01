#!/usr/bin/env bash
# Builds two releases of one source tree, for the platform it runs on:
#   OUTPUT_DIR/candidate/release.tar.gz    flip on the Blood SQLite library
#   OUTPUT_DIR/fallback/release.tar.gz     flip on the Go SQLite driver
# Both have the layout that deploy/deploy-release.sh installs, and the same
# flip-score, website and units. RELEASE_ID beside each names its content. How to
# install one and get back is in docs/blood-sqlite-release.md. Nothing here
# publishes or deploys.
#   bash tools/blood-sqlite/bundle.sh OUTPUT_DIR
#   bash tools/blood-sqlite/bundle.sh fallback OUTPUT_DIR   # skip Blood SQLite
# or one step at a time, on machines that share the paths of OUTPUT_DIR and of
# the checkout (checks/P1.sh does this where Go cannot run on the target):
#   blood  the library and flip-score. Needs what build.sh --library needs.
#   go     both flips. Honors GOOS, GOARCH and CC. Offline, needs the module cache.
#   web    the website, with npm. WEB_DIST names a finished web/dist instead.
#   pack   the archives. Needs Python 3, and Git unless SOURCE_COMMIT is set.
set -euo pipefail
usage() { echo 'usage: bundle.sh [fallback|blood|go|web|pack] OUTPUT_DIR' >&2; exit 2; }
steps=(blood go web pack)
build_candidate=true
if [[ $# -eq 2 ]]; then
    case $1 in
        fallback) build_candidate=false ;;
        blood | go | web | pack) steps=("$1") ;;
        *) usage ;;
    esac
    shift
fi
[[ $# -eq 1 && -n "$1" ]] || usage
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd -P)
umask 022
mkdir -p "$1/stage"
out=$(cd "$1" && pwd -P)
stage=$out/stage
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'rm -rf "$work"' EXIT

# The commands of deploy/build-scorer.sh, which cannot use an emulator. It also
# compares the worker with Go. checks/P1.sh does that on the target.
build_scorer() (
    source "$root/tools/blood-sqlite/platform.sh"
    unpack_blood "$work"
    cp -R "$root/internal/bloodscore/worker" "$work/worker"
    isolate_blood "$work"
    cd "$work/worker"
    "${blood[@]}" test --engine native --release --frozen >&2
    "${blood[@]}" build --release --frozen -o "$work/flip-score" >&2
    {
        cat NOTICE
        printf '\nGo license\n\n'
        cat GO-LICENSE
        printf '\nBlood 0.0.25\n\n'
        cat "$work/tool/LICENSE" "$work/tool/THIRD-PARTY-NOTICES.md" "$work/tool/UNICODE-LICENSE.txt"
    } > "$stage/scorer/flip-score.NOTICES"
    cp "$work/flip-score" "$stage/scorer/"
)

step_blood() {
    rm -rf "$stage/blood" "$stage/scorer"
    mkdir -p "$stage/scorer"
    if $build_candidate; then
        bash "$root/tools/blood-sqlite/build.sh" --library "$stage/blood"
    fi
    build_scorer
    clang --version | sed -n 1p > "$stage/scorer/clang"
}

# The license of Go and of every module that go list finds in flip.
go_notices() {
    printf 'flip contains Go and the modules below.\n\nGo\n\n'
    cat "$root/internal/bloodscore/worker/GO-LICENSE"
    go list -deps "$@" -f '{{with .Module}}{{if not .Main}}{{.}}{{"\t"}}{{.Dir}}{{end}}{{end}}' ./cmd/flip > "$work/packages"
    LC_ALL=C sort -u "$work/packages" > "$work/modules"
    [[ -s $work/modules ]]
    local module dir file
    while IFS=$'\t' read -r module dir; do
        [[ -n $module ]] || continue
        find "$dir" -maxdepth 1 -type f \( -iname '*licen[cs]e*' -o -iname 'copying*' -o -iname 'notice*' -o -iname 'patents*' \) \
            ! -name '*.go' ! -name 'go.*' | LC_ALL=C sort > "$work/licenses"
        [[ -s $work/licenses ]] || { echo "No license found for $module" >&2; return 1; }
        while IFS= read -r file; do
            printf '\n%s, %s\n\n' "$module" "$(basename "$file")"
            cat "$file"
        done < "$work/licenses"
    done < "$work/modules"
}

step_go() {
    rm -rf "$stage/go"
    mkdir -p "$stage/go/candidate" "$stage/go/fallback"
    # Without the VCS stamp the bytes depend on the sources alone. The bundle
    # names its commit in a file.
    export GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off GOWORK=off
    export GOCACHE=${GOCACHE:-$root/.scratch/blood-sqlite/go-cache}
    cd "$root"
    (
        export CGO_ENABLED=0
        go build -trimpath -o "$stage/go/fallback/flip" ./cmd/flip
        go_notices > "$stage/go/fallback/flip.NOTICES"
    )
    go env GOOS GOARCH | paste -sd- - > "$stage/go/platform"
    go env GOVERSION > "$stage/go/version"
    $build_candidate || return 0
    bash "$root/tools/blood-sqlite/build.sh" --flip "$stage/blood"
    cp "$stage/blood/bin/flip" "$stage/go/candidate/"
    (
        source "$stage/blood/go.env"
        go_notices -tags bloodsqlite > "$stage/go/candidate/flip.NOTICES"
    )
    "${CC:-cc}" --version | sed -n 1p > "$stage/go/candidate/cc"
}

step_web() {
    rm -rf "$stage/web"
    mkdir "$stage/web"
    local dist=${WEB_DIST:-}
    if [[ -z $dist ]]; then
        # A fresh install, whatever node_modules the checkout has.
        mkdir "$work/web"
        tar -C "$root/web" --exclude ./node_modules --exclude ./dist --exclude ./.claude -cf - . | tar -C "$work/web" -xf -
        (cd "$work/web" && npm ci --no-audit --no-fund && npm run build) >&2
        dist=$work/web/dist
    fi
    [[ -s $dist/index.html ]] || { echo "No website in $dist" >&2; return 1; }
    cp -R "$dist" "$stage/web/dist"
}

commit() {
    if [[ -n ${SOURCE_COMMIT:-} ]]; then printf '%s\n' "$SOURCE_COMMIT"; return; fi
    local revision changed
    revision=$(git -C "$root" rev-parse HEAD) || return 1
    changed=$(git -C "$root" status --porcelain) || return 1
    printf '%s\n' "$revision${changed:+-dirty}"
}

step_pack() {
    local revision kind tree name
    revision=$(commit)
    for kind in candidate fallback; do
        if [[ $kind == candidate ]] && ! $build_candidate; then continue; fi
        tree=$work/$kind
        mkdir -p "$tree/bin" "$tree/web" "$tree/deploy"
        cp "$stage/go/$kind/flip" "$stage/go/$kind/flip.NOTICES" "$stage/scorer/flip-score" "$stage/scorer/flip-score.NOTICES" "$tree/bin/"
        chmod 0755 "$tree/bin/flip" "$tree/bin/flip-score"
        cp -R "$stage/web/dist" "$tree/web/dist"
        # What deploy/assemble-release.py takes from the checkout.
        for name in Caddyfile validate-caddy.sh systemd sysusers.d tmpfiles.d; do cp -R "$root/deploy/$name" "$tree/deploy/"; done
        printf '%s\n' "$revision" > "$tree/COMMIT"
        {
            if [[ $kind == candidate ]]; then echo 'sqlite blood'; else echo 'sqlite modernc'; fi
            printf 'platform %s\ncommit %s\n' "$(cat "$stage/go/platform")" "$revision"
            printf 'go %s\nblood 0.0.25\nclang %s\n' "$(cat "$stage/go/version")" "$(cat "$stage/scorer/clang")"
            if [[ $kind == candidate ]]; then printf 'cc %s\n' "$(cat "$stage/go/candidate/cc")"; fi
        } > "$tree/BUILD"
        if [[ $kind == candidate ]]; then
            mkdir "$tree/lib"
            cp "$stage"/blood/lib/libbsqlite_v1.* "$stage/blood/lib/NOTICES" "$tree/lib/"
        fi
        rm -rf "${out:?}/$kind"
        mkdir "$out/$kind"
        python3 -I "$root/tools/blood-sqlite/pack.py" "$tree" "$out/$kind"
        printf '%s %s %s\n' "$kind" "$(cat "$out/$kind/RELEASE_ID")" "$out/$kind/release.tar.gz" >&2
    done
}

for step in "${steps[@]}"; do ("step_$step"); done
