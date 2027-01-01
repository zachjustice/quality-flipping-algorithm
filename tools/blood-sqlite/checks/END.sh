#!/usr/bin/env bash
# The last audit of the Blood SQLite candidate. Run it after the other checks:
#   - What git has, and nothing else, builds both flips with an empty Go cache and
#     passes the whole suite on each driver with the same tests, under the umask of
#     the controller. No other check runs the whole suites.
#   - No statement of flip relies on what only the reference driver accepts.
#   - The releases that P1 kept and the rehearsal of P2 are of this commit. Their
#     names and results go to .scratch/blood-sqlite/END/evidence.md, for
#     docs/blood-sqlite-release.md.
#   END.sh          everything, after P1.sh and P2.sh on the same tree
#   END.sh --host   without the last part. It says nothing about the releases.
# Needs what build.sh needs, as an unprivileged user. Offline. About five minutes.
# It publishes and deploys nothing.
set -euo pipefail
case "${1-}" in '' | --host) host=${1-} ;; *) echo 'usage: END.sh [--host]' >&2; exit 2 ;; esac
cd "$(dirname "$0")/../../.."
root=$(pwd -P)
cache=$root/.scratch/blood-sqlite
umask 077
work=$(mktemp -d)
work=$(cd "$work" && pwd -P)
trap 'chmod -R u+w "$work" || true; rm -rf "$work"' EXIT
# shellcheck source=tools/blood-sqlite/platform.sh
source tools/blood-sqlite/platform.sh

