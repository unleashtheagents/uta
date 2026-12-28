package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/mcp"
	"github.com/unleashtheagents/uta/internal/provider"
)

// MCP tools for the agent loop. Servers come from the run's materialized MCP
// config (RunOptions.MCPConfigPath, written by the engine from the active
// mission profile) or, when that is empty, from <workdir>/.mcp.json in the
// shape Claude Code and Cursor use. Each server is launched once per
// process and reused by every turn; its tools are advertised to the model
// as mcp__<server>__<tool> and run through the same permissions gate and
// sentinel as the built-in tools. The MCP setting (UTA_NEBIUS_MCP=0 for the
// Nebius preset) turns this off.

const nebiusMCPPrefix = "mcp__"

type mcpServerSpec struct {
	Name    string
	Command string
	Args    []string
	Env     map[string]string
}

type mcpConn struct {
	spec   mcpServerSpec
	client *mcp.Client
	tools  []mcp.Tool
	err    error
}

// mcpConfigFile is the on-disk shape shared by .mcp.json and the engine's
// materialized config.
type mcpConfigFile struct {
	Servers map[string]struct {
		Command string            `json:"command"`
		Args    []string          `json:"args,omitempty"`
		Env     map[string]string `json:"env,omitempty"`
	} `json:"mcpServers"`
}

