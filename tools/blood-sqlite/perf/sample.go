// Package perf holds what the benchmarks' client and comparison share.
package perf

import "strings"

// Sample is one workload timed in one process of client.
type Sample struct {
	Engine    string            `json:"engine"`
	Revision  uint32            `json:"library_revision"` // of the Blood library, 0 for the reference
	SQLite    string            `json:"sqlite"`
	Settings  map[string]string `json:"settings"`
	Workload  string            `json:"workload"`
	PID       int               `json:"pid"`
	Rows      int               `json:"rows"`
	ElapsedNS int64             `json:"elapsed_ns"`
	// Peak resident memory at the middle and end of the timed requests, in the
	// unit of the host's getrusage.
	PeakHalf  int64   `json:"peak_half"`
	PeakEnd   int64   `json:"peak_end"`
	LatencyNS []int64 `json:"latency_ns,omitempty"`

	// The rest is measured by the suite "release" only.

	// Digest covers every result, so both engines must have returned the same.
	Digest string `json:"digest,omitempty"`
	// FlipPeak is the peak resident memory of the flip that client started, and
	// takes the place of client's own.
	FlipPeak int64 `json:"flip_peak,omitempty"`
	// Bytes of all -wal files at the middle and end of the timed requests. SQLite
	// reuses such a file without shortening it, so this is its largest size.
	WALHalf int64 `json:"wal_half,omitempty"`
	WALEnd  int64 `json:"wal_end,omitempty"`
}

// Suites lists the workloads of each benchmark. All of them are required.
var Suites = map[string][]string{
	"driver": {"lookup", "scan", "insert", "journal"}, // SPEC.md, before A1
	"loops":  {"window", "rollup", "stream"},          // of internal/store, for A3
	// internal/store and internal/journal at the size of production, then the
	// flips of both releases, for V4.
	"release": {"open", "lookup", "decision", "mixed reads", "mixed writes", "window", "rollup", "quote", "quote-grown", "scan",
		"cli", "web"},
}

// Process is the client run that measures a workload. "mixed" measures two.
func Process(workload string) string {
	process, _, _ := strings.Cut(workload, " ")
	return process
}

// Files lists the databases a run of the suite "release" uses. It gets copies of
// those it writes and links to the others.
var Files = map[string]struct{ Copied, Linked []string }{
	"open":        {Copied: []string{"small.db", "journal.db"}},
	"lookup":      {Copied: []string{"journal.db"}},
	"decision":    {Copied: []string{"journal.db"}},
	"mixed":       {Copied: []string{"journal.db"}},
	"window":      {Copied: []string{"market.db"}},
	"rollup":      {Copied: []string{"market.db"}},
	"quote":       {Linked: []string{"market.db"}},
	"quote-grown": {Linked: []string{"grown.db"}},
	"scan":        {Linked: []string{"market.db"}},
	"cli":         {Copied: []string{"small.db", "journal.db"}},
	"web":         {Copied: []string{"journal.db"}},
}

// Trace returns what the traced build of client saw of its driver so far, and
// starts again. It is nil in the builds that are timed.
var Trace func() Traced

// Traced sums up the calls of a workload to its driver.
type Traced struct {
	Connects int `json:"connects"`
	Prepares int `json:"prepares"` // statements compiled
	Runs     int `json:"runs"`     // statements executed
	Rows     int `json:"rows"`     // delivered to database/sql
	// Time inside the driver, opening connections and in everything else.
	ConnectNS int64 `json:"connect_ns"`
	SQLNS     int64 `json:"sql_ns"`
	// Time between two rows, which is Scan and the caller's own work on a row.
	RowNS int64 `json:"row_ns"`
	// Statements in the order of their first use.
	Statements []Statement `json:"statements"`
	// Settings of every connection when it was closed, with their number.
	Settings map[string]int `json:"settings"`
}

// Statement is one text with the arguments of its last run.
type Statement struct {
	SQL  string   `json:"sql"`
	Args []any    `json:"args"`
	Runs int      `json:"runs"`
	Rows int      `json:"rows"`
	Plan []string `json:"plan"` // EXPLAIN QUERY PLAN, of queries
}

// Query reports whether a statement only reads, by its first word.
func (s Statement) Query() bool {
	word, _, _ := strings.Cut(strings.TrimSpace(s.SQL), " ")
	return word == "SELECT" || word == "WITH"
}

// TracedRun is a workload in the traced build of client.
type TracedRun struct {
	Workload  string         `json:"workload"`
	Engine    string         `json:"engine"`
	Requests  int            `json:"requests"`
	ElapsedNS int64          `json:"elapsed_ns"`
	Calls     Traced         `json:"calls"`
	Settings  map[string]int `json:"settings"`
}

// FullScan is one pass over a whole market in a fresh process.
type FullScan struct {
	Engine string  `json:"engine"`
	Rows   int     `json:"rows"`
	Sum    float64 `json:"sum"`
	NS     int64   `json:"ns"`
	Peak   int64   `json:"peak"`
}

// The two engines a client can be built with.
const (
	Reference = "reference"
	Blood     = "blood"
)
