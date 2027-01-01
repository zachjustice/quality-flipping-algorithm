package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
)

// A script holds statements separated by empty lines, all run on one
// connection. Lines starting with "--" describe the statement below them:
//
//	-- what it shows
//	-- args [1, 2.5, "text", null, {"blob": "00ff"}]
//	-- want ok | changes 1 | none | [1, "text"] | code 2067 MESSAGE
//
// Each statement needs a want. Give one per row for a query, spelled as
// literal does. The transcript has the rest of what the driver returned.
type statement struct {
	name, text string
	args       []any
	want       []string
}

func parseScript(script string) (all []statement, err error) {
	for block := range strings.SplitSeq(script, "\n\n") {
		var s statement
		var text []string
		for line := range strings.Lines(strings.Trim(block, "\n")) {
			line = strings.TrimSuffix(line, "\n")
			comment, ok := strings.CutPrefix(line, "-- ")
			if !ok {
				text = append(text, line)
				continue
			}
			if want, ok := strings.CutPrefix(comment, "want "); ok {
				s.want = append(s.want, want)
			} else if args, ok := strings.CutPrefix(comment, "args "); ok {
				if s.args, err = parseArgs(args); err != nil {
					return nil, fmt.Errorf("%s: %w", line, err)
				}
			} else {
				s.name = strings.TrimSpace(s.name + " " + comment)
			}
		}
		s.text = strings.Join(text, "\n")
		if s.text == "" {
			continue // a heading
		}
		if len(s.want) == 0 {
			return nil, fmt.Errorf("no want for %s", s.text)
		}
		all = append(all, s)
	}
	if len(all) == 0 {
		return nil, errors.New("an empty script")
	}
	return all, nil
}

func parseArgs(text string) ([]any, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var args []any
	if err := decoder.Decode(&args); err != nil {
		return nil, err
	}
	for i, arg := range args {
		switch arg := arg.(type) {
		case nil, string:
		case json.Number:
			if n, err := arg.Int64(); err == nil {
				args[i] = n
			} else if f, err := arg.Float64(); err == nil {
				args[i] = f
			} else {
				return nil, err
			}
		case map[string]any:
			text, ok := arg["blob"].(string)
			b, err := hex.DecodeString(text)
			if !ok || err != nil || len(arg) != 1 {
				return nil, fmt.Errorf("argument %v", arg)
			}
			args[i] = b
		default:
			return nil, fmt.Errorf("argument %v", arg)
		}
	}
	return args, nil
}

var (
	returnsRows = regexp.MustCompile(`(?is)^\s*(SELECT|WITH|EXPLAIN|PRAGMA\s+\w+\s*(\(|$))|\bRETURNING\b`)
	writes      = regexp.MustCompile(`(?i)^\s*(INSERT|REPLACE|UPDATE|DELETE)\b`)
	errorSuffix = regexp.MustCompile(` \(\d+\)$`)
)

// outcome is all that a statement returned. Message is SQLite's own text.
type outcome struct {
	Columns []string `json:",omitempty"`
	Rows    []string `json:",omitempty"`
	Changes *int64   `json:",omitempty"`
	RowID   *int64   `json:",omitempty"`
	Code    int      `json:",omitempty"`
	Message string   `json:",omitempty"`
}

func (s statement) run(ctx context.Context, conn *sql.Conn) (o outcome, err error) {
	if returnsRows.MatchString(s.text) {
		o.Columns, o.Rows, err = query(ctx, conn, s.text, s.args...)
	} else {
		var result sql.Result
		if result, err = conn.ExecContext(ctx, s.text, s.args...); err == nil && writes.MatchString(s.text) {
			changes, changesErr := result.RowsAffected()
			o.Changes = &changes
			if err = changesErr; err == nil && strings.HasPrefix(strings.ToUpper(s.text), "INSERT") {
				id, idErr := result.LastInsertId()
				o.RowID, err = &id, idErr
			}
		}
	}
	if err == nil {
		return o, nil
	}
	var coded interface{ Code() int }
	if !errors.As(err, &coded) {
		return o, err // not SQLite's
	}
	// The reference writes "GENERAL: MESSAGE (CODE)", Blood "sqlite: MESSAGE (CODE)".
	o.Code = coded.Code()
	_, o.Message, _ = strings.Cut(errorSuffix.ReplaceAllString(err.Error(), ""), ": ")
	return o, nil
}

// got spells the outcome as a want.
func (o outcome) got() []string {
	switch {
	case o.Code != 0:
		return []string{fmt.Sprintf("code %d %s", o.Code, o.Message)}
	case len(o.Rows) > 0:
		return o.Rows
	case o.Columns != nil:
		return []string{"none"}
	case o.Changes != nil:
		return []string{fmt.Sprintf("changes %d", *o.Changes)}
	}
	return []string{"ok"}
}

// runScript prints a transcript and fails if any statement did not do what its
// want says.
func runScript(ctx context.Context, script, dsn string) error {
	statements, err := parseScript(script)
	if err != nil {
		return err
	}
	db, err := sql.Open(sqlitedriver.Name, dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var wrong bytes.Buffer
	for _, s := range statements {
		o, err := s.run(ctx, conn)
		if err != nil {
			return fmt.Errorf("%s: %s: %w", s.name, s.text, err)
		}
		if err := print(s.name, o); err != nil {
			return err
		}
		if got := o.got(); !slices.Equal(got, s.want) {
			fmt.Fprintf(&wrong, "\n%s\n%s\n got  %s\n want %s", s.name, s.text,
				strings.Join(got, "\n      "), strings.Join(s.want, "\n      "))
		}
	}
	if wrong.Len() > 0 {
		return errors.New("unexpected results" + wrong.String())
	}
	return nil
}
