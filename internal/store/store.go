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
	DB     *sql.DB
	readDB *sql.DB
	Path   string

	// who is the attribution new sessions are sealed with; see ledger.go.
	who principalState
}

// Open opens (or creates) the SQLite database at path, enables WAL, applies
// any pending migrations, and returns the wrapped handle. For file-backed
// databases, Open also creates a read-only WAL connection pool so concurrent
// readers (SSE/Web/dash) do not serialize behind the single writer connection.
// Caller owns Close.
func Open(path string) (*Store, error) {
	// modernc.org/sqlite uses driver name "sqlite". Pragmas via DSN.
	dsn := sqliteDSN(path, "_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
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

	var readDB *sql.DB
	if !isMemorySQLitePath(path) {
		readDSN := sqliteDSN(path, "mode=ro&_pragma=busy_timeout(5000)&_pragma=query_only(1)")
		rdb, err := sql.Open("sqlite", readDSN)
		if err != nil {
			db.Close()
			return nil, fmt.Errorf("open sqlite read pool: %w", err)
		}
		rdb.SetMaxOpenConns(4)
		rdb.SetMaxIdleConns(4)
		if err := rdb.Ping(); err != nil {
			rdb.Close()
			db.Close()
			return nil, fmt.Errorf("ping sqlite read pool: %w", err)
		}
		readDB = rdb
	}

	return &Store{DB: db, readDB: readDB, Path: path}, nil
}

// ReadDB returns the read-only WAL connection pool for file-backed databases,
// falling back cleanly to the primary DB handle for in-memory databases or
// stores constructed directly without Open.
func (s *Store) ReadDB() *sql.DB {
	if s.readDB != nil {
		return s.readDB
	}
	return s.DB
}

func (s *Store) Close() error {
	var err error
	if s.readDB != nil && s.readDB != s.DB {
		err = s.readDB.Close()
	}
	if s.DB != nil {
		if werr := s.DB.Close(); werr != nil && err == nil {
			err = werr
		}
	}
	return err
}

func isMemorySQLitePath(path string) bool {
	p := strings.TrimSpace(path)
	if p == "" || p == ":memory:" {
		return true
	}
	lower := strings.ToLower(p)
	if strings.HasPrefix(lower, "file::memory:") {
		return true
	}
	return strings.Contains(lower, "mode=memory")
}

func sqliteDSN(path, query string) string {
	if strings.HasPrefix(strings.ToLower(path), "file:") {
		if strings.Contains(path, "?") {
			return path + "&" + query
		}
		return path + "?" + query
	}
	if strings.Contains(path, "?") {
		return "file:" + path + "&" + query
	}
	return "file:" + path + "?" + query
}
