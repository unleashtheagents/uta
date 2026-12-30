package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestRunnerRegistry_DefaultAndResolve(t *testing.T) {
	reg := DefaultRunnerRegistry()
	defer func() {
		if err := reg.Close(); err != nil {
			t.Errorf("registry Close: %v", err)
		}
	}()

	wantOrder := []string{"local", "docker-sbx", "sprites", "e2b", "ssh"}
	gotNames := reg.Names()
	if strings.Join(gotNames, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("Names() = %v, want %v", gotNames, wantOrder)
	}

	for _, name := range wantOrder {
		r, err := reg.Get(name)
		if err != nil {
			t.Fatalf("Get(%q) failed: %v", name, err)
		}
		if r.Name() != name {
			t.Errorf("runner.Name() = %q, want %q", r.Name(), name)
		}
	}

	// Case-insensitive and empty -> local.
	if r, err := reg.Get(""); err != nil || r.Name() != "local" {
		t.Fatalf("Get(\"\") = (%v, %v), want local", r, err)
	}
	if r, err := reg.Get("DOCKER-SBX"); err != nil || r.Name() != "docker-sbx" {
		t.Fatalf("Get(\"DOCKER-SBX\") = (%v, %v), want docker-sbx", r, err)
	}

	if _, err := reg.Get("nonexistent"); !errors.Is(err, ErrRunnerNotFound) {
		t.Fatalf("Get(\"nonexistent\") err = %v, want ErrRunnerNotFound", err)
	}

	infos := reg.DetectAll(context.Background())
	if len(infos) != len(wantOrder) {
		t.Fatalf("DetectAll len = %d, want %d", len(infos), len(wantOrder))
	}
	if !infos[0].Available || infos[0].Name != "local" {
		t.Errorf("expected local runner to be available, got %+v", infos[0])
	}
}

