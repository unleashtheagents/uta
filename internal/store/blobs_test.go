package store

import (
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

func TestBlobsDelete_RemovesPutBlob(t *testing.T) {
	b := NewBlobs(t.TempDir())

	path, err := b.Put([]byte("hello"), "txt")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("blob should exist after Put: %v", err)
	}

	if err := b.Delete(path); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("blob should be gone after Delete, got err=%v", err)
	}

	var buf bytes.Buffer
	if err := b.Get(path, &buf); !os.IsNotExist(err) {
		t.Fatalf("Get on deleted blob: want IsNotExist, got %v", err)
	}
}

func TestBlobsDelete_MissingIsNoop(t *testing.T) {
	b := NewBlobs(t.TempDir())

	if err := b.Delete(b.Dir + "/does-not-exist"); err != nil {
		t.Fatalf("Delete missing should be a no-op, got: %v", err)
	}
}

func TestBlobsList_ReturnsPutBlobs(t *testing.T) {
	b := NewBlobs(t.TempDir())

	payloads := map[string][]byte{
		"txt":  []byte("hello"),
		"json": []byte(`{"a":1}`),
		"":     []byte("no extension here"),
	}
	wantPaths := make(map[string]int64, len(payloads))
	for ext, data := range payloads {
		path, err := b.Put(data, ext)
		if err != nil {
			t.Fatalf("Put(%q): %v", ext, err)
		}
		wantPaths[path] = int64(len(data))
	}

	got, err := b.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != len(payloads) {
		t.Fatalf("List returned %d entries, want %d (%+v)", len(got), len(payloads), got)
	}

	gotByPath := make(map[string]BlobInfo, len(got))
	for _, info := range got {
		gotByPath[info.Path] = info
		if len(info.Hash) != 64 {
			t.Errorf("hash %q is not a 64-char hex digest", info.Hash)
		}
	}
	for path, wantSize := range wantPaths {
		info, ok := gotByPath[path]
		if !ok {
			t.Errorf("List missing blob %s", path)
			continue
		}
		if info.Size != wantSize {
			t.Errorf("size for %s: got %d, want %d", path, info.Size, wantSize)
		}
	}
}

func TestBlobsList_EmptyDir(t *testing.T) {
	b := NewBlobs(t.TempDir())
	got, err := b.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("List on empty dir: got %d entries, want 0", len(got))
	}
}

