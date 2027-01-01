//go:build bloodsqlite

package v2

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// step is a statement of a workload, with the rows it must return if any are
// named. One that adds commits the next transaction.
type step struct {
	sql  string
	rows []string
	adds bool
}

// workload commits before and after each kind of checkpoint, with frames that
// spill into the WAL early, a rollback of such frames and checkpoints that a
// commit starts by itself.
func workload() (steps []step) {
	k := 3 // seeded
	commit := func() {
		k++
		steps = append(steps, step{sql: transaction(k), adds: true})
	}
	run := func(sql string, rows ...string) { steps = append(steps, step{sql: sql, rows: rows}) }
	commit()
	commit()
	run("PRAGMA cache_size = 2")
	commit()
	run("BEGIN IMMEDIATE;" + body(k+1) + ";" + body(k+2) + "; ROLLBACK")
	commit()
	run("PRAGMA wal_checkpoint(PASSIVE)")
	commit() // starts the WAL again from its beginning
	commit()
	run("PRAGMA wal_checkpoint(TRUNCATE)", "[0, 0, 0]")
	commit()
	run("PRAGMA wal_autocheckpoint = 12")
	for range 4 {
		commit()
	}
	return steps
}

// recording is what a workload did to the files of a database.
type recording struct {
	base    [2][]byte // main file and WAL at the start
	changes []change
	acked   []int // for every number of changes, transactions acknowledged until then
	begun   []int // and transactions begun
}

// record runs the workload, after setup if that is not empty.
func record(t *testing.T, b build, setup string) recording {
	t.Helper()
	const before = 3
	path := seeded(t, before)
	main, err := os.ReadFile(path)
	must(t, err)
	f := newFaults(t, path)
	p := b.open(t, f.env, path+journalOpen)
	if setup != "" {
		p.want(t, setup)
	}
	r := recording{base: [2][]byte{main, nil}}
	r.changes = f.changes(t)
	acked, begun := before, before
	// A process that waits for its next statement changes nothing, so the
	// length of the log tells what an answer came after.
	mark := func() {
		for len(r.acked) < len(r.changes) {
			r.acked, r.begun = append(r.acked, acked), append(r.begun, begun)
		}
	}
	mark()
	for _, s := range workload() {
		if s.adds {
			begun++
		}
		o := p.do(t, s.sql)
		if o.Code != 0 || s.rows != nil && fmt.Sprint(o.Rows) != fmt.Sprint(s.rows) {
			t.Fatalf("%s = %+v, want %v", s.sql, o, s.rows)
		}
		r.changes = f.changes(t)
		mark()
		acked = begun
	}
	r.acked, r.begun = append(r.acked, acked), append(r.begun, begun)
	p.kill(t) // closing would checkpoint once more
	return r
}

// disk is a file as a power loss may leave it. Changes since its last sync may
// be missing, each on its own and a write also in part.
type disk struct {
	synced  []byte
	pending []change
}

func apply(b []byte, c change) []byte {
	end := int(c.at) + len(c.data)
	if c.op == opTruncate {
		end = int(c.at)
	}
	if end > len(b) {
		b = append(b, make([]byte, end-len(b))...)
	}
	if c.op == opTruncate {
		return b[:end]
	}
	copy(b[c.at:], c.data)
	return b
}

func (d *disk) add(c change) {
	if c.op != opSync {
		d.pending = append(d.pending, c)
		return
	}
	d.synced, d.pending = d.with(keepAll), nil
}

func keepAll() bool  { return true }
func keepNone() bool { return false }

// with returns the file with those sectors of pending writes that keep says.
func (d *disk) with(keep func() bool) []byte {
	const sector = 512
	b := append([]byte(nil), d.synced...)
	for _, c := range d.pending {
		if c.op == opTruncate {
			if keep() {
				b = apply(b, c)
			}
			continue
		}
		for from := 0; from < len(c.data); {
			to := min(len(c.data), from+sector-int((c.at+int64(from))%sector))
			if keep() {
				b = apply(b, change{op: opWrite, at: c.at + int64(from), data: c.data[from:to]})
			}
			from = to
		}
	}
	return b
}

// at returns both files after the first n changes.
func (r recording) at(n int) (main, wal disk) {
	main.synced, wal.synced = r.base[0], r.base[1]
	for _, c := range r.changes[:n] {
		if c.file == inMain {
			main.add(c)
		} else {
			wal.add(c)
		}
	}
	return main, wal
}

func stored(t *testing.T, main, wal []byte) string {
	t.Helper()
	path := newDatabase(t)
	must(t, os.WriteFile(path, main, 0o600))
	must(t, os.WriteFile(path+"-wal", wal, 0o600))
	return path
}

