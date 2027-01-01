package e2e

// `flip scorer`, the market scorer that runs outside flip web (ADR 0021),
// driven as a compiled process. It scores the frozen testdata/wiki market
// and publishes each generation to a file; the tests observe it through its
// log and the highest generation number it records beside that file.

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/e2e/harness"
)

const scorerWait = 30 * time.Second

// journalFiles is every file under dir whose name mentions the journal.
func journalFiles(t *testing.T, dir string) []string {
	t.Helper()
	var found []string
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.Contains(d.Name(), "journal") {
			found = append(found, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return found
}

func TestScorerPublishesGenerationsAndNumbersThemAcrossRestarts(t *testing.T) {
	w := harness.NewWorkdir(t)
	w.WriteConfig(t, marketFixtureConfig())
	fw := harness.NewFakeWiki(t, "testdata/wiki")
	// No FLIP_WEB_* setting at all: the scorer needs none.
	env := map[string]string{"FLIP_MARKET_TICK_SECONDS": "1"}

	first := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, env)
	// A cycle at startup, then one per (shortened) interval.
	n := w.WaitForPublishedGeneration(t, first, 2, scorerWait)
	first.Stop()
	if err := first.ExitErr(); err != nil {
		t.Fatalf("scorer exited with %v:\n%s", err, first.Output())
	}
	log := first.Stderr()
	for _, want := range []string{
		"flip scorer: market pass scored in ",
		"flip scorer: published generation 1: scored",
		"flip scorer: published generation 2: scored",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("scorer log lacks %q:\n%s", want, log)
		}
	}
	if info, err := os.Stat(filepath.Join(w.GenerationDir(), "current")); err != nil || info.Size() == 0 {
		t.Errorf("generation file = %v, %v; want a non-empty file", info, err)
	}
	if found := journalFiles(t, w.Dir); len(found) != 0 {
		t.Errorf("the scorer created journal files: %q", found)
	}

	second := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, nil)
	w.WaitForPublishedGeneration(t, second, n+1, scorerWait)
	if strings.Contains(second.Stderr(), "published generation 1: ") {
		t.Errorf("the restarted scorer reused a generation number:\n%s", second.Stderr())
	}
}

func TestScorerRefusesAnOversizedWikiUpdate(t *testing.T) {
	t.Parallel()
	w := harness.NewWorkdir(t)
	w.WriteConfig(t, marketFixtureConfig())
	first := harness.NewFakeWiki(t, "testdata/wiki")
	initial := w.StartScorer(t, first.BaseURL(), marketFixtureNow, nil)
	n := w.WaitForPublishedGeneration(t, initial, 1, scorerWait)
	initial.Stop()
	path := filepath.Join(w.GenerationDir(), "current")
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	// A different Wiki origin avoids the first cycle's warm mapping cache.
	fw := harness.NewFakeWiki(t, "testdata/wiki")
	fw.SetMapping([]byte("[]" + strings.Repeat(" ", (4<<20)-1)))
	p := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, map[string]string{"FLIP_MARKET_TICK_SECONDS": "1"})
	waitForLog(t, p, fmt.Sprintf("flip scorer: refused generation %d: mapping: wiki: response exceeds size limit", n+1))
	if got := w.PublishedGeneration(t); got != n {
		t.Fatalf("published advanced from %d to %d on refusal", n, got)
	}
	if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
		t.Fatalf("refusal changed current: %v", err)
	}

	mapping, err := os.ReadFile("testdata/wiki/mapping.json")
	if err != nil {
		t.Fatal(err)
	}
	fw.SetMapping(mapping)
	next := w.WaitForPublishedGeneration(t, p, n+2, scorerWait)
	if !strings.Contains(p.Stderr(), fmt.Sprintf("published generation %d: scored", next)) {
		t.Fatalf("valid update failed after refusal:\n%s", p.Output())
	}
}

