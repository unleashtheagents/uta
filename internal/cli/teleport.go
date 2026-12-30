package cli

import (
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

// teleportRunnerRegistry returns the runner registry inspected by
// `uta teleport runners`. Overridable in tests for deterministic checks.
var teleportRunnerRegistry = sandbox.DefaultRunnerRegistry

// newTeleportCmd builds the `uta teleport` command tree for seamless
// local<->remote session handoff and pluggable sandbox runner discovery.
// Call with zero arguments from NewRootCmd (`newTeleportCmd()`) or pass an
// injected *App in tests (`newTeleportCmd(app)`).
func newTeleportCmd(apps ...*App) *cobra.Command {
	var injected *App
	if len(apps) > 0 {
		injected = apps[0]
	}

	cmd := &cobra.Command{
		Use:          "teleport",
		Short:        "move redacted sessions and git patches between local and cloud runners",
		SilenceUsage: true,
		Long: `Teleport sessions cleanly across local workstations, Docker microVMs (sbx),
cloud microVMs (Fly.io Sprites, E2B Firecracker), and remote SSH hosts.

  uta teleport export <session-id> [--out path] [--json]
  uta teleport import <bundle.tar.gz> [--apply-patch] [--json]
  uta teleport runners [--json]`,
	}

	cmd.AddCommand(
		newTeleportExportCmd(injected),
		newTeleportImportCmd(injected),
		newTeleportRunnersCmd(),
	)
	return cmd
}

func newTeleportExportCmd(injected *App) *cobra.Command {
	var (
		outPath string
		workdir string
		asJSON  bool
	)

	cmd := &cobra.Command{
		Use:               "export <session-id>",
		Short:             "pack a redacted, SHA-256-checksummed teleport bundle (.tar.gz)",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app := injected
			if app == nil {
				var err error
				app, err = newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
			}

			repoDir := app.EffectiveWorkdir(workdir)
			manifest, err := engine.ExportTeleportBundle(cmd.Context(), engine.TeleportExportRequest{
				StateDir:  app.StateDir,
				RepoDir:   repoDir,
				SessionID: args[0],
				OutPath:   strings.TrimSpace(outPath),
				Store:     app.Store,
				Blobs:     app.Blobs,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, manifest)
			}

			patchState := "clean"
			if manifest.HasPatch {
				patchState = "included"
			}
			redactedTotal := 0
			for _, n := range manifest.Redactions {
				redactedTotal += n
			}
			fmt.Fprintf(out, "exported session %s -> %s\n", shortID(manifest.SessionID), manifest.BundlePath)
			fmt.Fprintf(out, "  events=%d  patch=%s  redactions=%d", manifest.EventCount, patchState, redactedTotal)
			if manifest.BaseCommit != "" {
				commitShort := manifest.BaseCommit
				if len(commitShort) > 12 {
					commitShort = commitShort[:12]
				}
				fmt.Fprintf(out, "  base_commit=%s", commitShort)
			}
			if manifest.LedgerHead != "" {
				headShort := manifest.LedgerHead
				if len(headShort) > 12 {
					headShort = headShort[:12]
				}
				fmt.Fprintf(out, "  ledger_head=%s", headShort)
			}
			fmt.Fprintln(out)
			return nil
		},
	}

	cmd.Flags().StringVarP(&outPath, "out", "o", "", "output .tar.gz bundle path (defaults to <state_dir>/teleport-<id>.tar.gz)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "git repository directory to capture base commit and diff patch from")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit teleport manifest as JSON")
	return cmd
}

func newTeleportImportCmd(injected *App) *cobra.Command {
	var (
		applyPatch bool
		force      bool
		workdir    string
		asJSON     bool
	)

	cmd := &cobra.Command{
		Use:   "import <bundle.tar.gz>",
		Short: "verify and import a teleport bundle (optionally applying its git patch)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			app := injected
			if app == nil {
				var err error
				app, err = newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()
			}

			repoDir := app.EffectiveWorkdir(workdir)
			manifest, err := engine.ImportTeleportBundle(cmd.Context(), engine.TeleportImportRequest{
				BundlePath: args[0],
				StateDir:   app.StateDir,
				RepoDir:    repoDir,
				ApplyPatch: applyPatch,
				Force:      force,
				Store:      app.Store,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, manifest)
			}

			patchStatus := "none"
			if manifest.PatchApplied {
				patchStatus = "applied"
			} else if manifest.HasPatch {
				patchStatus = "present (pass --apply-patch to apply)"
			}
			fmt.Fprintf(out, "imported session %s from %s\n", shortID(manifest.SessionID), manifest.BundlePath)
			fmt.Fprintf(out, "  events=%d  patch=%s\n", manifest.EventCount, patchStatus)
			return nil
		},
	}

	cmd.Flags().BoolVar(&applyPatch, "apply-patch", false, "verify and apply changes.patch to the target repository via git apply")
	cmd.Flags().BoolVar(&force, "force", false, "replace an existing session with the same id")
	cmd.Flags().StringVar(&workdir, "workdir", "", "target git repository directory for --apply-patch")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit imported teleport manifest as JSON")
	return cmd
}

type teleportRunnersPayload struct {
	Runners []sandbox.RunnerInfo `json:"runners"`
}

func newTeleportRunnersCmd() *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "runners",
		Short: "list available sandbox runner backends and their capabilities",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			reg := teleportRunnerRegistry()
			infos := reg.DetectAll(cmd.Context())

			out := cmd.OutOrStdout()
			if asJSON {
				return writeJSON(out, teleportRunnersPayload{Runners: infos})
			}

			tw := tabwriter.NewWriter(out, 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, "RUNNER\tSTATUS\tCAPABILITIES\tDETAIL")
			for _, info := range infos {
				status := "unavailable"
				if info.Available {
					status = "ready"
				}
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n",
					info.Name, status, formatRunnerCaps(info.Capabilities), info.Reason)
			}
			return tw.Flush()
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "emit runner availability and capabilities as JSON")
	return cmd
}

func formatRunnerCaps(c sandbox.RunnerCaps) string {
	var caps []string
	if c.HardwareVM {
		caps = append(caps, "vm")
	}
	if c.DockerInSandbox {
		caps = append(caps, "dind")
	}
	if c.Snapshots {
		caps = append(caps, "snapshots")
	}
	if c.Forking {
		caps = append(caps, "fork")
	}
	if c.Tunnels {
		caps = append(caps, "tunnels")
	}
	if c.Remote {
		caps = append(caps, "remote")
	}
	if c.WindowsSupported {
		caps = append(caps, "windows")
	}
	if len(caps) == 0 {
		return "local"
	}
	return strings.Join(caps, ",")
}
