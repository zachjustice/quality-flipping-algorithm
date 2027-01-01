package journal

import (
	"database/sql"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// tools/blood-sqlite/checks/V1.sh uses these to compare the drivers. One leaves
// each upgraded journal and its backup behind, the other upgrades such a backup,
// written by another build, instead of a journal this build has seeded.
var (
	keepGoldenUpgrades = flag.String("keep-golden-upgrades", "", "existing directory to leave the journals of TestUpgradeFromEveryGolden in")
	goldenBackups      = flag.String("golden-backups", "", "a -keep-golden-upgrades directory whose backups TestUpgradeFromEveryGolden upgrades")
)

// oldestGolden is the first schema this binary upgrades. Raise it when deleting
// that version's step, golden and fixture.
const oldestGolden = 13

// TestUpgradeFromEveryGolden takes a populated journal of every retained
// version through all its steps at once, as Open does for an operator who
// skipped releases. TestUpgradeFromPreviousGolden covers only the last step.
func TestUpgradeFromEveryGolden(t *testing.T) {
	captureNotice(t)
	fixedClock(t)
	t.Cleanup(func() { uuid.SetRand(nil) })
	goldens, err := filepath.Glob(filepath.Join("testdata", "schema_v*.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(goldens) != SchemaVersion-oldestGolden+1 {
		t.Fatalf("%d goldens, want one for each version from %d to %d", len(goldens), oldestGolden, SchemaVersion)
	}
	fresh, err := Open(filepath.Join(t.TempDir(), "fresh.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	want := schemaStructure(t, fresh.db.DB)

	for from := oldestGolden; from <= SchemaVersion; from++ {
		t.Run(fmt.Sprintf("v%d", from), func(t *testing.T) {
			dir := t.TempDir()
			if *keepGoldenUpgrades != "" {
				dir = filepath.Join(*keepGoldenUpgrades, fmt.Sprintf("v%d", from))
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			// The Character upgrade mints ids.
			uuid.SetRand(rand.New(rand.NewSource(1)))
			path := filepath.Join(dir, "journal.db")
			if *goldenBackups != "" {
				copyKeptBackup(t, filepath.Join(*goldenBackups, fmt.Sprintf("v%d", from)), path, from)
			}
			header, golden := readGolden(t, from)
			if header != from {
				t.Fatalf("%s declares version %d", goldenPath(from), header)
			}
			db, err := sql.Open(sqlitedriver.Name, path+"?_foreign_keys=on&_journal_mode=WAL")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			if *goldenBackups == "" {
				if _, err := db.Exec(golden + fmt.Sprintf("PRAGMA user_version = %d", from)); err != nil {
					t.Fatal(err)
				}
				fixture, ok := upgradeFixtures[from]
				if !ok {
					t.Fatalf("no upgradeFixtures entry for version %d", from)
				}
				fixture(t, db)
			}

			renames, columns := upgradeRenames(from), keptColumns(t, db, from, SchemaVersion)
			before, counters := rowDigest(t, db, columns, nil), autoincrementCounters(t, db, renames)
			var options []Option
			owners, err := legacyPortfolioOwners(t.Context(), db)
			if err != nil {
				t.Fatal(err)
			}
			if from < 22 && len(owners) > 0 {
				hash, err := ParseAccountHash(legacyIdentityMappedHash)
				if err != nil {
					t.Fatal(err)
				}
				mapping, err := NewLegacyCharacterMapping("u1", hash, "Legacy Main")
				if err != nil {
					t.Fatal(err)
				}
				options = append(options, WithLegacyCharacterMapping(mapping))
			}
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			j, err := Open(path, options...)
			if err != nil {
				t.Fatal(err)
			}
			defer j.Close()
			if got := userVersion(t, path); got != SchemaVersion {
				t.Errorf("user_version = %d, want %d", got, SchemaVersion)
			}
			if got := schemaStructure(t, j.db.DB); got != want {
				t.Errorf("structure differs from a fresh journal's: %s", firstDifference(got, want))
			}
			if after := rowDigest(t, j.db.DB, columns, renames); after != before {
				t.Errorf("rows changed:\nbefore:\n%s\nafter:\n%s", before, after)
			}
			if after := autoincrementCounters(t, j.db.DB, nil); after != counters {
				t.Errorf("AUTOINCREMENT counters = %s, want %s", after, counters)
			}
		})
	}
}

// copyKeptBackup copies the journal that TestUpgradeFromEveryGolden kept in dir
// as it was before its upgrade. One at the current version has no backup.
func copyKeptBackup(t *testing.T, dir, path string, version int) {
	t.Helper()
	name := filepath.Join(dir, "journal.db")
	if version < SchemaVersion {
		backups := backupsOf(t, name)
		if len(backups) != 1 {
			t.Fatalf("backups of %s = %q, want one", name, backups)
		}
		name = backups[0]
	}
	if err := os.WriteFile(path, readFile(t, name), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := userVersion(t, path); got != version {
		t.Fatalf("%s is at version %d, want %d", name, got, version)
	}
}
