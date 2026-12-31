//go:build rehearsal

package e2e

// The packaged releases of the Blood SQLite candidate and its Go fallback, run
// in turns on the same databases. tools/blood-sqlite/rehearse.sh builds both and
// names them, the tracer of the Blood library and the fault injector in the
// environment. The rest of this suite tests one binary and does not need it.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/e2e/harness"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func rehearsalSetting(t *testing.T, name string) string {
	t.Helper()
	v := os.Getenv(name)
	if v == "" {
		t.Fatalf("%s is not set. Run tools/blood-sqlite/rehearse.sh", name)
	}
	return v
}

// release is one unpacked release, as deploy-release.sh installs it.
type release struct {
	name, dir string
	blood     bool
}

func releases(t *testing.T) (fallback, candidate release) {
	t.Helper()
	fallback = release{"fallback", rehearsalSetting(t, "REHEARSAL_FALLBACK"), false}
	candidate = release{"candidate", rehearsalSetting(t, "REHEARSAL_CANDIDATE"), true}
	return fallback, candidate
}

// use makes the harness start the programs of r from now on. rehearse.sh names an
// emulator for flip where Docker's own crashes at random.
func (r release) use(t *testing.T) {
	t.Helper()
	flip := filepath.Join(r.dir, "bin", "flip")
	if emulator := os.Getenv("REHEARSAL_EMULATOR"); emulator != "" {
		flip = emulator + " " + flip // the harness takes a command of several words
	}
	t.Setenv("FLIP_BIN", flip)
	t.Setenv("FLIP_BLOOD_SCORER", filepath.Join(r.dir, "bin", "flip-score"))
}

func preload(t *testing.T, library string) {
	t.Helper()
	name := "LD_PRELOAD"
	if runtime.GOOS == "darwin" {
		name = "DYLD_INSERT_LIBRARIES"
	}
	t.Setenv(name, library)
}

// trace is what processes sent to the Blood library, by process and by the name
// of the database file. tools/blood-sqlite/checks/A1-trace.c writes it.
type trace map[int]map[string]string

// traceTo gives the processes started from now on a trace file of their own.
func traceTo(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trace")
	t.Setenv("BSQLITE_TRACE", path)
	return path
}

func readTrace(t *testing.T, path string) trace {
	t.Helper()
	raw, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	must(t, err)
	all, files := trace{}, map[string]string{}
	for line := range strings.Lines(string(raw)) {
		line = strings.TrimSuffix(line, "\n")
		f := strings.SplitN(line, " ", 4)
		if len(f) != 4 {
			t.Fatalf("unreadable trace: %s", line)
		}
		pid, err := strconv.Atoi(f[1])
		must(t, err)
		connection := f[1] + " " + f[2]
		if f[0] == "open" {
			files[connection] = filepath.Base(line)
			if all[pid] == nil {
				all[pid] = map[string]string{}
			}
			all[pid][files[connection]] += "\n"
			continue
		}
		file, ok := files[connection]
		if f[0] != "call" || !ok {
			t.Fatalf("unreadable trace: %s", line)
		}
		all[pid][file] += f[3] + "\n"
	}
	return all
}

// only requires that a process of r used just this file and, on the candidate,
// ran the statements on it through the Blood library. The fallback must never
// reach that library.
func (r release) only(t *testing.T, what string, path string, pid int, file string, statements ...string) {
	t.Helper()
	all := readTrace(t, path)
	if !r.blood {
		if len(all) != 0 {
			t.Errorf("%s: the %s reached the Blood library: %v", what, r.name, all)
		}
		return
	}
	if pid == 0 { // a command, which has the trace to itself
		if len(all) != 1 {
			t.Fatalf("%s: %d processes of the %s reached the Blood library, want one", what, len(all), r.name)
		}
		for pid = range all {
		}
	}
	if len(all[pid]) == 0 {
		t.Fatalf("%s: the %s never reached the Blood library", what, r.name)
	}
	if files := slices.Collect(maps.Keys(all[pid])); !slices.Equal(files, []string{file}) {
		t.Errorf("%s: opened %q, want only %s", what, files, file)
	}
	for _, statement := range statements {
		if !strings.Contains(all[pid][file], statement) {
			t.Errorf("%s: no %q on %s in the Blood library:\n%s", what, statement, file, all[pid][file])
		}
	}
}

