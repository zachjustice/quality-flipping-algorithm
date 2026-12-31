//go:build bloodsqlite

package v2

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"
)

// checkpoint returns the row of a checkpoint.
func (p *process) checkpoint(t *testing.T, mode string) (busy, log, copied int) {
	t.Helper()
	o := p.do(t, "PRAGMA wal_checkpoint("+mode+")")
	if o.Code != 0 || len(o.Rows) != 1 {
		t.Fatalf("%s: checkpoint %s = %+v", p.name, mode, o)
	}
	_, err := fmt.Sscanf(o.Rows[0], "[%d, %d, %d]", &busy, &log, &copied)
	must(t, err)
	return busy, log, copied
}

// framesIn counts the frames of a WAL that was written from its beginning.
func framesIn(t *testing.T, path string) int {
	t.Helper()
	return int((walSize(t, path) - 32) / (4096 + 24))
}

// A reader that stays keeps its snapshot, and a checkpoint copies only the
// frames before it. Each kind says so in its row. When the reader has gone the
// checkpoint completes and the WAL starts again instead of growing.
func TestALongReaderHoldsBackCheckpoints(t *testing.T) {
	pairs(t, func(t *testing.T, one, other build) {
		path := seeded(t, 2)
		reader, writer := one.open(t, nil, path+journalOpen), other.open(t, nil, path+noWait)
		writer.want(t, transaction(3))
		before := framesIn(t, path)
		reader.want(t, "BEGIN")
		reader.want(t, "SELECT count(*) FROM parent", "[3]")
		writer.want(t, transaction(4))
		writer.want(t, transaction(5))
		all := framesIn(t, path)
		if before < 1 || all <= before {
			t.Fatalf("%d frames before the reader and %d after", before, all)
		}
		for _, c := range []struct {
			mode string
			busy int
		}{{"PASSIVE", 0}, {"FULL", 1}, {"RESTART", 1}, {"TRUNCATE", 1}} {
			if b, log, copied := writer.checkpoint(t, c.mode); b != c.busy || log != all || copied != before {
				t.Errorf("%s = %d, %d, %d, want %d, %d, %d", c.mode, b, log, copied, c.busy, all, before)
			}
		}
		reader.want(t, "SELECT count(*), count(DISTINCT txn) FROM child", "[24, 3]")
		survives(t, path, 5, 5)

		reader.want(t, "COMMIT")
		reader.want(t, "SELECT count(*) FROM parent", "[5]")
		if b, log, copied := writer.checkpoint(t, "RESTART"); b != 0 || log != all || copied != all {
			t.Errorf("RESTART after the reader = %d, %d, %d, want 0, %d, %[4]d", b, log, copied, all)
		}
		size := walSize(t, path)
		writer.want(t, transaction(6))
		if walSize(t, path) != size {
			t.Errorf("the WAL grew from %d to %d bytes", size, walSize(t, path))
		}
		if b, log, copied := writer.checkpoint(t, "TRUNCATE"); b != 0 || log != 0 || copied != 0 || walSize(t, path) != 0 {
			t.Errorf("TRUNCATE = %d, %d, %d and %d bytes", b, log, copied, walSize(t, path))
		}
		reader.want(t, "SELECT count(*) FROM parent", "[6]")
		reader.quit(t)
		writer.quit(t)
		survives(t, path, 6, 6)
	})
}

