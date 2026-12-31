//go:build bloodsqlite

// Package v3 backs up, restores, erases and exports the same journals with the
// reference and the Blood build and requires the same files, reports and
// refusals. V3.sh builds both and names them in the environment.
package v3

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"filippo.io/age"

	"github.com/zachjustice/quality-flipping-algorithm/internal/billing/stripefake"
	"github.com/zachjustice/quality-flipping-algorithm/internal/deletionledger"
	"github.com/zachjustice/quality-flipping-algorithm/internal/journalbackup"
	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

const (
	alice = "a11ce000-0000-4000-8000-000000000001"
	bob   = "b0b00000-0000-4000-8000-000000000002"
	carol = "ca401000-0000-4000-8000-000000000003"

	now         = 1_800_000_000_000 // of every flip
	journalOpen = "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000"
	plainOpen   = "?_busy_timeout=5000"
	patience    = 2 * time.Minute // for one process
)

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
		t.Fatalf("%s is not set. Run tools/blood-sqlite/checks/V3.sh", name)
	}
	return v
}

// build is a directory with one driver's flip and probe.
type build struct{ name, dir string }

func builds(t *testing.T) [2]build {
	t.Helper()
	return [2]build{{"reference", setting(t, "V3_REFERENCE")}, {"candidate", setting(t, "V3_CANDIDATE")}}
}

// pairs calls test with each build in each of two roles.
func pairs(t *testing.T, test func(t *testing.T, one, other build)) {
	for _, one := range builds(t) {
		for _, other := range builds(t) {
			t.Run(one.name+" and "+other.name, func(t *testing.T) { t.Parallel(); test(t, one, other) })
		}
	}
}

func (b build) probe(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, filepath.Join(b.dir, "probe"), args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		err = fmt.Errorf("%s probe %q: %w\n%s", b.name, args, err, &stderr)
	}
	return string(out), err
}

// dump returns what both builds read from a file.
func dump(t *testing.T, path string) string {
	t.Helper()
	var read [2]string
	for i, b := range builds(t) {
		out, err := b.probe("dump", path)
		must(t, err)
		read[i] = out
	}
	same(t, path+" read by the candidate", read[1], read[0])
	return read[0]
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got == want {
		return
	}
	g, w := strings.Split(got, "\n"), strings.Split(want, "\n")
	for i := range min(len(g), len(w)) {
		if g[i] != w[i] {
			t.Fatalf("%s: line %d is\n%s\nwant\n%s", what, i+1, g[i], w[i])
		}
	}
	t.Fatalf("%s: %d lines, want %d", what, len(g), len(w))
}

// content is a dump without what VACUUM changes, the journal mode and the order
// of the schema.
func content(dump string) string {
	before, rest, _ := strings.Cut(dump, "# journal_mode\n")
	_, rest, _ = strings.Cut(rest, "\n# ")
	head, rest, _ := strings.Cut(rest, "# schema\n")
	schema, rest, _ := strings.Cut(rest, "\n# ")
	lines := strings.Split(schema, "\n")
	slices.Sort(lines)
	return before + head + strings.Join(lines, "\n") + rest
}

// rows splits a dump into the sorted rows of each table.
func rows(dump string) map[string][]string {
	all := map[string][]string{}
	for section := range strings.SplitSeq("\n"+dump, "\n# ") {
		title, text, _ := strings.Cut(section, "\n")
		if table, ok := strings.CutPrefix(title, "rows of "); ok {
			all[table] = strings.Split(strings.Trim(text, "\n"), "\n")
			if text == "" || all[table][0] == "" {
				all[table] = nil
			}
			slices.Sort(all[table])
		}
	}
	return all
}

// edit runs statements on a closed journal. Foreign keys are off.
func edit(t *testing.T, path string, statements ...string) {
	t.Helper()
	db, err := sql.Open(sqlitedriver.Name, path+plainOpen)
	must(t, err)
	for _, s := range statements {
		_, execErr := db.Exec(s)
		err = errors.Join(err, execErr)
	}
	must(t, errors.Join(err, db.Close()))
}