// copySite copies the databases of w while nothing has them open, with a WAL
// that a killed process left. Reading the original would recover it before the
// next release can.
func copySite(t *testing.T, w *harness.Workdir) *harness.Workdir {
	t.Helper()
	c := harness.NewWorkdir(t)
	must(t, os.Mkdir(c.Path("data"), 0o700))
	for _, name := range []string{"config.yaml", "data/journal.db", "data/journal.db-wal", "data/market.db", "data/market.db-wal"} {
		raw, err := os.ReadFile(w.Path(name))
		if errors.Is(err, fs.ErrNotExist) && (strings.HasSuffix(name, "-wal") || name == "data/market.db") {
			continue
		}
		must(t, err)
		must(t, os.WriteFile(c.Path(name), raw, 0o600))
	}
	return c
}

// rowsOf returns every row of a sound database by table.
func rowsOf(t *testing.T, path string) map[string][]string {
	t.Helper()
	db, err := sql.Open("sqlite", path+"?_busy_timeout=5000")
	must(t, err)
	defer db.Close()
	list := func(query string) (all []string) {
		rows, err := db.Query(query)
		must(t, err)
		defer rows.Close()
		for rows.Next() {
			var s string
			must(t, rows.Scan(&s))
			all = append(all, s)
		}
		must(t, rows.Err())
		return all
	}
	if got := list("PRAGMA integrity_check"); !slices.Equal(got, []string{"ok"}) {
		t.Fatalf("integrity_check of %s: %q", path, got)
	}
	if got := list(`SELECT "table" FROM pragma_foreign_key_check`); len(got) != 0 {
		t.Fatalf("foreign_key_check of %s: %q", path, got)
	}
	all := map[string][]string{}
	for _, table := range list(`SELECT name FROM sqlite_schema WHERE type = 'table' AND name NOT LIKE 'sqlite_%'`) {
		text := harness.PersonalRowSnapshot(t, db, []string{table})
		if _, text, _ = strings.Cut(text, "\n"); text != "" {
			all[table] = strings.Split(strings.TrimSuffix(text, "\n"), "\n")
		}
	}
	return all
}

// shift is what one release did with the site while it ran.
type shift struct {
	offers []string
	key    string // of its recommendation request
	answer string
}

