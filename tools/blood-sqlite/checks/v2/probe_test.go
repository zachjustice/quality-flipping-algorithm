//go:build bloodsqlite

// Package v2 kills, starves and fails processes of the reference and the Blood
// build on shared files and requires that no acknowledged write is lost. V2.sh
// builds the probes and the library that V2-fault.c describes, and names them
// in the environment.
package v2

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"
)

const (
	journalOpen = "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=5000"
	noWait      = "?_foreign_keys=on&_journal_mode=WAL&_busy_timeout=0"
	patience    = 2 * time.Minute // for a whole test

	// SQLite's codes
	busy         = 5
	busySnapshot = 517
	corrupt      = 11
	full         = 13
	ioRead       = 266
	ioWrite      = 778
	ioSync       = 1034
	ioTruncate   = 1546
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
		t.Fatalf("%s is not set. Run tools/blood-sqlite/checks/V2.sh", name)
	}
	return v
}

// build is one build of v1/probe.
type build struct{ name, path string }

func builds(t *testing.T) [2]build {
	t.Helper()
	return [2]build{{"reference", setting(t, "V2_REFERENCE")}, {"candidate", setting(t, "V2_CANDIDATE")}}
}

// injectable are the builds whose file calls V2-fault.c can reach. On Linux
// the reference makes its system calls without the C library.
func injectable(t *testing.T) []build {
	t.Helper()
	all := builds(t)
	if runtime.GOOS == "darwin" {
		return all[:]
	}
	return all[1:]
}

// pairs calls test with each build in each of two roles.
func pairs(t *testing.T, test func(t *testing.T, one, other build)) {
	for _, one := range builds(t) {
		for _, other := range builds(t) {
			t.Run(one.name+" and "+other.name, func(t *testing.T) { t.Parallel(); test(t, one, other) })
		}
	}
}

// run waits for a command that does not read stdin.
func (b build) run(env []string, args ...string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	cmd := exec.CommandContext(ctx, b.path, args...)
	cmd.Env = append(os.Environ(), env...)
	var out, errs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errs
	if err = cmd.Run(); err != nil {
		err = fmt.Errorf("%s %q: %w\n%s", b.name, args, err, &errs)
	}
	return out.String(), errs.String(), err
}

func (b build) dump(t *testing.T, path string) string {
	t.Helper()
	out, _, err := b.run(nil, "dump", path)
	must(t, err)
	return out
}

// process is a probe that answers each line it is sent.
type process struct {
	build
	cmd    *exec.Cmd
	in     io.WriteCloser
	out    *bufio.Scanner
	stderr *bytes.Buffer
}

func (b build) start(t *testing.T, env []string, args ...string) *process {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	cmd := exec.CommandContext(ctx, b.path, args...)
	cmd.Env = append(os.Environ(), env...)
	p := &process{build: b, cmd: cmd, stderr: new(bytes.Buffer)}
	cmd.Stderr = p.stderr
	var err error
	p.in, err = cmd.StdinPipe()
	must(t, err)
	out, err := cmd.StdoutPipe()
	must(t, err)
	p.out = bufio.NewScanner(out)
	p.out.Buffer(nil, 1<<20)
	must(t, cmd.Start())
	t.Cleanup(func() { cancel(); _ = cmd.Wait() })
	return p
}

// open starts a session and waits until it is connected.
func (b build) open(t *testing.T, env []string, dsn string) *process {
	t.Helper()
	p := b.start(t, env, "session", dsn)
	p.read(t, "ready", new(any))
	return p
}

func (p *process) send(t *testing.T, line string) {
	t.Helper()
	_, err := io.WriteString(p.in, line+"\n")
	must(t, err)
}

// next returns false once the process has ended.
func (p *process) next(what string, v any) (bool, error) {
	if !p.out.Scan() {
		return false, p.out.Err()
	}
	text, ok := strings.CutPrefix(p.out.Text(), what+" ")
	if !ok {
		return true, fmt.Errorf("the %s said %s, want %s", p.name, p.out.Text(), what)
	}
	return true, json.Unmarshal([]byte(text), v)
}

func (p *process) read(t *testing.T, what string, v any) {
	t.Helper()
	switch more, err := p.next(what, v); {
	case err != nil:
		t.Fatal(err)
	case !more:
		_ = p.cmd.Wait()
		t.Fatalf("the %s stopped: %v\n%s", p.name, p.cmd.ProcessState, p.stderr)
	}
}

// outcome is what a session answers.
type outcome struct {
	Rows []string
	Code int
}

