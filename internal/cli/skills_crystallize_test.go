package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/skills"
)

func TestSkillsCrystallize_RedactsSecretsAndIsDiscoverable(t *testing.T) {
	tmp := t.TempDir()
	syntheticSecret := strings.Join([]string{"sk-ant-api03-", "abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"}, "")
	trace := skills.SessionTrace{
		ID:        "99887766-1111-2222-3333-444444444444",
		Goal:      "Add token-bucket rate limiter with secret " + syntheticSecret,
		Worker:    "claude",
		Status:    "completed",
		ModeName:  "dev",
		CreatedAt: time.Now().UTC(),
		Subtasks: []skills.SubtaskTrace{
			{
				ID:         "s1",
				Ord:        1,
				Title:      "Implement limiter",
				Status:     "completed",
				ResultText: "Added internal/ratelimit/limiter.go",
			},
		},
		Events: []skills.EventTrace{
			{Kind: "gate_passed", Payload: json.RawMessage(`{"cmd":"go test -race ./internal/ratelimit/...","exit":0}`)},
			{Kind: "subtask_tool_call", Payload: json.RawMessage(`{"name":"edit_file"}`)},
		},
	}

	outDir := filepath.Join(tmp, ".agents", "skills")
	rep, err := skills.Crystallize(context.Background(), []skills.SessionTrace{trace}, skills.CrystallizeOptions{
		Workdir:     tmp,
		OutDir:      outDir,
		SkillName:   "rate-limit-gateway",
		RequireGate: true,
	})
	if err != nil {
		t.Fatalf("skills.Crystallize: %v", err)
	}
	if len(rep.Skills) != 1 || !rep.Skills[0].Written {
		t.Fatalf("expected 1 written crystallized skill, got %+v", rep.Skills)
	}

	sk := rep.Skills[0]
	raw, err := os.ReadFile(sk.Path)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", sk.Path, err)
	}
	md := string(raw)
	if strings.Contains(md, "sk-ant-api03-") {
		t.Fatalf("crystallized SKILL.md leaked secret:\n%s", md)
	}
	if !strings.Contains(md, "go test -race ./internal/ratelimit/...") {
		t.Fatalf("crystallized SKILL.md missing verification gate:\n%s", md)
	}

	// Verify skills.Discover finds the newly crystallized skill!
	cat := skills.Discover(tmp, "")
	if _, ok := cat.Find(sk.Slug); !ok {
		t.Fatalf("crystallized skill %q was not discovered by skills.Discover; items=%+v", sk.Slug, cat.Items)
	}
}
