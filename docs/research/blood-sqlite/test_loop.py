"""Exercise the real controller and Git in a temporary repository without an API call."""
from pathlib import Path
import os
import shutil
import subprocess
import tempfile
import unittest

from loop import BRANCH, DOC, WORK, PROGRESS, TOOLS, tasks, select

FAKE = '''#!/usr/bin/env python3
import json, os, pathlib, sys
prompt = sys.stdin.read()
role = sys.argv[sys.argv.index("--sandbox")+1]
key = prompt.split("Work only on ")[1].split(".")[0]
case = os.environ.get("CASE")
check = pathlib.Path("tools/blood-sqlite/checks", key+".sh")
files = []
if role == "read-only":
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
    if case == "interrupt": sys.exit(7)
pathlib.Path(sys.argv[sys.argv.index("-o")+1]).write_text(json.dumps(
    dict(status=status, summary="summary", evidence="test", risks="", files=files)))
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
        fake = self.root / "codex"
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

    def invoke(self, case="", *args, ok=True):
        proc = subprocess.run(["bash", str(DOC / "ralph.sh"), "--once", "--attempts", "1", *args],
                              cwd=self.root, text=True, capture_output=True,
                              env={**os.environ, "CASE": case, "PATH": str(self.root)+":"+os.environ["PATH"]})
        self.assertEqual(proc.returncode == 0, ok, proc.stdout + proc.stderr)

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
        self.invoke("interrupt", ok=False)
        self.invoke(ok=False)
        self.invoke("", "--resume")
        self.assertIn("## S1", (self.root / PROGRESS).read_text())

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
