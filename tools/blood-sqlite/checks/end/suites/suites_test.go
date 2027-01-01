//go:build bloodsqlite

// Package suites compares the runs of the whole Go suite that END.sh makes.
package suites

import (
	"encoding/json"
	"io"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

const module = "github.com/zachjustice/quality-flipping-algorithm/"

// optIn are the tests that only run when an environment variable asks for them.
// The scorer has its own gate and the others are experiments on private data.
// None of them tests a driver.
var optIn = map[string]bool{
	"internal/backtest TestRegenReplayCoreFixture":          true,
	"internal/backtest TestSweepIndependentHorizonMatrix":   true,
	"internal/backtest TestSweepSellWindowSlotAccounting":   true,
	"internal/bloodscore TestBloodGenerationMatchesGo":      true,
	"internal/bloodscore TestBloodLargeSparseMarket":        true,
	"internal/bloodscore TestBloodMatchesHostAtQuantileTie": true,
	"internal/bloodscore TestBloodRepeatedItemResults":      true,
	"internal/experiment/markout TestChargeCalibration":     true,
	"internal/experiment/markout TestMarkoutCharge":         true,
	"internal/experiment/markout TestMarkoutSensitivity":    true,
	"internal/experiment/panel TestBuildPanel":              true,
	"internal/experiment/panel TestBuildPanelSeamNoOp":      true,
	"internal/experiment/panel TestControlBaseline":         true,
	"internal/experiment/panel TestExportCSV":               true,
	"internal/experiment/panel TestRecencyHalfLifeSweep":    true,
	"internal/experiment/panel TestSegmentDiagnosis":        true,
}

// bloodOnly has no counterpart, because modernc.org/sqlite does not refuse
// statements after SQLite has ended a transaction by itself.
const bloodOnly = "internal/journal TestABodyCannotOutliveItsTransaction"

// readSuite returns the outcome of every test and subtest in go test -json.
func readSuite(t *testing.T, r io.Reader) map[string]string {
	t.Helper()
	outcomes := map[string]string{}
	decoder := json.NewDecoder(r)
	for {
		var e struct{ Action, Package, Test string }
		if err := decoder.Decode(&e); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if e.Test != "" && (e.Action == "pass" || e.Action == "fail" || e.Action == "skip") {
			outcomes[strings.TrimPrefix(e.Package, module)+" "+e.Test] = e.Action
		}
	}
	return outcomes
}

// suiteProblems says where the candidate's suite is not the reference's.
func suiteProblems(reference, candidate map[string]string) (problems []string) {
	names := maps.Clone(reference)
	maps.Copy(names, candidate)
	for _, name := range slices.Sorted(maps.Keys(names)) {
		want, got := reference[name], candidate[name]
		if name == bloodOnly || strings.HasPrefix(name, "internal/bloodsqlite ") {
			want = "pass"
			if reference[name] != "" {
				problems = append(problems, name+": the reference ran it")
			}
		}
		if got != want || want != "pass" && !(want == "skip" && optIn[name]) {
			problems = append(problems, name+": reference "+want+", candidate "+got)
		}
	}
	return problems
}

// The whole Go suite passes on both drivers with the same tests, down to the
// subtests. A test left out or skipped on one of them is a difference.
func TestBothSuitesRanAndPassedTheSameTests(t *testing.T) {
	suite := func(name string) map[string]string {
		f, err := os.Open(os.Getenv(name))
		if err != nil {
			t.Fatalf("%s: %v. Run tools/blood-sqlite/checks/END.sh", name, err)
		}
		defer f.Close()
		return readSuite(t, f)
	}
	reference, candidate := suite("END_REFERENCE_SUITE"), suite("END_CANDIDATE_SUITE")
	for _, problem := range suiteProblems(reference, candidate) {
		t.Error(problem)
	}
	t.Logf("%d tests and subtests on the reference, %d on the candidate", len(reference), len(candidate))
	if candidate[bloodOnly] == "" || candidate["internal/bloodsqlite TestTransactions"] == "" {
		t.Error("the candidate's own tests did not run")
	}

	// A test that is missing, skipped or failed on one driver must be noticed.
	// This one must also have run at all, or leaving it out would change nothing.
	const name = "internal/journal TestUpgradeFromEveryGolden/v59"
	for _, outcome := range []string{"", "skip", "fail"} {
		altered := maps.Clone(candidate)
		if altered[name] = outcome; outcome == "" {
			delete(altered, name)
		}
		if len(suiteProblems(reference, altered)) == 0 {
			t.Errorf("%s as %q passes", name, outcome)
		}
	}
}