// list returns the rows of a query, their values separated by "|".
func list(t *testing.T, path, query string) (all []string) {
	t.Helper()
	db, err := sql.Open(sqlitedriver.Name, path+plainOpen)
	must(t, err)
	defer db.Close()
	found, err := db.Query(query)
	must(t, err)
	defer found.Close()
	columns, err := found.Columns()
	must(t, err)
	for found.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		must(t, found.Scan(targets...))
		text := make([]string, len(values))
		for i, v := range values {
			text[i] = fmt.Sprint(v)
		}
		all = append(all, strings.Join(text, "|"))
	}
	must(t, found.Err())
	return all
}

func want(t *testing.T, path, query string, rows ...string) {
	t.Helper()
	if got := list(t, path, query); !slices.Equal(got, rows) {
		t.Errorf("%s\n got  %s\n want %s", query, strings.Join(got, "\n      "), strings.Join(rows, "\n      "))
	}
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	must(t, err)
	return b
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	must(t, err)
	var all []string
	for _, e := range entries {
		all = append(all, e.Name())
	}
	return all
}

func glob(t *testing.T, pattern string) []string {
	t.Helper()
	found, err := filepath.Glob(pattern)
	must(t, err)
	return found
}

// private requires that only the owner can read a file.
func private(t *testing.T, paths ...string) {
	t.Helper()
	for _, path := range paths {
		info, err := os.Stat(path)
		must(t, err)
		if info.Mode() != 0o600 {
			t.Errorf("%s has mode %v", path, info.Mode())
		}
	}
}

// site is one disposable installation. Any build can run it.
type site struct {
	dir, journal string
	identity     *age.X25519Identity
	stripe       string // the fake's URL, or empty
}

func newSite(t *testing.T, journal []byte) site {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	must(t, err)
	s := site{dir: dir, journal: filepath.Join(dir, "state", "journal.db")}
	for _, name := range []string{"state", "tmp", "out"} {
		must(t, os.Mkdir(filepath.Join(dir, name), 0o700))
	}
	s.identity, err = age.GenerateX25519Identity()
	must(t, err)
	for name, text := range map[string]string{
		"config.yaml": "journal_path: state/journal.db\n", "recipients.txt": s.identity.Recipient().String() + "\n",
		"identity.txt": s.identity.String() + "\n", "state/journal.db": string(journal),
	} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600))
	}
	ledger, err := deletionledger.Open(filepath.Join(dir, "ledger.json"), s.journal)
	must(t, err)
	must(t, ledger.Initialize())
	return s
}

func (s site) path(name string) string { return filepath.Join(s.dir, name) }

func (s site) command(ctx context.Context, b build, args ...string) (*exec.Cmd, *bytes.Buffer) {
	cmd, out := exec.CommandContext(ctx, filepath.Join(b.dir, "flip"), args...), new(bytes.Buffer)
	cmd.Dir, cmd.Stdout, cmd.Stderr = s.dir, out, out
	cmd.Env = []string{"HOME=" + s.dir, "PATH=" + os.Getenv("PATH"), "TMPDIR=" + s.path("tmp"), fmt.Sprintf("FLIP_NOW=%d", now/1000)}
	if s.stripe != "" {
		cmd.Env = append(cmd.Env, "FLIP_WEB_ORIGIN=https://127.0.0.1", "FLIP_STRIPE_API_BASE="+s.stripe, "FLIP_STRIPE_SECRET_KEY=sk_test_v3",
			"FLIP_STRIPE_WEBHOOK_SECRET=whsec_v3", "FLIP_STRIPE_PRODUCT_ID=prod_v3", "FLIP_STRIPE_PRICE_MONTHLY=price_m", "FLIP_STRIPE_PRICE_ANNUAL=price_a")
	}
	return cmd, out
}