// A crash after any single change to the files leaves every acknowledged
// transaction and no part of another. That holds if the writes arrived, as
// after a killed process, and if those that were never synced got lost or
// arrived in part, as after a power loss.
func TestEveryCrashPointKeepsWholeTransactions(t *testing.T) {
	for _, b := range injectable(t) {
		t.Run(b.name, func(t *testing.T) {
			r := record(t, b, "")
			kinds := map[[2]int]int{}
			for _, c := range r.changes {
				kinds[[2]int{c.op, c.file}]++
			}
			t.Logf("%d changes: %d writes and %d syncs of the WAL, %d and %d of the main file", len(r.changes),
				kinds[[2]int{opWrite, inWAL}], kinds[[2]int{opSync, inWAL}], kinds[[2]int{opWrite, inMain}], kinds[[2]int{opSync, inMain}])
			if kinds[[2]int{opWrite, inWAL}] < 100 || kinds[[2]int{opSync, inWAL}] < 10 || kinds[[2]int{opWrite, inMain}] < 30 ||
				kinds[[2]int{opSync, inMain}] < 3 || kinds[[2]int{opTruncate, inWAL}] < 1 {
				t.Fatalf("the log has gaps: %v", kinds)
			}
			for n := range len(r.changes) + 1 {
				t.Run(fmt.Sprint(n), func(t *testing.T) {
					t.Parallel()
					main, wal := r.at(n)
					random := rand.New(rand.NewSource(int64(n)))
					some := func() bool { return random.Intn(2) == 0 }
					seen := map[string]bool{}
					for _, keep := range [][2]func() bool{{keepAll, keepAll}, {keepNone, keepNone}, {keepAll, keepNone}, {keepNone, keepAll}, {some, some}} {
						m, w := main.with(keep[0]), wal.with(keep[1])
						if files := string(m) + string(w); !seen[files] {
							seen[files] = true
							survives(t, stored(t, m, w), r.acked[n], r.begun[n])
						}
					}
				})
			}
		})
	}
}

// The same check has to fail for a writer that does not sync its commits, and
// for a checkpoint whose WAL is gone before the main file is whole.
func TestTheCrashCheckNoticesLosses(t *testing.T) {
	b := builds(t)[1]
	r := record(t, b, "PRAGMA synchronous = NORMAL")
	lost, torn := 0, 0
	for n := 0; n <= len(r.changes); n++ {
		main, wal := r.at(n)
		last := n == len(r.changes) || r.acked[n] != r.acked[max(n-1, 0)]
		if last && len(wal.pending) > 0 {
			if _, err := verify(t, stored(t, main.with(keepNone), wal.with(keepNone)), r.acked[n], r.begun[n]); err != nil {
				lost++
			}
		}
		if n > 0 && r.changes[n-1].file == inMain && len(main.pending) == 2 {
			if _, err := verify(t, stored(t, main.with(keepAll), nil), 0, r.begun[n]); err != nil {
				torn++
			}
		}
	}
	if lost == 0 || torn == 0 {
		t.Errorf("%d lost transactions and %d torn files were noticed, want some of both", lost, torn)
	}
}

// kills are places inside a commit and a checkpoint. more says whether the
// transaction may have become durable without an answer.
var kills = []struct {
	name, fault, sql string
	more             int
}{
	{"before the first frame", "write wal 1 kill", "", 0},
	{"between frames", "write wal 5 kill", "", 0},
	{"inside a frame", "write wal 6 tear", "", 0},
	{"before the sync of a commit", "sync wal 1 kill", "", 1},
	{"before a checkpoint copies", "write main 1 kill", "PRAGMA wal_checkpoint(TRUNCATE)", 0},
	{"inside a page of a checkpoint", "write main 3 tear", "PRAGMA wal_checkpoint(TRUNCATE)", 0},
	{"before the sync of a checkpoint", "sync main 1 kill", "PRAGMA wal_checkpoint(TRUNCATE)", 0},
	{"before the WAL is truncated", "truncate wal 1 kill", "PRAGMA wal_checkpoint(TRUNCATE)", 0},
}

