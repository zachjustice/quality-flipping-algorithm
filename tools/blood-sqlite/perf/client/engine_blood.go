//go:build bloodsqlite

package main

import (
	"github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite"
	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

var newConnector = bloodsqlite.NewConnector

func identify() (name string, revision uint32) {
	revision, _ = bloodsqlite.LibraryVersion()
	return perf.Blood, revision
}
