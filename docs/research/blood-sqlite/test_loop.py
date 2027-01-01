"""Exercise the real controller and Git in a temporary repository without an API call."""
from pathlib import Path
import json
import os
import shutil
import subprocess
import tempfile
import unittest

from loop import BRANCH, COVERED, DOC, WORK, PROGRESS, TOOLS, tasks, select

FAKE = '''#!/usr/bin/env python3
import json, os, pathlib, sys
prompt = sys.stdin.read()
claude = pathlib.Path(sys.argv[0]).name == "claude"
if claude:
    rules = json.loads(sys.argv[sys.argv.index("--settings")+1])
    root = str(pathlib.Path.cwd().resolve())
    role = "read-only" if root in rules["sandbox"]["filesystem"]["denyWrite"] else "workspace-write"
else:
    role = sys.argv[sys.argv.index("--sandbox")+1]
key = prompt.split("Work only on ")[1].split(".")[0]
case = os.environ.get("CASE")
check = pathlib.Path("tools/blood-sqlite/checks", key+".sh")
if "--json" in sys.argv:
    print(json.dumps(dict(type="thread.started", thread_id=f"{key}-{role}")))
files = []
if role == "read-only":
    if case == "safety" and claude:
        print(json.dumps(dict(type="system", subtype="model_refusal_no_fallback")))
        sys.exit(1)
    if case == "safety":
        print(json.dumps(dict(type="turn.failed", error=dict(
            message="This content was flagged for possible cybersecurity risk."))))
        print(json.dumps(dict(type="error", message="Worker session terminated.")))
        sys.exit(1)
    status = "fix" if case == "reject" else "pass"
elif case == "block" and key == "S1":
    status = "blocked"
else:
    status = "ready"
    check.parent.mkdir(parents=True, exist_ok=True)
    check.write_text("exit 1" if case == "fail" else "exit 0")
    files = [str(check)]
    if case == "mutate": check.write_text('echo changed >> "$0"; exit 0')
    if case == "extra": pathlib.Path("other").touch()
    if case == "interrupt":
        print("ERROR: Worker transport closed.", file=sys.stderr)
        sys.exit(7)
    if case == "limit":
        print(json.dumps(dict(type="result", is_error=True, result="Usage limit reached.")))
        sys.exit(1)
report = dict(status=status, summary=pathlib.Path(sys.argv[0]).name, evidence="test", risks="", files=files)
if claude:
    if case != "unstructured":
        print(json.dumps(dict(type="result", is_error=False, structured_output=report)))
    print(json.dumps(dict(type="result", is_error=False, result="Background task finished.")))
else:
    pathlib.Path(sys.argv[sys.argv.index("-o")+1]).write_text(json.dumps(report))
'''


