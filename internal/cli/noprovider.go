package cli

import (
	"errors"
	"os/exec"
	"strings"
)

// errNoProviders is the shared, actionable "nothing to run on" error.
// Every command that fans work out to a provider (run, audit, shadow,
// improve) funnels through this message so the fix is spelled out once,
// consistently: instant zero-key demo, provider options, how to verify,
// and where the tour is.
var errNoProviders = errors.New(`no agent provider is configured yet.

Try uta immediately (zero keys, zero cost):
  uta demo                                    # 5-second offline walkthrough
  uta serve --web --demo --open               # explore the seeded Web Control Plane

Or connect any provider:
  claude     npm install -g @anthropic-ai/claude-code
  gemini     npm install -g @google/gemini-cli
  codex      npm install -g @openai/codex
  agy        https://antigravity.google/docs/cli
  ollama     uta providers add ollama --model llama3.3
  openai     export OPENAI_API_KEY=... (auto-detected)
  anthropic  export ANTHROPIC_API_KEY=... (auto-detected)
  nebius     uta setup   # optional preset: Nebius Token Factory (NVIDIA Nemotron)

Then verify the setup:   uta doctor
And take the 60s tour:   uta hello`)

// providerInstallHint returns a crisp, human-readable install or setup hint
// for a built-in or auto-env provider so doctor, hello, and zero-key guidance
// stay in sync.
func providerInstallHint(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude":
		return "install: npm install -g @anthropic-ai/claude-code  (https://docs.claude.com/en/docs/claude-code)"
	case "gemini":
		return "install: npm install -g @google/gemini-cli  (https://github.com/google-gemini/gemini-cli)"
	case "codex":
		return "install: npm install -g @openai/codex  (https://github.com/openai/codex)"
	case "agy":
		return "install: https://antigravity.google/docs/cli"
	case "nebius":
		return "optional preset: run 'uta setup' or export NEBIUS_API_KEY (Nebius Token Factory / Nemotron)"
	case "openai":
		return "configure: export OPENAI_API_KEY=... (auto-detected) or 'uta providers add openai --model gpt-4.1'"
	case "anthropic":
		return "configure: export ANTHROPIC_API_KEY=... (auto-detected) or 'uta providers add anthropic --model claude-sonnet-4-5'"
	case "openrouter":
		return "configure: export OPENROUTER_API_KEY=... (auto-detected)"
	case "groq":
		return "configure: export GROQ_API_KEY=... (auto-detected)"
	case "ollama":
		return "configure: set OLLAMA_HOST / UTA_OLLAMA_MODEL or run 'uta providers add ollama --model llama3.3'"
	case "lmstudio":
		return "configure: set LMSTUDIO_HOST / UTA_LMSTUDIO_MODEL or run 'uta providers add lmstudio --model <id>'"
	default:
		return ""
	}
}

// isNotFoundErr reports whether err represents a missing executable on PATH
// so doctor can replace raw Go `exec:` errors with a human-readable hint.
func isNotFoundErr(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "executable file not found") || strings.Contains(msg, "file does not exist")
}
