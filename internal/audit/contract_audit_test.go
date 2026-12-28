package audit

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/config"
	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/profile"
)

func TestBuildReflectorRequest_ProfileToolsPoliciesAndModeVibe(t *testing.T) {
	projectRoot := t.TempDir()
	fixture := filepath.Join("..", "..", "tests", "fixtures", "contracts", "reentrancy.sol")

	if err := profile.AppendVibe(projectRoot, "audit", "Focus on CEI reentrancy in withdrawAll and unguarded sweep."); err != nil {
		t.Fatalf("AppendVibe: %v", err)
	}

	auditProf := &profile.MissionProfile{
		Name:         "audit",
		Personas:     []string{"trail-of-bits", "formal-verification"},
		Tools:        []string{"slither", "aderyn"},
		AllowedTools: []string{"Read", "Bash(slither *)"},
		DeniedTools:  []string{"Write"},
		Env:          map[string]string{"AUDIT_STRICT": "1"},
		Policies: profile.Policies{
			HITLSeverity:      "high",
			TokenBudget:       50000,
			PerCallBudget:     10000,
			DollarBudgetCents: 250,
		},
	}

	req, err := BuildReflectorRequest(Options{
		TargetPath:      fixture,
		ProjectRoot:     projectRoot,
		ProjectName:     "vault-proj",
		Profile:         auditProf,
		Fix:             true,
		PreApproveTools: []string{"Read", "Write"},
	})
	if err != nil {
		t.Fatalf("BuildReflectorRequest: %v", err)
	}

	if req.ModeName != "audit" {
		t.Errorf("ModeName = %q, want \"audit\"", req.ModeName)
	}
	if req.StopWhen != engine.StopAtNoHigh {
		t.Errorf("StopWhen = %q, want %q", req.StopWhen, engine.StopAtNoHigh)
	}
	if req.Reviser == nil || !strings.Contains(req.Reviser.Prompt, "## Current vibe") || !strings.Contains(req.Reviser.Prompt, "Focus on CEI reentrancy") {
		t.Errorf("reviser missing injected mode vibe: %+v", req.Reviser)
	}
	if len(req.Critics) != 2 {
		t.Fatalf("len(Critics) = %d, want 2", len(req.Critics))
	}
	for _, c := range req.Critics {
		if !strings.Contains(c.Prompt, "## Current vibe") || !strings.Contains(c.Prompt, "Focus on CEI reentrancy") {
			t.Errorf("critic %q missing injected mode vibe:\n%s", c.ID, c.Prompt)
		}
	}

	if len(req.Tools) != 2 || req.Tools[0].Adapter != "slither" || req.Tools[1].Adapter != "aderyn" {
		t.Errorf("unexpected Tools: %+v", req.Tools)
	}
	if req.MaxTokens != 50000 || req.PerCallMaxTokens != 10000 || req.MaxUSDCents != 250 {
		t.Errorf("budget caps not applied: max=%d perCall=%d cents=%d", req.MaxTokens, req.PerCallMaxTokens, req.MaxUSDCents)
	}
	if len(req.PreApproveTools) != 1 || req.PreApproveTools[0] != "Read" {
		t.Errorf("PreApproveTools = %v, want [Read] after profile intersection/deny", req.PreApproveTools)
	}

	sawFileEnv := false
	sawProfileEnv := false
	for _, kv := range req.Env {
		if strings.HasPrefix(kv, "UTA_AUDIT_FILE=") && strings.HasSuffix(kv, "reentrancy.sol") {
			sawFileEnv = true
		}
		if kv == "AUDIT_STRICT=1" {
			sawProfileEnv = true
		}
	}
	if !sawFileEnv {
		t.Errorf("expected UTA_AUDIT_FILE env for single-contract target, got %v", req.Env)
	}
	if !sawProfileEnv {
		t.Errorf("expected AUDIT_STRICT=1 merged from profile, got %v", req.Env)
	}
}

func TestBuildReflectorRequest_LoadsDefaultVibeWhenNoProfile(t *testing.T) {
	projectRoot := t.TempDir()
	if err := profile.AppendVibe(projectRoot, profile.DefaultProfileName, "Flag missing access control on ETH sweeps."); err != nil {
		t.Fatalf("AppendVibe(default): %v", err)
	}

	req, err := BuildReflectorRequest(Options{
		TargetPath:  projectRoot,
		ProjectRoot: projectRoot,
	})
	if err != nil {
		t.Fatalf("BuildReflectorRequest: %v", err)
	}
	if len(req.Critics) != len(DefaultCritics) {
		t.Fatalf("len(Critics) = %d, want %d", len(req.Critics), len(DefaultCritics))
	}
	for _, c := range req.Critics {
		if !strings.Contains(c.Prompt, "Flag missing access control on ETH sweeps.") {
			t.Errorf("critic %q did not receive default.vibe.md section", c.ID)
		}
	}
}

func TestBuildReflectorRequest_NoVibeFileLeavesPromptsUnchanged(t *testing.T) {
	projectRoot := t.TempDir()
	req, err := BuildReflectorRequest(Options{
		TargetPath:  projectRoot,
		ProjectRoot: projectRoot,
	})
	if err != nil {
		t.Fatalf("BuildReflectorRequest: %v", err)
	}
	for _, c := range req.Critics {
		if strings.Contains(c.Prompt, "## Current vibe") {
			t.Errorf("unexpected vibe section in critic %q when no vibe file exists", c.ID)
		}
	}
}

func TestBuildReflectorRequest_UserPersonaOverrideAndValidation(t *testing.T) {
	dir := t.TempDir()
	userPersonas := []*config.Persona{
		{ID: "trail-of-bits", Title: "No-Force Ignored", Prompt: "ignored", Force: false},
		{ID: "openzeppelin-style", Title: "Forced Override", Prompt: "custom-oz-prompt", Force: true},
	}
	req, err := BuildReflectorRequest(Options{
		TargetPath:   dir,
		UserPersonas: userPersonas,
	})
	if err != nil {
		t.Fatalf("BuildReflectorRequest: %v", err)
	}
	if req.Critics[0].Prompt == "ignored" {
		t.Errorf("non-forced user persona should not override built-in")
	}
	if req.Critics[1].Prompt != "custom-oz-prompt" {
		t.Errorf("forced user persona should override built-in, got %q", req.Critics[1].Prompt)
	}

	// ToolsOnly without tools must error.
	if _, err := BuildReflectorRequest(Options{TargetPath: dir, ToolsOnly: true}); err == nil {
		t.Errorf("expected error when ToolsOnly=true with no tools")
	}
	// Unknown critic must error.
	if _, err := BuildReflectorRequest(Options{TargetPath: dir, Critics: []string{"nonexistent-persona"}}); err == nil {
		t.Errorf("expected error for unknown critic")
	}
}