// Production today is the fallback. The candidate takes over its files, and
// each takes over from the other, once after a kill. The Browser session and the
// Plugin's credential of the first shift last through all of them. Every write
// that a release acknowledged must be there for the next, and nothing else than
// the selected driver may touch either file.
func TestReleasesTakeOverFromEachOther(t *testing.T) {
	fallback, candidate := releases(t)
	preload(t, rehearsalSetting(t, "REHEARSAL_TRACER"))
	w := seedRecommendationsWorkdir(t)
	fw := harness.NewFakeWiki(t, "testdata/wiki")
	addr := harness.FreeLoopbackAddr(t)

	shifts := []struct {
		release
		kill bool
	}{{fallback, false}, {candidate, false}, {fallback, false}, {candidate, true}, {fallback, true}, {candidate, false}}
	var (
		browser *http.Client
		plugin  string
		past    []shift
		before  map[string][]string
	)
	windows := map[int64]string{}
	for i, s := range shifts {
		s.use(t)
		what := func(step string) string { return fmt.Sprintf("shift %d, %s, %s", i+1, s.name, step) }
		// Five minutes a shift, so that each has a new window to collect.
		now := marketFixtureNow - 300*float64(len(shifts)-1-i)

		// The market file on the command line. The window has the rows of the
		// Wiki's answer.
		file := traceTo(t)
		w.MustRun(t, fw.BaseURL(), now, "collect")
		s.only(t, what("flip collect"), file, 0, "market.db", "INSERT OR REPLACE INTO five_minute")
		latest := int64(now)/300*300 - 300
		windows[latest] = wikiWindow(t, latest)

		served := traceTo(t)
		web := w.StartWebAt(t, addr, map[string]string{"FLIP_API_BASE": fw.BaseURL(), "FLIP_NOW": strconv.FormatFloat(now, 'f', -1, 64)})
		if browser == nil {
			browser = loginFollowing(t, web, recEmailA)
			plugin = issuePluginBearerFrom(t, web, browser, pluginBearerRequest{email: recEmailA})
		}
		resp, err := browser.Get(web.BaseURL + "/login")
		must(t, err)
		page := readAndClose(t, resp)
		index, err := os.ReadFile(filepath.Join(s.dir, "web", "dist", "index.html"))
		must(t, err)
		if resp.StatusCode != http.StatusOK || page != string(index) {
			t.Errorf("%s: /login = %d, not the packaged page", what("the website"), resp.StatusCode)
		}

		// What the shifts before stored is served again.
		var want []string
		for n, p := range past {
			want = append(want, p.offers...)
			status, raw, _ := recommendationsCall{client: browser, baseURL: web.BaseURL, body: decisionBodyA, key: p.key}.send(t)
			if status != http.StatusOK || raw != p.answer {
				t.Errorf("%s = %d %s, want %s", what(fmt.Sprintf("the answer of shift %d", n+1)), status, raw, p.answer)
			}
		}
		if got := offerIDs(t, web, browser); !slices.Equal(got, want) {
			t.Fatalf("%s: %q, want %q", what("the Offers so far"), got, want)
		}

		// New work, through the Plugin, the Browser and the scorer.
		var this shift
		for n := range 3 {
			id := fmt.Sprintf("%08d-0000-4000-8000-%012d", i+1, n)
			this.offers = append(this.offers, id)
			mustUploadParents(t, web, plugin, e2eParent(id, "BUYING", int64(10*(i+1)+n)))
		}
		// The same Offer moves on under every release.
		mustUploadParents(t, web, plugin, e2eParent("00000001-0000-4000-8000-000000000000", "BUYING", int64(20+10*i)))
		waitForSnapshot(t, browser, web.BaseURL, decisionBodyA)
		this.key = newIdempotencyKey(t)
		status, raw, _ := recommendationsCall{client: browser, baseURL: web.BaseURL, body: decisionBodyA, key: this.key}.send(t)
		advice := decodeRecommendation(t, status, raw)
		if this.answer = raw; len(advice.Items) == 0 {
			t.Fatalf("%s: %s", what("no advice"), raw)
		}
		f := &decisionsFixture{w: w, proc: web, a: browser}
		status, raw, _ = postDecisionBrowser(t, f, browser, decisionPayload(fmt.Sprintf("shift-%d", i+1), advice.RecommendationID, advice.Items[0], "skip"), "")
		wantRecordedE2E(t, status, raw, true)
		past = append(past, this)

		// An operator's command beside the running server.
		file = traceTo(t)
		w.MustRun(t, "", now, "accounts", "administer", "revoke", "--journal", w.JournalPath(), "--user", recUserD, "--reason", "rehearsal",
			"--confirm", recUserD, "--event-id", fmt.Sprintf("e0000000-0000-4000-8000-%012d", i+1))
		s.only(t, what("flip accounts administer"), file, 0, "journal.db", "INSERT INTO security_events")

		stopWith := syscall.SIGTERM
		if s.kill {
			stopWith = syscall.SIGKILL
		}
		must(t, web.Signal(stopWith))
		must(t, web.Scorer.Signal(stopWith))
		for name, p := range map[string]interface {
			Exited() <-chan struct{}
			ExitErr() error
			Output() string
		}{"flip web": web, "flip scorer": web.Scorer} {
			select {
			case <-p.Exited():
			case <-time.After(60 * time.Second): // TimeoutStopSec of flip-web.service
				t.Fatalf("%s did not stop:\n%s", what(name), p.Output())
			}
			if err := p.ExitErr(); (err != nil) != s.kill {
				t.Errorf("%s ended with %v:\n%s", what(name), err, p.Output())
			}
		}
		s.only(t, what("flip web"), served, web.PID(), "journal.db", "INSERT INTO recommendations", "INSERT INTO ge_offers", "INSERT INTO decisions")
		s.only(t, what("flip scorer"), served, web.Scorer.PID(), "market.db", "FROM five_minute")
		if s.kill {
			if info, err := os.Stat(w.JournalPath() + "-wal"); err != nil || info.Size() == 0 {
				t.Fatalf("%s: the kill left no WAL to recover: %v", s.name, err)
			}
		}

		// The next release opens what this one left, so only copies are read.
		// Both releases must say the same about them.
		var reports [2]string
		for n, r := range []release{fallback, candidate} {
			c := copySite(t, w)
			r.use(t)
			file := traceTo(t)
			reports[n] = c.MustRun(t, "", now, "accounts", "list", "--json").Stdout
			r.only(t, what("flip accounts list of the "+r.name), file, 0, "journal.db", "FROM users")
			file = traceTo(t)
			reports[n] += c.MustRun(t, "", now, "collect", "--status", "--json").Stdout
			r.only(t, what("flip collect --status of the "+r.name), file, 0, "market.db", "FROM five_minute")
			out := c.MustRun(t, "", now, "data-summary", "--json", "--market-db", c.DBPath(), "--journal-db", c.JournalPath(), "--user", recUserA).Stdout
			summary, parts := decodeJSON[summaryOutJSON](t, []byte(out)), decodeJSON[map[string]any](t, []byte(out))
			if got := summary.Journal; got.Offers.Total != 3*(i+1) || got.Decisions.Total != i+1 {
				t.Errorf("%s: %d Offers and %d Decisions, want %d and %d", what("flip data-summary of the "+r.name), got.Offers.Total, got.Decisions.Total, 3*(i+1), i+1)
			}
			// Its paths differ, and the checksums depend on the layout of the pages.
			delete(parts, "inputs")
			reports[n] += fmt.Sprint(parts)
		}
		if reports[0] != reports[1] {
			t.Errorf("%s: the fallback says\n%s\nand the candidate\n%s", what("the files"), reports[0], reports[1])
		}

		c := copySite(t, w)
		after := rowsOf(t, c.JournalPath())
		for _, table := range []string{"recommendations", "suggestions", "decisions", "security_events"} {
			if len(after[table]) <= len(before[table]) {
				t.Errorf("%s: %d rows in %s after %d", what("new rows"), len(after[table]), table, len(before[table]))
			}
			for _, row := range before[table] {
				if !slices.Contains(after[table], row) {
					t.Errorf("%s: lost from %s: %s", what("kept rows"), table, row)
				}
			}
		}
		before = after
		db := harness.OpenJournalDBAsIs(t, c.JournalPath())
		var filled int
		must(t, db.QueryRow("SELECT qty_filled FROM ge_offers WHERE uuid = '00000001-0000-4000-8000-000000000000'").Scan(&filled))
		if filled != 20+10*i {
			t.Errorf("%s: %d of the shared Offer filled, want %d", what("the ledger"), filled, 20+10*i)
		}
		market := harness.OpenJournalDBAsIs(t, c.DBPath())
		for ts, want := range windows {
			if got := storedWindow(t, market, ts); got != want {
				t.Errorf("%s: window %d holds\n%s\nwant\n%s", what("the market"), ts, got, want)
			}
		}
	}
	if len(windows) != len(shifts) {
		t.Fatalf("%d windows for %d shifts", len(windows), len(shifts))
	}
}

