package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/principal"
)

func TestServeCmd_PrintACPConfig(t *testing.T) {
	for _, client := range []string{"zed", "jetbrains", "neovim"} {
		cmd := newServeCmd()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs([]string{"--print-acp-config", client})
		if err := cmd.Execute(); err != nil {
			t.Fatalf("--print-acp-config %s: %v", client, err)
		}
		var parsed map[string]any
		if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
			t.Fatalf("--print-acp-config %s produced invalid JSON: %v\nraw=%s", client, err, out.String())
		}
		if !strings.Contains(out.String(), `"serve"`) || !strings.Contains(out.String(), `"--acp"`) {
			t.Errorf("--print-acp-config %s missing serve --acp args: %s", client, out.String())
		}
	}

	cmd := newServeCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--print-acp-config", "unknown-editor"})
	if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), "unknown ACP client") {
		t.Fatalf("expected unknown ACP client error, got %v", err)
	}
}

func TestServeCmd_FlagMutualExclusion(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{
			args: nil,
			want: "pass --mcp, --mcp-http, --acp, or --web",
		},
		{
			args: []string{"--mcp", "--acp"},
			want: "pass only one of --mcp, --mcp-http, --acp, or --web",
		},
		{
			args: []string{"--web", "--mcp-http"},
			want: "pass only one of --mcp, --mcp-http, --acp, or --web",
		},
		{
			args: []string{"--print-mcp-config", "cursor", "--print-acp-config", "zed"},
			want: "pass only one of --print-mcp-config or --print-acp-config",
		},
	}

	for _, tc := range cases {
		cmd := newServeCmd()
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs(tc.args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("args=%v: err=%v, want substring %q", tc.args, err, tc.want)
		}
	}
}

func TestRunACPServer_StdioRoundtrip(t *testing.T) {
	app := newServeTestApp(t)
	app.ProjectRoot = t.TempDir()
	app.ProjectName = "uta-acp-cli-test"
	if err := app.Registry.Register(&stubServeProvider{name: "claude"}, false); err != nil {
		t.Fatalf("Register provider: %v", err)
	}

	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	var errOut bytes.Buffer

	cmd := newServeCmd()
	cmd.SetIn(c2sR)
	cmd.SetOut(s2cW)
	cmd.SetErr(&errOut)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srvDone := make(chan error, 1)
	go func() {
		err := runACPServer(ctx, cmd, app, "claude", true, []string{"read_file"})
		_ = s2cW.Close()
		srvDone <- err
	}()

	enc := json.NewEncoder(c2sW)
	sc := bufio.NewScanner(s2cR)
	sc.Buffer(make([]byte, 1024*1024), 4*1024*1024)

	send := func(id int, method string, params any) acp.Message {
		t.Helper()
		rawParams, err := json.Marshal(params)
		if err != nil {
			t.Fatalf("marshal params (%s): %v", method, err)
		}
		idRaw, _ := json.Marshal(id)
		if err := enc.Encode(acp.Message{
			JSONRPC: "2.0",
			ID:      idRaw,
			Method:  method,
			Params:  rawParams,
		}); err != nil {
			t.Fatalf("encode request (%s): %v", method, err)
		}
		for sc.Scan() {
			var msg acp.Message
			if err := json.Unmarshal(sc.Bytes(), &msg); err != nil {
				t.Fatalf("decode server line: %v", err)
			}
			if string(msg.ID) == string(idRaw) {
				return msg
			}
		}
		t.Fatalf("EOF waiting for response to %s", method)
		return acp.Message{}
	}

	initResp := send(1, "initialize", map[string]any{
		"protocolVersion": acp.DefaultProtocolVersion,
		"clientInfo":      map[string]string{"name": "zed-test", "version": "0.1"},
	})
	if initResp.Error != nil {
		t.Fatalf("initialize error: %+v", initResp.Error)
	}
	var initRes acp.InitializeResult
	if err := json.Unmarshal(initResp.Result, &initRes); err != nil {
		t.Fatalf("decode InitializeResult: %v", err)
	}
	if !initRes.AgentCapabilities.LoadSession {
		t.Errorf("expected LoadSession=true")
	}

	newResp := send(2, "session/new", acp.NewSessionParams{Cwd: app.ProjectRoot})
	if newResp.Error != nil {
		t.Fatalf("session/new error: %+v", newResp.Error)
	}
	var newRes acp.NewSessionResult
	if err := json.Unmarshal(newResp.Result, &newRes); err != nil {
		t.Fatalf("decode NewSessionResult: %v", err)
	}
	led, err := app.Store.LedgerSession(newRes.SessionID)
	if err != nil {
		t.Fatalf("LedgerSession(%s): %v", newRes.SessionID, err)
	}
	if led.Surface != principal.SurfaceACP {
		t.Errorf("LedgerSession.Surface = %q, want %q", led.Surface, principal.SurfaceACP)
	}

	promptResp := send(3, "session/prompt", map[string]any{
		"sessionId": newRes.SessionID,
		"prompt":    []acp.ContentBlock{{Type: "text", Text: "explain serve_acp.go"}},
	})
	if promptResp.Error != nil {
		t.Fatalf("session/prompt error: %+v", promptResp.Error)
	}
	var promptRes acp.PromptResult
	if err := json.Unmarshal(promptResp.Result, &promptRes); err != nil {
		t.Fatalf("decode PromptResult: %v", err)
	}
	if promptRes.StopReason != acp.StopReasonEndTurn {
		t.Errorf("StopReason = %q, want %q", promptRes.StopReason, acp.StopReasonEndTurn)
	}

	_ = c2sW.Close()
	select {
	case err := <-srvDone:
		if err != nil {
			t.Errorf("runACPServer returned err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("runACPServer did not exit after stdin EOF")
	}
	if !strings.Contains(errOut.String(), "uta ACP server ready") {
		t.Errorf("stderr banner = %q", errOut.String())
	}
}
