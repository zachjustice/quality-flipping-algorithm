//go:build bloodsqlite

package sqlitedriver

import (
	"database/sql/driver"

	"github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite"
)

// Name is what the build's driver is registered as with database/sql.
const Name = bloodsqlite.Name

// NewConnector returns the build's driver for one data source name.
func NewConnector(dsn string) (driver.Connector, error) { return bloodsqlite.NewConnector(dsn) }
