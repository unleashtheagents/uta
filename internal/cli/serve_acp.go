package cli

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/acp"
	"github.com/unleashtheagents/uta/internal/principal"
	"github.com/unleashtheagents/uta/internal/version"
)

func runPrintACPConfig(cmd *cobra.Command, client string) error {
	snippet, ok := acpConfigSnippet(client)
	if !ok {
		return fmt.Errorf("unknown ACP client %q (want one of: zed, jetbrains, neovim)", client)
	}
	fmt.Fprintln(cmd.OutOrStdout(), snippet)
	return nil
}

// acpConfigSnippet returns a ready-to-paste JSON config snippet for the named
// ACP editor client.
func acpConfigSnippet(client string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(client)) {
	case "zed":
		return `{
  "agent_servers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--acp"]
    }
  }
}`, true
	case "jetbrains", "intellij":
		return `{
  "default_mcp_settings": {
    "use_idea_mcp": true,
    "use_custom_mcp": true
  },
  "agent_servers": {
    "uta": {
      "command": "uta",
      "args": ["serve", "--acp"]
    }
  }
}`, true
	case "neovim", "nvim":
		return `{
  "acp": {
    "adapters": {
      "uta": {
        "command": "uta",
        "args": ["serve", "--acp"]
      }
    }
  }
}`, true
	}
	return "", false
}

func runACPServer(ctx context.Context, cmd *cobra.Command, app *App, workerOverride string, direct bool, preApprove []string) error {
	app.Store.SetSurface(principal.SurfaceACP)

	mode, err := resolveActiveMode(cmd, app)
	if err != nil {
		return err
	}

	detections := app.Registry.DetectAll(ctx)
	avail := availableProviders(app.Registry.Names(), detections)
	worker := strings.TrimSpace(workerOverride)
	if worker == "" {
		worker = defaultWorker(avail)
	} else if !containsString(avail, worker) {
		det := detections[worker]
		return fmt.Errorf("provider %q is not available: %s", worker, firstNonEmptyStr(det.Notes, "not detected"))
	}

	workdir := app.ProjectRoot
	if workdir == "" {
		workdir, _ = os.Getwd()
	}

	srv := acp.NewServerWithDeps(version.Version, acp.Deps{
		Store:         app.Store,
		Blobs:         app.Blobs,
		Registry:      app.Registry,
		Usage:         app.Usage,
		GlobalHome:    app.GlobalHome,
		StateDir:      app.StateDir,
		ProjectRoot:   app.ProjectRoot,
		ProjectName:   app.ProjectName,
		ContextDir:    app.ContextDir,
		Workdir:       workdir,
		DefaultWorker: worker,
		PreApprove:    preApprove,
		Direct:        direct,
		Mode:          mode,
		SubtaskEnv:    app.ProjectSubtaskEnv(),
	})

	fmt.Fprintf(cmd.ErrOrStderr(), "uta ACP server ready · proto=v%d · worker=%s · project=%s\n",
		acp.DefaultProtocolVersion, firstNonEmptyStr(worker, "auto"), mcpProjectLabel(app))

	return srv.Serve(ctx, cmd.InOrStdin(), cmd.OutOrStdout())
}
