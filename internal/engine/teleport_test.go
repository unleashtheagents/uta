package engine

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/store"
)

func initTeleportTestGitRepo(t *testing.T, dir string, files map[string]string) string {
	t.Helper()
	runGit := func(args ...string) string {
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=uta-test",
			"GIT_AUTHOR_EMAIL=test@uta.local",
			"GIT_COMMITTER_NAME=uta-test",
			"GIT_COMMITTER_EMAIL=test@uta.local",
		)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
		return strings.TrimSpace(string(out))
	}

	runGit("init", "-b", "main")
	for rel, content := range files {
		full := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	runGit("add", ".")
	runGit("commit", "-m", "initial commit")
	return runGit("rev-parse", "HEAD")
}

func TestTeleport_ExportImportRoundTripWithRedactionAndPatch(t *testing.T) {
	ctx := context.Background()
	srcStateDir := t.TempDir()
	srcRepo := t.TempDir()
	baseCommit := initTeleportTestGitRepo(t, srcRepo, map[string]string{
		"hello.txt": "line 1\nline 2\n",
	})
	// Dirty the tracked file to produce a changes.patch.
	if err := os.WriteFile(filepath.Join(srcRepo, "hello.txt"), []byte("line 1\nline 2 modified remotely\nline 3\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcStore, err := store.Open(paths.DB(srcStateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer srcStore.Close()
	blobsDir, err := paths.Blobs(srcStateDir)
	if err != nil {
		t.Fatal(err)
	}
	srcBlobs := store.NewBlobs(blobsDir)

	finalRef, err := srcBlobs.Put([]byte("final answer with ghp_1234567890abcdefghijklmnopqrstuvwxyz1234"), "txt")
	if err != nil {
		t.Fatal(err)
	}

	sessID := "11111111-2222-3333-4444-555555555555"
	createdAt := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	if err := srcStore.CreateSession(store.Session{
		ID:        sessID,
		Goal:      "migrate auth using key sk-ant-secretvalue1234567890abcdef",
		Worker:    "claude",
		Status:    "completed",
		CreatedAt: createdAt,
		Surface:   "cli",
		MetaJSON:  `{"note":"AWS_SECRET_ACCESS_KEY=supersecretvalue99999"}`,
	}); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.MarkSession(sessID, "completed", finalRef); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.CreateSubtask(store.Subtask{
		ID:        "sub-1",
		SessionID: sessID,
		Ord:       1,
		Title:     "inspect config",
		PromptRef: "",
		Worker:    "claude",
		Status:    "completed",
	}); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.InsertEvent(sessID, "sub-1", 1, createdAt.Add(time.Second), "subtask_stdout",
		json.RawMessage(`{"text":"leaked aws key AKIAIOSFODNN7EXAMPLE and db postgres://admin:TopSecretPass123@db.internal:5432/prod"}`)); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.InsertEvent(sessID, "sub-1", 2, createdAt.Add(2*time.Second), "subtask_done",
		json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}

	bundlePath := filepath.Join(t.TempDir(), "session.tar.gz")
	manifest, err := ExportTeleportBundle(ctx, TeleportExportRequest{
		StateDir:  srcStateDir,
		RepoDir:   srcRepo,
		SessionID: sessID[:8], // short prefix resolution
		OutPath:   bundlePath,
		Store:     srcStore,
		Blobs:     srcBlobs,
	})
	if err != nil {
		t.Fatalf("ExportTeleportBundle failed: %v", err)
	}

	if manifest.Version != TeleportFormatVersion {
		t.Errorf("Version = %d, want %d", manifest.Version, TeleportFormatVersion)
	}
	if manifest.SessionID != sessID {
		t.Errorf("SessionID = %q, want %q", manifest.SessionID, sessID)
	}
	if manifest.BaseCommit != baseCommit {
		t.Errorf("BaseCommit = %q, want %q", manifest.BaseCommit, baseCommit)
	}
	if manifest.LedgerHead == "" {
		t.Error("expected non-empty LedgerHead")
	}
	if manifest.EventCount != 2 {
		t.Errorf("EventCount = %d, want 2", manifest.EventCount)
	}
	if !manifest.HasPatch || !manifest.Redacted {
		t.Errorf("expected HasPatch=true and Redacted=true, got %+v", manifest)
	}
	for _, member := range []string{"session.json", "trajectory.jsonl", "changes.patch"} {
		if len(manifest.SHA256[member]) != 64 {
			t.Errorf("manifest missing 64-char sha256 for %s: %q", member, manifest.SHA256[member])
		}
	}

	// Verify NO secret material exists anywhere inside the archive.
	members, err := readAndValidateTeleportTarGz(bundlePath)
	if err != nil {
		t.Fatalf("read exported archive: %v", err)
	}
	for name, content := range members {
		txt := string(content)
		for _, secret := range []string{
			"sk-ant-secretvalue1234567890abcdef",
			"AKIAIOSFODNN7EXAMPLE",
			"TopSecretPass123",
			"ghp_1234567890abcdefghijklmnopqrstuvwxyz1234",
			"supersecretvalue99999",
		} {
			if strings.Contains(txt, secret) {
				t.Errorf("secret %q leaked into %s:\n%s", secret, name, txt)
			}
		}
	}
	if !strings.Contains(string(members["trajectory.jsonl"]), "[REDACTED:aws-key]") {
		t.Errorf("expected [REDACTED:aws-key] in trajectory.jsonl:\n%s", string(members["trajectory.jsonl"]))
	}

	// Import into a brand-new destination store + clean git repo at the same base commit.
	dstStateDir := t.TempDir()
	dstRepo := t.TempDir()
	initTeleportTestGitRepo(t, dstRepo, map[string]string{
		"hello.txt": "line 1\nline 2\n",
	})
	dstStore, err := store.Open(paths.DB(dstStateDir))
	if err != nil {
		t.Fatal(err)
	}
	defer dstStore.Close()

	imported, err := ImportTeleportBundle(ctx, TeleportImportRequest{
		BundlePath: bundlePath,
		StateDir:   dstStateDir,
		RepoDir:    dstRepo,
		ApplyPatch: true,
		Store:      dstStore,
	})
	if err != nil {
		t.Fatalf("ImportTeleportBundle failed: %v", err)
	}
	if !imported.PatchApplied || imported.SessionID != sessID || imported.EventCount != 2 {
		t.Fatalf("unexpected import manifest: %+v", imported)
	}

	// Verify restored store state.
	gotSess, err := dstStore.GetSession(sessID)
	if err != nil {
		t.Fatalf("restored session missing: %v", err)
	}
	if !strings.Contains(gotSess.Goal, "[REDACTED:anthropic-key]") {
		t.Errorf("restored session goal should be redacted, got %q", gotSess.Goal)
	}
	gotEvents, err := dstStore.ListEvents(sessID, 0, 0)
	if err != nil || len(gotEvents) != 2 {
		t.Fatalf("restored events = (%d, %v), want 2", len(gotEvents), err)
	}
	gotLed, err := dstStore.LedgerSession(sessID)
	if err != nil {
		t.Fatalf("restored ledger session failed: %v", err)
	}
	if gotLed.Head != manifest.LedgerHead || gotLed.Origin != "import-redacted" {
		t.Errorf("restored ledger = %+v, want head=%q origin=import-redacted", gotLed, manifest.LedgerHead)
	}

	// Verify git patch was applied cleanly to dstRepo.
	gotFile, err := os.ReadFile(filepath.Join(dstRepo, "hello.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(gotFile) != "line 1\nline 2 modified remotely\nline 3\n" {
		t.Errorf("patched file content mismatch:\n%q", string(gotFile))
	}

	// Re-import without Force fails; with Force succeeds.
	if _, err := ImportTeleportBundle(ctx, TeleportImportRequest{
		BundlePath: bundlePath,
		StateDir:   dstStateDir,
		Store:      dstStore,
	}); err == nil {
		t.Error("expected duplicate import without Force to fail")
	}
	if _, err := ImportTeleportBundle(ctx, TeleportImportRequest{
		BundlePath: bundlePath,
		StateDir:   dstStateDir,
		Force:      true,
		Store:      dstStore,
	}); err != nil {
		t.Errorf("import with Force=true failed: %v", err)
	}

	// Verify StateDir-only path (Store == nil) with a clean non-git directory.
	cleanBundle := filepath.Join(t.TempDir(), "state-dir-only.tar.gz")
	cleanManifest, err := ExportTeleportBundle(ctx, TeleportExportRequest{
		StateDir:  srcStateDir,
		RepoDir:   t.TempDir(), // not a git repo
		SessionID: sessID,
		OutPath:   cleanBundle,
	})
	if err != nil {
		t.Fatalf("StateDir-only ExportTeleportBundle failed: %v", err)
	}
	if cleanManifest.HasPatch || cleanManifest.BaseCommit != "" {
		t.Errorf("expected empty patch/commit outside git repo, got %+v", cleanManifest)
	}
	freshStateDir := t.TempDir()
	cleanImported, err := ImportTeleportBundle(ctx, TeleportImportRequest{
		BundlePath: cleanBundle,
		StateDir:   freshStateDir,
		ApplyPatch: true, // no-op when patch is empty
	})
	if err != nil {
		t.Fatalf("StateDir-only ImportTeleportBundle failed: %v", err)
	}
	if cleanImported.PatchApplied || cleanImported.SessionID != sessID {
		t.Errorf("unexpected StateDir-only import manifest: %+v", cleanImported)
	}
}

func writeCustomTarGz(t *testing.T, outPath string, writeEntries func(tw *tar.Writer) error) {
	t.Helper()
	f, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	gzw := gzip.NewWriter(f)
	tw := tar.NewWriter(gzw)
	if err := writeEntries(tw); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gzw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
}

func TestTeleport_ImportRejectsSecurityAttacks(t *testing.T) {
	ctx := context.Background()

	openTempStore := func(t *testing.T) (*store.Store, string) {
		t.Helper()
		dir := t.TempDir()
		st, err := store.Open(paths.DB(dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { st.Close() })
		return st, dir
	}

	t.Run("path_traversal_dotdot", func(t *testing.T) {
		st, dir := openTempStore(t)
		p := filepath.Join(t.TempDir(), "evil.tar.gz")
		writeCustomTarGz(t, p, func(tw *tar.Writer) error {
			data := []byte("owned")
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "../evil.txt", Size: int64(len(data)), Mode: 0o600}); err != nil {
				return err
			}
			_, err := tw.Write(data)
			return err
		})
		_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
		if !errors.Is(err, ErrTeleportPathTraversal) {
			t.Fatalf("err = %v, want ErrTeleportPathTraversal", err)
		}
	})

	t.Run("absolute_path", func(t *testing.T) {
		st, dir := openTempStore(t)
		p := filepath.Join(t.TempDir(), "abs.tar.gz")
		writeCustomTarGz(t, p, func(tw *tar.Writer) error {
			data := []byte("root")
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: "/etc/passwd", Size: int64(len(data)), Mode: 0o600}); err != nil {
				return err
			}
			_, err := tw.Write(data)
			return err
		})
		_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
		if !errors.Is(err, ErrTeleportPathTraversal) {
			t.Fatalf("err = %v, want ErrTeleportPathTraversal", err)
		}
	})

	t.Run("windows_backslash_and_drive", func(t *testing.T) {
		for _, badName := range []string{`..\evil.txt`, `C:/Windows/evil.txt`} {
			st, dir := openTempStore(t)
			p := filepath.Join(t.TempDir(), "win.tar.gz")
			writeCustomTarGz(t, p, func(tw *tar.Writer) error {
				data := []byte("x")
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: badName, Size: int64(len(data)), Mode: 0o600}); err != nil {
					return err
				}
				_, err := tw.Write(data)
				return err
			})
			_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
			if !errors.Is(err, ErrTeleportPathTraversal) {
				t.Fatalf("name=%q err = %v, want ErrTeleportPathTraversal", badName, err)
			}
		}
	})

	t.Run("symlink_and_hardlink_rejected", func(t *testing.T) {
		for _, tf := range []byte{tar.TypeSymlink, tar.TypeLink} {
			st, dir := openTempStore(t)
			p := filepath.Join(t.TempDir(), "link.tar.gz")
			writeCustomTarGz(t, p, func(tw *tar.Writer) error {
				return tw.WriteHeader(&tar.Header{
					Typeflag: tf,
					Name:     "session.json",
					Linkname: "/etc/passwd",
					Mode:     0o777,
				})
			})
			_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
			if !errors.Is(err, ErrTeleportPathTraversal) {
				t.Fatalf("typeflag=%d err = %v, want ErrTeleportPathTraversal", tf, err)
			}
		}
	})

	t.Run("oversize_bomb_over_50mib", func(t *testing.T) {
		st, dir := openTempStore(t)
		p := filepath.Join(t.TempDir(), "bomb.tar.gz")
		const bombSize = TeleportMaxBundleBytes + 1024*1024 // 51 MiB of compressible zeros
		writeCustomTarGz(t, p, func(tw *tar.Writer) error {
			if err := tw.WriteHeader(&tar.Header{
				Typeflag: tar.TypeReg,
				Name:     "trajectory.jsonl",
				Size:     bombSize,
				Mode:     0o600,
			}); err != nil {
				return err
			}
			chunk := make([]byte, 1024*1024)
			var written int64
			for written < bombSize {
				n := int64(len(chunk))
				if bombSize-written < n {
					n = bombSize - written
				}
				if _, err := tw.Write(chunk[:n]); err != nil {
					return err
				}
				written += n
			}
			return nil
		})
		_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
		if !errors.Is(err, ErrTeleportOversize) {
			t.Fatalf("err = %v, want ErrTeleportOversize", err)
		}
	})

	t.Run("checksum_mismatch_rejected", func(t *testing.T) {
		st, dir := openTempStore(t)
		p := filepath.Join(t.TempDir(), "tampered.tar.gz")
		sessBytes := []byte(`{"id":"s1","goal":"g","worker":"claude","status":"completed","created_at":"2026-12-30T00:00:00Z"}`)
		trajBytes := []byte(`{"session_id":"s1","seq":1,"ts":"2026-12-30T00:00:01Z","kind":"note","payload":{}}` + "\n")
		manifest := TeleportManifest{
			Version:   TeleportFormatVersion,
			SessionID: "s1",
			Goal:      "g",
			CreatedAt: "2026-12-30T00:00:00Z",
			SHA256: map[string]string{
				"session.json":     teleportSHA256Hex(sessBytes),
				"trajectory.jsonl": teleportSHA256Hex(trajBytes),
				"changes.patch":    teleportSHA256Hex(nil),
			},
		}
		manifestBytes, _ := json.Marshal(manifest)
		tamperedTraj := append([]byte(nil), trajBytes...)
		tamperedTraj[0] = ' ' // alter 1 byte

		writeCustomTarGz(t, p, func(tw *tar.Writer) error {
			for _, m := range []teleportArchiveMember{
				{Name: "manifest.json", Data: manifestBytes},
				{Name: "session.json", Data: sessBytes},
				{Name: "trajectory.jsonl", Data: tamperedTraj},
				{Name: "changes.patch", Data: nil},
			} {
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.Name, Size: int64(len(m.Data)), Mode: 0o600}); err != nil {
					return err
				}
				if _, err := io.Copy(tw, bytes.NewReader(m.Data)); err != nil {
					return err
				}
			}
			return nil
		})

		_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
		if !errors.Is(err, ErrTeleportChecksumMismatch) {
			t.Fatalf("err = %v, want ErrTeleportChecksumMismatch", err)
		}
	})

	t.Run("unlisted_extra_member_rejected", func(t *testing.T) {
		st, dir := openTempStore(t)
		p := filepath.Join(t.TempDir(), "extra.tar.gz")
		sessBytes := []byte(`{"id":"s2","goal":"g","worker":"claude","status":"completed","created_at":"2026-12-30T00:00:00Z"}`)
		manifest := TeleportManifest{
			Version:   TeleportFormatVersion,
			SessionID: "s2",
			Goal:      "g",
			CreatedAt: "2026-12-30T00:00:00Z",
			SHA256: map[string]string{
				"session.json":     teleportSHA256Hex(sessBytes),
				"trajectory.jsonl": teleportSHA256Hex(nil),
			},
		}
		manifestBytes, _ := json.Marshal(manifest)
		writeCustomTarGz(t, p, func(tw *tar.Writer) error {
			for _, m := range []teleportArchiveMember{
				{Name: "manifest.json", Data: manifestBytes},
				{Name: "session.json", Data: sessBytes},
				{Name: "trajectory.jsonl", Data: nil},
				{Name: "unlisted.txt", Data: []byte("sneaky")},
			} {
				if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: m.Name, Size: int64(len(m.Data)), Mode: 0o600}); err != nil {
					return err
				}
				if _, err := tw.Write(m.Data); err != nil {
					return err
				}
			}
			return nil
		})

		_, err := ImportTeleportBundle(ctx, TeleportImportRequest{BundlePath: p, StateDir: dir, Store: st})
		if !errors.Is(err, ErrTeleportInvalidArchive) {
			t.Fatalf("err = %v, want ErrTeleportInvalidArchive", err)
		}
	})

	t.Run("patch_check_failure_leaves_store_clean", func(t *testing.T) {
		srcDir := t.TempDir()
		srcRepo := t.TempDir()
		initTeleportTestGitRepo(t, srcRepo, map[string]string{"a.txt": "alpha\nbeta\n"})
		if err := os.WriteFile(filepath.Join(srcRepo, "a.txt"), []byte("alpha\nbeta-changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		srcStore, err := store.Open(paths.DB(srcDir))
		if err != nil {
			t.Fatal(err)
		}
		defer srcStore.Close()
		sid := "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		if err := srcStore.CreateSession(store.Session{
			ID: sid, Goal: "test", Worker: "claude", Status: "completed", CreatedAt: time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}
		bundle := filepath.Join(t.TempDir(), "b.tar.gz")
		if _, err := ExportTeleportBundle(ctx, TeleportExportRequest{
			StateDir: srcDir, RepoDir: srcRepo, SessionID: sid, OutPath: bundle, Store: srcStore,
		}); err != nil {
			t.Fatal(err)
		}

		// Conflicting target repo.
		dstStore, dstDir := openTempStore(t)
		conflictRepo := t.TempDir()
		initTeleportTestGitRepo(t, conflictRepo, map[string]string{"a.txt": "completely different\n"})

		if _, err := ImportTeleportBundle(ctx, TeleportImportRequest{
			BundlePath: bundle, StateDir: dstDir, RepoDir: conflictRepo, ApplyPatch: true, Store: dstStore,
		}); err == nil {
			t.Fatal("expected git apply --check failure on conflicting repo")
		}
		if _, err := dstStore.GetSession(sid); err == nil {
			t.Error("expected store NOT to be mutated when git apply --check fails")
		}
	})
}