func TestScorerPublishesAFailedGenerationWhenTheMarketIsUnreachable(t *testing.T) {
	w := harness.NewWorkdir(t)
	w.WriteConfig(t, marketFixtureConfig())

	p := w.StartScorer(t, harness.OfflineAPIBase, marketFixtureNow, nil)
	w.WaitForPublishedGeneration(t, p, 1, scorerWait)
	if log := p.Stderr(); !strings.Contains(log, "flip scorer: published generation 1: failed: ") ||
		!strings.Contains(log, "flip scorer: market pass failed in ") {
		t.Errorf("scorer log does not report a failed generation:\n%s", log)
	}
	if info, err := os.Stat(filepath.Join(w.GenerationDir(), "current")); err != nil || info.Size() == 0 {
		t.Errorf("generation file = %v, %v; want the failed generation written", info, err)
	}
}

// waitExit waits for p to leave after a signal and fails unless it exits 0.
func waitExit(t *testing.T, p *harness.ScorerProcess) {
	t.Helper()
	select {
	case <-p.Exited():
	case <-time.After(10 * time.Second):
		t.Fatalf("scorer did not exit after the signal:\n%s", p.Output())
	}
	if err := p.ExitErr(); err != nil {
		t.Errorf("scorer exited with %v, want a clean exit:\n%s", err, p.Output())
	}
}

func TestScorerExitsCleanlyOnSignals(t *testing.T) {
	for name, sig := range map[string]syscall.Signal{"SIGINT": syscall.SIGINT, "SIGTERM": syscall.SIGTERM} {
		t.Run(name+" between cycles", func(t *testing.T) {
			w := harness.NewWorkdir(t)
			w.WriteConfig(t, marketFixtureConfig())
			fw := harness.NewFakeWiki(t, "testdata/wiki")
			p := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, nil)
			w.WaitForPublishedGeneration(t, p, 1, scorerWait)
			if err := p.Signal(sig); err != nil {
				t.Fatal(err)
			}
			waitExit(t, p)
		})
	}

	// A signal during a cycle stops it without publishing: the shutdown
	// says nothing about the market, and the last generation stays current.
	t.Run("SIGTERM during a cycle", func(t *testing.T) {
		w := harness.NewWorkdir(t)
		w.WriteConfig(t, marketFixtureConfig())
		fw := harness.NewFakeWiki(t, "testdata/wiki")
		fw.SetTimeseriesDelay(3 * time.Second)
		p := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, nil)
		deadline := time.Now().Add(scorerWait)
		for fw.PeakTimeseriesItems() == 0 {
			if time.Now().After(deadline) {
				t.Fatalf("the cycle never reached its timeseries fetch:\n%s", p.Output())
			}
			time.Sleep(25 * time.Millisecond)
		}
		if err := p.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(t, p)
		if n := w.PublishedGeneration(t); n != 0 {
			t.Errorf("a cycle cut short by shutdown published generation %d:\n%s", n, p.Output())
		}
	})

	t.Run("SIGTERM while the worker is scoring", func(t *testing.T) {
		w := harness.NewWorkdir(t)
		w.WriteConfig(t, marketFixtureConfig())
		fw := harness.NewFakeWiki(t, "testdata/wiki")
		initial := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, nil)
		n := w.WaitForPublishedGeneration(t, initial, 1, scorerWait)
		initial.Stop()

		// Block after consuming the request. With KillMode=mixed only the
		// parent gets SIGTERM, so it must stop the worker itself.
		path := w.Path("flip-score")
		const worker = `#!/bin/sh
set -e
/bin/cat >/dev/null
echo worker-ready >&2
exec /bin/sleep 30
`
		if err := os.WriteFile(path, []byte(worker), 0755); err != nil {
			t.Fatal(err)
		}
		p := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, map[string]string{"FLIP_BLOOD_SCORER": path})
		waitForLog(t, p, "worker-ready")
		if err := p.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(t, p)
		if got := w.PublishedGeneration(t); got != n {
			t.Errorf("shutdown advanced generation %d to %d:\n%s", n, got, p.Output())
		}
		if r := w.RunRawEnv(t, nil, "", marketFixtureNow, "scorer", "ready"); r.ExitCode != 0 {
			t.Errorf("generation %d unavailable after shutdown: %s", n, r.Stderr)
		}
	})
}

