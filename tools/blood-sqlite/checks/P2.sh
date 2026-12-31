#!/usr/bin/env bash
# The packaged web and command line journeys, the selection of the driver and the
# way back, on both releases. rehearse.sh describes what runs and what it needs.
#   P2.sh           everything, on macOS with Docker for Linux amd64
#   P2.sh --host    on macOS without Docker. It says nothing about Linux.
set -euo pipefail
cd "$(dirname "$0")/../../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# A rule that cannot fail would prove nothing. One package with the required
# tests passes, and each fault in the second log must fail.
suite=tools/blood-sqlite/checks/p2/suite.py
event() { printf '{"Action":"%s","Package":"x/e2e%s","Test":"%s"}\n' "$@"; }
for name in TestProductionBrowserJourneysUseQAHTTPSDeployment TestCaddyFrontsFlipWebAsShipped \
    TestCaddyCarriesRequestsAcrossAFlipWebRestart TestCompiledWebPluginSessionTransport TestRuneLiteOkHttpKeyExchange TestOther; do
    event run '' $name
    event pass '' $name
done > "$work/good"
python3 -I "$suite" "$work/good" "$work/good" > /dev/null
refused() {
    if python3 -I "$suite" "$work/good" "$work/bad" 2> "$work/reason"; then echo "suite.py accepts: $1" >&2; exit 1; fi
    grep -q "$1" "$work/reason"
}
{ cat "$work/good"; event run /tools TestNew; event fail /tools TestNew; } > "$work/bad"; refused 'fail: tools TestNew'
{ cat "$work/good"; event run '' TestNew; event skip '' TestNew; } > "$work/bad"; refused 'skip:  TestNew'
{ cat "$work/good"; event run '' TestNew; } > "$work/bad"; refused 'unfinished:  TestNew'
grep -v TestOther "$work/good" > "$work/bad"; refused 'one release only:  TestOther'
grep -v TestCaddyFronts "$work/good" > "$work/bad"; refused 'did not pass: TestCaddyFronts'

bash -euo pipefail tools/blood-sqlite/rehearse.sh "$@"
