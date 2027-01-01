"""One exclusive, resumable queue for the local Blood SQLite branch."""
import argparse
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess as sp
import sys
import tempfile

DOC = Path("docs/research/blood-sqlite")
WORK = Path(".scratch/blood-sqlite")
TOOLS = Path("tools/blood-sqlite")
PROGRESS = DOC / "PROGRESS.md"
BRANCH = "feature/blood-sqlite"
CLAUDE_REFUSAL = "Claude refused the request"
MODELS = {"codex": "gpt-6.3-astra", "claude": "claude-opus-5-6"}


def require(ok, message):
    if not ok:
        raise RuntimeError(message)


def git(*args):
    return sp.check_output(["git", *args], text=True).rstrip("\n")


def tasks():
    rows = {}
    for line in (DOC / "BACKLOG.md").read_text().splitlines():
        if not line.startswith("| ") or line.startswith(("| ID ", "| ---")):
            continue
        key, deps, goal = (s.strip() for s in line.strip("|").split("|"))
        needs = set(deps.split()) - {"-"}
        require(re.fullmatch("[A-Z]+[0-9]*", key) and key not in rows
                and needs <= rows.keys() and goal, f"Invalid backlog row {line}")
        rows[key] = (needs, goal)
    require(list(rows)[-1:] == ["END"], "Missing final gate")
    return rows


def completed(rows):
    entries = re.findall(r"^## (\w+) — ", PROGRESS.read_text(), re.M)
    done = set()
    for key in entries:
        require(key in rows and key not in done and rows[key][0] <= done,
                f"Invalid checkpoint {key}")
        done.add(key)
    return done


def select(rows, done, blocked):
    for key, (deps, _) in rows.items():
        if key == "END" and len(done) != len(rows) - 1:
            continue
        if key not in done and key not in blocked and deps <= done:
            return key
    return None


def changes():
    names = git("diff", "--name-only", "--no-renames", "-z", "HEAD")
    names += git("ls-files", "--others", "--exclude-standard", "-z")
    return set(names.split("\0")) - {""}


def guard(head):
    require(git("branch", "--show-current") == BRANCH and git("rev-parse", "HEAD") == head,
            f"Expected {BRANCH} at {head}. Stopping without resetting anything.")
    require(not git("diff", "--cached", "--name-only"), "Unexpected staged files")


def validate(files, key):
    require(set(files) == changes(), "Reported files differ from git status")
    require(str(TOOLS / "checks" / f"{key}.sh") in files, f"Missing {key} check")
    for name in files:
        path = Path(name)
        require(not path.is_symlink() and not any(part.startswith(".env") for part in path.parts)
                and path.suffix not in (".db", ".pem", ".key")
                and (DOC not in path.parents or path == DOC / "DECISIONS.md"),
                f"Protected path {name}")


def snapshot(files):
    # A passing review applies only to the bytes that reviewer saw.
    result = {}
    for name in files:
        path = Path(name)
        if path.exists():
            result[name] = (path.stat().st_mode, hashlib.sha256(path.read_bytes()).digest())
    return result


def worker_diagnostics(log, events):
    with log.open(encoding="utf-8", errors="replace") as stream:
        for entry in stream:
            label, _, message = entry.partition(":")
            if label.casefold() == "error" and message.strip():
                yield message
    with events.open(encoding="utf-8", errors="replace") as stream:
        for entry in stream:
            try:
                event = json.loads(entry)
            except ValueError:
                continue  # An interrupted worker can leave a partial event.
            if not isinstance(event, dict):
                continue
            if event.get("type") == "turn.failed":
                event = event.get("error")
            elif event.get("type") == "result" and event.get("is_error"):
                detail = event.get("result") or event.get("errors") or event.get("subtype")
                event = {"message": str(detail)}
            elif event.get("subtype") == "model_refusal_no_fallback":
                event = {"message": CLAUDE_REFUSAL}
            elif event.get("type") != "error":
                continue
            if isinstance(event, dict) and isinstance(event.get("message"), str):
                yield event["message"]


def codex_command(schema, out, review):
    return ["codex", "exec", "--ephemeral", "--json", "--color", "never", "-m", MODELS["codex"],
            "--sandbox", "read-only" if review else "workspace-write",
            "--output-schema", str(schema), "-o", str(out), "-"]