// SIGKILL arrives at a chosen call. The files recover, and a process of either
// build that had the database open goes on without opening it again.
func TestAKillInsideACallLeavesTheOthersWorking(t *testing.T) {
	for _, b := range injectable(t) {
		for _, other := range builds(t) {
			for _, k := range kills {
				t.Run(b.name+" beside "+other.name+" "+k.name, func(t *testing.T) {
					t.Parallel()
					path := seeded(t, 2)
					f := newFaults(t, path)
					p := b.open(t, f.env, path+journalOpen)
					survivor := other.open(t, nil, path+noWait)
					p.want(t, transaction(3))
					survivor.want(t, "SELECT count(*) FROM parent", "[3]")
					f.inject(t, k.fault)
					if k.sql == "" {
						k.sql = transaction(4)
					}
					p.ask(t, k.sql)
					var o outcome
					if more, err := p.next("answer", &o); more || err != nil {
						t.Fatalf("answered %+v, %v", o, err)
					}
					p.died(t)
					f.happened(t)
					survives(t, path, 3, 3+k.more)

					n, err := survivor.examine(t)
					must(t, err)
					if n < 3 || n > 3+k.more {
						t.Fatalf("the survivor sees %d transactions", n)
					}
					survivor.want(t, transaction(n+1))
					survivor.want(t, "PRAGMA wal_checkpoint(TRUNCATE)", "[0, 0, 0]")
					survivor.want(t, transaction(n+2))
					survives(t, path, n+2, n+2)
					survivor.quit(t)
				})
			}
		}
	}
}

// A transaction whose frames are already in the WAL is gone with its process.
// Its lock is too, so a writer that does not wait succeeds at once.
func TestAKilledTransactionLeavesNoTraceAndNoLock(t *testing.T) {
	pairs(t, func(t *testing.T, one, other build) {
		path := seeded(t, 2)
		survivor := other.open(t, nil, path+noWait)
		survivor.want(t, "SELECT count(*) FROM parent", "[2]")
		p := one.open(t, nil, path+journalOpen)
		p.want(t, "PRAGMA cache_size = 2")
		p.want(t, "BEGIN IMMEDIATE")
		for k := 3; k < 8; k++ {
			p.want(t, body(k))
		}
		if size := walSize(t, path); size < 10*4096 {
			t.Fatalf("the WAL has %d bytes, so nothing was spilled", size)
		}
		survivor.wantCode(t, "BEGIN IMMEDIATE", busy)
		p.kill(t)
		survives(t, path, 2, 2)
		survivor.want(t, transaction(3))
		survives(t, path, 3, 3)
		survivor.quit(t)
	})
}

// kept requires every acknowledged item in stored, with the same number, and at
// most extra others.
func kept[K comparable](t *testing.T, stored, acked map[K]int64, extra int) {
	t.Helper()
	for k, v := range acked {
		if stored[k] != v {
			t.Fatalf("%v was acknowledged as %d and is stored as %d", k, v, stored[k])
		}
	}
	if len(stored) > len(acked)+extra {
		t.Fatalf("%d are stored, %d acknowledged, %d may differ", len(stored), len(acked), extra)
	}
}

// The journal and market.db of internal/ stay whole when their processes are
// killed at arbitrary moments, over and over on the same files. Each kill may
// hide the answer to one write that was stored.
func TestKilledApplicationsKeepWhatTheyAcknowledged(t *testing.T) {
	const rounds, sent = 12, 200
	// feed sends lines, kills p some answers later and returns after the last
	// answer. handle gets the number of each.
	feed := func(t *testing.T, p *process, random *rand.Rand, first int, line func(int) string, handle func(n int) (more bool, err error)) {
		t.Helper()
		for n := first; n < first+sent; n++ {
			p.send(t, line(n))
		}
		last := first + 1 + random.Intn(25)
		for n := first; ; n++ {
			if n == last {
				time.Sleep(time.Duration(random.Intn(3000)) * time.Microsecond)
				must(t, p.cmd.Process.Kill())
			}
			more, err := handle(n)
			must(t, err)
			if !more {
				if n < last || n == first+sent {
					t.Fatalf("the %s ended after %d answers\n%s", p.name, n-first, p.stderr)
				}
				break
			}
		}
		p.died(t)
	}
	t.Run("journal", func(t *testing.T) {
		t.Parallel()
		random, path, acked := rand.New(rand.NewSource(1)), newJournal(t), map[string]int64{}
		key := func(n int) string { return fmt.Sprintf("key-%d", n) }
		for round := range rounds {
			p := builds(t)[round%2].race(t, nil, path)
			feed(t, p, random, round*sent, key, func(n int) (bool, error) {
				var a served
				more, err := p.next("served", &a)
				if !more || err != nil {
					return more, err
				}
				if a.Error != "" || a.Conflict || a.Replayed || a.ID == 0 {
					return true, fmt.Errorf("%s: %+v", key(n), a)
				}
				acked[key(n)] = a.ID
				return true, nil
			})
			kept(t, storedKeys(t, path), acked, round+1)
		}
		// Whichever build stored an answer, both give it again. Four processes
		// recover the last crash together.
		var all []*process
		for i := range 4 {
			all = append(all, builds(t)[i%2].start(t, nil, "race", path, "1"))
		}
		for _, p := range all {
			p.read(t, "ready", new(any))
		}
		for _, p := range all {
			for k, id := range acked {
				if a := p.serve(t, k); a != (served{ID: id, Replayed: true}) {
					t.Fatalf("%s: %s = %+v, want %d replayed", p.name, k, a, id)
				}
			}
			p.quit(t)
		}
	})
	t.Run("market", func(t *testing.T) {
		t.Parallel()
		random, path, acked := rand.New(rand.NewSource(2)), newDatabase(t), map[int64]int64{}
		ts := func(n int) string { return fmt.Sprint(300 * (n + 1)) }
		for round := range rounds {
			p := builds(t)[round%2].start(t, nil, "collect", path)
			p.read(t, "ready", new(any))
			feed(t, p, random, round*sent, ts, func(n int) (bool, error) {
				var w window
				more, err := p.next("stored", &w)
				if !more || err != nil {
					return more, err
				}
				if w.Error != "" || w.Rows != 40 || fmt.Sprint(w.TS) != ts(n) {
					return true, fmt.Errorf("%s: %+v", ts(n), w)
				}
				acked[w.TS] = w.TS
				return true, nil
			})
			kept(t, storedWindows(t, path), acked, round+1)
		}
	})
}

