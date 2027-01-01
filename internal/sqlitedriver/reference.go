//go:build !bloodsqlite

package sqlitedriver

import (
	"database/sql/driver"

	"modernc.org/sqlite"
)

// Name is what the build's driver is registered as with database/sql.
const Name = "sqlite"

// NewConnector returns the build's driver for one data source name.
func NewConnector(dsn string) (driver.Connector, error) { return sqlite.NewConnector(dsn) }
