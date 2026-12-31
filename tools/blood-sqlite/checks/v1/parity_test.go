//go:build bloodsqlite

// Package v1 runs the same work through the reference and the Blood driver, in
// separate processes, and requires the same answers and the same files. V1.sh
// builds the two probes, runs the suites and names the results in the
// environment.
package v1

import (
	"bufio"
	"bytes"
	"context"
	"debug/buildinfo"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	module          = "github.com/zachjustice/quality-flipping-algorithm/"
	referenceDriver = "modernc.org/sqlite"
	journalOpen     = "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000"
)

// patience is for a probe that takes a second or two. A roll-up that cannot
// read back its own marker, for one, never ends.
const patience = time.Minute

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func setting(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set. Run tools/blood-sqlite/checks/V1.sh", name)
	}
	return v
}

// probe is one build of ./probe.
type probe struct{ name, path string }

func probes(t *testing.T) (reference, candidate probe) {
	t.Helper()
	return probe{"reference", setting(t, "V1_REFERENCE")}, probe{"candidate", setting(t, "V1_CANDIDATE")}
}

func (p probe) try(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, p.path, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return string(out), fmt.Errorf("%s %q: %w\n%s", p.name, args, err, &stderr)
	}
	return string(out), nil
}

func (p probe) run(t *testing.T, args ...string) string {
	t.Helper()
	out, err := p.try(args...)
	must(t, err)
	if out == "" && args[0] != "create" {
		t.Fatalf("%s %q printed nothing", p.name, args)
	}
	return out
}

// same reports the first line where two outputs differ.
func same(t *testing.T, what, got, want string) {
	t.Helper()
	if d := difference(got, want); d != "" {
		t.Errorf("%s: %s", what, d)
	}
}

func difference(got, want string) string {
	if got == want {
		return ""
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			return fmt.Sprintf("line %d is\n%s\nwant\n%s", i+1, g[i], w[i])
		}
	}
	return fmt.Sprintf("%d lines, want %d", len(g), len(w))
}

// sameFiles requires that both builds read the same from every file.
func sameFiles(t *testing.T, what string, paths ...string) string {
	t.Helper()
	reference, candidate := probes(t)
	want := reference.run(t, "dump", paths[0])
	for _, path := range paths {
		for _, p := range []probe{reference, candidate} {
			same(t, fmt.Sprintf("%s: %s read by the %s", what, path, p.name), p.run(t, "dump", path), want)
		}
	}
	return want
}

// The comparisons below would all pass between two builds of one driver.
func TestTheProbesUseDifferentDrivers(t *testing.T) {
	reference, candidate := probes(t)
	for _, p := range []probe{reference, candidate} {
		info, err := buildinfo.ReadFile(p.path)
		must(t, err)
		links, tag := false, ""
		for _, dep := range info.Deps {
			links = links || dep.Path == referenceDriver
		}
		for _, s := range info.Settings {
			if s.Key == "-tags" {
				tag = s.Value
			}
		}
		if blood := p == candidate; links == blood || (tag == "bloodsqlite") != blood {
			t.Errorf("the %s links %s: %v, tags %q", p.name, referenceDriver, links, tag)
		}
	}
}

