//go:build bloodsqlite

package sqlitedriver

import (
	"database/sql/driver"

	"github.com/zachjustice/quality-flipping-algorithm/internal/bloodsqlite"
)

func base(dsn string) (driver.Connector, error) { return bloodsqlite.NewConnector(dsn) }
