package bloodscore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/config"
	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
	"github.com/zachjustice/quality-flipping-algorithm/internal/snapshot"
)

func script(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "flip-score")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRequestRowBudget(t *testing.T) {
	tiers := make([]tier, 128)
	for i := range tiers {
		tiers[i].minutes = 30 * (i + 1)
	}
	in := snapshot.Inputs{Series: make(map[int64]snapshot.Series)}
	for id := int64(1); id <= 2049; id++ {
		in.Measurements = append(in.Measurements, evaluate.PrefilterMeasurement{ID: id, Limit: 1})
		in.Series[id] = snapshot.Series{}
	}
	if err := validateRequest(in, tiers); !errors.Is(err, ErrRequestTooLarge) {
		t.Fatalf("one item past the row limit: %v", err)
	}
	in.Measurements = in.Measurements[:2048]
	if err := validateRequest(in, tiers); err != nil {
		t.Fatalf("batch exactly at the row limit: %v", err)
	}
}

func TestOversizedResponseIsAWorkerFailure(t *testing.T) {
	// The scorer publishes worker failures, but keeps the previous
	// generation when a request is too large to send.
	w, err := New(script(t, "cat >/dev/null\necho QFA1\nprintf x"))
	if err != nil {
		t.Fatal(err)
	}
	out, err := w.run(t.Context(), snapshot.Inputs{}, []tier{{minutes: 30, buy: 0.25, sell: 0.25}})
	if err == nil || errors.Is(err, ErrRequestTooLarge) || out != nil {
		t.Fatalf("oversized worker response: %v, %v", out, err)
	}
}

func TestWorkerStaysOnItsReleaseAndReceivesNoHostEnvironment(t *testing.T) {
	t.Setenv("FLIP_WEB_SECRET", "private")
	// A single worker must handle both tiers. Empty inputs still produce
	// the version header and two servable, empty snapshots.
	release := script(t, `test -z "$FLIP_WEB_SECRET" || exit 5
cat >/dev/null
echo QFA1`)
	active := filepath.Join(t.TempDir(), "active")
	if err := os.Symlink(release, active); err != nil {
		t.Fatal(err)
	}
	w, err := New(active)
	if err != nil {
		t.Fatal(err)
	}
	next := active + "-next"
	if err := os.Symlink(script(t, "exit 6"), next); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(next, active); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	got, err := w.Score(t.Context(), snapshot.Inputs{}, &cfg, []int{30, 60})
	if err != nil || len(got) != 2 || got[0].Tier() != 30 || got[1].Tier() != 60 {
		t.Fatalf("running scorer after release switch: %v, %v", got, err)
	}
}

func TestWorkerRejectsExitAfterResult(t *testing.T) {
	w, err := New(script(t, "cat >/dev/null\necho QFA1\nexit 7"))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	if snaps, err := w.Score(t.Context(), snapshot.Inputs{}, &cfg, []int{30}); err == nil || snaps != nil {
		t.Fatalf("accepted results from failed worker: %v, %v", snaps, err)
	}
}

func TestWorkerCancellationUnblocksInput(t *testing.T) {
	// The child signals only after inheriting stdin. It holds the pipe
	// open until the test removes the marker, even after the wrapper dies.
	w, err := New(script(t, `exec 3<&0
(
  : > "$0.ready"
  while test -f "$0.ready"; do /bin/sleep 0.02; done
) <&3 >&2 &
wait`))
	if err != nil {
		t.Fatal(err)
	}
	in := testMarket()
	for range 5 { // Write more than a pipe's capacity.
		in.Measurements = append(in.Measurements, in.Measurements...)
	}
	cfg := config.Default()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	var snaps []*snapshot.Snapshot
	go func() {
		defer close(done)
		snaps, err = w.Score(ctx, in, &cfg, []int{30})
	}()

	ready := w.path + ".ready"
	defer os.Remove(ready)
	startup := time.After(10 * time.Second)
	for {
		if _, err := os.Stat(ready); err == nil {
			break
		} else if !os.IsNotExist(err) {
			t.Fatal(err)
		}
		select {
		case <-done:
			t.Fatalf("worker exited before child was ready: %v", err)
		case <-startup:
			t.Fatal("child did not inherit stdin")
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()
	select {
	case <-done:
		if !errors.Is(err, context.Canceled) || snaps != nil {
			t.Fatalf("cancelled score returned %v, %v", snaps, err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("cancelled worker blocked writing to child's stdin")
	}
}
