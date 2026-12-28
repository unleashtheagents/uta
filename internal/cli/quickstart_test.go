package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func seedSampleGoRepo(t *testing.T, dir string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/sample\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("# Sample Service\nA Go HTTP microservice.\n"), 0o644); err != nil {
		t.Fatalf("write README.md: %v", err)
	}
	pkgDir := filepath.Join(dir, "internal", "auth")
	if err := os.MkdirAll(pkgDir, 0o755); err != nil {
		t.Fatalf("mkdir internal/auth: %v", err)
	}
	if err := os.WriteFile(filepath.Join(pkgDir, "token.go"), []byte("package auth\n\nfunc Verify(tok string) bool { return tok != \"\" }\n"), 0o644); err != nil {
		t.Fatalf("write token.go: %v", err)
	}
}

func TestQuickstartCmd_NonInteractiveZeroProvidersAndGoStack(t *testing.T) {
	_, workdir := setupIsolatedCLIEnv(t)
	seedSampleGoRepo(t, workdir)

	out, _, err := execRootCmd(t, "", "quickstart", "--non-interactive")
	if err != nil {
		t.Fatalf("uta quickstart --non-interactive: %v", err)
	}
	for _, want := range []string{
		"uta Quickstart — Your AI Coordinator is Ready",
		"Go",
		"go test ./...",
		"0 external providers detected",
		"uta demo",
		"@README.md",
		"internal",
		"uta templates list",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("quickstart output missing %q:\n%s", want, out)
		}
	}
}

func TestQuickstartCmd_JSONWithMultipleProvidersAndIntentAlignment(t *testing.T) {
	utaHome, workdir := setupIsolatedCLIEnv(t)
	seedSampleGoRepo(t, workdir)
	installFakeCLIProvider(t, utaHome, "alpha", "#!/bin/sh\necho alpha-ok\n")
	installFakeCLIProvider(t, utaHome, "beta", "#!/bin/sh\necho beta-ok\n")

	out, _, err := execRootCmd(t, "", "quickstart", "--json")
	if err != nil {
		t.Fatalf("uta quickstart --json: %v", err)
	}
	var rep quickstartReport
	if err := json.Unmarshal([]byte(out), &rep); err != nil {
		t.Fatalf("unmarshal quickstartReport: %v\n%s", err, out)
	}
	if rep.VerifyCmd != "go test ./..." {
		t.Errorf("VerifyCmd = %q, want go test ./...", rep.VerifyCmd)
	}
	if len(rep.Languages) != 1 || rep.Languages[0] != "Go" {
		t.Errorf("Languages = %v, want [Go]", rep.Languages)
	}
	if !rep.HeterogeneousReady || rep.ZeroProviders || len(rep.AvailableProviders) < 2 {
		t.Errorf("expected >=2 providers & HeterogeneousReady=true, got %+v", rep)
	}
	if len(rep.Missions) != 3 {
		t.Fatalf("len(Missions) = %d, want 3", len(rep.Missions))
	}

	// Verify the 3 tailored missions map cleanly onto the 3 intent tiers.
	i1 := ClassifyGoalIntent(rep.Missions[0].Goal, len(rep.AvailableProviders))
	if !i1.Direct {
		t.Errorf("Mission 1 (%q) expected Direct=true, got %+v", rep.Missions[0].Goal, i1)
	}
	i2 := ClassifyGoalIntent(rep.Missions[1].Goal, len(rep.AvailableProviders))
	if i2.Direct || i2.AutoIsolate || !i2.Heterogeneous {
		t.Errorf("Mission 2 (%q) expected Direct=false AutoIsolate=false Heterogeneous=true, got %+v", rep.Missions[1].Goal, i2)
	}
	i3 := ClassifyGoalIntent(rep.Missions[2].Goal, len(rep.AvailableProviders))
	if i3.Direct || !i3.AutoIsolate || !i3.Heterogeneous {
		t.Errorf("Mission 3 (%q) expected Direct=false AutoIsolate=true Heterogeneous=true, got %+v", rep.Missions[2].Goal, i3)
	}
}