class Controller(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        (self.root / DOC).mkdir(parents=True)
        for name in ("PROGRESS.md", "BACKLOG.md", "loop.py", "ralph.sh"):
            shutil.copy(Path(__file__).parent / name, self.root / DOC)
        (self.root / PROGRESS).write_text("# Verified work\n")
        (self.root / ".gitignore").write_text(".scratch/\n")
        for name in ("codex", "claude"):
            fake = self.root / name
            fake.write_text(FAKE)
            fake.chmod(0o755)
        self.git("init", "-b", BRANCH)
        self.git("config", "user.name", "Test")
        self.git("config", "user.email", "test@example.invalid")
        self.git("config", "commit.gpgsign", "false")
        self.git("add", ".")
        self.git("commit", "-m", "Initial")

    def git(self, *args):
        return subprocess.check_output(["git", *args], cwd=self.root, text=True).strip()

    def invoke(self, case="", *args, ok=True, attempts=1):
        proc = subprocess.run(["bash", str(DOC / "ralph.sh"), "--once", "--attempts", str(attempts), *args],
                              cwd=self.root, text=True, capture_output=True,
                              env={**os.environ, "CASE": case, "PATH": str(self.root)+":"+os.environ["PATH"]})
        self.assertEqual(proc.returncode == 0, ok, proc.stdout + proc.stderr)
        return proc

    def test_commit_then_advance(self):
        self.invoke()
        self.invoke()
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "3")
        self.assertTrue((self.root / TOOLS / "checks/S2.sh").exists())
        self.assertEqual(self.git("status", "--porcelain"), "")

    def test_failed_g2_check_blocks_integration(self):
        prior = list(tasks())
        prior = prior[:prior.index("G2")]
        (self.root / PROGRESS).write_text("".join(f"## {key} — verified\n" for key in prior))
        self.git("commit", "-am", "Ready for G2")
        self.assertIsNone(select(tasks(), set(prior), {"G2"}))
        self.invoke("fail", ok=False)
        self.assertTrue((self.root / TOOLS / "checks/G2.sh").exists())
        self.assertNotIn("## G2", (self.root / PROGRESS).read_text())
        self.invoke("", "--resume")
        self.invoke()
        self.assertTrue((self.root / TOOLS / "checks/A1.sh").exists())

    def test_interrupt_requires_resume(self):
        proc = self.invoke("interrupt", ok=False)
        state = json.loads((self.root / WORK / "active.json").read_text())
        folder = (self.root / state["folder"]).resolve()
        log = folder / "implement.log"
        self.assertIn("exited with status 7", proc.stderr)
        self.assertIn("Worker transport closed.", proc.stderr)
        self.assertIn(str(log), proc.stderr)
        self.assertIn("Worker transport closed.", log.read_text())
        self.invoke(ok=False)
        self.invoke("", "--resume")
        self.assertIn("## S1", (self.root / PROGRESS).read_text())

    def test_safety_flag_pauses_without_retrying(self):
        proc = self.invoke("safety", ok=False, attempts=3)
        state = json.loads((self.root / WORK / "active.json").read_text())
        folder = (self.root / state["folder"]).resolve()
        self.assertEqual(list(folder.parent.glob("attempt-*")), [folder])
        self.assertIn("paused after a Codex safety flag", proc.stderr)
        events = folder / "review.events.jsonl"
        self.assertIn(str(events), proc.stderr)
        self.assertIn("flagged for possible cybersecurity risk", proc.stderr)
        for role, sandbox in (("implement", "workspace-write"), ("review", "read-only")):
            with (folder / f"{role}.events.jsonl").open() as stream:
                self.assertEqual(json.loads(next(stream))["thread_id"], f"S1-{sandbox}")
            self.assertIn("Work only on S1.", (folder / f"{role}.prompt.txt").read_text())
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "1")

    def test_worker_flag_selects_backend(self):
        self.invoke("", "--worker", "claude")
        self.invoke()
        progress = (self.root / PROGRESS).read_text()
        self.assertIn("## S1 — claude", progress)
        self.assertIn("Review — claude", progress)
        self.assertIn("## S2 — codex", progress)

    def test_claude_failures_keep_checkpoint(self):
        for case, message in (("limit", "Usage limit reached."),
                              ("unstructured", "Could not read worker report"),
                              ("safety", "paused after a Claude safety flag")):
            proc = self.invoke(case, "--resume", "--worker", "claude", ok=False, attempts=3)
            self.assertIn(message, proc.stderr)
            self.assertTrue((self.root / WORK / "active.json").exists())
        # Each stop ends the run instead of spending its remaining attempts.
        self.assertEqual(len(list((self.root / WORK / "S1").glob("attempt-*"))), 3)
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "1")

    def test_no_commit_on_rejection_or_failure(self):
        self.invoke("reject", ok=False)
        self.invoke("fail", "--resume", ok=False)
        self.invoke("extra", "--resume", ok=False)
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "1")

    def test_check_cannot_change_reviewed_bytes(self):
        self.invoke("mutate", ok=False)
        self.assertEqual(self.git("rev-list", "--count", "HEAD"), "1")

    def test_dirty_checkout_preserved(self):
        (self.root / "user-change").write_text("preserve")
        self.invoke(ok=False)
        self.assertEqual(self.git("status", "--porcelain"), "?? user-change")
        self.assertFalse((self.root / WORK / "S1").exists())

    def test_no_agent_on_wrong_branch(self):
        self.git("switch", "-c", "unrelated")
        self.invoke(ok=False)
        self.assertFalse((self.root / WORK / "S1").exists())

    def test_verify_runs_each_remaining_check_once(self):
        rows = list(tasks())
        (self.root / PROGRESS).write_text("".join(f"## {key} — verified\n" for key in rows))
        checks = self.root / TOOLS / "checks"
        checks.mkdir(parents=True)
        wanted = [key for key in rows if key not in COVERED]
        for key in wanted:
            (checks / f"{key}.sh").write_text(f"echo {key} >> ran")
        verify = ["bash", str(DOC / "ralph.sh"), "--verify"]
        subprocess.run(verify, cwd=self.root, check=True, capture_output=True)
        self.assertEqual((self.root / "ran").read_text().split(), wanted)
        (checks / "G1.sh").unlink()
        proc = subprocess.run(verify, cwd=self.root, text=True, capture_output=True)
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn("Missing gate", proc.stderr)

    def test_skip_clean_blocker(self):
        proc = subprocess.run(["bash", str(DOC / "ralph.sh"), "--run"], cwd=self.root,
                              text=True, capture_output=True,
                              env={**os.environ, "CASE": "block", "PATH": str(self.root)+":"+os.environ["PATH"]})
        self.assertNotEqual(proc.returncode, 0)
        self.assertTrue((self.root / TOOLS / "checks/S2.sh").exists())
        self.assertFalse((self.root / TOOLS / "checks/G1.sh").exists())
        self.assertNotIn("## END", (self.root / PROGRESS).read_text())


if __name__ == "__main__":
    unittest.main()
