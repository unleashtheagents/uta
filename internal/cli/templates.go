package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/engine"
	"github.com/unleashtheagents/uta/internal/templates"
)

func newTemplatesCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "templates",
		Aliases: []string{"template", "recipes", "recipe"},
		Short:   "list, inspect, and apply battle-tested multi-agent coordinator recipes",
		Long: `Browse and materialize 6 built-in multi-agent coordinator recipes
(pr-review, bug-hunt, test-gen, security-audit, refactor-safe, council-adr).

Each recipe ships both a version-2 uta.yaml DAG workflow (with verification
gates and worktree isolation) and a typed .steer mission program, automatically
substituting your detected default agent provider and repository test gate.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplatesList(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit recipes as JSON")
	cmd.AddCommand(newTemplatesListCmd(), newTemplatesShowCmd(), newTemplatesApplyCmd())
	return cmd
}

func newTemplatesListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "list all built-in multi-agent coordinator recipes",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runTemplatesList(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit recipes as JSON")
	return cmd
}

func runTemplatesList(cmd *cobra.Command, asJSON bool) error {
	all := templates.All()
	out := cmd.OutOrStdout()
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		return enc.Encode(all)
	}

	fmt.Fprintln(out, "uta Built-In Multi-Agent Coordinator Recipes")
	fmt.Fprintln(out)
	tw := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tCATEGORY\tDESCRIPTION")
	for _, r := range all {
		fmt.Fprintf(tw, "%s\t%s\t%s\n", r.Name, r.Category, r.Description)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Inspect or apply a recipe:")
	fmt.Fprintln(out, "  uta templates show pr-review")
	fmt.Fprintln(out, "  uta templates apply pr-review -o uta.yaml && uta run -f uta.yaml -y")
	fmt.Fprintln(out, "  uta templates apply council-adr -o council-adr.steer && uta mission run council-adr.steer")
	return nil
}

func completeTemplateNames(_ *cobra.Command, args []string, _ string) ([]string, cobra.ShellCompDirective) {
	if len(args) > 0 {
		return nil, cobra.ShellCompDirectiveNoFileComp
	}
	return templates.Names(), cobra.ShellCompDirectiveNoFileComp
}

func resolveTemplateRenderOptions(ctx context.Context, explicitWorker string) templates.RenderOptions {
	worker := strings.TrimSpace(explicitWorker)
	workdir := ""
	app, err := newApp(ctx)
	if err == nil {
		workdir = app.EffectiveWorkdir("")
		if worker == "" {
			dets := app.Registry.DetectAll(ctx)
			avail := availableProviders(app.Registry.Names(), dets)
			worker = defaultWorker(avail)
		}
		app.Close()
	}
	if workdir == "" {
		workdir, _ = os.Getwd()
	}
	if worker == "" {
		worker = "claude"
	}
	rm := engine.BuildRepoMap(workdir, 60)
	return templates.RenderOptions{
		Worker:    worker,
		VerifyCmd: rm.VerifyCmd,
	}
}

func lookupRecipeOrErr(name string) (templates.Recipe, error) {
	r, ok := templates.Lookup(name)
	if !ok {
		return templates.Recipe{}, fmt.Errorf("unknown template %q (available: %s)",
			name, strings.Join(templates.Names(), ", "))
	}
	return r, nil
}

func newTemplatesShowCmd() *cobra.Command {
	var (
		workerFlag string
		formatFlag string
		asJSON     bool
	)
	cmd := &cobra.Command{
		Use:               "show <name>",
		Short:             "print a rendered coordinator recipe and its 1-line run command",
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTemplateNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			name := strings.TrimSpace(args[0])
			inferredFormat := formatFlag
			if strings.HasSuffix(strings.ToLower(name), ".steer") {
				name = strings.TrimSuffix(name, filepath.Ext(name))
				if inferredFormat == "" {
					inferredFormat = "steer"
				}
			}
			recipe, err := lookupRecipeOrErr(name)
			if err != nil {
				return err
			}
			format, err := templates.ParseFormat(inferredFormat)
			if err != nil {
				return err
			}
			opts := resolveTemplateRenderOptions(cmd.Context(), workerFlag)
			rendered, err := recipe.Render(format, opts)
			if err != nil {
				return err
			}
			destHint := recipe.DefaultFile
			if format == templates.FormatSteer {
				destHint = recipe.SteerFile
			}
			runLine := recipe.OneLineInvocation(destHint, format)

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"name":             recipe.Name,
					"title":            recipe.Title,
					"category":         recipe.Category,
					"description":      recipe.Description,
					"format":           string(format),
					"worker":           opts.Worker,
					"verify_cmd":       opts.VerifyCmd,
					"one_line_command": recipe.OneLineCommand,
					"run_command":      runLine,
					"content":          rendered,
				})
			}

			fmt.Fprintf(out, "# %s — %s\n", recipe.Name, recipe.Title)
			fmt.Fprintf(out, "# %s\n", recipe.Description)
			fmt.Fprintf(out, "# 1-line run:  %s\n\n", recipe.OneLineCommand)
			fmt.Fprint(out, rendered)
			if !strings.HasSuffix(rendered, "\n") {
				fmt.Fprintln(out)
			}
			fmt.Fprintf(out, "\n# Materialize & run:\n#   uta templates apply %s -o %s && %s\n",
				recipe.Name, destHint, runLine)
			return nil
		},
	}
	cmd.Flags().StringVar(&workerFlag, "worker", "", "worker provider to embed (defaults to auto-detected provider)")
	cmd.Flags().StringVar(&formatFlag, "format", "yaml", "template format to show: yaml (uta.yaml DAG) or steer (.steer mission)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit rendered recipe metadata and body as JSON")
	return cmd
}

func newTemplatesApplyCmd() *cobra.Command {
	var (
		outputPath string
		workerFlag string
		overwrite  bool
		formatFlag string
	)
	cmd := &cobra.Command{
		Use:   "apply <name>",
		Short: "write a coordinator recipe into the workspace ready for uta run -f",
		Example: `  # materialize pr-review into uta.yaml with your detected default agent
  uta templates apply pr-review

  # write bug-hunt to a dedicated file and run it immediately
  uta templates apply bug-hunt -o bug-hunt.yaml --overwrite && uta run -f bug-hunt.yaml -y

  # materialize the .steer mission variant
  uta templates apply council-adr -o council-adr.steer && uta mission run council-adr.steer`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeTemplateNames,
		RunE: func(cmd *cobra.Command, args []string) error {
			recipe, err := lookupRecipeOrErr(args[0])
			if err != nil {
				return err
			}

			chosenFormat := formatFlag
			if !cmd.Flags().Changed("format") && strings.HasSuffix(strings.ToLower(strings.TrimSpace(outputPath)), ".steer") {
				chosenFormat = "steer"
			}
			format, err := templates.ParseFormat(chosenFormat)
			if err != nil {
				return err
			}

			dest := strings.TrimSpace(outputPath)
			if dest == "" {
				if format == templates.FormatSteer {
					dest = recipe.SteerFile
				} else {
					dest = recipe.DefaultFile
				}
			}

			if _, serr := os.Stat(dest); serr == nil && !overwrite {
				return fmt.Errorf("%s already exists (pass --overwrite to replace it)", dest)
			}

			opts := resolveTemplateRenderOptions(cmd.Context(), workerFlag)
			rendered, err := recipe.Render(format, opts)
			if err != nil {
				return err
			}

			if dir := filepath.Dir(dest); dir != "" && dir != "." {
				if merr := os.MkdirAll(dir, 0o755); merr != nil {
					return merr
				}
			}
			if werr := os.WriteFile(dest, []byte(rendered), 0o644); werr != nil {
				return werr
			}

			runCmd := recipe.OneLineInvocation(dest, format)
			out := cmd.OutOrStdout()
			fmt.Fprintf(out, "wrote %s (recipe: %s, format: %s, worker: %s)\n", dest, recipe.Name, format, opts.Worker)
			fmt.Fprintf(out, "next:  %s\n", runCmd)
			return nil
		},
	}
	cmd.Flags().StringVarP(&outputPath, "output", "o", "", "destination file path (defaults to uta.yaml, or <name>.steer for --format steer)")
	cmd.Flags().StringVar(&workerFlag, "worker", "", "default worker provider to write into the recipe (defaults to auto-detected provider)")
	cmd.Flags().BoolVar(&overwrite, "overwrite", false, "replace destination file if it already exists")
	cmd.Flags().StringVar(&formatFlag, "format", "yaml", "recipe format to write: yaml (uta.yaml DAG) or steer (.steer mission)")
	return cmd
}