func (p *process) ask(t *testing.T, sql string) {
	t.Helper()
	line, err := json.Marshal(sql)
	must(t, err)
	p.send(t, string(line))
}

func (p *process) answer(t *testing.T) (o outcome) {
	t.Helper()
	p.read(t, "answer", &o)
	return o
}

func (p *process) do(t *testing.T, sql string) outcome {
	t.Helper()
	p.ask(t, sql)
	return p.answer(t)
}

// want runs sql and requires these rows, or none.
func (p *process) want(t *testing.T, sql string, rows ...string) {
	t.Helper()
	if o := p.do(t, sql); o.Code != 0 || strings.Join(o.Rows, " ") != strings.Join(rows, " ") {
		t.Fatalf("%s: %.200s = %+v, want %v", p.name, sql, o, rows)
	}
}

func (p *process) wantCode(t *testing.T, sql string, code int) {
	t.Helper()
	if o := p.do(t, sql); o.Code != code {
		t.Fatalf("%s: %.200s = code %d and %d rows, want code %d", p.name, sql, o.Code, len(o.Rows), code)
	}
}

// died requires that SIGKILL ended the process.
func (p *process) died(t *testing.T) {
	t.Helper()
	_ = p.cmd.Wait()
	status, ok := p.cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok || !status.Signaled() || status.Signal() != syscall.SIGKILL {
		t.Fatalf("the %s was not killed: %v\n%s", p.name, p.cmd.ProcessState, p.stderr)
	}
}

func (p *process) kill(t *testing.T) {
	t.Helper()
	must(t, p.cmd.Process.Kill())
	p.died(t)
}

func (p *process) quit(t *testing.T) {
	t.Helper()
	must(t, p.in.Close())
	if err := p.cmd.Wait(); err != nil {
		t.Fatalf("%s: %v\n%s", p.name, err, p.stderr)
	}
}

func newDatabase(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir()) // as V2-fault.c sees it
	must(t, err)
	return filepath.Join(dir, "a.db")
}

// copyFiles copies a database as a crash of every process leaves it.
func copyFiles(t *testing.T, from string) string {
	t.Helper()
	to := newDatabase(t)
	for _, suffix := range []string{"", "-wal", "-shm"} {
		b, err := os.ReadFile(from + suffix)
		if suffix != "" && errors.Is(err, os.ErrNotExist) {
			continue
		}
		must(t, err)
		must(t, os.WriteFile(to+suffix, b, 0o600))
	}
	return to
}

func walSize(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path + "-wal")
	must(t, err)
	return info.Size()
}

// The tables make a transaction that is not whole visible: transaction k adds
// k to parent, eight rows of 900 bytes to child and eight to the total.
const schema = `CREATE TABLE parent (txn INTEGER PRIMARY KEY);
CREATE TABLE child (txn INTEGER NOT NULL REFERENCES parent, n INTEGER NOT NULL, pad TEXT NOT NULL, PRIMARY KEY (txn, n)) WITHOUT ROWID;
CREATE TABLE total (rows INTEGER NOT NULL);
INSERT INTO total VALUES (0)`

func body(k int) string {
	return fmt.Sprintf(`INSERT INTO parent VALUES (%d);
INSERT INTO child WITH RECURSIVE s(n) AS (VALUES (1) UNION ALL SELECT n + 1 FROM s WHERE n < 8)
  SELECT %[1]d, n, printf('%%0900d', %[1]d * 100 + n) FROM s;
UPDATE total SET rows = rows + 8`, k)
}

func transaction(k int) string { return "BEGIN IMMEDIATE;\n" + body(k) + ";\nCOMMIT" }

// seeded returns a database with the first n transactions, closed.
func seeded(t *testing.T, n int) string {
	t.Helper()
	path := newDatabase(t)
	p := builds(t)[0].open(t, nil, path+journalOpen)
	p.want(t, schema)
	for k := 1; k <= n; k++ {
		p.want(t, transaction(k))
	}
	p.quit(t)
	return path
}

// examine opens a database with b and returns how many whole transactions it
// holds, or what is wrong with it.
func (b build) examine(t *testing.T, path string) (int, error) {
	t.Helper()
	p := b.start(t, nil, "session", path+journalOpen)
	if more, err := p.next("ready", new(any)); !more || err != nil {
		_ = p.cmd.Wait()
		return 0, fmt.Errorf("the %s cannot open it: %v %s", b.name, err, p.stderr)
	}
	defer p.quit(t)
	return p.examine(t)
}