// Every golden, upgraded by each build from its own journal and from the one
// that the other build wrote, holds the same objects and rows afterwards. So
// does the backup taken before the upgrade.
func TestUpgradesFromEveryGoldenMatch(t *testing.T) {
	root := setting(t, "V1_UPGRADES")
	goldens, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "internal", "journal", "testdata", "schema_v*.sql"))
	must(t, err)
	newest := 0
	for _, golden := range goldens {
		version, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(filepath.Base(golden), "schema_v"), ".sql"))
		must(t, err)
		newest = max(newest, version)
	}
	if newest < 59 || len(goldens) != newest-13+1 {
		t.Fatalf("%d goldens up to v%d, want all from v13 to at least v59", len(goldens), newest)
	}
	for version := 13; version <= newest; version++ {
		var journals, backups []string
		for _, run := range []string{"reference", "candidate", "candidate-from-reference", "reference-from-candidate"} {
			dir := filepath.Join(root, run, fmt.Sprintf("v%d", version))
			journals = append(journals, filepath.Join(dir, "journal.db"))
			found, err := filepath.Glob(filepath.Join(dir, "journal.db.v*-pre-v*"))
			must(t, err)
			backups = append(backups, found...)
		}
		what := fmt.Sprintf("v%d", version)
		after := sameFiles(t, what, journals...)
		for _, want := range []string{fmt.Sprintf("# user_version\n[%d]\n", newest), "# integrity_check\n[\"ok\"]\n", "# foreign_key_check\n\n", "# rows of users\n[\"u1\", "} {
			if !strings.Contains(after, want) {
				t.Errorf("%s: no %q in the upgraded journal", what, want)
			}
		}
		if version == newest {
			if len(backups) != 0 {
				t.Errorf("a current journal was backed up: %q", backups)
			}
			continue
		}
		if len(backups) != 4 {
			t.Fatalf("%s: backups %q, want one for each run", what, backups)
		}
		if before := sameFiles(t, what+" backup", backups...); !strings.Contains(before, fmt.Sprintf("# user_version\n[%d]\n", version)) {
			t.Errorf("%s: the backup is of another version", what)
		}
	}
}

func script(name string) string { return filepath.Join("testdata", name+".sql") }

// newJournal has the Accounts of accounts.sql.
func (p probe) newJournal(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.db")
	p.run(t, "create", path)
	p.run(t, "sql", script("accounts"), path, journalOpen)
	return path
}

// The statements also state what they must return, so that the two builds
// cannot pass by being wrong together.
func TestTheSameStatementsReturnTheSame(t *testing.T) {
	reference, candidate := probes(t)
	left, right := reference.newJournal(t), candidate.newJournal(t)
	want := reference.run(t, "sql", script("journal"), left, journalOpen)
	same(t, "journal.sql", candidate.run(t, "sql", script("journal"), right, journalOpen), want)
	sameFiles(t, "after journal.sql", left, right)

	// One other value must fail the script, the transcripts and the files.
	text, err := os.ReadFile(script("journal"))
	must(t, err)
	changed := bytes.Replace(text, []byte("SET qty_filled = 12"), []byte("SET qty_filled = 13"), 1)
	altered := filepath.Join(t.TempDir(), "altered.sql")
	must(t, os.WriteFile(altered, changed, 0o600))
	path := candidate.newJournal(t)
	got, err := candidate.try("sql", altered, path, journalOpen)
	if err == nil || !strings.Contains(err.Error(), "unexpected results") || difference(got, want) == "" {
		t.Errorf("an altered script passed: %v", err)
	}
	must(t, os.WriteFile(altered, []byte("-- want changes 1\nUPDATE users SET display_name = 'other' WHERE user_id = 'bob'"), 0o600))
	before := candidate.run(t, "dump", path)
	candidate.run(t, "sql", altered, path, journalOpen)
	if difference(candidate.run(t, "dump", path), before) == "" {
		t.Error("an altered row does not show in the dump")
	}
}

// portfolio is what probe read back from one Character.
type portfolio struct {
	Offers []struct {
		UUID      string `json:"uuid"`
		Price     int64  `json:"price"`
		QtyFilled int64  `json:"qty_filled"`
	}
	Suggestions     []struct{ RecommendationID, BuyPrice int64 }
	Recommendations []struct {
		RecommendationID    int64
		UserID, RequestHash string
	}
	Decisions    []struct{ RecommendationID, Buy int64 }
	Observations map[string][]struct {
		Spent int64 `json:"spent"`
	}
	Holdings  map[string]int64
	Served    struct{ Response []byte }
	LastBuy   int64             `json:"last buy"`
	Overrides map[string]string `json:"overrides"`
	Foreign   json.RawMessage   `json:"foreign recommendation"`
	Character string            `json:"foreign character"`
}

