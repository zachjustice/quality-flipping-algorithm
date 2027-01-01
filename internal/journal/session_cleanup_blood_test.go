//go:build bloodsqlite

package journal

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

// SQLite rolls the whole transaction back when it interrupts a write. A body
// that carries on regardless must not have the rest committed one by one. The
// reference driver would do that, so this is no shared test.
func TestABodyCannotOutliveItsTransaction(t *testing.T) {
	j, connector := newFaultyJournal(t)
	ctx := context.Background()
	err := withImmediateTx(ctx, j.db, func(ctx context.Context, conn *sql.Conn) error {
		const insert = "INSERT INTO writes (n) VALUES (?)"
		if _, err := conn.ExecContext(ctx, insert, 1); err != nil {
			return err
		}
		short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
		defer cancel()
		if _, err := conn.ExecContext(short, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n)
			INSERT INTO writes (n) SELECT i FROM n WHERE i < 0 OR i = 5`); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("endless write = %v", err)
		}
		if _, err := conn.ExecContext(ctx, insert, 2); err == nil {
			t.Error("a write ran after its transaction had ended")
		}
		return nil
	})
	var coded interface{ Code() int }
	if !errors.As(err, &coded) || coded.Code() != 516 {
		t.Errorf("transaction = %v, want code 516 from its commit", err)
	}
	leftNothing(t, j, 0)
	if connector.opened != 1 {
		t.Errorf("%d connections opened, want the first to stay usable", connector.opened)
	}
}
