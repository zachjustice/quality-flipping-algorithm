//go:build bloodsqlite

package v3

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// rootPage returns the offset and the content of the first page of a table or
// an index.
func rootPage(t *testing.T, path, name string) (int64, []byte) {
	t.Helper()
	db, err := sql.Open(sqlitedriver.Name, path+plainOpen)
	must(t, err)
	var page, size int64
	err = db.QueryRow("SELECT rootpage, (SELECT page_size FROM pragma_page_size) FROM sqlite_schema WHERE name = ?", name).Scan(&page, &size)
	must(t, errors.Join(err, db.Close()))
	return (page - 1) * size, read(t, path)[(page-1)*size : page*size]
}

func overwrite(t *testing.T, path string, at int64, page []byte) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	must(t, err)
	_, err = f.WriteAt(page, at)
	must(t, errors.Join(err, f.Close()))
}

func damageTable(t *testing.T, path string) {
	t.Helper()
	at, page := rootPage(t, path, "ge_offers")
	overwrite(t, path, at, bytes.Repeat([]byte{0xa5}, len(page)))
}

// staleIndex leaves an index without the entry of the newest row. The tables
// stay readable, so only integrity_check can tell.
func staleIndex(t *testing.T, path string) {
	t.Helper()
	at, page := rootPage(t, path, "security_events_time")
	edit(t, path, "INSERT INTO security_events VALUES ('unindexed', 9, NULL, NULL, 'x', 'success', NULL, '{}')")
	overwrite(t, path, at, page)
}

// Every refusal is the same from both builds, says why, and leaves the journal
// and the destination as they were.
func TestRefusalsMatch(t *testing.T) {
	start := fixture(t)
	stripe, _ := customer(t)
	statements := func(all ...string) func(*testing.T, string) {
		return func(t *testing.T, path string) { t.Helper(); edit(t, path, all...) }
	}
	orphan := statements("DELETE FROM ge_offers WHERE uuid = 'alice-offer' AND character_id = 'alice-main'")
	version := func(n int) func(*testing.T, string) {
		return statements(fmt.Sprintf("PRAGMA user_version = %d", n))
	}
	garbage := func(t *testing.T, path string) {
		t.Helper()
		must(t, os.WriteFile(path, bytes.Repeat([]byte("not a journal\n"), 1000), 0o600))
	}
	backup, export, erase := backupArgs("out"), []string{"journal", "export-research", "--out", "out/research.db"}, deleteArgs(alice)
	for _, tc := range []struct {
		name  string
		spoil func(*testing.T, string)
		args  []string // or nil for restore-check of a backup of the journal
		want  string
	}{
		{"restore a damaged table", damageTable, nil, "integrity check failed"},
		{"restore a stale index", staleIndex, nil, "integrity check failed"},
		{"restore an orphan", orphan, nil, "foreign key check found"},
		{"restore a newer version", version(journal.SchemaVersion + 1), nil, "version"},
		{"restore what is no database", garbage, nil, "not a database"},
		{"back up a damaged table", damageTable, backup, "journal_path: snapshot failed"},
		{"back up an older version", version(journal.SchemaVersion - 1), backup, "incompatible user_version"},
		{"export a damaged table", damageTable, export, "malformed"},
		{"export an older version", version(journal.SchemaVersion - 1), export, "user_version"},
		{"export an orphan", orphan, export, "FOREIGN KEY constraint failed"},
		{"delete a referenced Account", statements("CREATE TABLE later (user_id TEXT REFERENCES users)", "INSERT INTO later VALUES ('"+alice+"')"), erase, "The Account was not erased"},
		{"delete from a damaged table", damageTable, erase, "malformed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var reports [2]string
			for i, b := range builds(t) {
				s := newSite(t, start)
				s.stripe = stripe
				tc.spoil(t, s.journal)
				before, args := read(t, s.journal), tc.args
				if args == nil {
					args = []string{"accounts", "restore-check", "--backup", s.wrap(t, s.journal, journal.SchemaVersion), "--identity", "identity.txt", "--destination", "out/restored.db"}
				}
				out, ok := s.flip(t, b, args...)
				if ok || !strings.Contains(out, tc.want) {
					t.Errorf("the %s: succeeded %v, want %q: %s", b.name, ok, tc.want, out)
				}
				if tc.args == nil {
					anonymous(t, out)
				}
				if left := slices.DeleteFunc(names(t, s.path("out")), func(name string) bool { return name == "research.db.lock" }); len(left) != 0 {
					t.Errorf("the %s left %q at the destination", b.name, left)
				}
				if left := names(t, s.path("state")); !slices.Equal(left, []string{"journal.db"}) {
					t.Errorf("the %s left %q beside the journal", b.name, left)
				}
				if !bytes.Equal(read(t, s.journal), before) {
					t.Errorf("the %s changed the journal", b.name)
				}
				reports[i] = out
			}
			same(t, "the candidate's report", reports[1], reports[0])
		})
	}
}