// `flip scorer ready` is the deploy's question before it restarts flip web
// (docs/deployment.md): would a flip web of this binary, started now, serve
// every tier from the generation directory's current generation? It answers
// with the generation's number, or exits 1 naming why not.
func TestScorerReadyJudgesTheCurrentGenerationAsFlipWebWould(t *testing.T) {
	t.Parallel()
	w := harness.NewWorkdir(t)
	w.WriteConfig(t, marketFixtureConfig())
	fw := harness.NewFakeWiki(t, "testdata/wiki")
	ready := func(env map[string]string, now float64) harness.Result {
		t.Helper()
		return w.RunRawEnv(t, env, "", now, "scorer", "ready")
	}
	notReady := func(label string, res harness.Result, why string) {
		t.Helper()
		if res.ExitCode != 1 || !strings.Contains(res.Stderr, "no generation flip web can serve") || !strings.Contains(res.Stderr, why) {
			t.Errorf("%s: exit %d, stdout %q, stderr %q; want exit 1 naming %q", label, res.ExitCode, res.Stdout, res.Stderr, why)
		}
	}

	notReady("before any publication", ready(nil, marketFixtureNow), "no such file")

	p := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, nil)
	n := w.WaitForPublishedGeneration(t, p, 1, scorerWait)
	p.Stop()
	res := ready(nil, marketFixtureNow)
	if want := fmt.Sprintf("Generation %d in %s is ready for flip web.\n", n, "data/generations"); res.ExitCode != 0 || res.Stdout != want {
		t.Errorf("after publication: exit %d, stdout %q, stderr %q; want exit 0 and %q", res.ExitCode, res.Stdout, res.Stderr, want)
	}

	// A release that moves the directory is judged by where it points.
	moved := w.Path("data", "moved-generations")
	notReady("a new, empty directory", ready(map[string]string{"FLIP_GENERATION_DIR": moved}, marketFixtureNow), "no such file")

	// Two intervals after it was scored, flip web would refuse it.
	notReady("ten minutes on", ready(nil, marketFixtureNow+601), "stale")

	// A generation written in a format this binary cannot read.
	current := filepath.Join(w.GenerationDir(), "current")
	raw, err := os.ReadFile(current)
	if err != nil {
		t.Fatal(err)
	}
	copy(raw[8:12], []byte{0xff, 0xff, 0xff, 0xff})
	if err := os.WriteFile(current, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	notReady("another format version", ready(nil, marketFixtureNow), "unknown format version")

	if err := os.Truncate(current, (64<<20)+1); err != nil {
		t.Fatal(err)
	}
	notReady("oversized generation", ready(nil, marketFixtureNow), "size limit")
}

// A configured worker must never fall back to Go or publish a partial
// generation. Switching back to Go on restart reuses the same directory.
func TestScorerRejectsIncompleteBloodBatchAndRecoversOnRestart(t *testing.T) {
	t.Parallel()
	w := harness.NewWorkdir(t)
	w.WriteConfig(t, marketFixtureConfig())
	fw := harness.NewFakeWiki(t, "testdata/wiki")
	path := w.Path("flip-score")
	if err := os.WriteFile(path, []byte("#!/bin/sh\ncat >/dev/null\necho QFA2\n"), 0755); err != nil {
		t.Fatal(err)
	}
	broken := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, map[string]string{"FLIP_BLOOD_SCORER": path})
	n := w.WaitForPublishedGeneration(t, broken, 1, scorerWait)
	broken.Stop()
	ready := func() harness.Result {
		return w.RunRawEnv(t, nil, "", marketFixtureNow, "scorer", "ready")
	}
	if r := ready(); r.ExitCode != 1 || !strings.Contains(broken.Stderr(), "Blood market scoring") {
		t.Fatalf("truncated worker output: ready %+v, scorer log %s", r, broken.Output())
	}
	control := w.StartScorer(t, fw.BaseURL(), marketFixtureNow, map[string]string{"FLIP_BLOOD_SCORER": ""})
	w.WaitForPublishedGeneration(t, control, n+1, scorerWait)
	if r := ready(); r.ExitCode != 0 {
		t.Fatalf("control did not restore a usable generation: %+v, scorer log %s", r, control.Output())
	}
}
