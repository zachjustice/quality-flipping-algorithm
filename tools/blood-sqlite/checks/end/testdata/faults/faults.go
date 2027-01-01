// Package faults has statements that only the reference driver accepts, among
// some that both do. TestTheAuditFindsFaults reads the marks.
package faults

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const insert = "INSERT INTO t(a, b) VALUES (?, ?)"

func Run(ctx context.Context, db *sql.DB, table, condition string, now time.Time, all []any) {
	db.Exec(insert, 1, 2)
	db.Exec("DELETE FROM t; DELETE FROM u;")
	db.QueryRow("SELECT ?1, ?3, ?1", 1, 2, 3)
	db.Query("SELECT '?', \"?\", a -- ?\n /* ? */ FROM t WHERE a = ?", 1)
	db.Exec("DELETE FROM "+table+" WHERE a = ?", 1)
	db.Exec(fmt.Sprintf("DELETE FROM %s WHERE a LIKE '%%?' AND b = ?", table), 1)
	db.Query("SELECT ';:name'; -- done")
	db.Query("SELECT ? AS col$name", 1)
	db.Query("SELECT ? /* :x", 1)
	db.Query("SELECT 1; /* cleanup")

	db.QueryRow("SELECT ?1, :é", 1)                          // want named placeholder
	db.Query("SELECT 1; SELECT 2")                           // want query of a script
	db.QueryRow("SELECT :value", 1)                          // want named placeholder
	db.Exec(insert, 1, 2, 3)                                 // want 2 parameters, 3 arguments
	db.ExecContext(ctx, insert+" ON CONFLICT DO NOTHING", 1) // want 2 parameters, 1 arguments
	db.QueryRow("SELECT ?1, ?3, ?1", 1, 2, 3, 4)             // want 3 parameters, 4 arguments
	db.Query("SELECT '?' FROM t", 1)                         // want 0 parameters, 1 arguments
	db.Exec("DELETE FROM t WHERE a = ?", now)                // want argument 1 is a time.Time
	db.Exec("DELETE FROM t WHERE a = ?", &now)               // want argument 1 is a time.Time
	db.Exec("DELETE FROM t WHERE a = ?", sql.Named("a", 1))  // want argument 1 is a database/sql.NamedArg
	db.Exec("DELETE FROM t; DELETE FROM u WHERE a = ?", 1)   // want arguments to a script

	// Only running these can tell.
	db.Exec(insert, all...)
	db.Exec("DELETE FROM t WHERE "+condition, 1)
	db.Exec(condition, 1)
}
