//go:build !bloodsqlite

package main

import (
	"modernc.org/sqlite"

	"github.com/zachjustice/quality-flipping-algorithm/tools/blood-sqlite/perf"
)

var newConnector = sqlite.NewConnector

func identify() (name string, revision uint32) { return perf.Reference, 0 }