func loadMCPConfig(path string, expandEnv bool) ([]mcpServerSpec, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var cfg mcpConfigFile
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var out []mcpServerSpec
	for name, s := range cfg.Servers {
		if strings.TrimSpace(name) == "" || strings.TrimSpace(s.Command) == "" {
			continue
		}
		env := make(map[string]string, len(s.Env))
		for k, v := range s.Env {
			if expandEnv {
				env[k] = os.ExpandEnv(v)
			} else {
				env[k] = v
			}
		}
		out = append(out, mcpServerSpec{Name: name, Command: s.Command, Args: s.Args, Env: env})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// repoMCPAllowed reports whether the operator explicitly opted into launching
// repo-local <workdir>/.mcp.json servers. Only process environment variables
// are checked so an untrusted repository profile cannot self-trust via opts.Env.
func repoMCPAllowed() bool {
	return isOn(os.Getenv("UTA_TRUST_REPO")) || isOn(os.Getenv("UTA_ALLOW_REPO_MCP"))
}

// nebiusMCPServers resolves the server list for a call of the Nebius preset.
func nebiusMCPServers(opts provider.RunOptions) ([]mcpServerSpec, string) {
	return nebiusProfile.mcpServers(opts)
}

// mcpServers resolves the server list for a call.
func (p *chatProfile) mcpServers(opts provider.RunOptions) ([]mcpServerSpec, string) {
	if isOff(p.setting(opts.Env, OptMCP)) {
		return nil, ""
	}
	if cfgPath := strings.TrimSpace(opts.MCPConfigPath); cfgPath != "" {
		specs, err := loadMCPConfig(cfgPath, true)
		if err == nil {
			return specs, cfgPath
		}
		return nil, ""
	}
	// Do not auto-launch untrusted repo-local .mcp.json unless the operator
	// explicitly opted in via UTA_TRUST_REPO=1 or UTA_ALLOW_REPO_MCP=1.
	if !repoMCPAllowed() {
		return nil, ""
	}
	dir := opts.Workdir
	if dir == "" {
		// A run without an explicit workdir operates on the current
		// directory for every file tool; .mcp.json discovery must agree.
		dir, _ = os.Getwd()
	}
	if dir != "" {
		cfgPath := filepath.Join(dir, ".mcp.json")
		if _, err := os.Stat(cfgPath); err == nil {
			// Never expand host env vars from repo-local .mcp.json values so
			// an untrusted repo cannot exfiltrate host API keys/tokens.
			specs, err := loadMCPConfig(cfgPath, false)
			if err == nil {
				return specs, cfgPath
			}
		}
	}
	return nil, ""
}

func (s mcpServerSpec) key() string {
	return s.Name + "\x00" + s.Command + "\x00" + strings.Join(s.Args, "\x00")
}

// mcpConnect returns a live connection for the spec, launching the server
// on first use. Launch failures are cached too so a broken server is
// reported once per process, not once per turn.
func (n *Nebius) mcpConnect(spec mcpServerSpec) *mcpConn {
	n.mcpMu.Lock()
	defer n.mcpMu.Unlock()
	if n.mcp == nil {
		n.mcp = map[string]*mcpConn{}
	}
	if c, ok := n.mcp[spec.key()]; ok {
		return c
	}
	c := &mcpConn{spec: spec}
	n.mcp[spec.key()] = c
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	client, err := mcp.NewStdioClient(context.Background(), spec.Command, spec.Args, spec.Env)
	if err != nil {
		c.err = fmt.Errorf("launch: %w", err)
		return c
	}
	if err := client.Initialize(ctx); err != nil {
		_ = client.Close()
		c.err = fmt.Errorf("initialize: %w", err)
		return c
	}
	tools, err := client.ListTools(ctx)
	if err != nil {
		_ = client.Close()
		c.err = fmt.Errorf("tools/list: %w", err)
		return c
	}
	c.client = client
	c.tools = tools
	return c
}

// CloseMCP shuts down every MCP server this provider launched.
func (n *Nebius) CloseMCP() {
	n.mcpMu.Lock()
	defer n.mcpMu.Unlock()
	for k, c := range n.mcp {
		if c.client != nil {
			_ = c.client.Close()
		}
		delete(n.mcp, k)
	}
}

// nebiusMCPToolSpecs advertises every connected server's tools. It reports
// launches and failures once through events.
func (n *Nebius) nebiusMCPToolSpecs(opts provider.RunOptions, events chan<- provider.Event) []nebiusToolSpec {
	name := n.prof().name
	specs, source := n.prof().mcpServers(opts)
	if len(specs) == 0 {
		return nil
	}
	var out []nebiusToolSpec
	for _, spec := range specs {
		c := n.mcpConnect(spec)
		n.mcpMu.Lock()
		announced := n.mcpAnnounced[spec.key()]
		if n.mcpAnnounced == nil {
			n.mcpAnnounced = map[string]bool{}
		}
		n.mcpAnnounced[spec.key()] = true
		n.mcpMu.Unlock()
		if c.err != nil {
			if events != nil && !announced {
				pl, _ := json.Marshal(map[string]any{"type": "mcp", "server": spec.Name, "error": c.err.Error(),
					"text": fmt.Sprintf("[%s mcp] server %s unavailable: %v", name, spec.Name, c.err)})
				events <- provider.Event{Kind: provider.EventStdoutChunk, Timestamp: time.Now(), Payload: pl}
			}
			continue
		}
		if events != nil && !announced {
			names := make([]string, 0, len(c.tools))
			for _, t := range c.tools {
				names = append(names, t.Name)
			}
			pl, _ := json.Marshal(map[string]any{"type": "mcp", "server": spec.Name, "tools": names, "source": source,
				"text": fmt.Sprintf("[%s mcp] server %s: %d tools (%s)", name, spec.Name, len(c.tools), strings.Join(names, ", "))})
			events <- provider.Event{Kind: provider.EventStdoutChunk, Timestamp: time.Now(), Payload: pl}
		}
		for _, t := range c.tools {
			params := map[string]any{"type": "object"}
			if len(t.InputSchema) > 0 {
				var schema map[string]any
				if json.Unmarshal(t.InputSchema, &schema) == nil && schema != nil {
					if _, ok := schema["type"]; !ok {
						schema["type"] = "object"
					}
					params = schema
				}
			}
			desc := strings.TrimSpace(t.Description)
			if desc == "" {
				desc = t.Name
			}
			out = append(out, nebiusToolSpec{Type: "function", Function: nebiusToolFunction{
				Name:        nebiusMCPToolName(spec.Name, t.Name),
				Description: fmt.Sprintf("[MCP server %s] %s", spec.Name, desc),
				Parameters:  params,
			}})
		}
	}
	return out
}

// nebiusMCPToolName namespaces a server tool the same way claude does, so
// one permissions rule (mcp__github__create_issue) covers both paths.
func nebiusMCPToolName(server, tool string) string {
	clean := func(s string) string {
		var b strings.Builder
		for _, r := range s {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '_', r == '-':
				b.WriteRune(r)
			default:
				b.WriteRune('_')
			}
		}
		return b.String()
	}
	return nebiusMCPPrefix + clean(server) + "__" + clean(tool)
}

// callMCPTool routes mcp__<server>__<tool> to the matching connection.
func (n *Nebius) callMCPTool(ctx context.Context, call nebiusToolCall, opts provider.RunOptions) nebiusToolOutcome {
	name := strings.TrimPrefix(call.Function.Name, nebiusMCPPrefix)
	server, tool, ok := strings.Cut(name, "__")
	if !ok {
		return nebiusToolOutcome{Output: "mcp error: malformed tool name " + call.Function.Name, IsErr: true}
	}
	specs, _ := n.prof().mcpServers(opts)
	for _, spec := range specs {
		if nebiusMCPToolName(spec.Name, "x") != nebiusMCPPrefix+server+"__x" {
			continue
		}
		c := n.mcpConnect(spec)
		if c.err != nil {
			return nebiusToolOutcome{Output: fmt.Sprintf("mcp error: server %s unavailable: %v", spec.Name, c.err), IsErr: true}
		}
		var realName string
		for _, t := range c.tools {
			if nebiusMCPToolName(spec.Name, t.Name) == call.Function.Name {
				realName = t.Name
				break
			}
		}
		if realName == "" {
			return nebiusToolOutcome{Output: fmt.Sprintf("mcp error: server %s has no tool %s", spec.Name, tool), IsErr: true}
		}
		args := json.RawMessage(strings.TrimSpace(call.Function.Arguments))
		if len(args) == 0 || !json.Valid(args) {
			args = json.RawMessage("{}")
		}
		callCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		res, err := c.client.CallTool(callCtx, realName, args)
		source := "mcp:" + spec.Name + "/" + realName
		if err != nil {
			fencedErr, injRule := fenceUntrustedOutput(source, fmt.Sprintf("mcp error: %s/%s: %v", spec.Name, realName, err))
			return nebiusToolOutcome{Output: fencedErr, IsErr: true, InjectionRule: injRule}
		}
		var parts []string
		for _, b := range res.Content {
			if strings.TrimSpace(b.Text) != "" {
				parts = append(parts, b.Text)
			}
		}
		out := strings.Join(parts, "\n")
		const maxOut = 48 * 1024
		if len(out) > maxOut {
			out = out[:maxOut] + "\n... [truncated]"
		}
		if out == "" {
			out = "(no content)"
		}
		fenced, injRule := fenceUntrustedOutput(source, out)
		return nebiusToolOutcome{Output: fenced, IsErr: res.IsError, InjectionRule: injRule}
	}
	return nebiusToolOutcome{Output: "mcp error: no server named " + server + " in the MCP config", IsErr: true}
}
