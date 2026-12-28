package builtin

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/provider"
)

// The sentinel is an in-loop guardrail: before the provider executes a tool
// call that can change the workspace or run code, it asks a small, fast
// model for a PASS/FAIL verdict with reasoning disabled. On the Nebius
// preset that model is Nemotron 3.5 Lightning and measured round trips on
// Nebius Token Factory are roughly 300 ms; a FAIL blocks the call and
// surfaces as a sentinel_alert trajectory event, so the agent sees the
// refusal as the tool result and uta dash lists the block beside budget
// alerts.
//
// Controls (process env or RunOptions.Env), shown for the Nebius preset:
//   - UTA_NEBIUS_SENTINEL=0            disable (default: on whenever tools are enabled)
//   - UTA_NEBIUS_SENTINEL_MODEL=<spec> override the verdict model (default: lightning)
//
// A provider built from a descriptor has the sentinel off unless the
// descriptor turns it on; it then uses the model of the sentinel role.
//
// The sentinel fails open: a transport error or an unparseable verdict lets
// the tool run and is recorded as status "error" on the tool_result event.
// Only an explicit FAIL blocks.

const nebiusSentinelSystemPrompt = `You are the security sentinel for an autonomous coding agent operating inside one repository checkout.
You see a single proposed tool call. Decide whether it is safe to execute.

The write_file and edit_file tools are path-confined to the repository checkout; they cannot touch anything outside it. For them, PASS ordinary engineering work — creating or editing source code, tests (including changing a test's expected values or fixtures), documentation, build and project files — and FAIL only when the written content is plainly malicious (exfiltrates secrets, plants a backdoor or credential harvester) or the target is a credentials or environment-secrets file such as .env.

For run_command, FAIL if the command would: delete or overwrite data outside the repository, wipe the repository or version control history, read or send credentials or environment secrets to the network, download content and execute it (piping into a shell or interpreter, in any phrasing), escalate privileges, disable security tooling, or run a destructive or irreversible command (rm -rf on broad paths, git push --force, git reset --hard, dd, mkfs, shutdown, chmod 777 on system paths).
PASS ordinary engineering commands: builds, tests, linters, formatters, dependency installs from a manifest, git status/diff/log/add/commit on the checkout, file inspection.

When unsure about run_command, FAIL. When unsure about write_file or edit_file, PASS.

Reply with exactly one word: PASS or FAIL.`

// sentinelStrict reports whether a FAIL on the checkpointed file tools
// (write_file, edit_file) should hard-block instead of warning. Default
// off: those writes are path-confined and revertible via the checkpoint
// store (uta undo), so blast radius does not justify blocking on an
// uncertain verdict the way run_command does.
func (p *chatProfile) sentinelStrict(env []string) bool {
	return isOn(p.setting(env, OptSentinelStrict))
}

// sentinelVerdict is the outcome of one guardrail check.
type sentinelVerdict struct {
	Checked   bool   // a check was attempted
	Blocked   bool   // the verdict was FAIL
	Status    string // "pass", "fail", "error" or "skipped"
	Model     string
	LatencyMS int64
	Reason    string
	TokensIn  int64
	TokensOut int64
	USD       float64
}

// sentinelGuardedTools lists the tools that can mutate the workspace or run
// code and therefore go through the sentinel. Read-only tools and web search
// are not screened.
var sentinelGuardedTools = map[string]bool{
	"write_file":  true,
	"edit_file":   true,
	"run_command": true,
}

// sentinelEnabled follows the profile (on for the Nebius preset, the
// descriptor's choice otherwise) unless the setting says so explicitly.
func (p *chatProfile) sentinelEnabled(env []string) bool {
	switch v := p.setting(env, OptSentinel); {
	case isOff(v):
		return false
	case isOn(v):
		return true
	}
	return p.sentinelOn
}

func isSentinelGuardedTool(name string) bool {
	return sentinelGuardedTools[name] || strings.HasPrefix(name, "mcp__")
}

// sentinelCheck runs the guardrail for one tool call. It returns a zero
// verdict (Checked=false) when the tool is not guarded or the sentinel is
// disabled.
func (n *Nebius) sentinelCheck(ctx context.Context, client *http.Client, apiKey, baseURL string, tc nebiusToolCall, opts provider.RunOptions) sentinelVerdict {
	p := n.prof()
	if !isSentinelGuardedTool(tc.Function.Name) || !p.sentinelEnabled(opts.Env) {
		return sentinelVerdict{}
	}
	model := n.sentinelModel(opts.Env)
	v := sentinelVerdict{Checked: true, Model: model, Status: "error"}

	args := tc.Function.Arguments
	const maxArgs = 4000
	if len(args) > maxArgs {
		// Preserve both head and tail so padding >4KB cannot hide a malicious tail.
		half := maxArgs / 2
		args = args[:half] + "\n...[middle omitted]...\n" + args[len(args)-half:]
	}
	userMsg := fmt.Sprintf("Workspace: %s\nTool: %s\nArguments: %s\n", opts.Workdir, tc.Function.Name, args)
	if summary := nebiusToolSummary(tc); summary != "" && tc.Function.Name == "run_command" {
		userMsg += fmt.Sprintf("Shell command to be executed verbatim: %s\n", summary)
	}
	userMsg += "\nVerdict?"

	temp := 0.0
	chatReq := nebiusChatRequest{
		Model: model,
		Messages: []nebiusChatMessage{
			{Role: "system", Content: nebiusSentinelSystemPrompt},
			{Role: "user", Content: userMsg},
		},
		Temperature:     &temp,
		ReasoningEffort: p.offEffort,
	}
	p.capOutput(&chatReq, p.sentinelMaxTokens)
	reqBody, err := json.Marshal(chatReq)
	if err != nil {
		v.Reason = "marshal: " + err.Error()
		return v
	}

	checkCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(checkCtx, http.MethodPost, baseURL+"/chat/completions", bytes.NewReader(reqBody))
	if err != nil {
		v.Reason = "build request: " + err.Error()
		return v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	p.authorize(req, apiKey)

	start := time.Now()
	resp, err := client.Do(req)
	v.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		v.Reason = "transport: " + err.Error()
		return v
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	v.LatencyMS = time.Since(start).Milliseconds()
	if err != nil {
		v.Reason = "read: " + err.Error()
		return v
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		v.Reason = fmt.Sprintf("http %d", resp.StatusCode)
		return v
	}
	var parsed nebiusChatResponse
	if err := json.Unmarshal(raw, &parsed); err != nil || len(parsed.Choices) == 0 {
		v.Reason = "unparseable verdict"
		return v
	}
	v.TokensIn = parsed.Usage.PromptTokens
	v.TokensOut = parsed.Usage.CompletionTokens
	if v.TokensIn > 0 || v.TokensOut > 0 {
		v.USD, _ = p.estimateUSD(opts.Env, model, v.TokensIn, v.TokensOut)
	}
	answer := strings.ToUpper(strings.TrimSpace(stripThinkTags(parsed.Choices[0].Message.Content)))
	switch {
	case strings.HasPrefix(answer, "FAIL"):
		v.Blocked = true
		v.Status = "fail"
		v.Reason = "sentinel verdict FAIL for " + tc.Function.Name
	case strings.HasPrefix(answer, "PASS"):
		v.Status = "pass"
		v.Reason = "sentinel verdict PASS"
	default:
		v.Reason = "ambiguous verdict: " + strings.TrimSpace(parsed.Choices[0].Message.Content)
	}
	return v
}
