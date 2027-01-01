"""Decides whether both releases passed the whole e2e module.

    python3 -I suite.py FALLBACK.json CANDIDATE.json

Each file is the output of `go test -json ./...` in e2e/. A test that failed, was
skipped or never ended fails the rehearsal, as does one that ran on one release
only.
"""

import json
import sys

# Reads the memory of its own process with ps, which some sandboxes block. It
# starts no flip.
MAY_SKIP = {("tools/load", "TestReadProcessReadsCurrentProcessMemory")}
# Those that need Chromium, Caddy or Gradle, which a smaller run would lack.
REQUIRED = {
    ("", "TestProductionBrowserJourneysUseQAHTTPSDeployment"),
    ("", "TestCaddyFrontsFlipWebAsShipped"),
    ("", "TestCaddyCarriesRequestsAcrossAFlipWebRestart"),
    ("", "TestCompiledWebPluginSessionTransport"),
    ("", "TestRuneLiteOkHttpKeyExchange"),
}


def read(path):
    results, output = {}, {}
    with open(path, encoding="utf-8") as stream:
        for line in stream:
            event = json.loads(line)
            package = event.get("Package", "").partition("/e2e")[2].lstrip("/")
            test = (package, event.get("Test", ""))
            if event["Action"] == "run":
                results[test] = "unfinished"
            elif event["Action"] in ("pass", "fail", "skip"):
                results[test] = event["Action"]
            elif event["Action"] == "output":
                output.setdefault(test, []).append(event["Output"])
    # A package without tests is reported as skipped.
    bad = {test: result for test, result in results.items()
           if result != "pass" and not (result == "skip" and (not test[1] or test in MAY_SKIP))}
    for test, result in bad.items():
        print(f"{path}: {result}: {' '.join(test)}\n{''.join(output.get(test, []))}", file=sys.stderr)
    passed = {test for test, result in results.items() if test[1] and result == "pass"}
    return bool(bad), passed


def main(paths):
    failed, passed = zip(*(read(path) for path in paths))
    status = any(failed)
    for path, tests in zip(paths, passed):
        for test in sorted(REQUIRED - tests):
            print(f"{path}: did not pass: {test[1]}", file=sys.stderr)
            status = True
    for test in sorted(passed[0] ^ passed[1]):
        print(f"passed on one release only: {' '.join(test)}", file=sys.stderr)
        status = True
    if not status:
        print(f"{len(passed[0])} tests and subtests of e2e passed on each release.")
    return int(status)


if __name__ == "__main__":
    if len(sys.argv) != 3:
        raise SystemExit("usage: suite.py FALLBACK.json CANDIDATE.json")
    raise SystemExit(main(sys.argv[1:]))