def claude_command(schema, review):
    # Settings files are ignored, so personal hooks and allow rules cannot widen access.
    # data/ holds the operator's real databases. Gates run in the controller, unsandboxed.
    root = Path.cwd().resolve()
    data = str(root / "data")
    settings = {
        "permissions": {
            "allow": ["Bash"] + ([] if review else [f"Edit(/{root}/**)"]),
            "deny": [f"Edit(/{root}/.git/**)", f"Edit(/{data}/**)", f"Read(/{data}/**)"]},
        "sandbox": {
            "enabled": True, "failIfUnavailable": True, "allowUnsandboxedCommands": False,
            "filesystem": {
                # macOS mktemp ignores TMPDIR and uses the per-user directory.
                "allowWrite": [str(Path(tempfile.gettempdir()).resolve())],
                "denyWrite": [str(root)] if review else [str(root / ".git"), data],
                "denyRead": [data]},
            "network": {"strictAllowlist": True, "allowLocalBinding": True}}}
    return ["claude", "-p", "--restricted", "--strict-mcp-config", "--no-session-persistence",
            "--model", MODELS["claude"], "--effort", "high",
            "--tools", "Bash,Read" if review else "Bash,Read,Edit,Write",
            "--permission-mode", "dontAsk", "--permission-prompts", "none",
            "--settings", json.dumps(settings), "--json-schema", schema.read_text(),
            "--output-format", "stream-json", "--verbose"]


def save_claude_report(events, out):
    report = None
    with events.open(encoding="utf-8", errors="replace") as stream:
        for entry in stream:
            try:
                event = json.loads(entry)
            except ValueError:
                continue
            if isinstance(event, dict) and event.get("type") == "result":
                report = event.get("structured_output") or report
    if report:
        out.write_text(json.dumps(report))


def worker(backend, folder, prompt, review=False):
    folder = folder.resolve()
    fields = {"status": {"enum": ["pass", "fix"] if review else ["ready", "blocked"]},
              "summary": {"type": "string"}, "evidence": {"type": "string"},
              "risks": {"type": "string"},
              "files": {"type": "array", "items": {"type": "string"}}}
    fields["status"]["type"] = "string"
    role = "review" if review else "implement"
    schema = folder / f"{role}.schema.json"
    schema.write_text(json.dumps({"type": "object", "properties": fields,
                                  "required": list(fields), "additionalProperties": False}))
    out = folder / f"{role}.json"
    cmd = (claude_command(schema, review) if backend == "claude"
           else codex_command(schema, out, review))
    log = folder / f"{role}.log"
    events = folder / f"{role}.events.jsonl"
    (folder / f"{role}.prompt.txt").write_text(prompt, encoding="utf-8")
    print(role, folder, flush=True)
    logs = f"Worker logs are {log} and {events}"
    with events.open("w") as stdout, log.open("w") as stderr:
        try:
            result = sp.run(cmd, input=prompt, encoding="utf-8", stdout=stdout, stderr=stderr,
                            env={"BASH_MAX_TIMEOUT_MS": "3600000", **os.environ})
        except OSError as err:
            raise RuntimeError(f"Could not start the {role} worker. {err}\n{logs}") from err
    diagnostic = ""
    for message in worker_diagnostics(log, events):
        diagnostic = line(message)
        if (CLAUDE_REFUSAL in diagnostic
                or "flagged for possible cybersecurity risk" in diagnostic.casefold()):
            raise RuntimeError(f"{role} worker paused after a {backend.title()} safety flag. "
                               f"Inspect the attempt before resuming.\n{diagnostic[:500]}\n{logs}")
    require(result.returncode == 0,
            f"{role} worker exited with status {result.returncode}. {diagnostic[:500]}\n{logs}")
    if backend == "claude":
        save_claude_report(events, out)
    try:
        report = json.loads(out.read_text())
    except (OSError, ValueError) as err:
        raise RuntimeError(f"Could not read worker report {out}. {err}\n{logs}") from err
    require(report["status"] in fields["status"]["enum"] and report["summary"].strip()
            and report["evidence"].strip(), f"Incomplete report {out}\n{logs}")
    return report


# What a full pass leaves out, and the checks that cover it. Of these only P1 has a
# script (DECISIONS.md, Trimmed checks).
COVERED = {"S1": "G1 P1 P2", "B1": "G1 F8", "B2": "G1 F7", "B3": "G1 G2 F6", "P1": "P2"}


def verify(rows, key):
    for item in (rows if key == "END" else [key]):
        if key == "END" and item in COVERED:
            print(f"Leaving {item} to {COVERED[item]}", flush=True)
            continue
        check = TOOLS / "checks" / f"{item}.sh"
        require(check.is_file(), f"Missing gate {check}")
        print("Checking", item, flush=True)
        sp.run(["bash", "-euo", "pipefail", str(check)], check=True)


def line(text):
    return " ".join(text.split())


def record(head, key, report, review):
    guard(head)
    validate(report["files"], key)
    with PROGRESS.open("a") as f:
        f.write(f'\n## {key} — {line(report["summary"])}\n\n')
        f.write(f'Checks — {line(report["evidence"])}\n\n')
        f.write(f'Review — {line(review["summary"])}\n\n')
        f.write(f'Risks — {line(report["risks"]) or "None reported"}\n')
    paths = sorted(set(report["files"]) | {str(PROGRESS)})
    git("--literal-pathspecs", "add", "--", *paths)
    print(git("commit", "-m", f'blood-sqlite {key} — {line(report["summary"])[:80]}'))
    require(not changes(), "Unexpected changes after commit")


