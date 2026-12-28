package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestUndo_PreservesExecutablePermissionsAndWarnsOnNewerNoOpSession(t *testing.T) {
	app, work := newGateTestApp(t)
	script := filepath.Join(work, "deploy.sh")
	orig := "#!/bin/sh\necho v1\n"
	if err := os.WriteFile(script, []byte(orig), 0o755); err != nil {
		t.Fatal(err)
	}
	ref, err := app.Blobs.Put([]byte(orig), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}

	t1 := time.Now().Add(-2 * time.Minute)
	t2 := time.Now().Add(-1 * time.Minute)
	_ = app.Store.CreateSession(store.Session{ID: "sess-edit-1234", Goal: "update deploy script", Worker: "claude", Status: "completed", CreatedAt: t1})
	_, _ = app.Store.InsertFileCheckpoint(store.FileCheckpoint{
		SessionID: "sess-edit-1234", Tool: "claude", Path: "deploy.sh", Workdir: work, Existed: true, BeforeRef: ref, Ts: t1,
	})
	// Overwrite file (simulating agent edit) while keeping +x.
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho v2\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Newer read-only session with no checkpoints.
	_ = app.Store.CreateSession(store.Session{ID: "sess-read-5678", Goal: "summarize repo", Worker: "agy", Status: "completed", CreatedAt: t2})

	var errBuf bytes.Buffer
	sid, err := resolveCheckpointSession(app, "latest", &errBuf)
	if err != nil {
		t.Fatalf("resolveCheckpointSession: %v", err)
	}
	if sid != "sess-edit-1234" {
		t.Fatalf("sid = %q, want sess-edit-1234", sid)
	}
	if !strings.Contains(errBuf.String(), "changed no files") {
		t.Errorf("expected notice about newer no-op session, got: %q", errBuf.String())
	}

	changes, err := sessionFileChanges(app, sid)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := undoChanges(&out, changes, false); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(script)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm()&0o111 == 0 {
		t.Errorf("undo stripped executable bit: mode=%o", st.Mode().Perm())
	}
}
