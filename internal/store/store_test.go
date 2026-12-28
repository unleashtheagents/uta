package store

import (
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestOpen_CreatesFileAndSetsPath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if s.DB == nil {
		t.Fatal("Store.DB is nil")
	}
	if s.Path != path {
		t.Fatalf("Store.Path = %q, want %q", s.Path, path)
	}
	if err := s.DB.Ping(); err != nil {
		t.Fatalf("DB.Ping: %v", err)
	}
}

func TestOpen_AppliesPragmas(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	var journalMode string
	if err := s.DB.QueryRow(`PRAGMA journal_mode`).Scan(&journalMode); err != nil {
		t.Fatalf("PRAGMA journal_mode: %v", err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q, want %q", journalMode, "wal")
	}

	var busyTimeout int
	if err := s.DB.QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("busy_timeout = %d, want 5000", busyTimeout)
	}

	var foreignKeys int
	if err := s.DB.QueryRow(`PRAGMA foreign_keys`).Scan(&foreignKeys); err != nil {
		t.Fatalf("PRAGMA foreign_keys: %v", err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d, want 1", foreignKeys)
	}
}

func TestOpen_AppliesMigrations(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	head, err := SchemaHead(s.DB)
	if err != nil {
		t.Fatalf("SchemaHead: %v", err)
	}
	if head == "" {
		t.Fatal("SchemaHead is empty after Open — migrations were not applied")
	}
}

func TestOpen_ReusesExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")

	s1, err := Open(path)
	if err != nil {
		t.Fatalf("Open (first): %v", err)
	}
	if _, err := s1.DB.Exec(
		`INSERT INTO sessions(id, goal, worker, planner, status, created_at, workflow_path, meta_json) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"sess-reopen", "g", "claude", "claude", "running", 1, "", "{}",
	); err != nil {
		t.Fatalf("seed sessions: %v", err)
	}
	if err := s1.Close(); err != nil {
		t.Fatalf("Close (first): %v", err)
	}

	s2, err := Open(path)
	if err != nil {
		t.Fatalf("Open (second): %v", err)
	}
	defer s2.Close()

	var n int
	if err := s2.DB.QueryRow(`SELECT COUNT(*) FROM sessions WHERE id = ?`, "sess-reopen").Scan(&n); err != nil {
		t.Fatalf("count sessions: %v", err)
	}
	if n != 1 {
		t.Fatalf("re-opened DB lost row: count = %d, want 1", n)
	}
}

func TestOpen_InvalidPath(t *testing.T) {
	// Path under a non-existent directory — SQLite cannot create the file.
	bogus := filepath.Join(t.TempDir(), "does", "not", "exist", "test.db")
	s, err := Open(bogus)
	if err == nil {
		s.Close()
		t.Fatal("Open with bogus path: expected error, got nil")
	}
}

func TestClose_Idempotent(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close (first): %v", err)
	}
	// Operations on a closed DB should fail, confirming Close actually closed.
	if err := s.DB.Ping(); err == nil {
		t.Fatal("DB.Ping after Close: expected error, got nil")
	}
	if s.readDB != nil {
		if err := s.readDB.Ping(); err == nil {
			t.Fatal("readDB.Ping after Close: expected error, got nil")
		}
	}
}

func TestOpen_FileBackedReadPoolAllowsConcurrentReadsDuringWriteTx(t *testing.T) {
	path := filepath.Join(t.TempDir(), "wal-pool.db")
	s, err := Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if s.readDB == nil {
		t.Fatal("expected non-nil readDB for file-backed SQLite store")
	}
	if s.ReadDB() != s.readDB {
		t.Fatal("ReadDB() did not return readDB pool")
	}
	if s.ReadDB() == s.DB {
		t.Fatal("file-backed ReadDB() should be distinct from write DB")
	}

	var busyTimeout int
	if err := s.ReadDB().QueryRow(`PRAGMA busy_timeout`).Scan(&busyTimeout); err != nil {
		t.Fatalf("readDB PRAGMA busy_timeout: %v", err)
	}
	if busyTimeout != 5000 {
		t.Fatalf("readDB busy_timeout = %d, want 5000", busyTimeout)
	}

	var queryOnly int
	if err := s.ReadDB().QueryRow(`PRAGMA query_only`).Scan(&queryOnly); err != nil {
		t.Fatalf("readDB PRAGMA query_only: %v", err)
	}
	if queryOnly != 1 {
		t.Fatalf("readDB query_only = %d, want 1", queryOnly)
	}

	// Verify readDB rejects writes.
	if _, err := s.ReadDB().Exec(
		`INSERT INTO sessions(id, goal, worker, status, created_at, meta_json) VALUES (?, ?, ?, ?, ?, ?)`,
		"ro-fail", "g", "w", "running", time.Now().UnixNano(), "{}",
	); err == nil {
		t.Fatal("expected write on readDB to fail, got nil")
	}

	// Seed one committed row visible to readers.
	if err := s.CreateSession(Session{
		ID: "sess-committed", Goal: "visible", Worker: "claude", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}

	// Hold an active write transaction on s.DB (which has MaxOpenConns(1)).
	// Without a separate WAL read pool, any concurrent DAO read would block
	// indefinitely waiting for the single connection.
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatalf("Begin write tx: %v", err)
	}
	if _, err := tx.Exec(
		`INSERT INTO sessions(id, goal, worker, status, created_at, meta_json) VALUES (?, ?, ?, ?, ?, ?)`,
		"sess-in-tx", "pending", "claude", "running", time.Now().UnixNano(), "{}",
	); err != nil {
		_ = tx.Rollback()
		t.Fatalf("tx insert: %v", err)
	}

	done := make(chan error, 1)
	go func() {
		var wg sync.WaitGroup
		errCh := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got, gerr := s.GetSession("sess-committed")
				if gerr != nil {
					errCh <- gerr
					return
				}
				if got.ID != "sess-committed" {
					errCh <- gerr
				}
				if _, lerr := s.ListSessions(10, 0, ""); lerr != nil {
					errCh <- lerr
				}
			}()
		}
		wg.Wait()
		close(errCh)
		for e := range errCh {
			if e != nil {
				done <- e
				return
			}
		}
		done <- nil
	}()

	select {
	case rerr := <-done:
		if rerr != nil {
			_ = tx.Rollback()
			t.Fatalf("concurrent WAL reads failed during open write tx: %v", rerr)
		}
	case <-time.After(3 * time.Second):
		_ = tx.Rollback()
		t.Fatal("concurrent WAL reads blocked behind active write tx on s.DB")
	}

	if err := tx.Commit(); err != nil {
		t.Fatalf("Commit write tx: %v", err)
	}

	// Committed row must immediately be visible through ReadDB().
	got, err := s.GetSession("sess-in-tx")
	if err != nil {
		t.Fatalf("GetSession after commit: %v", err)
	}
	if got.Goal != "pending" {
		t.Fatalf("Goal = %q, want pending", got.Goal)
	}
}

func TestOpen_MemoryFallsBackToPrimaryDB(t *testing.T) {
	for _, dsn := range []string{":memory:", "file:memfallback?mode=memory&cache=shared"} {
		t.Run(dsn, func(t *testing.T) {
			s, err := Open(dsn)
			if err != nil {
				t.Fatalf("Open(%q): %v", dsn, err)
			}
			defer s.Close()

			if s.readDB != nil {
				t.Fatalf("expected readDB == nil for in-memory path %q", dsn)
			}
			if s.ReadDB() != s.DB {
				t.Fatalf("expected ReadDB() == DB for in-memory path %q", dsn)
			}
			if err := s.CreateSession(Session{
				ID: "mem-1", Goal: "in-memory", Worker: "w", Status: "running", CreatedAt: time.Now(),
			}); err != nil {
				t.Fatalf("CreateSession: %v", err)
			}
			got, err := s.GetSession("mem-1")
			if err != nil || got.Goal != "in-memory" {
				t.Fatalf("GetSession: got=%+v err=%v", got, err)
			}
		})
	}
}
