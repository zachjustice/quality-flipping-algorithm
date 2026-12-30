// Package perf holds what the driver benchmark's client and comparison share.
package perf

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
	LatencyNS []int64 `json:"latency_ns"`
}

// Workloads are all required.
var Workloads = []string{"lookup", "scan", "insert", "journal"}

// The two engines a client can be built with.
const (
	Reference = "reference"
	Blood     = "blood"
)
