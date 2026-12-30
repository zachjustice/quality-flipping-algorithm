package sqlitedriver

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
)

// A second driver would be something to fall back to, and its copy of SQLite
// would drop this one's file locks.
func TestABuildRegistersOneDriver(t *testing.T) {
	if got := sql.Drivers(); !slices.Equal(got, []string{Name}) {
		t.Fatalf("registered drivers = %q, want only %q", got, Name)
	}
	connector, err := NewConnector(filepath.Join(t.TempDir(), "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	byName, err := sql.Open(Name, "a.db")
	if err != nil {
		t.Fatal(err)
	}
	defer byName.Close()
	if connector.Driver() != byName.Driver() {
		t.Errorf("NewConnector uses %T and Name %T", connector.Driver(), byName.Driver())
	}
}
