//go:build bloodsqlite

package v2

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
)

var (
	noSpace = fmt.Sprint(int(syscall.ENOSPC))
	broken  = fmt.Sprint(int(syscall.EIO))
)

// A commit that the disk refuses is reported with SQLite's code for it, is gone
// for everyone and can be repeated once the disk works.
func TestARefusedWriteIsReportedAndTakenBack(t *testing.T) {
	for _, c := range []struct {
		name, fault string
		code, more  int // more: a crash before the repetition may bring it back
	}{
		{"disk full at the first frame", "write wal 1+ " + noSpace, full, 0},
		{"disk full between frames", "write wal 6+ " + noSpace, full, 0},
		{"I/O error in a frame", "write wal 3 " + broken, ioWrite, 0},
		{"I/O error in the sync", "sync wal 1 " + broken, ioSync, 1},
	} {
		for _, b := range injectable(t) {
			t.Run(b.name+" "+c.name, func(t *testing.T) {
				t.Parallel()
				path := seeded(t, 2)
				f := newFaults(t, path)
				p := b.open(t, f.env, path+journalOpen)
				p.want(t, transaction(3))
				p.want(t, "BEGIN IMMEDIATE")
				p.want(t, body(4))
				f.inject(t, c.fault)
				p.wantCode(t, "COMMIT", c.code)
				// SQLite has ended the transaction. Blood waits for its owner to
				// say so too, the reference then has nothing to roll back.
				if o := p.do(t, "ROLLBACK"); b.name == "candidate" && o.Code != 0 || o.Code > 1 {
					t.Fatalf("ROLLBACK = %+v", o)
				}
				p.want(t, "SELECT count(*) FROM parent", "[3]")
				survives(t, path, 3, 3+c.more)
				if strings.Contains(c.fault, "+") {
					p.wantCode(t, transaction(4), c.code) // still full
					_ = p.do(t, "ROLLBACK")
					p.want(t, "SELECT count(*) FROM parent", "[3]")
				}
				f.clear(t)
				// The other processes were never locked out and see no trace.
				for i, other := range builds(t) {
					o := other.open(t, nil, path+noWait)
					o.want(t, "SELECT count(*) FROM parent", fmt.Sprintf("[%d]", 3+i))
					o.want(t, transaction(4+i))
					o.quit(t)
				}
				p.want(t, transaction(6))
				survives(t, path, 6, 6)
				p.quit(t)
			})
		}
	}
}

// Frames that spill into the WAL during a transaction can meet a full disk
// too. The statement fails, and so must the whole transaction.
func TestAFullDiskInsideATransaction(t *testing.T) {
	for _, b := range injectable(t) {
		t.Run(b.name, func(t *testing.T) {
			path := seeded(t, 2)
			f := newFaults(t, path)
			p := b.open(t, f.env, path+journalOpen)
			p.want(t, "PRAGMA cache_size = 2")
			p.want(t, "BEGIN IMMEDIATE")
			p.want(t, body(3))
			f.inject(t, "write wal 2+ "+noSpace)
			p.wantCode(t, body(4), full)
			f.clear(t)
			_ = p.do(t, "ROLLBACK")
			p.want(t, "SELECT count(*) FROM parent", "[2]")
			survives(t, path, 2, 2)
			p.want(t, transaction(3))
			survives(t, path, 3, 3)
			p.quit(t)
		})
	}
}