func offerIDs(t *testing.T, web *harness.WebProcess, browser *http.Client) (ids []string) {
	t.Helper()
	for _, o := range browserLedger(t, web, browser) {
		ids = append(ids, fmt.Sprint(o["uuid"]))
	}
	slices.Sort(ids)
	return ids
}

// wikiWindow is a five-minute answer of the fake Wiki in the form of
// storedWindow.
func wikiWindow(t *testing.T, ts int64) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "wiki", "5m", fmt.Sprint(ts)+".json"))
	must(t, err)
	var answer struct {
		Data map[string]struct {
			High *int64 `json:"avgHighPrice"`
			Low  *int64 `json:"avgLowPrice"`
			Sold int64  `json:"highPriceVolume"`
			Buys int64  `json:"lowPriceVolume"`
		}
	}
	must(t, json.Unmarshal(raw, &answer))
	if len(answer.Data) == 0 {
		t.Fatalf("no items at %d", ts)
	}
	price := func(p *int64) string {
		if p == nil {
			return "NULL"
		}
		return fmt.Sprint(*p)
	}
	var lines []string
	for item, v := range answer.Data {
		lines = append(lines, fmt.Sprintf("%s|%s|%s|%d|%d", item, price(v.High), price(v.Low), v.Sold, v.Buys))
	}
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

