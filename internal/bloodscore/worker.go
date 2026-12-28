// Package bloodscore prices a whole market in one invocation of flip-score.
// Only market histories, item limits, tax exemptions and deadlines cross the
// process boundary. Go owns admission, the check table and the generation file.
package bloodscore

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/config"
	"github.com/zachjustice/quality-flipping-algorithm/internal/evaluate"
	"github.com/zachjustice/quality-flipping-algorithm/internal/series"
	"github.com/zachjustice/quality-flipping-algorithm/internal/snapshot"
)

// Worker pins the executable from the same release as the running scorer.
// The deployment symlink can switch before the old scorer has stopped.
type Worker struct {
	path string
	args []string
}

func New(path string) (*Worker, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("expected an absolute path to flip-score")
	}
	path, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, err
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil, fmt.Errorf("%s is not an executable file", path)
	}
	w := &Worker{path: path}
	// Match math.Pow's actual decay rounding, including GODEBUG CPU
	// overrides. A one-bit change in weight can break a quantile tie.
	if runtime.GOARCH == "amd64" {
		switch math.Float64bits(math.Pow(0.5, 0.25)) {
		case 0x3feae89f995ad3ad:
			w.args = []string{"--amd64-fma"}
		case 0x3feae89f995ad3ae:
		default:
			return nil, errors.New("unrecognized Go amd64 decay arithmetic")
		}
	}
	return w, nil
}

type tier struct {
	minutes   int
	buy, sell float64
}

// Score requires the complete fetch checked by flip scorer. Any missing,
// extra or invalid result fails the cycle before any tier can be published.
func (w *Worker) Score(ctx context.Context, in snapshot.Inputs, cfg *config.Config, minutes []int) ([]*snapshot.Snapshot, error) {
	tiers := make([]tier, len(minutes))
	for i, m := range minutes {
		c, err := snapshot.MarketConfig(cfg, m)
		if err != nil {
			return nil, err
		}
		tiers[i] = tier{m, c.HorizonHours, c.SellWindowHours}
	}

	if err := validateRequest(in, tiers); err != nil {
		return nil, err
	}
	facts, err := w.run(ctx, in, tiers)
	if err != nil {
		return nil, err
	}
	snaps := make([]*snapshot.Snapshot, len(tiers))
	for i, t := range tiers {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// validateRequest guarantees a series for each measurement, so Score
		// visits every row in order, even when IDs repeat with different limits.
		row := 0
		snaps[i], err = snapshot.Score(in, cfg, t.minutes, func(item evaluate.ItemMeta, _, _ series.MarketSeries, latest *evaluate.Latest, c *config.Config, now float64) evaluate.Evaluation {
			f := facts[i][row]
			row++
			return f.EvaluateGlobal(item, latest, c, now)
		})
		if err != nil {
			return nil, err
		}
	}
	return snaps, nil
}

// run streams input while os/exec drains stdout. The worker is short-lived:
// no per-item process starts, on-disk market copies or stale state on retry.
func (w *Worker) run(ctx context.Context, in snapshot.Inputs, tiers []tier) ([][]evaluate.MarketFacts, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, w.path, w.args...)
	cmd.Env = []string{}
	cmd.Stderr = os.Stderr // Native diagnostics belong in the scorer log, outside the generation.
	cmd.WaitDelay = time.Second
	output := newResponse(in.Measurements, tiers)
	cmd.Stdout = output
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	// A descendant can retain the read end after CommandContext kills the
	// worker. Unblock encode even if that pipe never drains.
	stop := context.AfterFunc(ctx, func() { _ = stdin.Close() })
	defer stop()
	writeErr := encode(stdin, in, tiers)
	_ = stdin.Close()
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if writeErr != nil {
		// Rejecting an oversized request also leaves the worker at early EOF.
		return nil, fmt.Errorf("write flip-score input: %w", errors.Join(writeErr, err))
	}
	if err != nil {
		return nil, fmt.Errorf("flip-score: %w", err)
	}
	facts, err := output.finish()
	if err != nil {
		return nil, fmt.Errorf("invalid flip-score response: %w", err)
	}
	return facts, nil
}