// Two Accounts with two Characters each use the same ids for everything. Each
// reads back only its own numbers, and deleting one leaves the other's rows.
func TestOwnersThatShareIdsStayApart(t *testing.T) {
	reference, candidate := probes(t)
	left, right := reference.newJournal(t), candidate.newJournal(t)
	want := reference.run(t, "portfolios", left)
	same(t, "portfolios", candidate.run(t, "portfolios", right), want)
	before := sameFiles(t, "portfolios", left, right)

	read := 0
	for line := range strings.Lines(want) {
		line, ok := strings.CutPrefix(line, "read ")
		if !ok {
			continue
		}
		name, all, _ := strings.Cut(line, " ")
		account, _, _ := strings.Cut(name, "-")
		read++
		id, price, filled := int64(read), int64(100*read), int64(9+read)
		var p portfolio
		must(t, json.Unmarshal([]byte(all), &p))
		if len(p.Offers) != 2 || len(p.Suggestions) != 2 || len(p.Recommendations) != 1 || len(p.Decisions) != 1 || len(p.Observations["same-buy"]) != 1 {
			t.Fatalf("%s holds other numbers of rows: %s", name, all)
		}
		for _, o := range p.Offers {
			if o.UUID == "same-buy" && (o.Price != price || o.QtyFilled != filled) || o.UUID == "same-sale" && o.Price != price+20 {
				t.Errorf("%s reads offer %+v", name, o)
			}
		}
		r := p.Recommendations[0]
		if r.RecommendationID != id || r.UserID != account || r.RequestHash != name ||
			p.Suggestions[0].BuyPrice != price || p.Suggestions[1].RecommendationID != id || p.Decisions[0].Buy != price ||
			p.Observations["same-buy"][0].Spent != price*filled || p.Holdings["554"] != filled-4 || p.LastBuy != price ||
			string(p.Served.Response) != fmt.Sprintf(`{"price":%d}`, price) ||
			p.Overrides["same-sale"] != []string{"force_flip", "not_flip"}[read%2] {
			t.Errorf("%s reads another's rows: %s", name, all)
		}
		if string(p.Foreign) != "null" || p.Character != "not found" {
			t.Errorf("%s reaches the other Account: %s, %s", name, p.Foreign, p.Character)
		}
	}
	if read != 4 {
		t.Fatalf("%d Portfolios, want 4", read)
	}

	same(t, "erase", candidate.run(t, "erase", right, "alice"), reference.run(t, "erase", left, "alice"))
	after := sameFiles(t, "erase", left, right)
	if strings.Contains(after, "alice") {
		t.Error("alice is still in the journal")
	}
	bobs := func(dump string) (lines []string) {
		for line := range strings.Lines(dump) {
			if strings.HasPrefix(line, "[") && strings.Contains(line, `"bob`) {
				lines = append(lines, line)
			}
		}
		return lines
	}
	if kept := bobs(before); len(kept) < 15 || !slices.Equal(bobs(after), kept) {
		t.Errorf("deleting alice changed bob's %d rows", len(kept))
	}
}

// market.db starts as one from before the port, is collected into and read by
// each build, and then read and written again by the other.
func TestTheMarketMatches(t *testing.T) {
	reference, candidate := probes(t)
	paths := map[probe]string{}
	var first string
	for _, p := range []probe{reference, candidate} {
		paths[p] = filepath.Join(t.TempDir(), "market.db")
		out := p.run(t, "sql", script("market-old"), paths[p], "?_busy_timeout=5000") + p.run(t, "market", paths[p])
		if first == "" {
			first = out
		}
		same(t, "the "+p.name+"'s market", out, first)
	}
	dump := sameFiles(t, "market", paths[reference], paths[candidate])
	if strings.Contains(dump, "collected_windows") || !strings.Contains(dump, "# rows of hourly_rolled\n[") {
		t.Error("the old tables are still there, or nothing was rolled up")
	}
	same(t, "the other's market", candidate.run(t, "market", paths[reference]), reference.run(t, "market", paths[candidate]))
	sameFiles(t, "market after the exchange", paths[reference], paths[candidate])
}

type answer struct {
	ID       int64  `json:"id"`
	Response string `json:"response"`
	Replayed bool   `json:"replayed"`
	Conflict bool   `json:"conflict"`
	Error    string `json:"error"`
}