// A checkpoint that fails loses nothing, because the WAL stays as it is until
// the main file is synced. One that a commit started by itself does not make
// the commit fail.
func TestAFailedCheckpointKeepsTheWAL(t *testing.T) {
	for _, c := range []struct {
		name, fault string
		code        int
	}{
		{"disk full", "write main 2 " + noSpace, full},
		{"I/O error", "write main 1 " + broken, ioWrite},
		{"failed sync", "sync main 1 " + broken, ioSync},
		{"failed truncation", "truncate wal 1 " + broken, ioTruncate},
	} {
		for _, b := range injectable(t) {
			t.Run(b.name+" "+c.name, func(t *testing.T) {
				t.Parallel()
				path := seeded(t, 2)
				f := newFaults(t, path)
				p := b.open(t, f.env, path+journalOpen)
				p.want(t, transaction(3))
				f.inject(t, c.fault)
				p.wantCode(t, "PRAGMA wal_checkpoint(TRUNCATE)", c.code)
				f.clear(t)
				survives(t, path, 3, 3)
				p.want(t, transaction(4))
				survives(t, path, 4, 4)

				if c.code != ioTruncate {
					p.want(t, "PRAGMA wal_autocheckpoint = 1")
					f.inject(t, c.fault)
					p.want(t, transaction(5))
					f.clear(t)
					survives(t, path, 5, 5)
				} else {
					p.want(t, transaction(5))
				}

				p.want(t, "PRAGMA wal_checkpoint(TRUNCATE)", "[0, 0, 0]")
				alone := copyFiles(t, path)
				must(t, os.Remove(alone+"-wal"))
				must(t, os.Remove(alone+"-shm"))
				survives(t, alone, 5, 5)
				p.quit(t)
			})
		}
	}
}

// A read error must not pass for the end of the rows. SQLite takes EIO for a
// damaged file and reports others as they are.
func TestAFailedReadIsReported(t *testing.T) {
	for _, c := range []struct {
		file  string
		errno syscall.Errno
		code  int
	}{{"main", syscall.EIO, corrupt}, {"main", syscall.ESTALE, ioRead}, {"wal", syscall.EIO, corrupt}, {"wal", syscall.ESTALE, ioRead}} {
		for _, b := range injectable(t) {
			t.Run(fmt.Sprint(b.name, " ", c.file, " ", c.code), func(t *testing.T) {
				path, n := seeded(t, 30), 30
				writer := b.open(t, nil, path+journalOpen) // keeps the WAL there
				for ; c.file == "wal" && n < 60; n++ {
					writer.want(t, transaction(n+1))
				}
				f := newFaults(t, path)
				p := b.open(t, f.env, path+journalOpen)
				f.inject(t, fmt.Sprintf("read %s 40 %d", c.file, int(c.errno)))
				o := p.do(t, "SELECT txn, n FROM child WHERE pad <> ''")
				if o.Code != c.code || len(o.Rows) == 0 || len(o.Rows) >= 8*n {
					t.Fatalf("code %d after %d of %d rows, want code %d", o.Code, len(o.Rows), 8*n, c.code)
				}
				f.clear(t)
				if got, err := p.examine(t); err != nil || got != n {
					t.Fatalf("afterwards: %d transactions, %v", got, err)
				}
				p.quit(t)
				writer.quit(t)
			})
		}
	}
}

// internal/journal reports each refused Recommendation, keeps none of it,
// leaves the write lock free and serves the same keys once the disk works.
func TestTheJournalOutlivesAFailingDisk(t *testing.T) {
	for _, b := range injectable(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			path := newJournal(t)
			f := newFaults(t, path)
			p, other := b.race(t, f.env, path), builds(t)[0].race(t, nil, path)
			acked := map[string]int64{}
			for i, fault := range []string{"write wal 1+ " + noSpace, "write wal 4+ " + noSpace, "write wal 2+ " + broken, "sync wal 1+ " + broken} {
				if a := p.serve(t, fmt.Sprintf("before-%d", i)); a.Error != "" || a.ID == 0 {
					t.Fatalf("before %s: %+v", fault, a)
				} else {
					acked[fmt.Sprintf("before-%d", i)] = a.ID
				}
				f.inject(t, fault)
				key := func(n int) string { return fmt.Sprintf("refused-%d-%d", i, n) }
				// More than the pool keeps, so a leaked connection would show.
				for n := range 20 {
					if a := p.serve(t, key(n)); a.Error == "" || a.ID != 0 || a.Replayed {
						t.Fatalf("%s: %+v", fault, a)
					}
				}
				f.clear(t)
				kept(t, storedKeys(t, path), acked, map[bool]int{true: 1}[strings.HasPrefix(fault, "sync")])
				between := fmt.Sprintf("between-%d", i)
				a := other.serve(t, between)
				if a.Error != "" || a.ID == 0 {
					t.Fatalf("another process after %s: %+v", fault, a)
				}
				acked[between] = a.ID
				for n := range 20 {
					a := p.serve(t, key(n))
					if a.Error != "" || a.ID == 0 || a.Replayed {
						t.Fatalf("repeated after %s: %+v", fault, a)
					}
					acked[key(n)] = a.ID
				}
				kept(t, storedKeys(t, path), acked, 0)
			}
			p.quit(t)
			other.quit(t)
			kept(t, storedKeys(t, path), acked, 0)
		})
	}
}