// A transaction that has read an old snapshot cannot write on top of it. It is
// told at once, since waiting would not help, and works when it starts again.
func TestAStaleSnapshotCannotWrite(t *testing.T) {
	pairs(t, func(t *testing.T, one, other build) {
		path := seeded(t, 2)
		stale, writer := one.open(t, nil, path+journalOpen), other.open(t, nil, path+journalOpen)
		stale.want(t, "BEGIN")
		stale.want(t, "SELECT count(*) FROM parent", "[2]")
		writer.want(t, transaction(3))
		start := time.Now()
		stale.wantCode(t, "UPDATE total SET rows = 0", busySnapshot)
		if took := time.Since(start); took > 2*time.Second {
			t.Errorf("the refusal took %v", took)
		}
		stale.want(t, "SELECT count(*) FROM parent", "[2]")
		stale.want(t, "ROLLBACK")
		stale.want(t, transaction(4))
		writer.want(t, "SELECT count(*) FROM parent", "[4]")
		stale.quit(t)
		writer.quit(t)
		survives(t, path, 4, 4)
	})
}

// A writer waits for another process as long as it was told to and no longer,
// and readers and passive checkpoints do not wait at all.
func TestAHeldWriteLock(t *testing.T) {
	pairs(t, func(t *testing.T, one, other build) {
		path := seeded(t, 2)
		holder, waiter := one.open(t, nil, path+journalOpen), other.open(t, nil, path+noWait)
		holder.want(t, transaction(3))
		log := framesIn(t, path)
		holder.want(t, "BEGIN IMMEDIATE")
		holder.want(t, body(4))

		waiter.wantCode(t, transaction(4), busy)
		waiter.want(t, "SELECT count(*) FROM parent", "[3]")
		if b, all, copied := waiter.checkpoint(t, "FULL"); b != 1 || all != log || copied > log {
			t.Errorf("FULL beside a writer = %d, %d, %d, want 1, %d", b, all, copied, log)
		}
		if b, all, copied := waiter.checkpoint(t, "PASSIVE"); b != 0 || all != log || copied != log {
			t.Errorf("PASSIVE beside a writer = %d, %d, %d, want 0, %d, %[4]d", b, all, copied, log)
		}
		waiter.want(t, "PRAGMA busy_timeout = 400")
		start := time.Now()
		waiter.wantCode(t, "BEGIN IMMEDIATE", busy)
		if took := time.Since(start); took < 300*time.Millisecond || took > 3*time.Second {
			t.Errorf("a timeout of 400 ms took %v", took)
		}

		waiter.want(t, "PRAGMA busy_timeout = 30000")
		waiter.ask(t, transaction(5))
		time.Sleep(100 * time.Millisecond)
		holder.want(t, "COMMIT")
		if o := waiter.answer(t); o.Code != 0 {
			t.Fatalf("the waiting writer = %+v", o)
		}
		holder.quit(t)
		waiter.quit(t)
		survives(t, path, 5, 5)
	})
}

// Writers, readers and checkpoints of both builds at the same time. Every
// commit is kept, and no reader sees part of one.
func TestWritersReadersAndCheckpointsTogether(t *testing.T) {
	const each = 150
	path := seeded(t, 0)
	type worker struct {
		*process
		sql  string
		want func(outcome) bool
	}
	add := `BEGIN IMMEDIATE;
INSERT INTO parent SELECT coalesce(max(txn), 0) + 1 FROM parent;
INSERT INTO child WITH RECURSIVE s(n) AS (VALUES (1) UNION ALL SELECT n + 1 FROM s WHERE n < 8)
  SELECT (SELECT max(txn) FROM parent), n, printf('%0900d', (SELECT max(txn) FROM parent) * 100 + n) FROM s;
UPDATE total SET rows = rows + 8;
COMMIT`
	var workers []worker
	for _, b := range builds(t) {
		open := func(sql string, want func(outcome) bool) {
			workers = append(workers, worker{b.open(t, nil, path+strings.Replace(journalOpen, "5000", "60000", 1)), sql, want})
		}
		open(add, func(o outcome) bool { return o.Code == 0 })
		open(add, func(o outcome) bool { return o.Code == 0 })
		open("SELECT (SELECT count(*) FROM child) - 8 * (SELECT count(*) FROM parent), (SELECT sum(rows) FROM total) - (SELECT count(*) FROM child)",
			func(o outcome) bool { return o.Code == 0 && len(o.Rows) == 1 && o.Rows[0] == "[0, 0]" })
		open("PRAGMA wal_checkpoint(PASSIVE)", func(o outcome) bool { return o.Code == 0 && len(o.Rows) == 1 })
	}
	// Nobody can write before all have their work.
	gate := builds(t)[0].open(t, nil, path+journalOpen)
	gate.want(t, "BEGIN IMMEDIATE")
	for _, w := range workers {
		for range each {
			w.ask(t, w.sql)
		}
	}
	gate.want(t, "COMMIT")
	gate.quit(t)
	for _, w := range workers {
		for range each {
			if o := w.answer(t); !w.want(o) {
				t.Fatalf("%s: %.60s = %+v", w.name, w.sql, o)
			}
		}
	}
	survives(t, path, 4*each, 4*each)
	for _, w := range workers {
		w.quit(t)
	}
	survives(t, path, 4*each, 4*each)
}