// One build serves Recommendations while the other backs up. The backup is a
// prefix of what was served, with every Recommendation whole.
func TestABackupDuringWritesIsAPrefix(t *testing.T) {
	pairs(t, func(t *testing.T, writer, copier build) {
		s := newSite(t, nil)
		must(t, os.Remove(s.journal))
		_, err := writer.probe("create", s.journal)
		must(t, err)
		_, err = writer.probe("sql", "../v1/testdata/accounts.sql", s.journal, journalOpen)
		must(t, err)
		// Enough for commits to land while SQLite copies it.
		edit(t, s.journal, "CREATE TABLE padding (data BLOB)", "INSERT INTO padding VALUES (randomblob(100000000))")
		p := writer.start(t, "race", s.journal, "0")
		serve := func(n int) {
			t.Helper()
			_, err := fmt.Fprintf(p.in, "key-%05d\n", n)
			must(t, err)
			var answer struct{ Error string }
			p.read(t, "served", &answer)
			if answer.Error != "" {
				t.Fatalf("key %d: %s", n, answer.Error)
			}
		}
		served := 0
		for ; served < 5; served++ {
			serve(served)
		}
		cmd, out := s.command(t.Context(), copier, backupArgs("out")...)
		must(t, cmd.Start())
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		// The copy has begun once its file grows, and goes on if it grows after
		// a commit.
		copied := func() int64 {
			found := glob(t, s.path("state/.journal-snapshot-*/journal.db"))
			if len(found) == 0 {
				return 0
			}
			info, err := os.Stat(found[0])
			if err != nil {
				return 0
			}
			return info.Size()
		}
		during := 0
		for running := true; running; {
			select {
			case err := <-ended:
				if err != nil {
					t.Fatalf("backup: %v\n%s", err, out)
				}
				running = false
			default:
				size := copied()
				if size == 0 {
					time.Sleep(time.Millisecond)
					continue
				}
				if served < 400 {
					serve(served)
					served++
				}
				if copied() > size {
					during++
				}
			}
		}
		p.quit(t)
		if during == 0 {
			t.Fatal("no commit landed while the copy grew")
		}

		path, contents := s.decrypted(t, s.only(t, "out"))
		if contents.Manifest.SchemaVersion != journal.SchemaVersion {
			t.Errorf("manifest %+v", contents.Manifest)
		}
		want(t, path, "PRAGMA quick_check", "ok")
		want(t, path, "PRAGMA foreign_key_check")
		want(t, path, "PRAGMA user_version", fmt.Sprint(journal.SchemaVersion))
		keys := list(t, path, `SELECT r.request_key, json_extract(r.response_json, '$.recommendation_id') = r.recommendation_id,
			(SELECT count(*) FROM suggestions s WHERE s.recommendation_id = r.recommendation_id) FROM recommendations r ORDER BY r.recommendation_id`)
		for n, row := range keys {
			if row != fmt.Sprintf("key-%05d|1|2", n) {
				t.Fatalf("Recommendation %d of the backup is %s", n, row)
			}
		}
		if len(keys) < 5 || len(keys) >= served {
			t.Errorf("the backup has %d of %d keys, want the 5 from before it and not all", len(keys), served)
		}
		if left := names(t, s.path("state")); !slices.Equal(left, []string{"journal.db"}) {
			t.Errorf("beside the journal: %q", left)
		}
	})
}

// One build holds the journal's write lock or an old snapshot while the other
// operates on it.
func TestOperationsWhileAnotherProcessHoldsTheJournal(t *testing.T) {
	start := fixture(t)
	pairs(t, func(t *testing.T, holder, operator build) {
		s := newSite(t, start)
		p := holder.start(t, "session", s.journal+journalOpen)
		before := dump(t, s.journal)

		// An open transaction does not stop a backup and is not in it.
		p.do(t, "BEGIN IMMEDIATE", addUser(carol, "carol"))
		artifact, _ := s.backup(t, operator, "during")
		copied, _ := s.decrypted(t, artifact)
		want(t, copied, "SELECT display_name FROM users ORDER BY 1", "alice display", "bob display")
		// It does stop a deletion, which has not even recorded a receipt yet.
		ledger := read(t, s.path("ledger.json"))
		out, ok := s.flip(t, operator, deleteArgs(alice)...)
		if ok || !strings.Contains(out, "database is locked") {
			t.Fatalf("a deletion beside a writer: %v %s", ok, out)
		}
		same(t, "the ledger after the refusal", string(read(t, s.path("ledger.json"))), string(ledger))
		same(t, "after the refusal", dump(t, s.journal), before)
		p.do(t, "ROLLBACK")

		// A reader keeps the deletion's frames in the WAL.
		p.do(t, "BEGIN", "SELECT count(*) FROM users")
		out = s.succeeds(t, operator, deleteArgs(alice)...)
		if !strings.Contains(out, "Recorded Deletion receipt") || !strings.Contains(out, "Erased Account") {
			t.Errorf("the repeated deletion: %s", out)
		}
		if got := p.do(t, "SELECT count(*) FROM users"); !slices.Equal(got, []string{"[2]"}) {
			t.Errorf("the old snapshot shows %q Accounts", got)
		}
		if _, err := operator.probe("check", s.journal); err == nil || !strings.Contains(err.Error(), "checkpoint was blocked by another connection") {
			t.Errorf("the check beside a reader: %v", err)
		}
		p.do(t, "COMMIT")
		_, err := operator.probe("check", s.journal)
		must(t, err)
		if info, err := os.Stat(s.journal + "-wal"); err != nil || info.Size() != 0 {
			t.Errorf("the WAL afterwards: %v %v", info, err)
		}
		if got := p.do(t, "SELECT user_id FROM users"); !slices.Equal(got, []string{`["` + bob + `"]`}) {
			t.Errorf("Accounts afterwards: %q", got)
		}
		p.quit(t)
	})
}
