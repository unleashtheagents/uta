package otel

import (
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

func TestBuildTrace_RedactsSecretsInGoalTitleAndError(t *testing.T) {
	now := time.Now().UTC()
	end := now.Add(time.Second)
	sess := store.Session{
		ID:        "sess-otel-redact",
		Goal:      "deploy with token ghp_1234567890abcdefghijklmnopqrstuvwxyz",
		Worker:    "nebius",
		Status:    "failed",
		CreatedAt: now,
	}
	subs := []store.Subtask{
		{
			ID:          "st-1",
			SessionID:   sess.ID,
			Title:       "call with sk-ant-api03-1234567890abcdef1234567890abcdef",
			Worker:      "claude",
			Status:      "failed",
			StartedAt:   &now,
			CompletedAt: &end,
			Error:       "auth failed for https://alice:supersecretpass@example.com/api",
			ErrorKind:   "auth",
		},
	}

	trace := BuildTrace(sess, subs, nil)
	spans := trace.ResourceSpans[0].ScopeSpans[0].Spans
	for _, sp := range spans {
		if strings.Contains(sp.Name, "sk-ant-api03") {
			t.Errorf("unredacted secret in span name: %q", sp.Name)
		}
		if strings.Contains(sp.Status.Message, "supersecretpass") {
			t.Errorf("unredacted secret in span status message: %q", sp.Status.Message)
		}
		for _, a := range sp.Attributes {
			if a.Value.StringValue != nil && strings.Contains(*a.Value.StringValue, "ghp_1234567890") {
				t.Errorf("unredacted secret in span attribute %s: %q", a.Key, *a.Value.StringValue)
			}
		}
	}
}
