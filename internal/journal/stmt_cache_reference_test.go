//go:build !bloodsqlite

package journal

import "modernc.org/sqlite"

// newCacheTestConnector is the driver under the statement cache's tests.
var newCacheTestConnector = sqlite.NewConnector
