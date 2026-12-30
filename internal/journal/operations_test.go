package journal

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// These tests run the copies, checks and exports of the operator commands
// against real SQLite failures, on whichever driver the build selects.

// openFiles counts this process's descriptors, so that a database left attached
// or a connection left open shows.
func openFiles(t *testing.T) int {
	t.Helper()
	dir, err := os.Open("/dev/fd")
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	names, err := dir.Readdirnames(-1)
	if err != nil {
		t.Fatal(err)
	}
	return len(names)
}

func filesIn(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	return strings.Join(names, " ")
}

// The commit is only in the WAL, so a copy of the main file alone misses it.
// The target's name is a bound value and must not be read as SQL or as a URI.
func TestASnapshotHoldsTheWALWhateverItsPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), `it's a "copy"; %41 #ü --`)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	j, err := Open(filepath.Join(dir, "journal.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer j.Close()
	if _, err := j.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	seedUser(t, j, "late", "late@example.com", "Late", "active", "user", 1)

	users := func(path string) (n int) {
		t.Helper()
		db, err := sql.Open(sqlitedriver.Name, path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow("SELECT count(*) FROM users").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	clone := filepath.Join(t.TempDir(), "clone.db")
	if err := os.WriteFile(clone, readFile(t, j.JournalPath), 0o600); err != nil {
		t.Fatal(err)
	}
	if n := users(clone); n != 0 {
		t.Fatalf("the main file already holds %d Accounts, so this test shows nothing", n)
	}
	s, err := TakeSnapshot(t.Context(), j.JournalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Remove()
	if n := users(s.Path); n != 1 {
		t.Errorf("snapshot holds %d Accounts, want the one in the WAL", n)
	}
}

// Ending the context stops SQLite in the middle of its copy. The plaintext
// goes, nothing keeps the journal busy, and the next snapshot succeeds.
func TestASnapshotStopsWithItsContext(t *testing.T) {
	j := newTestJournal(t)
	if _, err := j.db.Exec("CREATE TABLE padding (data BLOB)"); err != nil {
		t.Fatal(err)
	}
	const size = 128 << 20
	if _, err := j.db.Exec("INSERT INTO padding VALUES (randomblob(?))", size); err != nil {
		t.Fatal(err)
	}
	before := filesIn(t, filepath.Dir(j.JournalPath))

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	copied := int64(-1)
	vacuumSnapshot = func(ctx context.Context, source, target string) error {
		done := make(chan error, 1)
		go func() { done <- vacuumInto(ctx, source, target) }()
		for {
			if info, err := os.Stat(target); err == nil && info.Size() > 0 {
				cancel()
				err := <-done
				if info, statErr := os.Stat(target); statErr == nil {
					copied = info.Size()
				}
				return err
			}
			select {
			case err := <-done:
				t.Error("the copy ended before it could be cancelled")
				return err
			case <-time.After(time.Millisecond):
			}
		}
	}
	t.Cleanup(func() { vacuumSnapshot = vacuumInto })
	if s, err := TakeSnapshot(ctx, j.JournalPath); !errors.Is(err, context.Canceled) {
		t.Fatalf("TakeSnapshot = %v, %v, want the cancellation", s, err)
	}
	if copied < 0 || copied >= size {
		t.Errorf("the copy stopped at %d bytes, want fewer than %d", copied, size)
	}
	if got := filesIn(t, filepath.Dir(j.JournalPath)); got != before {
		t.Errorf("beside the journal: %s, want %s", got, before)
	}
	// A read transaction left behind would block this checkpoint.
	seedUser(t, j, "next", "next@example.com", "Next", "active", "user", 1)
	if err := j.CheckRestoredCopy(t.Context()); err != nil {
		t.Errorf("the journal afterwards: %v", err)
	}

	vacuumSnapshot = vacuumInto
	s, err := TakeSnapshot(t.Context(), j.JournalPath)
	if err != nil {
		t.Fatalf("the next snapshot: %v", err)
	}
	if err := s.Remove(); err != nil {
		t.Error(err)
	}
}

// damageTable overwrites the first page of the users table. The file still
// opens and reports its version, so only quick_check can tell.
func damageTable(t *testing.T, path string) {
	t.Helper()
	db, err := sql.Open(sqlitedriver.Name, path)
	if err != nil {
		t.Fatal(err)
	}
	var page, size int64
	err = db.QueryRow("SELECT rootpage, (SELECT page_size FROM pragma_page_size) FROM sqlite_master WHERE name = 'users'").Scan(&page, &size)
	if err = errors.Join(err, db.Close()); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteAt([]byte(strings.Repeat("\xa5", int(size))), (page-1)*size)
	if err = errors.Join(err, f.Close()); err != nil {
		t.Fatal(err)
	}
	if got := userVersion(t, path); got != SchemaVersion {
		t.Fatalf("the damaged copy has version %d, so its version would give it away", got)
	}
}

// SQLite finds the damage in both kinds of copy. A snapshot is personal data
// nobody asked to keep. An upgrade's backup stays for the operator to inspect.
func TestDamagedCopiesFailTheirCheck(t *testing.T) {
	t.Run("snapshot", func(t *testing.T) {
		path := currentJournalWithRow(t)
		vacuumSnapshot = func(ctx context.Context, source, target string) error {
			err := vacuumInto(ctx, source, target)
			damageTable(t, target)
			return err
		}
		t.Cleanup(func() { vacuumSnapshot = vacuumInto })
		if s, err := TakeSnapshot(t.Context(), path); err == nil || !strings.Contains(err.Error(), "quick_check") {
			t.Errorf("TakeSnapshot = %v, %v, want a quick_check failure", s, err)
		}
		if left := snapshotLeftovers(t, path); len(left) != 0 {
			t.Errorf("left %v", left)
		}
	})
	t.Run("upgrade", func(t *testing.T) {
		captureNotice(t)
		path := currentJournalWithRow(t)
		before := readFile(t, path)
		spec := specAhead(addNickname)
		spec.checkBackup = func(backup string, version int) error {
			damageTable(t, backup)
			return checkBackup(backup, version)
		}
		if _, err := openWith(path, spec); err == nil || !strings.Contains(err.Error(), "quick_check") {
			t.Errorf("Open = %v, want a quick_check failure", err)
		}
		if string(readFile(t, path)) != string(before) {
			t.Error("the journal changed")
		}
		if got := backupsOf(t, path); len(got) != 1 {
			t.Errorf("backups = %v, want the failed one", got)
		}
	})
}

// A reader of an older snapshot keeps frames in the WAL, and then the main
// file alone is not the whole restored copy.
func TestARestoredCopyNeedsItsWholeWALCheckpointed(t *testing.T) {
	j := newTestJournal(t)
	if _, err := j.db.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); err != nil {
		t.Fatal(err)
	}
	reader, err := sql.Open(sqlitedriver.Name, j.JournalPath)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	tx, err := reader.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var n int
	if err := tx.QueryRow("SELECT count(*) FROM users").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the reader sees %d Accounts, %v", n, err)
	}
	seedUser(t, j, "restored", "restored@example.com", "Restored", "disabled", "user", 1)

	if err := j.CheckRestoredCopy(t.Context()); err == nil || !strings.Contains(err.Error(), "checkpoint was blocked") {
		t.Fatalf("with a reader in the way = %v, want a blocked checkpoint", err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := j.CheckRestoredCopy(t.Context()); err != nil {
		t.Fatalf("after the reader has gone: %v", err)
	}
	if info, err := os.Stat(j.JournalPath + "-wal"); err != nil || info.Size() != 0 {
		t.Errorf("WAL afterwards: %v, %v, want it empty", info, err)
	}
}

// An export that SQLite refuses or a signal stops has attached the snapshot,
// filled temporary tables and opened a transaction. None of it may outlive
// the call, and the same destination must work afterwards.
func TestAFailedResearchExportLeavesNothingOpen(t *testing.T) {
	// Replaces the Offers by a view of them with another price.
	offers := func(price string) string {
		var columns []string
		for _, table := range researchTables {
			for _, c := range table.columns {
				if table.name == "ge_offers" && c.name != "price" {
					columns = append(columns, c.name)
				}
			}
		}
		return `ALTER TABLE ge_offers RENAME TO real_offers;
			CREATE VIEW ge_offers AS SELECT ` + strings.Join(columns, ", ") + `, ` + price + ` AS price FROM real_offers`
	}
	coded := func(want int) func(error) bool {
		return func(err error) bool {
			var e interface{ Code() int }
			return errors.As(err, &e) && e.Code() == want
		}
	}
	for _, tc := range []struct {
		name, damage string
		at           string
		want         func(error) bool
		// limit ends the export's context. A slow machine needs a later one to
		// get as far as at.
		limit time.Duration
	}{
		{"missing parent", `DELETE FROM ge_offers WHERE user_id = '` + researchBravo + `' AND uuid = 'offer'`,
			"commit", coded(787), time.Minute},
		{"refused row", offers("NULL"), "copy ge_offers", coded(1299), time.Minute},
		{"cancelled write", offers(`(WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n) SELECT count(*) FROM n)`),
			"copy ge_offers", func(err error) bool { return errors.Is(err, context.DeadlineExceeded) }, 250 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sound, broken := researchFixture(t), researchFixture(t)
			db, err := sql.Open(sqlitedriver.Name, broken)
			if err != nil {
				t.Fatal(err)
			}
			_, err = db.Exec(tc.damage) // foreign keys are off
			if err = errors.Join(err, db.Close()); err != nil {
				t.Fatal(err)
			}
			sourceDir, dir := filepath.Dir(broken), t.TempDir()
			out := filepath.Join(dir, "research.db")
			before, files := filesIn(t, sourceDir), openFiles(t)

			for limit := tc.limit; ; limit *= 2 {
				ctx, cancel := context.WithTimeout(t.Context(), limit)
				_, err := ExportResearch(ctx, broken, out, 1)
				cancel()
				if left := filesIn(t, dir); left != "research.db.lock" {
					t.Errorf("at the destination: %s, want only the lock", left)
				}
				if left := filesIn(t, sourceDir); left != before {
					t.Errorf("beside the journal: %s, want %s", left, before)
				}
				if got := openFiles(t); got > files {
					t.Errorf("%d files open, %d before", got, files)
				}
				if err != nil && tc.want(err) && strings.Contains(err.Error(), "research export: "+tc.at+":") {
					break
				}
				if !errors.Is(err, context.DeadlineExceeded) || limit > 30*time.Second {
					t.Fatalf("export = %v, want it to fail at %q", err, tc.at)
				}
			}
			if _, err := ExportResearch(t.Context(), sound, out, 1); err != nil {
				t.Errorf("the same destination afterwards: %v", err)
			}
		})
	}
}
