#!/usr/bin/env bash
# Rehearses a release of the Blood SQLite candidate with the archives that
# bundle.sh packs from this checkout, on disposable synthetic databases.
#   - The Go fallback and the candidate take over the same files from each other,
#     with the web server, the scorer and the command line, and after a kill. A
#     trace shows which driver ran.
#   - The candidate without its library starts nothing. An upgrade that was killed
#     is finished by either release.
#   - The whole e2e module passes on each release.
#   - Linux amd64 archives do the first two on Linux amd64.
# Nothing here publishes, deploys or reads real data. docs/blood-sqlite-release.md
# has the steps for the maintainer.
#   Linux amd64     runs everything natively.
#   Darwin arm64    runs everything with macOS archives, then checks/P1.sh and the
#                   journeys on Linux amd64 in Docker.
#   --host          On Darwin only, without Docker. It says nothing about Linux.
# Needs what bundle.sh and e2e/README.md need: Node, JDK 11, the module cache of
# both Go modules and a filled Gradle cache or its network. Installs Playwright's
# Chromium and Caddy if they are missing. WEB_DIST as in bundle.sh. Docker mode
# also needs what P1.sh needs. Logs stay in .scratch/blood-sqlite/P2/rehearsal-*.
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")/../.."
root=$(pwd -P)
cache=$root/.scratch/blood-sqlite
umask 022
docker=
case "$(uname -sm) ${1:-}" in
    'Linux x86_64 ') platform=linux-x86_64 shared=(-shared -fPIC -pthread) ;;
    'Darwin arm64 ')
        platform=macos-arm64 shared=(-dynamiclib) docker=1
        docker info > /dev/null || { echo 'NOT RUN: Linux amd64. The rehearsal needs Docker on macOS.' >&2; exit 1; } ;;
    'Darwin arm64 --host') platform=macos-arm64 shared=(-dynamiclib) ;;
    *) echo 'usage: rehearse.sh, or rehearse.sh --host on Darwin arm64' >&2; exit 2 ;;
esac
[[ $(id -u) != 0 ]] || { echo 'Run the rehearsal as an unprivileged user' >&2; exit 1; }

mkdir -p "$cache/P2"
# Docker on macOS sees the checkout, but not the temporary directory.
work=$(mktemp -d "$cache/P2/run.XXXXXXXX")
trap 'chmod -R u+w "$work" || true; rm -rf "$work"' EXIT
logs=$cache/P2/rehearsal-$platform
rm -rf "$logs"
mkdir "$logs"
GOTOOLCHAIN=$(go env GOVERSION)
export GOTOOLCHAIN GOWORK=off GOFLAGS='-mod=readonly -buildvcs=false' GOPROXY=off GOCACHE=${GOCACHE:-$cache/go-cache}
checksums() { if command -v sha256sum > /dev/null; then sha256sum "$@"; else shasum -a 256 "$@"; fi; }

# unpack BUNDLES RELEASES installs both archives as deploy-release.sh does.
unpack() {
    local kind
    for kind in candidate fallback; do
        mkdir -p "$2/$kind"
        tar -xzf "$1/$kind/release.tar.gz" -C "$2/$kind"
        (cd "$2/$kind" && checksums -c SHA256SUMS > /dev/null)
        echo "$kind $(cat "$1/$kind/RELEASE_ID"), $(sed -n 2p "$2/$kind/BUILD"), $(sed -n 3p "$2/$kind/BUILD")"
    done
    chmod -R a-w "$2"
}

echo "== Releases for $platform"
bash tools/blood-sqlite/bundle.sh "$work/bundles" > "$logs/build.log" 2>&1 || { cat "$logs/build.log" >&2; exit 1; }
releases=$work/releases
unpack "$work/bundles" "$releases" | tee "$logs/releases.txt"
go version -m "$releases/fallback/bin/flip" > "$work/fallback.txt"
go version -m "$releases/candidate/bin/flip" > "$work/candidate.txt"
grep -q 'modernc.org/sqlite' "$work/fallback.txt"
grep -q -- '-tags=bloodsqlite' "$work/candidate.txt"
if grep 'modernc.org/sqlite' "$work/candidate.txt"; then echo 'The candidate links the reference driver' >&2; exit 1; fi
# Downloads the pinned Caddy once and validates the packaged configuration.
bash "$releases/candidate/deploy/validate-caddy.sh" > "$logs/caddy.log" 2>&1 || { cat "$logs/caddy.log" >&2; exit 1; }
caddy=$(bash "$releases/candidate/deploy/validate-caddy.sh" --bin)

echo "== Journeys on $platform"
mkdir "$work/tools"
(cd e2e && CGO_ENABLED=0 go vet -tags rehearsal . && CGO_ENABLED=0 go test -c -tags rehearsal -o "$work/tools/journeys" .)
capi=third_party/bloody-sqlite/capi
library=()
if [[ $platform == macos-arm64 ]]; then
    # Each flip brings the library of its own release. The fallback has none.
    library=("-L$releases/candidate/lib" -lbsqlite_v1 '-Wl,-rpath,@executable_path/../lib' "-Wl,-rpath,$releases/candidate/lib")
else
    library=(-ldl)
fi
"${CC:-cc}" -O1 -Wall -Wextra "${shared[@]}" "-I$capi" tools/blood-sqlite/checks/A1-trace.c "${library[@]}" -o "$work/tools/trace"
"${CC:-cc}" -O1 -Wall -Wextra -U_FORTIFY_SOURCE "${shared[@]}" tools/blood-sqlite/checks/V2-fault.c -o "$work/tools/fault"
bash tools/blood-sqlite/checks/p2/journeys.sh "$root" "$releases" "$work/tools" 2>&1 | tee "$logs/journeys.log"