// An upgrade that is killed leaves the old version or the new one, and the next
// start of either build finishes it.
func TestAKilledUpgradeIsFinishedByTheNextStart(t *testing.T) {
	old, current := oldJournal(t)
	for _, b := range injectable(t) {
		t.Run(b.name, func(t *testing.T) {
			// What an undisturbed upgrade does to the file.
			path := copyFiles(t, old)
			f := newFaults(t, path)
			_, _, err := b.run(f.env, "create", path)
			must(t, err)
			want := b.dump(t, path)
			frames, syncs := 0, 0
			for _, c := range f.changes(t) {
				if c.file == inWAL && c.op == opWrite {
					frames++
				} else if c.file == inWAL && c.op == opSync {
					syncs++
				}
			}
			if frames < 4 || syncs < 1 {
				t.Fatalf("the upgrade wrote %d times to the WAL and synced it %d times", frames, syncs)
			}
			faults := []string{"sync wal 1 kill", "write main 1 kill", "write main 2 tear"}
			for n := 1; n <= frames; n += max(1, frames/8) {
				faults = append(faults, fmt.Sprintf("write wal %d kill", n))
			}
			versions := map[int]int{}
			for _, fault := range append(faults, fmt.Sprintf("write wal %d tear", frames)) {
				path := copyFiles(t, old)
				f := newFaults(t, path)
				f.inject(t, fault)
				if _, _, err := b.run(f.env, "create", path); err == nil {
					t.Fatalf("%s: the upgrade ended", fault)
				}
				f.happened(t)
				for _, next := range builds(t) {
					crashed := copyFiles(t, path)
					p := next.open(t, nil, crashed+"?_busy_timeout=5000")
					o := p.do(t, "PRAGMA user_version")
					p.quit(t)
					var version int
					if _, err := fmt.Sscanf(fmt.Sprint(o.Rows), "[[%d]]", &version); err != nil || version != current && version != current-1 {
						t.Fatalf("%s: version %+v, %v", fault, o, err)
					}
					versions[version]++
					_, _, err := next.run(nil, "create", crashed)
					must(t, err)
					if got := next.dump(t, crashed); got != want {
						t.Errorf("%s: finished by the %s, the journal differs", fault, next.name)
					}
				}
			}
			if versions[current] == 0 || versions[current-1] == 0 {
				t.Errorf("versions after the kills: %v, want both", versions)
			}
		})
	}
}

// oldJournal returns a closed journal of the version before the current one,
// with Accounts in it.
func oldJournal(t *testing.T) (path string, current int) {
	t.Helper()
	testdata := filepath.Join("..", "..", "..", "..", "internal", "journal", "testdata")
	goldens, err := filepath.Glob(filepath.Join(testdata, "schema_v*.sql"))
	must(t, err)
	for _, golden := range goldens {
		var version int
		_, err := fmt.Sscanf(filepath.Base(golden), "schema_v%d.sql", &version)
		must(t, err)
		current = max(current, version)
	}
	ddl, err := os.ReadFile(filepath.Join(testdata, fmt.Sprintf("schema_v%d.sql", current-1)))
	must(t, err)
	path = newDatabase(t)
	p := builds(t)[0].open(t, nil, path+journalOpen)
	p.want(t, string(ddl))
	p.want(t, fmt.Sprintf("PRAGMA user_version = %d", current-1))
	p.quit(t)
	addAccounts(t, path)
	return path, current
}