// What differs between two runs of one build, and how each driver marks SQLite's
// own messages. Blood reads the file when it connects, one call before the
// reference, and what is no database is then reported with its path.
var (
	artifact = regexp.MustCompile(`\S*/flip-journal-\S+\.age: \d+ bytes`)
	random   = regexp.MustCompile(`\.(restore-check|research-export|journal-snapshot)-\d+`)
	upgraded = regexp.MustCompile(`(-pre-v\d+)-\d{8}T\d{6}Z`)
	mark     = regexp.MustCompile(`\bsqlite: |\bconstraint failed: | \(SQLITE_[A-Z_]+\)|journal: inspect \S+: `)
)

// flip runs a command to its end and returns what it said, without what
// differs between two sites. Nothing may stay in the temporary directory.
func (s site) flip(t *testing.T, b build, args ...string) (string, bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), patience)
	defer cancel()
	cmd, out := s.command(ctx, b, args...)
	err := cmd.Run()
	if exit := new(exec.ExitError); err != nil && (!errors.As(err, &exit) || exit.ExitCode() != 1) {
		t.Fatalf("%s flip %q: %v\n%s", b.name, args, err, out)
	}
	if left := names(t, s.path("tmp")); len(left) != 0 {
		t.Errorf("%s flip %q left %q in the temporary directory", b.name, args, left)
	}
	said := artifact.ReplaceAllString(out.String(), "ARTIFACT")
	said = upgraded.ReplaceAllString(random.ReplaceAllString(said, ".$1-N"), "$1-TIME")
	return strings.ReplaceAll(mark.ReplaceAllString(said, ""), s.dir, "SITE"), err == nil
}

func (s site) succeeds(t *testing.T, b build, args ...string) string {
	t.Helper()
	out, ok := s.flip(t, b, args...)
	if !ok {
		t.Fatalf("%s flip %q failed: %s", b.name, args, out)
	}
	return out
}

func backupArgs(out string) []string {
	return []string{"journal", "backup", "--recipients", "recipients.txt", "--ledger", "ledger.json", "--out", out}
}

func deleteArgs(user string) []string {
	return []string{"accounts", "delete", "--user", user, "--confirm", user, "--ledger", "ledger.json"}
}

// backup writes an artifact into a directory of its own and returns its path
// and the report.
func (s site) backup(t *testing.T, b build, name string) (string, string) {
	t.Helper()
	must(t, os.Mkdir(s.path(name), 0o700))
	out := s.succeeds(t, b, backupArgs(name)...)
	return s.only(t, name), out
}

// only returns the one file in a directory.
func (s site) only(t *testing.T, dir string) string {
	t.Helper()
	files := names(t, s.path(dir))
	if len(files) != 1 {
		t.Fatalf("%s holds %q, want one file", dir, files)
	}
	return filepath.Join(s.path(dir), files[0])
}

// decrypted returns the journal and the receipts of an artifact.
func (s site) decrypted(t *testing.T, path string) (string, journalbackup.Contents) {
	t.Helper()
	private(t, path)
	in, err := os.Open(path)
	must(t, err)
	defer in.Close()
	name := filepath.Join(t.TempDir(), "journal.db")
	out, err := os.Create(name)
	must(t, err)
	contents, err := journalbackup.Read(t.Context(), in, []age.Identity{s.identity}, out)
	must(t, errors.Join(err, out.Close()))
	return name, contents
}

// wrap encrypts a journal as it is, sound or not.
func (s site) wrap(t *testing.T, journal string, version int, receipts ...deletionledger.Receipt) string {
	t.Helper()
	f, err := os.Open(journal)
	must(t, err)
	defer f.Close()
	a, err := journalbackup.Write(t.Context(), t.TempDir(), journalbackup.Manifest{SchemaVersion: version, SnapshotAtMs: now}, receipts, f, []age.Recipient{s.identity.Recipient()})
	must(t, err)
	return a.Path
}

// customer starts a fake Stripe that knows one Customer of alice, created
// after the backups.
func customer(t *testing.T) (origin, id string) {
	t.Helper()
	fake := stripefake.New(stripefake.Options{SecretKey: "sk_test_v3"})
	server := httptest.NewServer(fake.Handler())
	t.Cleanup(server.Close)
	req := httptest.NewRequest("POST", "/v1/customers", strings.NewReader(url.Values{"metadata[flip_account]": {alice}}.Encode()))
	req.Header.Set("Authorization", "Bearer sk_test_v3")
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	answer := httptest.NewRecorder()
	fake.Handler().ServeHTTP(answer, req)
	var created struct{ ID string }
	must(t, json.Unmarshal(answer.Body.Bytes(), &created))
	if created.ID == "" {
		t.Fatalf("no Customer: %s", answer.Body)
	}
	return server.URL, created.ID
}