if [[ -n $docker ]]; then
    echo '== Releases for linux-x86_64'
    # Builds them afresh and checks the driver and every command on Linux.
    bash tools/blood-sqlite/checks/P1.sh > "$logs/p1.log" 2>&1 || { tail -n 200 "$logs/p1.log" >&2; exit 1; }
    tail -n 1 "$logs/p1.log"
    linux=$work/linux
    mkdir -p "$linux/tools" "$linux/source/tools/blood-sqlite/checks/p2" "$linux/source/internal/journal" "$linux/source/cmd/flip"
    cp -R "$cache/P1/releases-linux-x86_64" "$linux/bundles"
    # What the compiled test reads, and what is compiled for it.
    cp -R deploy "$linux/source/deploy"
    mkdir "$linux/source/e2e"
    cp -R e2e/testdata "$linux/source/e2e/testdata"
    cp -R internal/journal/testdata "$linux/source/internal/journal/testdata"
    cp tools/blood-sqlite/checks/p2/journeys.sh "$linux/source/tools/blood-sqlite/checks/p2/"
    cp tools/blood-sqlite/checks/A1-trace.c tools/blood-sqlite/checks/V2-fault.c "$capi"/*.h "$linux/tools/"
    (cd e2e && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go test -c -tags rehearsal -o "$linux/tools/journeys" .)
    chmod -R u+rwX,go+rX "$work/linux"
    chmod go+x "$work"
    docker run --rm --platform linux/arm64 -v "$linux/tools:/tools" -w /tools -e DEBIAN_FRONTEND=noninteractive \
        golang:1.26.12-bookworm bash -euo pipefail -c '
        apt-get update -qq
        apt-get install -y --no-install-recommends gcc-x86-64-linux-gnu libc6-dev-amd64-cross > /dev/null
        x86_64-linux-gnu-gcc -O1 -Wall -Wextra -shared -fPIC -I. A1-trace.c -ldl -o trace
        x86_64-linux-gnu-gcc -O1 -Wall -Wextra -U_FORTIFY_SOURCE -shared -fPIC -pthread V2-fault.c -o fault
        chmod a+rx trace fault
        cd /tmp
        apt-get download qemu-user-static
        dpkg-deb -x qemu-user-static*.deb qemu
        install -m 0755 qemu/usr/bin/qemu-x86_64-static /tools/' > "$logs/linux-tools.log" 2>&1 || { cat "$logs/linux-tools.log" >&2; exit 1; }
    echo '== Journeys on linux-x86_64, emulated'
    # The production system without any package added. As in P1, Go runs without
    # its garbage collector and preemption signals, which crash under emulation, and
    # QEMU writes no core, so that it reports a program that a signal ends. It is the
    # QEMU of P1, since the one in Docker's machine crashes at random.
    docker run --rm --network none --platform linux/amd64 --ulimit core=0 -v "$linux:/work:ro" \
        -e GOGC=off -e GODEBUG=asyncpreemptoff=1 -e REHEARSAL_EMULATOR=/work/tools/qemu-x86_64-static ubuntu:24.04 bash -euo pipefail -c '
        for kind in candidate fallback; do
            mkdir -p "/opt/releases/$kind"
            tar -xzf "/work/bundles/$kind/release.tar.gz" -C "/opt/releases/$kind" --no-same-owner
            (cd "/opt/releases/$kind" && sha256sum --quiet -c SHA256SUMS)
        done
        chmod -R a-w /opt/releases
        install -d -o nobody -g nogroup -m 0700 /tmp/nobody
        HOME=/tmp/nobody TMPDIR=/tmp/nobody setpriv --reuid=nobody --regid=nogroup --clear-groups --no-new-privs \
            bash /work/source/tools/blood-sqlite/checks/p2/journeys.sh /work/source /opt/releases /work/tools' 2>&1 | tee "$logs/linux-journeys.log"
fi

echo "== The e2e module on each release for $platform"
[[ -d web/node_modules ]] || (cd web && npm ci --no-audit --no-fund) > "$logs/npm.log" 2>&1
if ! (cd web && node -e 'process.exit(require("fs").existsSync(require("@playwright/test").chromium.executablePath()) ? 0 : 1)'); then
    (cd web && npx playwright install chromium) > "$logs/chromium.log" 2>&1
fi
status=0
for kind in fallback candidate; do
    # The commands of e2e/README.md, with the production scorer.
    (
        cd e2e
        export FLIP_BIN=$releases/$kind/bin/flip FLIP_BLOOD_SCORER=$releases/$kind/bin/flip-score FLIP_CADDY_BIN=$caddy
        go test -json -parallel 4 -timeout 40m ./... -count=1
    ) > "$logs/e2e-$kind.json" 2> "$logs/e2e-$kind.err" || { status=1; cat "$logs/e2e-$kind.err" >&2; echo "e2e failed on the $kind" >&2; }
done
python3 -I tools/blood-sqlite/checks/p2/suite.py "$logs/e2e-fallback.json" "$logs/e2e-candidate.json" | tee "$logs/e2e.txt" || status=1
[[ $status == 0 ]] || exit 1

if [[ $platform == linux-x86_64 ]]; then
    echo "The rehearsal passed on Linux amd64. Logs are in $logs."
elif [[ -n $docker ]]; then
    echo "The rehearsal passed on macOS arm64, and its journeys on Linux amd64 under emulation. NOT RUN: e2e on Linux amd64. Logs are in $logs."
else
    echo "The rehearsal passed for macOS arm64 only. NOT RUN: Linux amd64. Logs are in $logs."
fi
