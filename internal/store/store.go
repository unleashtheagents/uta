// Package store is the SQLite persistence layer for sessions, subtasks, and
// trajectory events. The driver is the pure-Go modernc.org/sqlite so the
// binary stays static (CGO_ENABLED=0).
package store

import (
	"database/sql"
	"fmt"
	"strings"

	_ "modernc.org/sqlite"
	// Registers the sqlite-vec extension (vec0 virtual tables, vector
	// KNN) on every connection this driver opens. Pure Go — verified
	// working under CGO_ENABLED=0 at the pinned driver version. The RAG
	// layer (internal/memory) creates its vec0 table lazily; without
	// this import that CREATE fails with "no such module: vec0".
	_ "modernc.org/sqlite/vec"
)

type Store struct {
	DB   *sql.DB
	Path string

	// who is the attribution new sessions are sealed with; see ledger.go.
	who principalState
}

// Open opens (or creates) the SQLite database at path, enables WAL, applies
// any pending migrations, and returns the wrapped handle. Caller owns Close.
func Open(path string) (*Store, error) {
	// modernc.org/sqlite uses driver name "sqlite". Pragmas via DSN.
	// Escape URI-significant characters in path so directories containing
	// '?', '#', or '%' never truncate pragmas or point at the wrong file.
	escapedPath := strings.NewReplacer("%", "%25", "?", "%3F", "#", "%23").Replace(path)
	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)", escapedPath)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// One connection: SQLite has a single writer anyway, and a pool of
	// connections turns concurrent writers into SQLITE_BUSY on Windows
	// even with busy_timeout set. No code path holds a Tx while using the
	// pool, so this cannot deadlock.
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}
	if err := applyMigrations(db); err != nil {
		db.Close()
		return nil, err
	}
	return &Store{DB: db, Path: path}, nil
}

func (s *Store) Close() error { return s.DB.Close() }