func TestRunner_LocalExecEnvScrubAndUnsupportedOps(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-test-super-secret-value-1234567890")
	t.Setenv("FLY_SPRITES_TOKEN", "fly-token-super-secret-1234567890")
	t.Setenv("E2B_API_KEY", "e2b-key-super-secret-1234567890")
	t.Setenv("UTA_TEST_SAFE_VAR", "visible-safe-value")

	sb := New(Options{Mode: ModeOff})
	defer sb.Close()
	r := &LocalRunner{
		Sandbox:  sb,
		AllowEnv: []string{"UTA_ALLOWED_TOKEN"},
	}

	ok, detail := r.Available(context.Background())
	if !ok || detail == "" {
		t.Fatalf("Available() = (%v, %q), want (true, non-empty)", ok, detail)
	}
	caps := r.Capabilities()
	if caps.HardwareVM || caps.Snapshots || caps.Forking || caps.Tunnels || caps.Remote || caps.DockerInSandbox || !caps.WindowsSupported {
		t.Errorf("unexpected local capabilities: %+v", caps)
	}

	var cmd []string
	if runtime.GOOS == "windows" {
		cmd = []string{"cmd", "/c", "set"}
	} else {
		cmd = []string{"/bin/sh", "-c", "printf 'stdin=%s\nSAFE=%s\nOPENAI=%s\nFLY=%s\nE2B=%s\nALLOWED=%s\nREQ=%s\n' \"$(cat)\" \"$UTA_TEST_SAFE_VAR\" \"$OPENAI_API_KEY\" \"$FLY_SPRITES_TOKEN\" \"$E2B_API_KEY\" \"$UTA_ALLOWED_TOKEN\" \"$REQ_PLAIN\""}
	}

	res, err := r.Exec(context.Background(), ExecRequest{
		Command: cmd,
		Workdir: t.TempDir(),
		Env: []string{
			"UTA_ALLOWED_TOKEN=allowed-secret-ok",
			"AWS_SECRET_ACCESS_KEY=should-be-dropped",
			"REQ_PLAIN=hello-req",
		},
		Stdin:   []byte("ping-stdin"),
		Timeout: 10 * time.Second,
	})
	if err != nil {
		t.Fatalf("LocalRunner.Exec failed: %v", err)
	}
	if res.ExitCode != 0 {
		t.Fatalf("ExitCode = %d, stderr=%s", res.ExitCode, string(res.Stderr))
	}
	out := string(res.Stdout)
	if runtime.GOOS != "windows" {
		for _, want := range []string{"stdin=ping-stdin", "SAFE=visible-safe-value", "ALLOWED=allowed-secret-ok", "REQ=hello-req", "OPENAI=\n", "FLY=\n", "E2B=\n"} {
			if !strings.Contains(out, want) {
				t.Errorf("expected %q in stdout:\n%s", want, out)
			}
		}
		if strings.Contains(out, "should-be-dropped") || strings.Contains(out, "sk-test-super-secret") {
			t.Errorf("secret leaked into local runner env:\n%s", out)
		}
	}

	// Non-zero exit code returns in ExecResult without transport error.
	if runtime.GOOS != "windows" {
		nz, err := r.Exec(context.Background(), ExecRequest{Command: []string{"/bin/sh", "-c", "echo boom >&2; exit 7"}})
		if err != nil {
			t.Fatalf("non-zero exec returned error: %v", err)
		}
		if nz.ExitCode != 7 || !strings.Contains(string(nz.Stderr), "boom") {
			t.Errorf("unexpected non-zero result: code=%d stderr=%q", nz.ExitCode, string(nz.Stderr))
		}
	}

	// Unsupported VM operations return ErrRunnerUnsupported.
	if _, err := r.Snapshot(context.Background(), SnapshotRequest{Name: "s1"}); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("Snapshot err = %v, want ErrRunnerUnsupported", err)
	}
	if err := r.Restore(context.Background(), "s1"); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("Restore err = %v, want ErrRunnerUnsupported", err)
	}
	if _, err := r.Fork(context.Background(), "s1", "f1"); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("Fork err = %v, want ErrRunnerUnsupported", err)
	}
	if _, _, err := r.Tunnel(context.Background(), 8080); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("Tunnel err = %v, want ErrRunnerUnsupported", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close err = %v", err)
	}

	// Verify LocalRunner picks up sandbox.Current() when Sandbox field is nil.
	prev := Current()
	SetCurrent(sb)
	defer SetCurrent(prev)
	defaultLocal := NewLocalRunner()
	if ok, _ := defaultLocal.Available(context.Background()); !ok {
		t.Error("expected NewLocalRunner().Available()=true")
	}
	if runtime.GOOS != "windows" {
		res2, err := defaultLocal.Exec(context.Background(), ExecRequest{Command: []string{"/bin/sh", "-c", "printf ok"}})
		if err != nil || string(res2.Stdout) != "ok" {
			t.Errorf("NewLocalRunner().Exec failed: res=%+v err=%v", res2, err)
		}
	}
}

func TestRunner_DockerSBXMissingBinaryReturnsInstallHint(t *testing.T) {
	r := NewDockerSBXRunner(DockerSBXConfig{
		LookPath: func(string) (string, error) {
			return "", os.ErrNotExist
		},
	})

	caps := r.Capabilities()
	if !caps.HardwareVM || !caps.DockerInSandbox || !caps.WindowsSupported {
		t.Fatalf("docker-sbx capabilities mismatch: %+v", caps)
	}

	ok, msg := r.Available(context.Background())
	if ok {
		t.Fatal("expected Available()=false when sbx binary is missing")
	}
	for _, want := range []string{"sbx", "https://docs.docker.com/ai/sandboxes/", "brew", "winget"} {
		if !strings.Contains(msg, want) {
			t.Errorf("install hint missing %q: %s", want, msg)
		}
	}

	_, err := r.Exec(context.Background(), ExecRequest{Command: []string{"echo", "hi"}})
	if !errors.Is(err, ErrRunnerUnavailable) {
		t.Fatalf("Exec err = %v, want ErrRunnerUnavailable", err)
	}
	if !strings.Contains(err.Error(), "https://docs.docker.com/ai/sandboxes/") {
		t.Errorf("Exec missing-binary error should contain install instructions, got: %v", err)
	}
}

