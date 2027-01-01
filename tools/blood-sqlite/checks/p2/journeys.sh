#!/usr/bin/env bash
# Runs e2e/release_rehearsal_test.go on two unpacked releases, on the machine or
# in the container that can run them. Neither a compiler nor a network is needed.
#   journeys.sh SOURCE RELEASES TOOLS
# SOURCE is a checkout or the part of one that the tests read. RELEASES holds
# candidate/ and fallback/. TOOLS holds the compiled test, trace and fault. If
# REHEARSAL_EMULATOR names an emulator, it runs the test and every flip.
set -euo pipefail
source=$1 releases=$2 tools=$3
scratch=$(mktemp -d)
scratch=$(cd "$scratch" && pwd -P)
trap 'chmod -R u+w "$scratch"; rm -rf "$scratch"' EXIT
export REHEARSAL_FALLBACK=$releases/fallback REHEARSAL_CANDIDATE=$releases/candidate
export REHEARSAL_TRACER=$tools/trace REHEARSAL_INJECTOR=$tools/fault
names='TestReleasesTakeOverFromEachOther TestTheCandidateFailsClosedWithoutItsLibrary TestAnInterruptedUpgradeIsFinishedByEitherRelease TestTheReleasesDifferOnlyInTheDriver'

run() { (cd "$source/e2e" && ${REHEARSAL_EMULATOR:+"$REHEARSAL_EMULATOR"} "$tools/journeys" -test.v -test.timeout 20m -test.run "^(${1// /|})\$") > "$scratch/log" 2>&1; }

if ! run "$names"; then cat "$scratch/log" >&2; exit 1; fi
if grep -E '^ *--- SKIP' "$scratch/log"; then exit 1; fi
for name in $names; do grep "^--- PASS: $name " "$scratch/log" || { echo "$name did not pass" >&2; exit 1; }; done

# A release with the wrong flip works as well as the right one. Only the trace of
# the Blood library can tell, so the journeys must fail with either.
impostor() {
    local wanted=$1
    if run TestReleasesTakeOverFromEachOther; then echo "Not noticed: $wanted" >&2; exit 1; fi
    grep -q "$wanted" "$scratch/log" || { cat "$scratch/log" >&2; exit 1; }
    chmod -R u+w "$scratch/impostor"
    rm -rf "$scratch/impostor"
}
cp -R "$releases/candidate" "$scratch/impostor"
chmod -R u+w "$scratch/impostor"
cp "$releases/fallback/bin/flip" "$scratch/impostor/bin/flip"
REHEARSAL_CANDIDATE=$scratch/impostor impostor '0 processes of the candidate reached the Blood library'
cp -R "$releases/candidate" "$scratch/impostor"
REHEARSAL_FALLBACK=$scratch/impostor impostor 'the fallback reached the Blood library'
echo 'The journeys notice a release with the wrong driver.'
