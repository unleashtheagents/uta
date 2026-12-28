package export

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestRestore_RejectsBlobTraversalAndArbitraryFileRefs(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "uta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	blobsDir := filepath.Join(tmp, "blobs")

	// 1. Blob key path traversal must fail before writing anything.
	expTraversal := &Export{
		Header: Header{FormatVersion: FormatVersion},
		Blobs: map[string]string{
			"../escaped.txt": base64.StdEncoding.EncodeToString([]byte("pwned")),
		},
	}
	if _, err := Restore(st, blobsDir, expTraversal, ImportOptions{SkipHashCheck: true}); err == nil {
		t.Fatal("expected Restore to reject traversal blob key")
	}
	if _, err := os.Stat(filepath.Join(tmp, "escaped.txt")); err == nil {
		t.Fatal("traversal blob file was written outside blobsDir")
	}

	// 2. Arbitrary host file path in FinalAnswerRef (non-blob: ref) must be rejected.
	expHostRef := &Export{
		Header: Header{FormatVersion: FormatVersion},
		Sessions: []SessionRow{
			{
				ID:             "sess-evil-ref",
				Goal:           "read secret",
				Worker:         "claude",
				Status:         "completed",
				CreatedAt:      time.Now(),
				FinalAnswerRef: "/etc/passwd",
			},
		},
	}
	if _, err := Restore(st, blobsDir, expHostRef, ImportOptions{SkipHashCheck: true}); err == nil || !strings.Contains(err.Error(), "non-blob") {
		t.Fatalf("expected non-blob ref rejection, got err=%v", err)
	}

	// 3. Blobs.Get must reject paths outside its configured Dir.
	b := store.NewBlobs(blobsDir)
	secret := filepath.Join(tmp, "outside-secret.txt")
	if err := os.WriteFile(secret, []byte("super-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	if err := b.Get(secret, &buf); err == nil || !strings.Contains(err.Error(), "escapes store directory") {
		t.Fatalf("Blobs.Get should refuse path outside Dir, got err=%v buf=%q", err, buf.String())
	}
}

func TestRestore_ForceRollbackIsAtomic(t *testing.T) {
	tmp := t.TempDir()
	st, err := store.Open(filepath.Join(tmp, "uta.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.CreateSession(store.Session{
		ID:        "sess-existing",
		Goal:      "keep me safe",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}

	// Second subtask has a bad non-blob ref, causing Restore to fail mid-tx.
	bad := &Export{
		Header: Header{FormatVersion: FormatVersion},
		Sessions: []SessionRow{
			{ID: "sess-existing", Goal: "replacement", Worker: "claude", Status: "completed", CreatedAt: time.Now()},
		},
		Subtasks: []SubtaskRow{
			{ID: "sub-1", SessionID: "sess-existing", Title: "bad", PromptRef: "/etc/hosts", Worker: "claude", Status: "completed"},
		},
	}
	if _, err := Restore(st, filepath.Join(tmp, "blobs"), bad, ImportOptions{Force: true, SkipHashCheck: true}); err == nil {
		t.Fatal("expected Restore to fail on bad subtask ref")
	}
	// Original session must still exist intact because DELETE ran inside the rolled-back tx.
	got, err := st.GetSession("sess-existing")
	if err != nil || got.Goal != "keep me safe" {
		t.Fatalf("existing session was lost on failed --force import: got=%+v err=%v", got, err)
	}
}
