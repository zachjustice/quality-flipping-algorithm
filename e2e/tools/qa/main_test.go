package main

import (
	"os"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/e2e/harness"
)

// The scorer fetches on startup. Keep tests offline even when the caller
// has configured a market for manual QA.
func TestMain(m *testing.M) {
	if err := os.Setenv("FLIP_API_BASE", harness.OfflineAPIBase); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
