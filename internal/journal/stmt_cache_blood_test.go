//go:build bloodsqlite

package journal

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite"
)

var newCacheTestConnector = bloodsqlite.NewConnector

// withImmediateTxNoWait switches the busy timeout off and on again through the
// cache. SQLite applies that pragma while compiling, so the driver must let it
// recompile a kept statement, or later no-wait writers would wait.
func TestStmtCacheAppliesARepeatedPragma(t *testing.T) {
	base, err := newCacheTestConnector(filepath.Join(t.TempDir(), "cache.db") + "?_busy_timeout=5000")
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(newStmtCacheConnector(base, 8))
	defer db.Close()
	db.SetMaxOpenConns(1)
	for round := range 3 {
		if err := withImmediateTxNoWait(context.Background(), newJournalDB(db), func(ctx context.Context, conn *sql.Conn) error {
			var ms int
			if err := conn.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
				return err
			}
			if ms != 0 {
				t.Errorf("round %d: a no-wait transaction waits %d ms", round, ms)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		var ms int
		if err := db.QueryRow("PRAGMA busy_timeout").Scan(&ms); err != nil || ms != 5000 {
			t.Fatalf("round %d: timeout %d afterwards, %v", round, ms, err)
		}
	}
}
