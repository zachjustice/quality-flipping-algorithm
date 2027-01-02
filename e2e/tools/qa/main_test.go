package main

import (
	"io"
	"os"
	"sync"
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

var buildTestFlip = sync.OnceValues(func() (string, error) {
	root, err := findRepoRoot()
	if err != nil {
		return "", err
	}
	return buildFlip(root, io.Discard)
})

// Share the native build across sessions, like the e2e CLI harness does.
func withTestFlip(t *testing.T, opts options) options {
	t.Helper()
	if opts.FlipBin != "" || os.Getenv("FLIP_BIN") != "" {
		return opts
	}
	bin, err := buildTestFlip()
	if err != nil {
		t.Fatal(err)
	}
	opts.FlipBin = bin
	return opts
}