func TestBlobsList_MissingDir(t *testing.T) {
	b := NewBlobs(filepath.Join(t.TempDir(), "does-not-exist"))
	got, err := b.List()
	if err != nil {
		t.Fatalf("List on missing dir should not error, got: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("List on missing dir: got %d entries, want 0", len(got))
	}
}

func TestBlobsList_SkipsNonBlobFiles(t *testing.T) {
	b := NewBlobs(t.TempDir())

	if _, err := b.Put([]byte("real blob"), "txt"); err != nil {
		t.Fatalf("Put: %v", err)
	}
	// A stray tmp file from an interrupted Put — should be ignored.
	if err := os.WriteFile(filepath.Join(b.Dir, "blob-12345.tmp"), []byte("junk"), 0o600); err != nil {
		t.Fatalf("write stray tmp: %v", err)
	}
	// Something that just doesn't look like a content-addressed blob.
	if err := os.WriteFile(filepath.Join(b.Dir, "README"), []byte("not a blob"), 0o600); err != nil {
		t.Fatalf("write stray readme: %v", err)
	}
	// A subdirectory — should also be ignored.
	if err := os.Mkdir(filepath.Join(b.Dir, "subdir"), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	got, err := b.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 1 {
		names := make([]string, len(got))
		for i, info := range got {
			names[i] = filepath.Base(info.Path)
		}
		sort.Strings(names)
		t.Fatalf("List returned %d entries (%v), want exactly 1 real blob", len(got), names)
	}
	if got[0].Ext != "txt" {
		t.Errorf("ext: got %q, want %q", got[0].Ext, "txt")
	}
	if got[0].Size != int64(len("real blob")) {
		t.Errorf("size: got %d, want %d", got[0].Size, len("real blob"))
	}
}

func TestBlobsList_DeletedBlobNotListed(t *testing.T) {
	b := NewBlobs(t.TempDir())

	path, err := b.Put([]byte("ephemeral"), "txt")
	if err != nil {
		t.Fatalf("Put: %v", err)
	}
	if err := b.Delete(path); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	got, err := b.List()
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("List after Delete: got %d entries, want 0", len(got))
	}

	var buf bytes.Buffer
	if err := b.Get(path, &buf); !os.IsNotExist(err) {
		t.Fatalf("Get on deleted blob: want IsNotExist, got %v", err)
	}
}

// TestUnreferencedBlobs verifies orphan detection: blobs pointed at by a
// session's final_answer_ref or a subtask's prompt/raw refs are kept; a
// blob nothing references is reported with its size.
func TestUnreferencedBlobs(t *testing.T) {
	s := newTestStore(t)
	b := NewBlobs(t.TempDir())

	answerRef, err := b.Put([]byte("final answer"), "txt")
	if err != nil {
		t.Fatalf("Put answer: %v", err)
	}
	promptRef, err := b.Put([]byte("the prompt"), "txt")
	if err != nil {
		t.Fatalf("Put prompt: %v", err)
	}
	orphanPayload := []byte("orphaned raw output, nothing references me")
	orphanRef, err := b.Put(orphanPayload, "jsonl")
	if err != nil {
		t.Fatalf("Put orphan: %v", err)
	}

	if err := s.CreateSession(Session{
		ID: "sess-orphan-test-01", Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	if err := s.MarkSession("sess-orphan-test-01", "completed", answerRef); err != nil {
		t.Fatalf("MarkSession: %v", err)
	}
	if err := s.CreateSubtask(Subtask{
		ID: "sub1", SessionID: "sess-orphan-test-01", Ord: 0, Title: "t",
		PromptRef: promptRef, Worker: "w", Status: "completed",
	}); err != nil {
		t.Fatalf("CreateSubtask: %v", err)
	}

	orphans, size, err := s.UnreferencedBlobs(b)
	if err != nil {
		t.Fatalf("UnreferencedBlobs: %v", err)
	}
	if len(orphans) != 1 {
		t.Fatalf("orphans = %d, want 1 (%+v)", len(orphans), orphans)
	}
	if orphans[0].Path != orphanRef {
		t.Errorf("orphan path = %q, want %q", orphans[0].Path, orphanRef)
	}
	if size != int64(len(orphanPayload)) {
		t.Errorf("orphan size = %d, want %d", size, len(orphanPayload))
	}
}

func TestUnreferencedBlobs_KeepsCheckpointsAndSubtaskResultRef(t *testing.T) {
	s := newTestStore(t)
	b := NewBlobs(t.TempDir())

	cpRef, err := b.Put([]byte("before-file-bytes"), "checkpoint")
	if err != nil {
		t.Fatal(err)
	}
	resRef, err := b.Put([]byte("full-subtask-result"), "txt")
	if err != nil {
		t.Fatal(err)
	}
	orphanRef, err := b.Put([]byte("truly-unreferenced"), "txt")
	if err != nil {
		t.Fatal(err)
	}

	if err := s.CreateSession(Session{
		ID: "sess-refs-1", Goal: "g", Worker: "w", Status: "running", CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.CreateSubtask(Subtask{
		ID: "sub-ref-1", SessionID: "sess-refs-1", Ord: 0, Title: "t",
		Worker: "w", Status: "completed",
		MetaJSON: `{"result_ref":"` + filepath.ToSlash(resRef) + `"}`,
	}); err != nil {
		t.Fatal(err)
	}
	// Note: store exact path as written on disk so cross-platform path match holds.
	if _, err := s.DB.Exec(`UPDATE subtasks SET meta_json = json_object('result_ref', ?) WHERE id = 'sub-ref-1'`, resRef); err != nil {
		t.Fatal(err)
	}
	if _, err := s.InsertFileCheckpoint(FileCheckpoint{
		SessionID: "sess-refs-1", SubtaskID: "sub-ref-1", Tool: "write_file",
		Path: "a.go", Workdir: "/tmp", Existed: true, BeforeRef: cpRef,
	}); err != nil {
		t.Fatal(err)
	}

	orphans, _, err := s.UnreferencedBlobs(b)
	if err != nil {
		t.Fatalf("UnreferencedBlobs: %v", err)
	}
	if len(orphans) != 1 || orphans[0].Path != orphanRef {
		t.Fatalf("expected only %s as orphan, got %+v", orphanRef, orphans)
	}
}

func TestStoreOpen_EscapesSpecialPathChars(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "proj#1?v=2%20test")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "uta.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open(%q): %v", dbPath, err)
	}
	defer s.Close()
	if _, err := os.Stat(dbPath); err != nil {
		t.Fatalf("expected db file at %q: %v", dbPath, err)
	}
}
