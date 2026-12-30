// Package sqlitedb opens SQLite databases with the settings Donetick relies on.
// It has no Donetick imports, so any package's tests can use it.
package sqlitedb

import (
	"strings"

	"github.com/glebarez/sqlite" // Pure go SQLite driver, checkout https://github.com/glebarez/sqlite for details
	"gorm.io/gorm"
)

// Open is the only way SQLite should be opened, in production and in tests.
//
// SQLite allows one writer at a time. By default a transaction starts as a
// reader, and if it later writes while another transaction is writing, SQLite
// can fail it with SQLITE_BUSY immediately, ignoring the busy timeout. Immediate
// transactions take the write lock at BEGIN instead, so writers queue there for
// up to the driver's default 5 second busy timeout.
//
// Inside a transaction, write only through its tx: a write through another
// connection would wait for the lock that the transaction itself holds.
func Open(path string, config *gorm.Config) (*gorm.DB, error) {
	separator := "?"
	if strings.Contains(path, "?") {
		separator = "&"
	}
	return gorm.Open(sqlite.Open(path+separator+"_txlock=immediate"), config)
}
