//go:build !bloodsqlite

package sqlitedriver

import (
	"database/sql/driver"

	"modernc.org/sqlite"
)

func base(dsn string) (driver.Connector, error) { return sqlite.NewConnector(dsn) }