func storedWindow(t *testing.T, db *sql.DB, ts int64) string {
	t.Helper()
	rows, err := db.Query(`SELECT item_id||'|'||quote(avg_high_price)||'|'||quote(avg_low_price)||'|'||high_price_volume||'|'||low_price_volume
		FROM five_minute WHERE ts = ?`, ts)
	must(t, err)
	defer rows.Close()
	var lines []string
	for rows.Next() {
		var line string
		must(t, rows.Scan(&line))
		lines = append(lines, line)
	}
	must(t, rows.Err())
	slices.Sort(lines)
	return strings.Join(lines, "\n")
}

// A candidate whose library is missing or damaged must not start in any role,
// nor touch the files. It must not run on another driver.
func TestTheCandidateFailsClosedWithoutItsLibrary(t *testing.T) {
	_, candidate := releases(t)
	broken := release{"candidate", t.TempDir(), true}
	must(t, os.CopyFS(broken.dir, os.DirFS(candidate.dir)))
	libraries, err := filepath.Glob(filepath.Join(broken.dir, "lib", "libbsqlite_v1.*"))
	must(t, err)
	if len(libraries) != 1 {
		t.Fatalf("the release has the libraries %q", libraries)
	}
	library := libraries[0]
	image, err := os.ReadFile(library)
	must(t, err)
	must(t, os.Chmod(filepath.Dir(library), 0o700))

	w := seedRecommendationsWorkdir(t)
	w.SeedMarket(t, []harness.FiveMinuteRow{{TS: 1787270400, ItemID: 561}})
	contents := func(w *harness.Workdir) map[string]string {
		t.Helper()
		found := map[string]string{}
		must(t, filepath.WalkDir(w.Dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			raw, err := os.ReadFile(path)
			found[path] = string(raw)
			return err
		}))
		return found
	}
	broken.use(t)
	addr := harness.FreeLoopbackAddr(t)
	for _, tc := range []struct {
		name string
		do   func() error
	}{
		{"missing", func() error { return os.Remove(library) }},
		{"damaged", func() error { return os.WriteFile(library, append(make([]byte, 64), image[64:]...), 0o700) }},
	} {
		must(t, tc.do())
		empty := harness.NewWorkdir(t)
		empty.WriteConfig(t, harness.Config{})
		for _, site := range []*harness.Workdir{w, empty} {
			env := harness.ValidWebEnv(t, site.Dir, addr)
			before := contents(site)
			for _, args := range [][]string{{"web"}, {"scorer"}, {"accounts", "list"}, {"collect", "--status"}} {
				r := site.RunRawEnv(t, env, "", marketFixtureNow, args...)
				if r.ExitCode == 0 || !strings.Contains(r.Stderr, "libbsqlite_v1") {
					t.Errorf("%s library: flip %q exited %d: %s", tc.name, args, r.ExitCode, r.Stderr)
				}
			}
			if after := contents(site); !maps.Equal(before, after) {
				t.Errorf("%s library: the files changed from %q to %q", tc.name, slices.Sorted(maps.Keys(before)), slices.Sorted(maps.Keys(after)))
			}
		}
	}
	// With it back the same copy serves the same files, so nothing else was
	// missing.
	must(t, os.Remove(library)) // macOS keeps the signature of a file it has mapped
	must(t, os.WriteFile(library, image, 0o700))
	loginFollowing(t, w.StartWebAt(t, addr, nil), recEmailA)
}