// So does internal/store with the collector's windows.
func TestTheCollectorOutlivesAFailingDisk(t *testing.T) {
	for _, b := range injectable(t) {
		t.Run(b.name, func(t *testing.T) {
			t.Parallel()
			path := newDatabase(t)
			f := newFaults(t, path)
			p := b.start(t, f.env, "collect", path)
			p.read(t, "ready", new(any))
			acked, ts := map[int64]int64{}, int64(0)
			store := func(fails bool) {
				t.Helper()
				w := p.store(t, ts)
				if fails != (w.Error != "") || !fails && w.Rows != 40 {
					t.Fatalf("%+v, want an error: %v", w, fails)
				}
				if !fails {
					acked[ts] = ts
				}
			}
			for _, fault := range []string{"write wal 1+ " + noSpace, "write wal 2+ " + broken, "sync wal 1+ " + broken} {
				ts += 300
				store(false)
				ts += 300
				f.inject(t, fault)
				for range 5 {
					store(true)
				}
				f.clear(t)
				kept(t, storedWindows(t, path), acked, map[bool]int{true: 1}[strings.HasPrefix(fault, "sync")])
				store(false)
				kept(t, storedWindows(t, path), acked, 0)
			}
			p.quit(t)
		})
	}
}

// A restored copy whose WAL cannot be brought into the main file must not pass
// its check, and passes it later with nothing lost. The faults stay, because
// opening the copy checkpoints it once already and nobody hears if that fails.
func TestAFailedRestoreCheckLosesNothing(t *testing.T) {
	restored := newJournal(t)
	p := builds(t)[0].race(t, nil, restored)
	acked := map[string]int64{}
	for n := range 10 {
		key := fmt.Sprintf("key-%d", n)
		acked[key] = p.serve(t, key).ID
	}
	p.kill(t)
	for _, c := range []struct {
		fault string
		code  int
	}{
		{"write main 1+ " + noSpace, full},
		{"write main 1+ " + broken, ioWrite},
		{"sync main 1+ " + broken, ioSync},
		{"truncate wal 1 " + broken, ioTruncate},
	} {
		for _, b := range injectable(t) {
			t.Run(b.name+" "+c.fault, func(t *testing.T) {
				t.Parallel()
				path := copyFiles(t, restored)
				f := newFaults(t, path)
				f.inject(t, c.fault)
				_, _, err := b.run(f.env, "check", path)
				if err == nil || !strings.Contains(err.Error(), "journal: checkpoint: ") || !strings.Contains(err.Error(), fmt.Sprintf("(%d)", c.code)) {
					t.Fatalf("the check = %v, want code %d", err, c.code)
				}
				f.clear(t)
				kept(t, storedKeys(t, path), acked, 0)
				_, _, err = b.run(f.env, "check", path)
				must(t, err)
				if _, err := os.Stat(path + "-wal"); err == nil && walSize(t, path) != 0 {
					t.Error("the checked copy still needs its WAL")
				}
				kept(t, storedKeys(t, path), acked, 0)
			})
		}
	}
}