type racer struct {
	in  io.WriteCloser
	out *bufio.Scanner
	cmd *exec.Cmd
}

func (r racer) read(t *testing.T, what string, v any) {
	t.Helper()
	if !r.out.Scan() {
		t.Fatalf("a writer stopped: %v, %v", r.out.Err(), r.cmd.Stderr)
	}
	text, ok := strings.CutPrefix(r.out.Text(), what+" ")
	if !ok {
		t.Fatalf("a writer said %s", r.out.Text())
	}
	must(t, json.Unmarshal([]byte(text), v))
}

// Two processes of each build serve the same request keys on one journal at
// the same time. Writer 3 asks for something else under the same key. One
// answer is stored for each key, and every process gives it.
func TestMixedProcessesServeOneAnswerForAKey(t *testing.T) {
	const writers, keys = 4, 60
	reference, candidate := probes(t)
	path := reference.newJournal(t)
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	var all [writers]racer
	for i := range all {
		cmd := exec.CommandContext(ctx, []probe{reference, candidate}[i%2].path, "race", path, strconv.Itoa(i))
		cmd.Stderr = new(bytes.Buffer)
		in, err := cmd.StdinPipe()
		must(t, err)
		out, err := cmd.StdoutPipe()
		must(t, err)
		must(t, cmd.Start())
		all[i] = racer{in, bufio.NewScanner(out), cmd}
		t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
		var name string
		all[i].read(t, "ready", &name)
	}
	var won [writers]int
	for key := range keys {
		var answers [writers]answer
		ask := func(i int) {
			_, err := fmt.Fprintf(all[i].in, "key-%d\n", key)
			must(t, err)
		}
		// Each writer answers one key alone first, so that every process has to
		// replay an answer of each build. The other keys are races.
		alone := -1
		if key < writers {
			alone = key
			ask(alone)
			all[alone].read(t, "served", &answers[alone])
		}
		for n := range writers {
			if i := (key + n) % writers; i != alone {
				ask(i)
			}
		}
		winner := -1
		for i := range writers {
			if i != alone {
				all[i].read(t, "served", &answers[i])
			}
			if a := answers[i]; a.Error == "" && !a.Conflict && !a.Replayed {
				if winner >= 0 {
					t.Fatalf("key %d was committed by writers %d and %d", key, winner, i)
				}
				winner = i
			}
		}
		if winner < 0 || alone >= 0 && winner != alone {
			t.Fatalf("key %d: writer %d committed, alone %d: %+v", key, winner, alone, answers)
		}
		won[winner]++
		stored := answers[winner]
		if stored.ID == 0 || stored.Response != fmt.Sprintf(`{"recommendation_id":%d,"writer":%d}`, stored.ID, winner) {
			t.Fatalf("key %d: the answer is %+v", key, stored)
		}
		for i, a := range answers {
			switch agrees := (i == writers-1) == (winner == writers-1); {
			case i == winner:
			case agrees && a != (answer{ID: stored.ID, Response: stored.Response, Replayed: true}):
				t.Errorf("key %d: writer %d got %+v, want %+v replayed", key, i, a, stored)
			case !agrees && a != (answer{Conflict: true}):
				t.Errorf("key %d: writer %d got %+v, want a conflict with writer %d", key, i, a, winner)
			}
		}
	}
	for _, r := range all {
		must(t, r.in.Close())
		must(t, r.cmd.Wait())
	}
	t.Logf("keys won by each writer: %v, the reference has 0 and 2", won)
	dump := sameFiles(t, "after the race", path)
	rows := func(table string) int {
		_, section, _ := strings.Cut(dump, "# rows of "+table+"\n[")
		section, _, _ = strings.Cut(section, "\n#")
		return 1 + strings.Count(section, "\n[")
	}
	if r, s := rows("recommendations"), rows("suggestions"); r != keys || s != 2*keys {
		t.Errorf("%d Recommendations with %d Suggestions, want %d with %d", r, s, keys, 2*keys)
	}
}