// flip web upgrades an older journal when it starts. A release that is killed on
// the way, before or after the commit, leaves a journal that either release
// finishes, and the backup of the old one.
func TestAnInterruptedUpgradeIsFinishedByEitherRelease(t *testing.T) {
	fallback, candidate := releases(t)
	current := userVersion(t, harness.OpenJournalDB(t, filepath.Join(t.TempDir(), "journal.db")))
	old := current - 1

	start := harness.NewWorkdir(t)
	start.WriteConfig(t, harness.Config{})
	db := harness.OpenJournalDBAtVersion(t, start.JournalPath(), old)
	harness.SeedUsersRows(t, db, []harness.User{
		{UserID: recUserA, Email: recEmailA, DisplayName: "A", Status: "active", Role: "user", CreatedAtMs: 1_700_000_000_000, UpdatedAtMs: 1_700_000_000_000},
		{UserID: recUserB, Email: recEmailB, DisplayName: "B", Status: "active", Role: "user", CreatedAtMs: 1_700_000_000_000, UpdatedAtMs: 1_700_000_000_000},
	})
	for _, user := range []string{recUserA, recUserB} {
		_, err := db.Exec(`INSERT INTO password_credentials (user_id, password_hash, changed_at_ms) VALUES (?, ?, 1700000000000)`, user, loginFixtureHash)
		must(t, err)
		harness.SeedCharacterRows(t, db, user)
		_, err = db.Exec(`INSERT INTO ge_offers (user_id, character_id, uuid, item_id, item_name, is_buy, price, qty_filled, qty_total, state, imported_at_ms)
			VALUES (?, ?, 'before', 561, 'Nature rune', 1, 100, 7, 100, 'BUYING', 0)`, user, harness.CharacterOf(user))
		must(t, err)
	}
	must(t, db.Close())
	original := rowsOf(t, copySite(t, start).JournalPath())

	// serve starts flip web on w, which finishes the upgrade, and stops it.
	serve := func(r release, w *harness.Workdir) map[string][]string {
		t.Helper()
		r.use(t)
		web := w.StartWebAloneAt(t, harness.FreeLoopbackAddr(t), nil)
		must(t, web.Signal(syscall.SIGTERM))
		<-web.Exited()
		if err := web.ExitErr(); err != nil {
			t.Fatalf("the %s ended with %v:\n%s", r.name, err, web.Output())
		}
		return rowsOf(t, w.JournalPath())
	}
	want := serve(fallback, copySite(t, start))
	if len(want["users"]) != 2 || len(want["ge_offers"]) != 2 {
		t.Fatalf("an undisturbed upgrade leaves %v", want)
	}

	// The system calls of the static fallback on Linux cannot be reached.
	interrupted := []release{candidate}
	if runtime.GOOS == "darwin" {
		interrupted = append(interrupted, fallback)
	}
	for _, first := range interrupted {
		for _, tc := range []struct {
			fault   string
			serves  bool // flip web is stopped, and the fault is in the checkpoint
			version int
		}{
			{"write wal 1 kill", false, old},     // nothing of the transaction is in the file
			{"sync wal 2 kill", false, current},  // the first is of the header, this one of the commit
			{"write main 1 kill", true, current}, // a part of the upgrade is copied into the main file
		} {
			t.Run(first.name+" at "+tc.fault, func(t *testing.T) {
				w := copySite(t, start)
				t.Run("kill", func(t *testing.T) { interrupt(t, first, w, tc.fault, tc.serves) })
				if got := userVersion(t, harness.OpenJournalDBAsIs(t, copySite(t, w).JournalPath())); got != tc.version {
					t.Errorf("the kill left version %d, want %d", got, tc.version)
				}
				backups, err := filepath.Glob(w.JournalPath() + fmt.Sprintf(".v%d-pre-v%d-*", old, current))
				must(t, err)
				if len(backups) != 1 {
					t.Fatalf("backups of the old journal: %q", backups)
				}
				if got := rowsOf(t, backups[0]); !maps.EqualFunc(got, original, slices.Equal) {
					t.Errorf("the backup holds %v, want %v", got, original)
				}
				for _, next := range []release{fallback, candidate} {
					c := copySite(t, w)
					if got := serve(next, c); !maps.EqualFunc(got, want, slices.Equal) {
						t.Errorf("finished by the %s, the journal holds %v, want %v", next.name, got, want)
					}
					if got := userVersion(t, harness.OpenJournalDBAsIs(t, c.JournalPath())); got != current {
						t.Errorf("the %s left version %d, want %d", next.name, got, current)
					}
					// People can use it again.
					web := c.StartWebAloneAt(t, harness.FreeLoopbackAddr(t), nil)
					if ledger := offerIDs(t, web, loginFollowing(t, web, recEmailB)); !slices.Equal(ledger, []string{"before"}) {
						t.Errorf("after the %s, the ledger has %q", next.name, ledger)
					}
					web.Stop()
				}
			})
		}
	}
}

