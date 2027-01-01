package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/zachjustice/quality-flipping-algorithm/internal/sqlitedriver"
	"github.com/zachjustice/quality-flipping-algorithm/internal/store"
)

// session runs the statement in each line of stdin, a JSON string, on one
// connection and answers with its outcome. A test drives several of them to
// decide what happens in which order between processes.
func session(ctx context.Context, dsn string, statements io.Reader) error {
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
	if err := print("ready", nil); err != nil {
		return err
	}
	decoder := json.NewDecoder(statements)
	for {
		var s statement
		if err := decoder.Decode(&s.text); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		o, err := s.run(ctx, conn)
		if err != nil {
			return fmt.Errorf("%s: %w", s.text, err)
		}
		if err := print("answer", o); err != nil {
			return err
		}
	}
}

// collect stores one window of 40 items for each time it reads and answers
// once internal/store says that it is stored.
func collect(path string, times io.Reader) error {
	s, err := store.Open(path)
	if err != nil {
		return err
	}
	defer s.Close()
	if err := print("ready", nil); err != nil {
		return err
	}
	lines := bufio.NewScanner(times)
	for lines.Scan() {
		var ts int64
		if _, err := fmt.Sscan(lines.Text(), &ts); err != nil {
			return err
		}
		window := map[int64]store.Row{}
		for item := int64(1); item <= 40; item++ {
			window[item] = store.Row{AvgHighPrice: ptr(ts + item), HighPriceVolume: item}
		}
		n, err := s.InsertWindow(ts, window)
		answer := map[string]any{"ts": ts, "rows": n}
		if err != nil {
			answer["error"] = err.Error()
		}
		if err := print("stored", answer); err != nil {
			return err
		}
	}
	return lines.Err()
}
