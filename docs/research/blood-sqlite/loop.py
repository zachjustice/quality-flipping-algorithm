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
MODEL = "gpt-6.3-astra"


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
            elif event.get("type") != "error":
                continue
            if isinstance(event, dict) and isinstance(event.get("message"), str):
                yield event["message"]


def worker(folder, prompt, review=False):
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
    cmd = ["codex", "exec", "--ephemeral", "--json", "--color", "never", "-m", MODEL, "--sandbox",
           "read-only" if review else "workspace-write",
           "--output-schema", str(schema), "-o", str(out), "-"]
    log = folder / f"{role}.log"
    events = folder / f"{role}.events.jsonl"
    (folder / f"{role}.prompt.txt").write_text(prompt, encoding="utf-8")
    print(role, folder, flush=True)
    logs = f"Worker logs are {log} and {events}"
    with events.open("w") as stdout, log.open("w") as stderr:
        try:
            result = sp.run(cmd, input=prompt, encoding="utf-8", stdout=stdout, stderr=stderr)
        except OSError as err:
            raise RuntimeError(f"Could not start the {role} worker. {err}\n{logs}") from err
    diagnostic = ""
    for message in worker_diagnostics(log, events):
        diagnostic = line(message)
        if "flagged for possible cybersecurity risk" in diagnostic.casefold():
            raise RuntimeError(f"{role} worker paused after a Codex safety flag. "
                               f"Inspect the attempt before resuming.\n{diagnostic[:500]}\n{logs}")
    require(result.returncode == 0,
            f"{role} worker exited with status {result.returncode}. {diagnostic[:500]}\n{logs}")
    try:
        report = json.loads(out.read_text())
    except (OSError, ValueError) as err:
        raise RuntimeError(f"Could not read worker report {out}. {err}\n{logs}") from err
    require(report["status"] in fields["status"]["enum"] and report["summary"].strip()
            and report["evidence"].strip(), f"Incomplete report {out}\n{logs}")
    return report


def verify(rows, key):
    for item in (rows if key == "END" else [key]):
        check = TOOLS / "checks" / f"{item}.sh"
        require(check.is_file(), f"Missing gate {check}")
        print("Checking", item, flush=True)
        sp.run(["bash", "-euo", "pipefail", str(check)], check=True)
    if key == "END":
        sp.run(["go", "test", "-count=1", "./internal/..."], check=True,
               env={**os.environ, "CGO_ENABLED": "0"})
        for name in ("test.sh", "rehearse.sh"):
            sp.run(["bash", "-euo", "pipefail", str(TOOLS / name)], check=True)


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


def attempt(rows, key, head, folder, feedback):
    prompt = (f"Read {DOC}/AGENTS.md and its references. Work only on {key}. "
              f"{rows[key][1]}\nCheck actual files and previous attempts in {folder.parent}. ")
    report = worker(folder, prompt + "Implement, test and report. No git writes. "
                    + "Previous feedback follows.\n" + feedback)
    guard(head)
    if report["status"] == "blocked":
        return "blocked", json.dumps(report)
    try:
        validate(report["files"], key)
    except RuntimeError as err:
        return "fix", str(err)
    reviewed = snapshot(report["files"])
    review = worker(folder, prompt + "Independent read-only review. Inspect git diff HEAD "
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
            status, feedback = attempt(rows, key, head, folder, feedback)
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
            for name in ("git", "go", "cc", "curl", "tar", "shasum", "codex"):
                require(shutil.which(name), f"Missing {name}")
            sp.run(["codex", "login", "status"], check=True)
            sp.run(["bash", str(DOC / "spike.sh")], check=True)
            guard(git("rev-parse", "HEAD"))
            require(not changes(), "Commit the setup before starting")
        else:
            drive(args, rows, done)


if __name__ == "__main__":
    try:
        main()
    except (RuntimeError, OSError, ValueError, KeyError, sp.CalledProcessError) as e:
        sys.exit(f"Stopped: {e}")
