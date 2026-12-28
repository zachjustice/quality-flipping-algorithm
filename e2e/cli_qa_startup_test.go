package e2e

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/e2e/harness"
)

func buildQALauncher(t *testing.T) (qaBin, root, flipBin string) {
	t.Helper()
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	flipBin = os.Getenv("FLIP_BIN")
	if !filepath.IsAbs(flipBin) {
		t.Fatal("FLIP_BIN must be absolute")
	}
	qaBin = filepath.Join(t.TempDir(), "qa")
	if output, err := exec.Command("go", "build", "-o", qaBin, "./tools/qa").CombinedOutput(); err != nil {
		t.Fatalf("build QA: %v\n%s", err, output)
	}
	return qaBin, root, flipBin
}

func TestQALauncherKeepsMarketOffline(t *testing.T) {
	qaBin, root, flipBin := buildQALauncher(t)
	inherited := harness.NewFakeWiki(t, "testdata/wiki")
	t.Setenv("FLIP_API_BASE", inherited.BaseURL())
	// Trap the public Wiki fallback too if the launcher ever clears the base.
	t.Setenv("HTTPS_PROXY", inherited.BaseURL())
	t.Setenv("NO_PROXY", "127.0.0.1,localhost")
	_, _, _, _, diagnostics := startQA(t, qaBin, root, flipBin, "")

	// QA can report ready before the scorer finishes its first market fetch.
	deadline := time.Now().Add(scorerWait)
	for {
		out := diagnostics.String()
		if got := inherited.Requests(); got != 0 {
			t.Fatalf("QA sent %d requests to the inherited Wiki or proxy", got)
		}
		if strings.Contains(out, "published generation 1: failed") {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("want a failed generation from the closed market endpoint:\n%s", out)
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestQALauncherReportsFailedChild(t *testing.T) {
	qaBin, root, flipBin := buildQALauncher(t)
	stripeBin := filepath.Join(t.TempDir(), "failed-stripe")
	if err := os.WriteFile(stripeBin, []byte("#!/bin/sh\nprintf 'fake Stripe startup rejected\\n' >&2\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	event, diagnostics, err := launchQA(t, qaBin, []string{
		"-json", "-addr", "127.0.0.1:0", "-root", root, "-bin", flipBin, "-stripe-bin", stripeBin,
	}, filepath.Join(t.TempDir(), "qa-events.ndjson"))
	if event.Event == "ready" || err == nil || !strings.Contains(err.Error(), "exit status 1") {
		t.Fatalf("QA ready event %q, startup error %v, want failed launcher exit", event.Event, err)
	}
	output := diagnostics.String()
	if !strings.Contains(output, "exit status 7") || !strings.Contains(output, "fake Stripe startup rejected") {
		t.Fatalf("QA startup diagnostics = %s, want failed child exit status and diagnostic", output)
	}
}
