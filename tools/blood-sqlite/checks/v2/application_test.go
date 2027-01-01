//go:build bloodsqlite

package v2

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func addAccounts(t *testing.T, path string) {
	t.Helper()
	_, _, err := builds(t)[0].run(nil, "sql", filepath.Join("..", "v1", "testdata", "accounts.sql"), path, journalOpen)
	must(t, err)
}

func newJournal(t *testing.T) string {
	t.Helper()
	path := newDatabase(t)
	_, _, err := builds(t)[0].run(nil, "create", path)
	must(t, err)
	addAccounts(t, path)
	return path
}

// race starts a process that serves a Recommendation for each key it is sent.
func (b build) race(t *testing.T, env []string, path string) *process {
	t.Helper()
	p := b.start(t, env, "race", path, "1")
	p.read(t, "ready", new(any))
	return p
}

// served is the answer to a key.
type served struct {
	ID       int64  `json:"id"`
	Replayed bool   `json:"replayed"`
	Conflict bool   `json:"conflict"`
	Error    string `json:"error"`
}

func (p *process) serve(t *testing.T, key string) (a served) {
	t.Helper()
	p.send(t, key)
	p.read(t, "served", &a)
	return a
}

// window is the answer to a time.
type window struct {
	TS    int64  `json:"ts"`
	Rows  int    `json:"rows"`
	Error string `json:"error"`
}

func (p *process) store(t *testing.T, ts int64) (w window) {
	t.Helper()
	p.send(t, fmt.Sprint(ts))
	p.read(t, "stored", &w)
	return w
}

// sound has both builds open their own copy of path, check it and run sql on
// it, and requires the same rows.
func sound(t *testing.T, path, sql string) []string {
	t.Helper()
	var found [2][]string
	for i, b := range builds(t) {
		p := b.open(t, nil, copyFiles(t, path)+journalOpen)
		p.want(t, "PRAGMA integrity_check", `["ok"]`)
		p.want(t, "PRAGMA foreign_key_check")
		o := p.do(t, sql)
		if o.Code != 0 {
			t.Fatalf("%s: %+v", b.name, o)
		}
		p.quit(t)
		found[i] = o.Rows
	}
	if !slices.Equal(found[0], found[1]) {
		t.Fatalf("the builds find %v", found)
	}
	return found[0]
}

// storedKeys returns the id of the Recommendation stored for each key. Each
// must have both of its Suggestions.
func storedKeys(t *testing.T, path string) map[string]int64 {
	t.Helper()
	sql, err := os.ReadFile(filepath.Join("testdata", "served.sql"))
	must(t, err)
	keys := map[string]int64{}
	for _, row := range sound(t, path, string(sql)) {
		var key string
		var id, answered int64
		var suggestions int
		if _, err := fmt.Sscanf(row, "[%q, %d, %d, %d]", &key, &id, &answered, &suggestions); err != nil {
			t.Fatalf("%s: %v", row, err)
		}
		if answered != id || suggestions != 2 || keys[key] != 0 {
			t.Fatalf("a Recommendation is not whole or not the only one for its key: %s", row)
		}
		keys[key] = id
	}
	return keys
}

// storedWindows returns the times of the windows in market.db, which must all
// have their 40 items.
func storedWindows(t *testing.T, path string) map[int64]int64 {
	t.Helper()
	windows := map[int64]int64{}
	for _, row := range sound(t, path, "SELECT ts, count(*), sum(avg_high_price - item_id = ts) FROM five_minute GROUP BY ts") {
		var ts int64
		var items, right int
		if _, err := fmt.Sscanf(row, "[%d, %d, %d]", &ts, &items, &right); err != nil {
			t.Fatalf("%s: %v", row, err)
		}
		if items != 40 || right != 40 {
			t.Fatalf("a window is not whole: %s", row)
		}
		windows[ts] = ts
	}
	return windows
}
