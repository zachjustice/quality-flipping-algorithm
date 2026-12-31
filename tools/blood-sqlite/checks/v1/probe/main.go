// Command probe is what V1.sh, V2.sh and V3.sh build twice, once with each SQLite
// driver, to compare them. It prints everything a driver returned, so that the same
// command on both builds must print the same.
//
//	probe create JOURNAL             a new journal, as flip creates it
//	probe sql SCRIPT DB [PARAMETERS] runs a script of statements (script.go)
//	probe dump DB...                 every object and row with its storage class
//	probe portfolios JOURNAL         four Portfolios that reuse the same ids
//	probe erase JOURNAL ACCOUNT      deletes an Account
//	probe race JOURNAL WRITER        serves the key on each line of stdin
//	probe market DB                  writes and reads market.db through internal/store
//	probe collect DB                 stores the window of each time on stdin (session.go)
//	probe session DB[PARAMETERS]     runs each statement on stdin (session.go)
//	probe check JOURNAL              checks a restored copy, as flip does
//	probe export JOURNAL OUT         a research export with repeatable ids (export.go)
//
// The journal's tables are named only in testdata, because SQL on them belongs
// to internal/journal.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"os"
	"strings"

	"github.com/google/uuid"

	"github.com/zachjustice/quality-flipping-algorithm/internal/auth"
	"github.com/zachjustice/quality-flipping-algorithm/internal/journal"
	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

func main() {
	if err := run(context.Background(), os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	uuid.SetRand(rand.New(rand.NewSource(1))) // both builds mint the same ids
	if len(args) < 2 {
		return errors.New("usage: probe COMMAND FILE...")
	}
	switch command, args := args[0], args[1:]; {
	case command == "create" && len(args) == 1:
		j, err := journal.Open(args[0])
		if err != nil {
			return err
		}
		return j.Close()
	case command == "sql" && (len(args) == 2 || len(args) == 3):
		script, err := os.ReadFile(args[0])
		if err != nil {
			return err
		}
		return runScript(ctx, string(script), args[1]+strings.Join(args[2:], ""))
	case command == "dump":
		for _, path := range args {
			if err := dump(ctx, path); err != nil {
				return fmt.Errorf("%s: %w", path, err)
			}
		}
		return nil
	case command == "portfolios" && len(args) == 1:
		return portfolios(ctx, args[0])
	case command == "erase" && len(args) == 2:
		j, err := journal.Open(args[0])
		if err != nil {
			return err
		}
		defer j.Close()
		erased, err := j.EraseAccount(ctx, auth.UserID(args[1]), 9_000_000)
		if err != nil {
			return err
		}
		return print("erased", erased)
	case command == "race" && len(args) == 2:
		return race(ctx, args[0], args[1], os.Stdin)
	case command == "market" && len(args) == 1:
		return market(args[0])
	case command == "collect" && len(args) == 1:
		return collect(args[0], os.Stdin)
	case command == "session" && len(args) == 1:
		return session(ctx, args[0], os.Stdin)
	case command == "check" && len(args) == 1:
		j, err := journal.Open(args[0])
		if err != nil {
			return err
		}
		return errors.Join(j.CheckRestoredCopy(ctx), j.Close())
	case command == "export" && len(args) == 2:
		return export(ctx, args[0], args[1])
	}
	return fmt.Errorf("unknown command %q", args)
}

func print(what string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Printf("%s %s\n", what, b)
	return err
}

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// query returns the column names and each row with the types the driver gave.
func query(ctx context.Context, q queryer, text string, args ...any) (columns, lines []string, err error) {
	rows, err := q.QueryContext(ctx, text, args...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	if columns, err = rows.Columns(); err != nil {
		return nil, nil, err
	}
	for rows.Next() {
		values, targets := make([]any, len(columns)), make([]any, len(columns))
		for i := range values {
			targets[i] = &values[i]
		}
		if err := rows.Scan(targets...); err != nil {
			return nil, nil, err
		}
		lines = append(lines, literal(values))
	}
	return columns, lines, rows.Err()
}

// literal spells a row so that no two storage classes look alike.
func literal(values []any) string {
	parts := make([]string, len(values))
	for i, v := range values {
		switch v := v.(type) {
		case nil:
			parts[i] = "null"
		case int64:
			parts[i] = fmt.Sprint(v)
		case float64:
			parts[i] = fmt.Sprint(v)
			if !strings.ContainsAny(parts[i], ".eIN") {
				parts[i] += ".0"
			}
		case string:
			parts[i] = fmt.Sprintf("%q", v)
		case []byte:
			parts[i] = fmt.Sprintf("x'%x'", v)
		default:
			parts[i] = fmt.Sprintf("%T(%v)", v, v)
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func dump(ctx context.Context, path string) error {
	if _, err := os.Stat(path); err != nil { // the driver would create it
		return err
	}
	db, err := sql.Open(sqlitedriver.Name, path+"?_busy_timeout=5000")
	if err != nil {
		return err
	}
	defer db.Close()
	section := func(title, text string) error {
		_, lines, err := query(ctx, db, text)
		if err != nil {
			return fmt.Errorf("%s: %w", text, err)
		}
		_, err = fmt.Printf("# %s\n%s\n", title, strings.Join(lines, "\n"))
		return err
	}
	for _, pragma := range []string{"user_version", "application_id", "encoding", "page_size", "journal_mode", "integrity_check", "foreign_key_check"} {
		if err := section(pragma, "PRAGMA "+pragma); err != nil {
			return err
		}
	}
	if err := section("schema", "SELECT type, name, tbl_name, sql FROM sqlite_schema ORDER BY rowid"); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, "SELECT name FROM sqlite_schema WHERE type = 'table' ORDER BY name")
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return errors.Join(err, rows.Close())
		}
		tables = append(tables, name)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, table := range tables {
		quoted := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		if err := section("columns of "+table, "PRAGMA table_xinfo("+quoted+")"); err != nil {
			return err
		}
		if err := section("rows of "+table, "SELECT * FROM "+quoted); err != nil {
			return err
		}
	}
	return nil
}

// race serves one Recommendation for each key it reads, under a hash that only
// writer 3 does not share, and answers with the outcome.
func race(ctx context.Context, path, writer string, keys io.Reader) error {
	j, err := journal.Open(path)
	if err != nil {
		return err
	}
	defer j.Close()
	u, err := j.ForUser("alice")
	if err != nil {
		return err
	}
	pf, err := u.CharacterPortfolio(ctx, "alice-main")
	if err != nil {
		return err
	}
	hash, item := "same", int64(1)
	if writer == "3" {
		hash, item = "different", 3
	}
	if err := print("ready", writer); err != nil {
		return err
	}
	for {
		var key string
		if _, err := fmt.Fscanln(keys, &key); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		served, err := pf.RecordServedRecommendation(ctx, servedRecord(key, hash),
			[]journal.Suggestion{suggestion(item, 100), suggestion(item+1, 100)},
			func(id int64) ([]byte, error) {
				return fmt.Appendf(nil, `{"recommendation_id":%d,"writer":%s}`, id, writer), nil
			})
		answer := map[string]any{"id": served.RecommendationID, "response": string(served.Response),
			"replayed": served.Replayed, "conflict": errors.Is(err, journal.ErrRequestKeyConflict)}
		if err != nil && !errors.Is(err, journal.ErrRequestKeyConflict) {
			answer["error"] = err.Error()
		}
		if err := print("served", answer); err != nil {
			return err
		}
	}
}
