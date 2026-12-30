package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/store"
)

func initCLITeleportGitRepo(t *testing.T, dir string, content string) {
	t.Helper()
	runGit := func(args ...string) {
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
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
}

func TestTeleportCmd_ExportImportRoundTripAndJSON(t *testing.T) {
	srcState := t.TempDir()
	srcRepo := t.TempDir()
	initCLITeleportGitRepo(t, srcRepo, "# Demo\nbase line\n")
	if err := os.WriteFile(filepath.Join(srcRepo, "README.md"), []byte("# Demo\nbase line\nteleported edit\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	srcStore, err := store.Open(paths.DB(srcState))
	if err != nil {
		t.Fatal(err)
	}
	defer srcStore.Close()
	blobsDir, err := paths.Blobs(srcState)
	if err != nil {
		t.Fatal(err)
	}

	sid := "22222222-3333-4444-5555-666666666666"
	now := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	if err := srcStore.CreateSession(store.Session{
		ID: sid, Goal: "ship teleport CLI", Worker: "claude", Status: "completed", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := srcStore.InsertEvent(sid, "", 1, now.Add(time.Second), "note",
		json.RawMessage(`{"msg":"token=sk-ant-1234567890abcdefghijklmno"}`)); err != nil {
		t.Fatal(err)
	}

	srcApp := &App{
		GlobalHome:  srcState,
		StateDir:    srcState,
		ProjectRoot: srcRepo,
		Store:       srcStore,
		Blobs:       store.NewBlobs(blobsDir),
	}

	bundlePath := filepath.Join(t.TempDir(), "bundle.tar.gz")
	expCmd := newTeleportCmd(srcApp)
	var expOut bytes.Buffer
	expCmd.SetOut(&expOut)
	expCmd.SetErr(&expOut)
	expCmd.SetArgs([]string{"export", sid[:8], "--out", bundlePath, "--json"})
	if err := expCmd.Execute(); err != nil {
		t.Fatalf("teleport export --json failed: %v\n%s", err, expOut.String())
	}

	var expManifest engine.TeleportManifest
	if err := json.Unmarshal(expOut.Bytes(), &expManifest); err != nil {
		t.Fatalf("unmarshal export manifest: %v\n%s", err, expOut.String())
	}
	if expManifest.SessionID != sid || !expManifest.HasPatch || expManifest.EventCount != 1 {
		t.Fatalf("unexpected export manifest: %+v", expManifest)
	}

	// Also verify human-readable export output.
	humanBundle := filepath.Join(t.TempDir(), "human.tar.gz")
	humanExpCmd := newTeleportCmd(srcApp)
	var humanExpOut bytes.Buffer
	humanExpCmd.SetOut(&humanExpOut)
	humanExpCmd.SetErr(&humanExpOut)
	humanExpCmd.SetArgs([]string{"export", sid, "--out", humanBundle})
	if err := humanExpCmd.Execute(); err != nil {
		t.Fatalf("teleport export (human) failed: %v", err)
	}
	if !strings.Contains(humanExpOut.String(), "exported session") {
		t.Errorf("unexpected human export output:\n%s", humanExpOut.String())
	}

	// Import into fresh destination store + clean target repo with --apply-patch --json.
	dstState := t.TempDir()
	dstRepo := t.TempDir()
	initCLITeleportGitRepo(t, dstRepo, "# Demo\nbase line\n")
	dstStore, err := store.Open(paths.DB(dstState))
	if err != nil {
		t.Fatal(err)
	}
	defer dstStore.Close()
	dstApp := &App{
		GlobalHome:  dstState,
		StateDir:    dstState,
		ProjectRoot: dstRepo,
		Store:       dstStore,
	}

	impCmd := newTeleportCmd(dstApp)
	var impOut bytes.Buffer
	impCmd.SetOut(&impOut)
	impCmd.SetErr(&impOut)
	impCmd.SetArgs([]string{"import", bundlePath, "--apply-patch", "--json"})
	if err := impCmd.Execute(); err != nil {
		t.Fatalf("teleport import --apply-patch --json failed: %v\n%s", err, impOut.String())
	}

	var impManifest engine.TeleportManifest
	if err := json.Unmarshal(impOut.Bytes(), &impManifest); err != nil {
		t.Fatalf("unmarshal import manifest: %v\n%s", err, impOut.String())
	}
	if impManifest.SessionID != sid || !impManifest.PatchApplied {
		t.Fatalf("unexpected import manifest: %+v", impManifest)
	}

	patched, err := os.ReadFile(filepath.Join(dstRepo, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(patched), "teleported edit") {
		t.Errorf("expected patched README.md to contain teleported edit, got:\n%s", string(patched))
	}

	// Human-readable import output with --force.
	humanImpCmd := newTeleportCmd(dstApp)
	var humanImpOut bytes.Buffer
	humanImpCmd.SetOut(&humanImpOut)
	humanImpCmd.SetErr(&humanImpOut)
	humanImpCmd.SetArgs([]string{"import", bundlePath, "--force"})
	if err := humanImpCmd.Execute(); err != nil {
		t.Fatalf("teleport import --force (human) failed: %v", err)
	}
	if !strings.Contains(humanImpOut.String(), "imported session") {
		t.Errorf("unexpected human import output:\n%s", humanImpOut.String())
	}
}

func TestTeleportCmd_RunnersTableAndJSON(t *testing.T) {
	t.Setenv(sandbox.SpritesTokenEnv, "")
	t.Setenv(sandbox.E2BAPIKeyEnv, "")
	t.Setenv(sandbox.SSHHostEnv, "")

	// Table output via zero-arg newTeleportCmd().
	cmd := newTeleportCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"runners"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("teleport runners failed: %v\n%s", err, out.String())
	}
	txt := out.String()
	for _, want := range []string{"RUNNER", "STATUS", "CAPABILITIES", "local", "docker-sbx", "sprites", "e2b", "ssh", "ready"} {
		if !strings.Contains(txt, want) {
			t.Errorf("expected %q in runners table:\n%s", want, txt)
		}
	}

	// JSON output.
	jsonCmd := newTeleportCmd()
	var jout bytes.Buffer
	jsonCmd.SetOut(&jout)
	jsonCmd.SetErr(&jout)
	jsonCmd.SetArgs([]string{"runners", "--json"})
	if err := jsonCmd.Execute(); err != nil {
		t.Fatalf("teleport runners --json failed: %v\n%s", err, jout.String())
	}

	var payload teleportRunnersPayload
	if err := json.Unmarshal(jout.Bytes(), &payload); err != nil {
		t.Fatalf("unmarshal runners --json: %v\n%s", err, jout.String())
	}
	if len(payload.Runners) != 5 {
		t.Fatalf("expected 5 runners, got %d", len(payload.Runners))
	}
	byName := map[string]sandbox.RunnerInfo{}
	for _, r := range payload.Runners {
		byName[r.Name] = r
	}
	if !byName["local"].Available {
		t.Errorf("expected local runner available: %+v", byName["local"])
	}
	sbx := byName["docker-sbx"].Capabilities
	if !sbx.HardwareVM || !sbx.DockerInSandbox || !sbx.WindowsSupported {
		t.Errorf("unexpected docker-sbx caps in JSON: %+v", sbx)
	}
	spr := byName["sprites"].Capabilities
	if !spr.HardwareVM || !spr.Snapshots || !spr.Forking || !spr.Tunnels || !spr.Remote {
		t.Errorf("unexpected sprites caps in JSON: %+v", spr)
	}
	e2b := byName["e2b"].Capabilities
	if !e2b.HardwareVM || !e2b.Snapshots || !e2b.Tunnels || !e2b.Remote {
		t.Errorf("unexpected e2b caps in JSON: %+v", e2b)
	}
	if !byName["ssh"].Capabilities.Remote {
		t.Errorf("unexpected ssh caps in JSON: %+v", byName["ssh"].Capabilities)
	}
}