func TestQuickstartCmd_RunDemoAndMission1AndPromptHelper(t *testing.T) {
	utaHome, workdir := setupIsolatedCLIEnv(t)
	seedSampleGoRepo(t, workdir)

	// 1. `--run demo` works even with 0 configured providers!
	demoOut, _, err := execRootCmd(t, "", "quickstart", "--run", "demo")
	if err != nil {
		t.Fatalf("quickstart --run demo: %v", err)
	}
	for _, want := range []string{
		"uta Quickstart — Your AI Coordinator is Ready",
		"uta demo — offline tour",
	} {
		if !strings.Contains(demoOut, want) {
			t.Errorf("quickstart --run demo missing %q:\n%s", want, demoOut)
		}
	}

	// 2. `--run 1` executes tailored mission 1 end-to-end against a detected provider.
	installFakeCLIProvider(t, utaHome, "mockworker", "#!/bin/sh\necho 'Quickstart mission 1 architecture summary'\n")
	m1Out, m1Err, err := execRootCmd(t, "", "quickstart", "--run", "1")
	if err != nil {
		t.Fatalf("quickstart --run 1: %v\nstderr:\n%s", err, m1Err)
	}
	if !strings.Contains(m1Out, "Quickstart mission 1 architecture summary") {
		t.Errorf("quickstart --run 1 stdout missing provider answer:\n%s", m1Out)
	}

	// 3. Interactive prompt helper handles 1/2/3/d/Enter and rejects bogus choice.
	var promptBuf strings.Builder
	choice, err := promptQuickstartChoice(strings.NewReader("2\n"), &promptBuf)
	if err != nil || choice != "2" {
		t.Errorf("promptQuickstartChoice(\"2\") = (%q, %v), want (\"2\", nil)", choice, err)
	}
	choice, err = promptQuickstartChoice(strings.NewReader("\n"), &promptBuf)
	if err != nil || choice != "" {
		t.Errorf("promptQuickstartChoice(\"\\n\") = (%q, %v), want (\"\", nil)", choice, err)
	}
	if _, err := promptQuickstartChoice(strings.NewReader("9\n"), &promptBuf); err == nil {
		t.Errorf("promptQuickstartChoice(\"9\") expected error, got nil")
	}
}

func TestQuickstartCmd_NoANSIEscapeLeakWhenPipedOrNoColor(t *testing.T) {
	_, workdir := setupIsolatedCLIEnv(t)
	seedSampleGoRepo(t, workdir)
	t.Setenv("NO_COLOR", "")

	// 1. Non-TTY buffer output (like execRootCmd or redirected stdout) must emit zero ANSI escapes.
	out, _, err := execRootCmd(t, "", "quickstart", "--non-interactive")
	if err != nil {
		t.Fatalf("quickstart --non-interactive: %v", err)
	}
	if strings.Contains(out, "\x1b[") {
		t.Errorf("non-TTY quickstart output leaked ANSI escape sequences:\n%q", out)
	}

	// 2. Real OS pipe (simulating `uta quickstart --non-interactive | cat`) must emit zero ANSI escapes.
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	rep := quickstartReport{
		Workdir:            workdir,
		Languages:          []string{"Go"},
		IndexedEntries:     4,
		VerifyCmd:          "go test ./...",
		AvailableProviders: []string{"claude", "codex"},
		DefaultWorker:      "claude",
		HeterogeneousReady: true,
		Missions: []quickstartMission{
			{ID: "1", Title: "Brief", Tier: "direct", Goal: "explain @README.md", Command: `uta "explain @README.md"`},
		},
	}
	done := make(chan string, 1)
	go func() {
		raw, _ := io.ReadAll(pr)
		_ = pr.Close()
		done <- string(raw)
	}()
	renderQuickstartSummary(pw, rep, false)
	_ = pw.Close()
	piped := <-done
	if strings.Contains(piped, "\x1b[") {
		t.Errorf("piped quickstart output leaked ANSI escape sequences:\n%q", piped)
	}
	if !strings.Contains(piped, "uta Quickstart — Your AI Coordinator is Ready") {
		t.Errorf("piped output missing summary header:\n%s", piped)
	}

	// 3. NO_COLOR=1 and --no-color both disable ANSI color cleanly.
	t.Setenv("NO_COLOR", "1")
	var buf bytes.Buffer
	renderQuickstartSummary(&buf, rep, false)
	if strings.Contains(buf.String(), "\x1b[") {
		t.Errorf("NO_COLOR=1 leaked ANSI escape sequences:\n%q", buf.String())
	}
	if quickstartUseColor(os.Stdout, false) {
		t.Errorf("quickstartUseColor returned true with NO_COLOR=1")
	}
	t.Setenv("NO_COLOR", "")
	if quickstartUseColor(os.Stdout, true) {
		t.Errorf("quickstartUseColor returned true with noColor=true")
	}
}