// Processes of both builds that start at the same moment create, or upgrade,
// one journal, the same as a single process would.
func TestSimultaneousStarts(t *testing.T) {
	const processes, rounds = 8, 6
	old, _ := oldJournal(t)
	together := func(t *testing.T, path string) (notices int) {
		t.Helper()
		type result struct {
			stderr string
			err    error
		}
		results, all := make(chan result), builds(t)
		for i := range processes {
			go func() {
				_, stderr, err := all[i%2].run(nil, "create", path)
				results <- result{stderr, err}
			}()
		}
		for range processes {
			r := <-results
			if r.err != nil {
				t.Error(r.err)
			}
			notices += strings.Count(r.stderr, "journal: upgraded ")
		}
		return notices
	}
	for name, from := range map[string]string{"new": "", "old": old} {
		t.Run(name, func(t *testing.T) {
			fresh := func() string {
				if from == "" {
					return newDatabase(t)
				}
				return copyFiles(t, from)
			}
			alone := fresh()
			reference := builds(t)[0]
			_, _, err := reference.run(nil, "create", alone)
			must(t, err)
			want, upgrades := reference.dump(t, alone), 0
			if from != "" {
				upgrades = 1
			}
			for range rounds {
				path := fresh()
				if n := together(t, path); n != upgrades {
					t.Errorf("%d processes upgraded the journal, want %d", n, upgrades)
				}
				for _, b := range builds(t) {
					if b.dump(t, path) != want {
						t.Errorf("the %s reads another journal than one process makes", b.name)
					}
				}
				if t.Failed() {
					t.FailNow()
				}
			}
		})
	}
}

// The WAL of a killed process is recovered by whoever comes first. Several at
// once must agree on it.
func TestSimultaneousRecoveries(t *testing.T) {
	path := seeded(t, 2)
	n := 2
	for round := range 10 {
		p := builds(t)[round%2].open(t, nil, path+journalOpen)
		for range 3 {
			n++
			p.want(t, transaction(n))
		}
		p.want(t, "BEGIN IMMEDIATE")
		p.want(t, body(n+1))
		p.kill(t)
		if info, err := os.Stat(path + "-wal"); err != nil || info.Size() == 0 {
			t.Fatalf("there is no WAL to recover: %v", err)
		}
		var all []*process
		for i := range 6 {
			all = append(all, builds(t)[i%2].start(t, nil, "session", path+journalOpen))
		}
		for _, p := range all {
			p.read(t, "ready", new(any))
		}
		for _, p := range all {
			p.ask(t, "SELECT count(*), max(txn) FROM parent")
		}
		for _, p := range all {
			if o := p.answer(t); o.Code != 0 || fmt.Sprint(o.Rows) != fmt.Sprintf("[[%d, %[1]d]]", n) {
				t.Fatalf("round %d: the %s finds %+v, want %d", round, p.name, o, n)
			}
		}
		for _, p := range all {
			p.quit(t)
		}
	}
	survives(t, path, n, n)
}