// fixture is the journal of alice, bob and what belongs to neither. Every table
// has rows, so that nothing passes for lack of data.
func fixture(t *testing.T) []byte {
	t.Helper()
	path := filepath.Join(t.TempDir(), "journal.db")
	run := func(args ...string) {
		t.Helper()
		_, err := builds(t)[0].probe(args...)
		must(t, err)
	}
	run("create", path)
	script := filepath.Join(t.TempDir(), "script.sql")
	account := string(read(t, filepath.Join("testdata", "account.sql")))
	for _, text := range []string{
		strings.NewReplacer("{id}", alice, "{name}", "alice", "{n}", "1").Replace(account),
		strings.NewReplacer("{id}", bob, "{name}", "bob", "{n}", "2").Replace(account),
		strings.NewReplacer("{alice}", alice, "{bob}", bob).Replace(string(read(t, filepath.Join("testdata", "shared.sql")))),
	} {
		must(t, os.WriteFile(script, []byte(text), 0o600))
		run("sql", script, path, journalOpen)
	}
	if left := names(t, filepath.Dir(path)); len(left) != 1 {
		t.Fatalf("the fixture is not one file: %q", left)
	}
	d := dump(t, path)
	for table, found := range rows(d) {
		if len(found) == 0 && table != "sqlite_stat1" && table != "sqlite_stat4" {
			t.Errorf("the fixture has no row in %s", table)
		}
	}
	if len(rows(d)) < 35 || !strings.Contains(d, "# integrity_check\n[\"ok\"]\n") || !strings.Contains(d, "# foreign_key_check\n\n") {
		t.Fatalf("the fixture is not sound: tables %q", slices.Sorted(maps.Keys(rows(d))))
	}
	return read(t, path)
}

// process is a probe that answers each line it is sent.
type process struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Scanner
	stderr *bytes.Buffer
}

func (b build) start(t *testing.T, args ...string) *process {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	p := &process{cmd: exec.CommandContext(ctx, filepath.Join(b.dir, "probe"), args...), stderr: new(bytes.Buffer)}
	p.cmd.Stderr = p.stderr
	var err error
	p.in, err = p.cmd.StdinPipe()
	must(t, err)
	out, err := p.cmd.StdoutPipe()
	must(t, err)
	p.out = bufio.NewScanner(out)
	must(t, p.cmd.Start())
	t.Cleanup(func() { cancel(); _ = p.cmd.Wait() })
	p.read(t, "ready", new(any))
	return p
}

func (p *process) read(t *testing.T, what string, v any) {
	t.Helper()
	if !p.out.Scan() {
		_ = p.cmd.Wait()
		t.Fatalf("a probe stopped: %v\n%s", p.cmd.ProcessState, p.stderr)
	}
	text, ok := strings.CutPrefix(p.out.Text(), what+" ")
	if !ok {
		t.Fatalf("a probe said %s, want %s", p.out.Text(), what)
	}
	must(t, json.Unmarshal([]byte(text), v))
}

// do runs statements in a session. Each must succeed.
func (p *process) do(t *testing.T, statements ...string) (last []string) {
	t.Helper()
	for _, s := range statements {
		line, err := json.Marshal(s)
		must(t, err)
		_, err = p.in.Write(append(line, '\n'))
		must(t, err)
		var o struct {
			Rows    []string
			Code    int
			Message string
		}
		p.read(t, "answer", &o)
		if o.Code != 0 {
			t.Fatalf("%s: %d %s", s, o.Code, o.Message)
		}
		last = o.Rows
	}
	return last
}

func (p *process) quit(t *testing.T) {
	t.Helper()
	must(t, p.in.Close())
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("%v\n%s", err, p.stderr)
	}
}