if [[ -z $host ]]; then
    commit=$(git rev-parse HEAD)
    if [[ -n $(git status --porcelain) ]]; then commit+=-dirty; fi
    releases=$cache/P1/releases-linux-x86_64
    rehearsal=$cache/P2/rehearsal-$platform
    evidence=$work/evidence.md
    {
        echo "# Evidence for $commit"
        echo
        echo "Written by END.sh on $(uname -sm), $(date -u +%Y-%m-%dT%H:%MZ)."
        if [[ $commit == *-dirty ]]; then echo 'The tree had uncommitted changes. Do not install these archives.'; fi
        echo
        echo '| Linux amd64 release | RELEASE_ID | SHA-256 of release.tar.gz |'
        echo '| --- | --- | --- |'
    } > "$evidence"
    for kind in candidate fallback; do
        driver=blood
        if [[ $kind == fallback ]]; then driver=modernc; fi
        mkdir "$work/$kind"
        tar -xzf "$releases/$kind/release.tar.gz" -C "$work/$kind"
        (cd "$work/$kind" && shasum -a 256 -c SHA256SUMS > /dev/null)
        printf 'sqlite %s\nplatform linux-amd64\ncommit %s\n' "$driver" "$commit" > "$work/build"
        head -n 3 "$work/$kind/BUILD" > "$work/built"
        diff "$work/build" "$work/built" >&2 || { echo "The kept $kind is not the $driver release of this commit. Run P1.sh again" >&2; exit 1; }
        id=$(cat "$releases/$kind/RELEASE_ID")
        [[ $(shasum -a 256 < "$work/$kind/SHA256SUMS" | cut -c1-40) == "$id" ]] ||
            { echo "The RELEASE_ID of the kept $kind is not that of its archive" >&2; exit 1; }
        if [[ $platform == linux-x86_64 ]]; then
            grep -Fxq "$kind $id, platform linux-amd64, commit $commit" "$rehearsal/releases.txt" ||
                { echo "P2 did not rehearse the kept $kind release. Run P2.sh again" >&2; exit 1; }
        fi
        echo "| $kind | $id | $(shasum -a 256 < "$releases/$kind/release.tar.gz" | cut -d' ' -f1) |" >> "$evidence"
    done
    [[ $(grep -c "commit $commit\$" "$rehearsal/releases.txt") == 2 ]] || { echo 'The rehearsal is not of this commit. Run P2.sh again' >&2; exit 1; }
    grep -q 'passed on each release' "$rehearsal/e2e.txt" || { echo 'e2e did not pass on both releases. Run P2.sh again' >&2; exit 1; }
    journeys=("$rehearsal/journeys.log")
    if [[ $platform == macos-arm64 ]]; then journeys+=("$rehearsal/linux-journeys.log"); fi
    for log in "${journeys[@]}"; do
        [[ $(grep -c '^--- PASS: ' "$log") == 4 ]] || { echo "Not every journey passed: $log" >&2; exit 1; }
    done
    {
        printf '\nRehearsal on %s: ' "$platform"
        cat "$rehearsal/e2e.txt"
        printf '\nSpeed and memory, from the results kept in the repository:\n\n'
        for results in tools/blood-sqlite/perf/release/*/; do
            echo "- $(basename "$results"): $(tail -n 1 "$results/verdict.txt")"
        done
        if [[ $platform != linux-x86_64 || ! -d tools/blood-sqlite/perf/release/linux-x86_64 ]]; then
            printf '\nThis is not enough to activate the candidate. See the open items at the top of\ndocs/blood-sqlite-release.md.\n'
        fi
    } >> "$evidence"
fi

source=$work/source
mkdir "$source"
git ls-files -z --cached --others --exclude-standard | while IFS= read -r -d '' file; do
    if [[ -e $file || -L $file ]]; then printf '%s\0' "$file"; fi
done > "$work/files"
COPYFILE_DISABLE=1 tar --null -T "$work/files" -cf - | tar -C "$source" -xf -
export BLOOD_ARCHIVE=${BLOOD_ARCHIVE:-$cache/blood-0.0.25-$platform.tar.gz}
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off GOCACHE=$work/go-cache
cd "$source"
# Every test and subtest, for the comparison of the two runs.
suite() {
    local out=$1
    shift
    if ! go test -count=1 -json "$@" ./internal/... ./cmd/... > "$out"; then
        grep -E '"Action":"(fail|build-fail)"|"Output":".*(FAIL|panic|_test\.go:)' "$out" >&2 || true
        echo "The suite failed: $*" >&2
        exit 1
    fi
}

echo '== The reference from a clean checkout'
(
    export CGO_ENABLED=0
    go build -trimpath -o "$work/flip" ./cmd/flip
    "$work/flip" --help > /dev/null
    suite "$work/reference.json"
    go test -count=1 -v ./tools/blood-sqlite/checks/end 2>&1 | tee "$work/log"
    for name in TestEveryStatementSuitsTheBloodDriver TestTheAuditFindsFaults; do
        grep -q "^--- PASS: $name " "$work/log" || { echo "$name did not pass" >&2; exit 1; }
    done
)
echo '== The candidate from a clean checkout'
bash tools/blood-sqlite/build.sh "$work/blood"
"$work/blood/bin/flip" --help > /dev/null
go version -m "$work/blood/bin/flip" > "$work/settings"
grep -q -- '-tags=bloodsqlite' "$work/settings"
if grep 'modernc.org/sqlite' "$work/settings"; then echo 'The candidate links the reference driver' >&2; exit 1; fi
(
    source "$work/blood/go.env"
    suite "$work/candidate.json" -tags bloodsqlite
)
# The comparison links no driver.
END_REFERENCE_SUITE=$work/reference.json END_CANDIDATE_SUITE=$work/candidate.json CGO_ENABLED=0 \
    go test -count=1 -v -tags bloodsqlite ./tools/blood-sqlite/checks/end/suites 2>&1 | tee "$work/log"
grep -q '^--- PASS: TestBothSuitesRanAndPassedTheSameTests ' "$work/log"

if [[ -n $host ]]; then
    echo 'END passed for this host. NOT RUN: the evidence of the Linux amd64 releases.'
else
    mkdir -p "$cache/END"
    mv "$evidence" "$cache/END/evidence.md"
    cat "$cache/END/evidence.md"
fi
