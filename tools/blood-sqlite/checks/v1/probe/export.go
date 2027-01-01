package main

import (
	"context"
	cryptorand "crypto/rand"
	"math/rand"

	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
)

// export writes a research export whose random ids both builds draw alike, so
// that the two files can be compared row by row.
func export(ctx context.Context, path, out string) error {
	cryptorand.Reader = rand.New(rand.NewSource(2))
	m, err := journal.ExportResearch(ctx, path, out, 9_000_000)
	if err != nil {
		return err
	}
	return print("exported", m)
}