// interrupt runs flip web on w until the fault kills it, on its way up or, if it
// serves by then, once it is told to stop.
func interrupt(t *testing.T, r release, w *harness.Workdir, fault string, serves bool) {
	t.Helper()
	database, err := filepath.EvalSymlinks(w.JournalPath()) // as the injector sees it
	must(t, err)
	control := filepath.Join(t.TempDir(), "fault")
	must(t, os.WriteFile(control, []byte("1 "+fault), 0o600))
	r.use(t)
	preload(t, rehearsalSetting(t, "REHEARSAL_INJECTOR"))
	t.Setenv("V2_DATABASE", database)
	t.Setenv("V2_LOG", control+".log")
	t.Setenv("V2_FAULT", control)

	addr := harness.FreeLoopbackAddr(t)
	if serves {
		web := w.StartWebAloneAt(t, addr, nil)
		must(t, web.Signal(syscall.SIGTERM))
		select {
		case <-web.Exited():
		case <-time.After(time.Minute):
			t.Fatalf("flip web did not stop:\n%s", web.Output())
		}
		err = web.ExitErr()
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		argv := append(strings.Fields(os.Getenv("FLIP_BIN")), "web")
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir, cmd.Env = w.Dir, w.Env("", 0)
		for name, value := range harness.ValidWebEnv(t, w.Dir, addr) {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
		err = cmd.Run()
		must(t, ctx.Err())
	}
	if err == nil || err.Error() != "signal: killed" {
		t.Fatalf("flip web ended with %v, want a kill", err)
	}
	if fired, err := os.ReadFile(control + ".fired"); err != nil || strings.TrimSpace(string(fired)) != "1" {
		t.Fatalf("the fault did not happen: %q, %v", fired, err)
	}
}

// The two archives differ in the driver alone.
func TestTheReleasesDifferOnlyInTheDriver(t *testing.T) {
	fallback, candidate := releases(t)
	files := func(r release) map[string][]byte {
		t.Helper()
		found := map[string][]byte{}
		must(t, filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			name, err := filepath.Rel(r.dir, path)
			must(t, err)
			found[filepath.ToSlash(name)], err = os.ReadFile(path)
			return err
		}))
		return found
	}
	a, b := files(fallback), files(candidate)
	var differ []string
	for name := range a {
		if !bytes.Equal(a[name], b[name]) {
			differ = append(differ, name)
		}
	}
	for name := range b {
		if _, ok := a[name]; !ok {
			differ = append(differ, name)
		}
	}
	slices.Sort(differ)
	library := "lib/libbsqlite_v1.so"
	if runtime.GOOS == "darwin" {
		library = "lib/libbsqlite_v1.dylib"
	}
	if want := []string{"BUILD", "SHA256SUMS", "bin/flip", "bin/flip.NOTICES", "lib/NOTICES", library}; !slices.Equal(differ, want) {
		t.Errorf("the releases differ in %q, want %q", differ, want)
	}
	for r, driver := range map[*release]string{&fallback: "sqlite modernc\n", &candidate: "sqlite blood\n"} {
		if got := files(*r)["BUILD"]; !bytes.HasPrefix(got, []byte(driver)) {
			t.Errorf("the %s says %q, want %q", r.name, got, driver)
		}
	}
	for _, name := range []string{"bin/flip-score", "web/dist/index.html", "deploy/Caddyfile", "deploy/validate-caddy.sh"} {
		if len(a[name]) == 0 {
			t.Errorf("the releases have no %s", name)
		}
	}
	shipped, err := os.ReadFile(filepath.Join("..", "deploy", "Caddyfile"))
	must(t, err)
	if !bytes.Equal(a["deploy/Caddyfile"], shipped) {
		t.Error("the packaged Caddyfile is not the one that the Caddy tests run")
	}
}