func (p *process) examine(t *testing.T) (int, error) {
	t.Helper()
	for sql, want := range map[string]string{"PRAGMA integrity_check": `["ok"]`, "PRAGMA foreign_key_check": ""} {
		if o := p.do(t, sql); o.Code != 0 || strings.Join(o.Rows, " ") != want {
			return 0, fmt.Errorf("%s: %s = %+v", p.name, sql, o)
		}
	}
	o := p.do(t, `SELECT (SELECT count(*) FROM parent), (SELECT coalesce(max(txn), 0) FROM parent), (SELECT count(*) FROM child),
  (SELECT sum(rows) FROM total), (SELECT count(*) FROM child WHERE pad <> printf('%0900d', txn * 100 + n))`)
	if o.Code != 0 || len(o.Rows) != 1 {
		return 0, fmt.Errorf("%s: %+v", p.name, o)
	}
	var n, last, children, total, wrong int
	if _, err := fmt.Sscanf(o.Rows[0], "[%d, %d, %d, %d, %d]", &n, &last, &children, &total, &wrong); err != nil {
		return 0, err
	}
	if last != n || children != 8*n || total != 8*n || wrong != 0 {
		return 0, fmt.Errorf("%s: torn transactions: %s", p.name, o.Rows[0])
	}
	return n, nil
}

// verify has both builds open their own copy of path. They must find the same
// whole transactions, at least least and at most most. It returns how many.
func verify(t *testing.T, path string, least, most int) (int, error) {
	t.Helper()
	var found [2]int
	for i, b := range builds(t) {
		n, err := b.examine(t, copyFiles(t, path))
		if err != nil {
			return 0, err
		}
		if n < least || n > most {
			return 0, fmt.Errorf("the %s finds %d transactions, want %d to %d", b.name, n, least, most)
		}
		found[i] = n
	}
	if found[0] != found[1] {
		return 0, fmt.Errorf("the builds find %v transactions", found)
	}
	return found[0], nil
}

func survives(t *testing.T, path string, least, most int) int {
	t.Helper()
	n, err := verify(t, path, least, most)
	must(t, err)
	return n
}

// faults controls V2-fault.c in the processes started with its env.
type faults struct {
	file, log string
	env       []string
	set       int
}

func newFaults(t *testing.T, database string) *faults {
	t.Helper()
	dir := t.TempDir()
	f := &faults{file: filepath.Join(dir, "fault"), log: filepath.Join(dir, "log")}
	preload := "LD_PRELOAD="
	if runtime.GOOS == "darwin" {
		preload = "DYLD_INSERT_LIBRARIES="
	}
	f.env = []string{preload + setting(t, "V2_INJECTOR"), "V2_DATABASE=" + database, "V2_FAULT=" + f.file, "V2_LOG=" + f.log}
	return f
}

// inject arms a fault such as "write wal 1 28".
func (f *faults) inject(t *testing.T, fault string) {
	t.Helper()
	f.set++
	f.replace(t, fmt.Sprintf("%d %s", f.set, fault))
}

func (f *faults) replace(t *testing.T, text string) {
	t.Helper()
	must(t, os.WriteFile(f.file+".new", []byte(text), 0o600))
	must(t, os.Rename(f.file+".new", f.file))
}

// clear disarms the fault, which must have happened.
func (f *faults) clear(t *testing.T) {
	t.Helper()
	f.replace(t, "")
	f.happened(t)
}

func (f *faults) happened(t *testing.T) {
	t.Helper()
	fired, err := os.ReadFile(f.file + ".fired")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	lines := strings.Fields(string(fired))
	if len(lines) == 0 || lines[len(lines)-1] != fmt.Sprint(f.set) {
		t.Fatalf("fault %d never happened: %q", f.set, lines)
	}
}

// change is one entry of V2_LOG.
type change struct {
	op, file int
	at       int64
	data     []byte
}

const (
	opWrite    = 1
	opSync     = 2
	opTruncate = 3
	inMain     = 1
	inWAL      = 2
)

func (f *faults) changes(t *testing.T) (all []change) {
	t.Helper()
	b, err := os.ReadFile(f.log)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	must(t, err)
	for len(b) > 0 {
		var head [4]uint64
		for i := range head {
			head[i] = binary.NativeEndian.Uint64(b[8*i:])
		}
		b = b[32:]
		all = append(all, change{int(head[0]), int(head[1]), int64(head[2]), b[:head[3]]})
		b = b[head[3]:]
	}
	return all
}
