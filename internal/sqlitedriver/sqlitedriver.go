// Package sqlitedriver decides which SQLite driver a build uses for journal.db
// and market.db. The build tag bloodsqlite selects internal/bloodsqlite, and
// without it the reference driver, modernc.org/sqlite, is used.
//
// The choice is made only when building. Each build links one driver and
// registers it under its own name, so there is nothing to fall back to at run
// time. Two SQLite copies in one process would also drop each other's file
// locks. Everything in cmd and internal, tests included, therefore opens
// databases with Name or NewConnector and never imports a driver itself.
package sqlitedriver
