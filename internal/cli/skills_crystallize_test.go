package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/skills"
	"github.com/unleashtheagents/uta/internal/store"
)

func TestSkillsCrystallize_RedactsSecretsAndIsDiscoverable(t *testing.T) {
	tmp := t.TempDir()
	sess := store.Session{
		ID:        "99887766-1111-2222-3333-444444444444",
		Goal:      "Add token-bucket rate limiter with secret sk-ant-api03-abcdefghijklmnopqrstuvwxyz0123456789ABCDEF",
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: time.Now(),
	}
	subs := []store.Subtask{
		{SpecID: "s1", Title: "Implement limiter", Worker: "claude", Status: "completed", ResultText: "Added internal/ratelimit/limiter.go"},
	}
	events := []store.EventRow{
		{Kind: "gate_passed", Payload: []byte(`{"cmd":"go test -race ./internal/ratelimit/..."}`)},
		{Kind: "subtask_tool_call", Payload: []byte(`{"tool_name":"edit_file"}`)},
	}

	slug := sanitizeSkillSlug("rate-limit-gateway")
	md := renderCrystallizedSkillMarkdown(slug, sess, subs, events, "All 14 race tests passed.")
	if strings.Contains(md, "sk-ant-api03-") {
		t.Fatalf("crystallized SKILL.md leaked secret:\n%s", md)
	}
	if !strings.Contains(md, "go test -race ./internal/ratelimit/...") {
		t.Fatalf("crystallized SKILL.md missing verification gate:\n%s", md)
	}

	skillFile := filepath.Join(tmp, ".agents", "skills", slug, "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(skillFile, []byte(md), 0o644); err != nil {
		t.Fatal(err)
	}

	// Verify skills.Discover finds the newly crystallized skill!
	cat := skills.Discover(tmp, "")
	if _, ok := cat.Find(slug); !ok {
		t.Fatalf("crystallized skill %q was not discovered by skills.Discover; items=%+v", slug, cat.Items)
	}
}