func TestRunner_DockerSBXLifecycleAndSecretScrubbing(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "sk-host-secret-must-not-leak")
	t.Setenv("EXPLICIT_ALLOWED_KEY", "allowed-host-val")

	type call struct {
		name string
		args []string
		env  []string
	}
	var calls []call
	fakeExec := func(ctx context.Context, name string, args []string, stdin []byte, workdir string, env []string) (*ExecResult, error) {
		calls = append(calls, call{name: name, args: append([]string(nil), args...), env: append([]string(nil), env...)})
		if len(args) > 0 && args[0] == "--version" {
			return &ExecResult{Stdout: []byte("sbx 1.4.2\n")}, nil
		}
		return &ExecResult{Stdout: []byte("ok\n"), ExitCode: 0}, nil
	}

	r := NewDockerSBXRunner(DockerSBXConfig{
		SandboxName: "uta-test-vm",
		Template:    "docker/sandbox-templates:shell",
		Workdir:     "/workspace",
		AllowEnv:    []string{"EXPLICIT_ALLOWED_KEY"},
		LookPath:    func(file string) (string, error) { return "/usr/local/bin/" + file, nil },
		Exec:        fakeExec,
	})

	ok, detail := r.Available(context.Background())
	if !ok || !strings.Contains(detail, "sbx 1.4.2") {
		t.Fatalf("Available() = (%v, %q)", ok, detail)
	}

	// First Exec -> `sbx run`.
	res, err := r.Exec(context.Background(), ExecRequest{
		Command: []string{"go", "test", "./..."},
		Env: []string{
			"GOFLAGS=-count=1",
			"ANTHROPIC_API_KEY=sk-ant-should-be-scrubbed",
		},
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("first Exec failed: res=%+v err=%v", res, err)
	}

	// Second Exec -> `sbx exec` reusing the same sandbox name.
	if _, err := r.Exec(context.Background(), ExecRequest{Command: []string{"docker", "ps"}}); err != nil {
		t.Fatalf("second Exec failed: %v", err)
	}

	// Close -> `sbx rm -f uta-test-vm`.
	if err := r.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
	// Second Close is a no-op.
	if err := r.Close(); err != nil {
		t.Fatalf("second Close failed: %v", err)
	}

	if len(calls) != 4 { // --version, run, exec, rm
		t.Fatalf("expected 4 sbx invocations, got %d: %+v", len(calls), calls)
	}

	runCall := calls[1]
	runJoined := strings.Join(runCall.args, " ")
	for _, want := range []string{"run", "--name uta-test-vm", "--template docker/sandbox-templates:shell", "-w /workspace", "-e GOFLAGS=-count=1", "-e EXPLICIT_ALLOWED_KEY=allowed-host-val", "-- go test ./..."} {
		if !strings.Contains(runJoined, want) {
			t.Errorf("sbx run args missing %q:\n%s", want, runJoined)
		}
	}
	for _, forbidden := range []string{"sk-ant-should-be-scrubbed", "sk-host-secret-must-not-leak"} {
		if strings.Contains(runJoined, forbidden) {
			t.Errorf("secret %q leaked into sbx run args: %s", forbidden, runJoined)
		}
		if strings.Contains(strings.Join(runCall.env, "\n"), forbidden) {
			t.Errorf("secret %q leaked into sbx subprocess env", forbidden)
		}
	}

	execCall := calls[2]
	if execCall.args[0] != "exec" || !strings.Contains(strings.Join(execCall.args, " "), "uta-test-vm -- docker ps") {
		t.Errorf("unexpected sbx exec args: %v", execCall.args)
	}

	rmCall := calls[3]
	if strings.Join(rmCall.args, " ") != "rm -f uta-test-vm" {
		t.Errorf("unexpected sbx rm args: %v", rmCall.args)
	}

	// Reject flag-like sandbox name.
	bad := NewDockerSBXRunner(DockerSBXConfig{
		SandboxName: "-evil-flag",
		LookPath:    func(file string) (string, error) { return "/usr/local/bin/sbx", nil },
		Exec:        fakeExec,
	})
	if _, err := bad.Exec(context.Background(), ExecRequest{Command: []string{"true"}}); err == nil {
		t.Error("expected error for sandbox name starting with '-'")
	}

	if _, err := r.Snapshot(context.Background(), SnapshotRequest{}); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("Snapshot err = %v, want ErrRunnerUnsupported", err)
	}
}