def attempt(backend, rows, key, head, folder, feedback):
    prompt = (f"Read {DOC}/AGENTS.md and its references. Work only on {key}. "
              f"{rows[key][1]}\nCheck actual files and previous attempts in {folder.parent}. ")
    report = worker(backend, folder, prompt + "Implement, test and report. No git writes. "
                    + "Previous feedback follows.\n" + feedback)
    guard(head)
    if report["status"] == "blocked":
        return "blocked", json.dumps(report)
    try:
        validate(report["files"], key)
    except RuntimeError as err:
        return "fix", str(err)
    reviewed = snapshot(report["files"])
    review = worker(backend, folder, prompt + "Independent read-only review. Inspect git diff HEAD "
                    "and all new files. Give pass or fix. Treat the report as evidence to verify.\n"
                    + json.dumps(report), review=True)
    if review["status"] == "fix":
        return "fix", json.dumps(review)
    try:
        verify(rows, key)
    except (sp.CalledProcessError, RuntimeError) as err:
        return "fix", f"Reproduce and repair failed gate: {err}"
    require(snapshot(report["files"]) == reviewed, "Files changed during review or checks")
    record(head, key, report, review)
    return "done", ""


def drive(args, rows, done):
    active = WORK / "active.json"
    blocked = set()
    while len(done) < len(rows):
        head = git("rev-parse", "HEAD")
        guard(head)
        feedback = ""
        if active.exists():
            state = json.loads(active.read_text())
            key = state["key"]
            require(args.resume and state["head"] == head and key not in done
                    and rows[key][0] <= done, f"Inspect {active} and git status before --resume")
            feedback = state["feedback"]
        else:
            require(not changes(), "Start from a clean checkout")
            key = select(rows, done, blocked)
            require(key, f"No eligible task. Blocked this run: {sorted(blocked)}")
        parent = WORK / key
        parent.mkdir(exist_ok=True)
        for _ in range(args.attempts):
            folder = Path(tempfile.mkdtemp(prefix="attempt-", dir=parent))
            state = {"key": key, "head": head, "feedback": feedback, "folder": str(folder)}
            temp = active.with_suffix(".tmp")
            temp.write_text(json.dumps(state))
            temp.replace(active)
            status, feedback = attempt(args.worker, rows, key, head, folder, feedback)
            if status == "done":
                done.add(key)
                break
            print(key, feedback, file=sys.stderr)
            (folder / "feedback.txt").write_text(feedback)
            state["feedback"] = feedback
            temp.write_text(json.dumps(state))
            temp.replace(active)
            if status == "blocked" and not changes():
                blocked.add(key)
                break
        else:
            raise RuntimeError(f"{key} exhausted attempts. Inspect {parent} before --resume")
        active.unlink()
        if args.once:
            require(status == "done", f"{key} blocked")
            return
    print("Backlog complete. Run --verify for a fresh rehearsal. No publication or deploy.")


def main():
    parser = argparse.ArgumentParser()
    mode = parser.add_mutually_exclusive_group()
    for flag in ("status", "run", "once", "check", "verify"):
        mode.add_argument("--" + flag, action="store_true")
    parser.add_argument("--resume", action="store_true")
    parser.add_argument("--attempts", type=int, default=3)
    parser.add_argument("--worker", choices=MODELS, default="codex",
                        help="agent that implements and reviews each task (default: %(default)s)")
    args = parser.parse_args()
    require(args.attempts > 0, "Need positive attempts")
    rows = tasks()
    done = completed(rows)
    print(f"{len(done)}/{len(rows)} verified. Next eligible: {select(rows, done, set())}", flush=True)
    if not (args.run or args.once or args.check or args.verify):
        if (WORK / "active.json").exists():
            print((WORK / "active.json").read_text())
        print(f"{DOC}/ralph.sh --check then --once or --run. See README.md.")
        return
    os.umask(0o077)
    os.environ.setdefault("GOCACHE", str(WORK.resolve() / "go-cache"))
    WORK.mkdir(parents=True, exist_ok=True)
    with (WORK / "lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        if args.verify:
            verify(rows, "END")
            require(len(done) == len(rows), "Incomplete reviewed backlog")
        elif args.check:
            for name in ("git", "go", "cc", "curl", "tar", "shasum", args.worker):
                require(shutil.which(name), f"Missing {name}")
            login = {"codex": ["codex", "login", "status"], "claude": ["claude", "auth", "status"]}
            sp.run(login[args.worker], check=True, stdout=sp.DEVNULL)
            sp.run(["bash", str(DOC / "spike.sh")], check=True)
            guard(git("rev-parse", "HEAD"))
            require(not changes(), "Commit the setup before starting")
        else:
            print(f"Workers use {args.worker} ({MODELS[args.worker]})", flush=True)
            drive(args, rows, done)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError, KeyError, sp.CalledProcessError) as e:
        sys.exit(f"Stopped: {e}")
