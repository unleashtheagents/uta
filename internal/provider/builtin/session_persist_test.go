package builtin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/unleashtheagents/uta/internal/provider"
)

func TestOpenAICompatible_PersistsSessionAcrossInstances(t *testing.T) {
	var lastMessages []nebiusChatMessage
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req nebiusChatRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		lastMessages = req.Messages
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"1","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"reply"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`))
	}))
	defer srv.Close()

	sessDir := t.TempDir()
	p1 := &Nebius{BaseURL: srv.URL, APIKey: "test-key", Model: "m", SessionDir: sessDir}
	res1, err := p1.RunHeadless(context.Background(), "first secret phrase: pineapple-42", provider.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}

	// Simulate a brand-new CLI process (fresh Nebius struct with empty in-memory sessions map).
	p2 := &Nebius{BaseURL: srv.URL, APIKey: "test-key", Model: "m", SessionDir: sessDir}
	_, err = p2.ResumeHeadless(context.Background(), res1.SessionID, "what was the secret phrase?", provider.RunOptions{}, nil)
	if err != nil {
		t.Fatalf("turn 2 resume: %v", err)
	}

	foundPrior := false
	for _, m := range lastMessages {
		if strings.Contains(m.Content, "pineapple-42") {
			foundPrior = true
			break
		}
	}
	if !foundPrior {
		t.Fatalf("turn 2 did not load persisted history across instances; messages=%+v", lastMessages)
	}
}