func TestRunner_SpritesRESTLifecycleAndSSRF(t *testing.T) {
	var (
		mu             sync.Mutex
		requests       []string
		tunnelDeleted  bool
		spriteDeleted  bool
		lastExecEnvMap map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-sprites-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()

		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "sprite-alpha"})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites/sprite-alpha/exec":
			var body struct {
				Cmd []string          `json:"cmd"`
				Env map[string]string `json:"env"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			lastExecEnvMap = body.Env
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stdout":    "ran:" + strings.Join(body.Cmd, " "),
				"stderr":    "",
				"exit_code": 0,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites/sprite-alpha/checkpoints":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":         "chk-001",
				"name":       "pre-refactor",
				"created_at": "2026-12-30T10:00:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites/sprite-alpha/checkpoints/chk-001/restore":
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/sprites/sprite-alpha/checkpoints/chk-001/fork":
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "sprite-beta"})
		case r.Method == http.MethodPut && r.URL.Path == "/v1/sprites/sprite-alpha/url":
			// Empty url tests canonical fallback https://<sprite>.sprites.app
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sprites/sprite-alpha/url":
			mu.Lock()
			tunnelDeleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/sprites/sprite-alpha":
			mu.Lock()
			spriteDeleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	// Unconfigured token -> unavailable.
	t.Setenv(SpritesTokenEnv, "")
	unavail := NewSpritesRunner(SpritesConfig{APIURL: srv.URL})
	if ok, _ := unavail.Available(context.Background()); ok {
		t.Fatal("expected SpritesRunner unavailable without token")
	}

	r := NewSpritesRunner(SpritesConfig{
		Token:  "test-sprites-tok",
		APIURL: srv.URL,
	})
	if ok, _ := r.Available(context.Background()); !ok {
		t.Fatal("expected SpritesRunner available with loopback httptest URL and token")
	}
	caps := r.Capabilities()
	if !caps.HardwareVM || !caps.Snapshots || !caps.Forking || !caps.Tunnels || !caps.Remote {
		t.Errorf("unexpected sprites capabilities: %+v", caps)
	}

	res, err := r.Exec(context.Background(), ExecRequest{
		Command: []string{"go", "version"},
		Env:     []string{"SAFE_VAR=1", "OPENAI_API_KEY=sk-must-not-send"},
	})
	if err != nil {
		t.Fatalf("Sprites.Exec failed: %v", err)
	}
	if string(res.Stdout) != "ran:go version" || res.ExitCode != 0 {
		t.Fatalf("unexpected exec result: %+v", res)
	}
	if _, leaked := lastExecEnvMap["OPENAI_API_KEY"]; leaked {
		t.Error("OPENAI_API_KEY leaked to Sprites API")
	}
	if lastExecEnvMap["SAFE_VAR"] != "1" {
		t.Errorf("SAFE_VAR missing from Sprites exec env: %+v", lastExecEnvMap)
	}

	snap, err := r.Snapshot(context.Background(), SnapshotRequest{Name: "pre-refactor", Description: "checkpoint"})
	if err != nil {
		t.Fatalf("Sprites.Snapshot failed: %v", err)
	}
	if snap.ID != "chk-001" || snap.Runner != "sprites" || snap.Name != "pre-refactor" {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}

	if err := r.Restore(context.Background(), snap.ID); err != nil {
		t.Fatalf("Sprites.Restore failed: %v", err)
	}

	forked, err := r.Fork(context.Background(), snap.ID, "sprite-beta")
	if err != nil || forked != "sprite-beta" {
		t.Fatalf("Sprites.Fork = (%q, %v), want (\"sprite-beta\", nil)", forked, err)
	}

	tunnelURL, closer, err := r.Tunnel(context.Background(), 3000)
	if err != nil {
		t.Fatalf("Sprites.Tunnel failed: %v", err)
	}
	if tunnelURL != "https://sprite-alpha.sprites.app" {
		t.Errorf("Tunnel URL = %q, want https://sprite-alpha.sprites.app", tunnelURL)
	}
	if err := closer.Close(); err != nil {
		t.Errorf("Tunnel closer.Close failed: %v", err)
	}
	if !tunnelDeleted {
		t.Error("expected tunnel DELETE request on closer.Close()")
	}

	if err := r.Close(); err != nil {
		t.Fatalf("Sprites.Close failed: %v", err)
	}
	if !spriteDeleted {
		t.Error("expected sprite DELETE request on Close()")
	}

	// Strict SSRF / metadata URL blocking.
	ssrfCases := []string{
		"http://169.254.169.254/latest/meta-data",
		"https://169.254.169.254",
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://metadata.google.internal",
		"http://[fd00:ec2::254]/",
		"http://[::ffff:169.254.169.254]/",
		"http://100.100.100.200/latest/meta-data",
		"http://192.0.0.192/opc/v2/instance/",
		"http://0.0.0.0:8080",
		"file:///etc/passwd",
		"gopher://127.0.0.1:80/",
		"http://api.sprites.dev", // non-loopback plaintext HTTP forbidden
		"https://user:pass@api.sprites.dev",
	}
	for _, badURL := range ssrfCases {
		bad := NewSpritesRunner(SpritesConfig{Token: "tok", APIURL: badURL})
		if ok, _ := bad.Available(context.Background()); ok {
			t.Errorf("expected Available()=false for SSRF URL %q", badURL)
		}
		if _, err := bad.Exec(context.Background(), ExecRequest{Command: []string{"id"}}); !errors.Is(err, ErrRunnerSSRFBlocked) {
			t.Errorf("Exec(%q) err = %v, want ErrRunnerSSRFBlocked", badURL, err)
		}
	}

	// Redirect to cloud metadata IP is also blocked!
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://169.254.169.254/latest/meta-data", http.StatusFound)
	}))
	defer redirSrv.Close()
	redirRunner := NewSpritesRunner(SpritesConfig{Token: "tok", APIURL: redirSrv.URL})
	if _, err := redirRunner.Exec(context.Background(), ExecRequest{Command: []string{"id"}}); !errors.Is(err, ErrRunnerSSRFBlocked) {
		t.Errorf("redirect to metadata IP err = %v, want ErrRunnerSSRFBlocked", err)
	}
}

func TestRunner_E2BRESTLifecycleAndSSRF(t *testing.T) {
	var (
		mu             sync.Mutex
		sandboxDeleted bool
		tunnelDeleted  bool
		lastEnv        map[string]string
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("X-API-Key"); got != "e2b-secret-key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID": "sbx-fc-99",
				"domain":    "e2b.app",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx-fc-99/commands":
			var body struct {
				Cmd  []string          `json:"cmd"`
				Envs map[string]string `json:"envs"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			lastEnv = body.Envs
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"stdout":   "e2b:" + strings.Join(body.Cmd, " "),
				"stderr":   "",
				"exitCode": 0,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx-fc-99/pause":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"snapshot_id": "snap-fc-99",
				"created_at":  "2026-12-30T10:05:00Z",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/snap-fc-99/resume":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"sandboxID": "sbx-fc-99",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/sandboxes/sbx-fc-99/tunnels":
			// 404 exercises native E2B host URL fallback https://<port>-<sandboxID>.e2b.app
			http.NotFound(w, r)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx-fc-99/tunnels/8080":
			mu.Lock()
			tunnelDeleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodDelete && r.URL.Path == "/sandboxes/sbx-fc-99":
			mu.Lock()
			sandboxDeleted = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	t.Setenv(E2BAPIKeyEnv, "")
	if ok, _ := NewE2BRunner(E2BConfig{APIURL: srv.URL}).Available(context.Background()); ok {
		t.Fatal("expected E2BRunner unavailable without E2B_API_KEY")
	}

	r := NewE2BRunner(E2BConfig{
		APIKey: "e2b-secret-key",
		APIURL: srv.URL,
	})
	if ok, _ := r.Available(context.Background()); !ok {
		t.Fatal("expected E2BRunner available with loopback URL and API key")
	}
	caps := r.Capabilities()
	if !caps.HardwareVM || !caps.Snapshots || caps.Forking || !caps.Tunnels || !caps.Remote {
		t.Errorf("unexpected e2b capabilities: %+v", caps)
	}

	res, err := r.Exec(context.Background(), ExecRequest{
		Command: []string{"python3", "-c", "print(1)"},
		Env:     []string{"APP_ENV=test", "GITHUB_TOKEN=ghp_should_not_leak"},
	})
	if err != nil {
		t.Fatalf("E2B.Exec failed: %v", err)
	}
	if string(res.Stdout) != "e2b:python3 -c print(1)" || res.ExitCode != 0 {
		t.Fatalf("unexpected E2B exec result: %+v", res)
	}
	if _, leaked := lastEnv["GITHUB_TOKEN"]; leaked {
		t.Error("GITHUB_TOKEN leaked to E2B API")
	}
	if lastEnv["APP_ENV"] != "test" {
		t.Errorf("APP_ENV missing from E2B exec env: %+v", lastEnv)
	}

	snap, err := r.Snapshot(context.Background(), SnapshotRequest{Name: "paused-1"})
	if err != nil {
		t.Fatalf("E2B.Snapshot failed: %v", err)
	}
	if snap.ID != "snap-fc-99" || snap.Runner != "e2b" {
		t.Fatalf("unexpected E2B snapshot: %+v", snap)
	}

	if err := r.Restore(context.Background(), snap.ID); err != nil {
		t.Fatalf("E2B.Restore failed: %v", err)
	}

	if _, err := r.Fork(context.Background(), snap.ID, "clone"); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("E2B.Fork err = %v, want ErrRunnerUnsupported", err)
	}

	tunnelURL, closer, err := r.Tunnel(context.Background(), 8080)
	if err != nil {
		t.Fatalf("E2B.Tunnel failed: %v", err)
	}
	if tunnelURL != "https://8080-sbx-fc-99.e2b.app" {
		t.Errorf("E2B Tunnel URL = %q, want https://8080-sbx-fc-99.e2b.app", tunnelURL)
	}
	if err := closer.Close(); err != nil {
		t.Errorf("E2B tunnel closer.Close failed: %v", err)
	}
	if !tunnelDeleted {
		t.Error("expected DELETE /sandboxes/sbx-fc-99/tunnels/8080")
	}

	if err := r.Close(); err != nil {
		t.Fatalf("E2B.Close failed: %v", err)
	}
	if !sandboxDeleted {
		t.Error("expected DELETE /sandboxes/sbx-fc-99 on Close()")
	}

	// SSRF protection on E2B API URL.
	bad := NewE2BRunner(E2BConfig{APIKey: "k", APIURL: "http://169.254.169.254/latest/meta-data"})
	if _, err := bad.Exec(context.Background(), ExecRequest{Command: []string{"id"}}); !errors.Is(err, ErrRunnerSSRFBlocked) {
		t.Errorf("E2B SSRF err = %v, want ErrRunnerSSRFBlocked", err)
	}
}

func TestRunner_SSHQuotingFlagsScrubAndInjectionDefense(t *testing.T) {
	t.Setenv(SSHHostEnv, "")
	t.Setenv("OPENAI_API_KEY", "sk-local-secret-should-not-leak")

	// Without UTA_SSH_HOST -> unavailable.
	unavail := NewSSHRunner(SSHConfig{LookPath: func(string) (string, error) { return "/usr/bin/ssh", nil }})
	if ok, _ := unavail.Available(context.Background()); ok {
		t.Fatal("expected SSHRunner unavailable without host")
	}

	var gotBin string
	var gotArgs []string
	var gotStdin []byte
	var gotEnv []string
	r := NewSSHRunner(SSHConfig{
		Host:         "devbox.internal",
		User:         "alice",
		Port:         2222,
		IdentityFile: "/home/alice/.ssh/id_ed25519",
		LookPath:     func(string) (string, error) { return "/usr/bin/ssh", nil },
		Exec: func(ctx context.Context, name string, args []string, stdin []byte, workdir string, env []string) (*ExecResult, error) {
			gotBin = name
			gotArgs = append([]string(nil), args...)
			gotStdin = append([]byte(nil), stdin...)
			gotEnv = append([]string(nil), env...)
			return &ExecResult{Stdout: []byte("remote-ok\n"), ExitCode: 0}, nil
		},
	})

	if ok, detail := r.Available(context.Background()); !ok || !strings.Contains(detail, "alice@devbox.internal") {
		t.Fatalf("Available() = (%v, %q)", ok, detail)
	}
	caps := r.Capabilities()
	if !caps.Remote || !caps.WindowsSupported || caps.HardwareVM || caps.Snapshots {
		t.Errorf("unexpected ssh capabilities: %+v", caps)
	}

	res, err := r.Exec(context.Background(), ExecRequest{
		Command: []string{"echo", "hello world", "it's $(rm -rf /); `id`"},
		Workdir: "/srv/my repo's dir",
		Env: []string{
			"GOFLAGS=-mod=readonly",
			"ANTHROPIC_API_KEY=sk-ant-must-be-scrubbed",
			"AWS_SECRET_ACCESS_KEY=secret-must-be-scrubbed",
		},
		Stdin: []byte("hello-stdin"),
	})
	if err != nil {
		t.Fatalf("SSH.Exec failed: %v", err)
	}
	if string(res.Stdout) != "remote-ok\n" || gotBin != "/usr/bin/ssh" || string(gotStdin) != "hello-stdin" {
		t.Fatalf("unexpected ssh exec outcome: bin=%q res=%+v stdin=%q", gotBin, res, string(gotStdin))
	}

	// Verify required SSH flags and -- delimiter.
	joined := strings.Join(gotArgs[:len(gotArgs)-1], " ")
	for _, want := range []string{
		"-o BatchMode=yes",
		"-o StrictHostKeyChecking=accept-new",
		"-o ConnectTimeout=10",
		"-p 2222",
		"-i /home/alice/.ssh/id_ed25519",
		"-- alice@devbox.internal",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("ssh args missing %q:\n%v", want, gotArgs)
		}
	}

	// Verify shell quoting and scrubbed remote env.
	remoteCmd := gotArgs[len(gotArgs)-1]
	for _, want := range []string{
		`cd '/srv/my repo'"'"'s dir' &&`,
		`env GOFLAGS='-mod=readonly'`,
		`'echo' 'hello world' 'it'"'"'s $(rm -rf /); ` + "`id`" + `'`,
	} {
		if !strings.Contains(remoteCmd, want) {
			t.Errorf("remote command missing %q:\n%s", want, remoteCmd)
		}
	}
	for _, forbidden := range []string{"ANTHROPIC_API_KEY", "sk-ant-must-be-scrubbed", "AWS_SECRET_ACCESS_KEY"} {
		if strings.Contains(remoteCmd, forbidden) {
			t.Errorf("secret %q leaked into remote ssh command: %s", forbidden, remoteCmd)
		}
	}
	if strings.Contains(strings.Join(gotEnv, "\n"), "sk-local-secret-should-not-leak") {
		t.Error("local OPENAI_API_KEY leaked into ssh subprocess environment")
	}

	// Option-injection host must be rejected.
	evilHost := NewSSHRunner(SSHConfig{
		Host:     "-oProxyCommand=id",
		LookPath: func(string) (string, error) { return "/usr/bin/ssh", nil },
	})
	if ok, _ := evilHost.Available(context.Background()); ok {
		t.Error("expected host starting with '-' to fail Available()")
	}
	if _, err := evilHost.Exec(context.Background(), ExecRequest{Command: []string{"true"}}); err == nil {
		t.Error("expected host starting with '-' to be rejected")
	}

	// Invalid env key injection must be rejected.
	if _, err := r.Exec(context.Background(), ExecRequest{
		Command: []string{"true"},
		Env:     []string{"BAD;ID=1"},
	}); err == nil {
		t.Error("expected invalid POSIX env var name to be rejected")
	}

	// Unsupported VM ops.
	if _, err := r.Snapshot(context.Background(), SnapshotRequest{}); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("SSH.Snapshot err = %v, want ErrRunnerUnsupported", err)
	}
	if err := r.Restore(context.Background(), "s1"); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("SSH.Restore err = %v, want ErrRunnerUnsupported", err)
	}
	if _, err := r.Fork(context.Background(), "s1", "f1"); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("SSH.Fork err = %v, want ErrRunnerUnsupported", err)
	}
	if _, _, err := r.Tunnel(context.Background(), 8080); !errors.Is(err, ErrRunnerUnsupported) {
		t.Errorf("SSH.Tunnel err = %v, want ErrRunnerUnsupported", err)
	}
}

// Compile-time interface assertions for all 5 runner implementations.
var (
	_ Runner    = (*LocalRunner)(nil)
	_ Runner    = (*DockerSBXRunner)(nil)
	_ Runner    = (*SpritesRunner)(nil)
	_ Runner    = (*E2BRunner)(nil)
	_ Runner    = (*SSHRunner)(nil)
	_ io.Closer = (*LocalRunner)(nil)
)
