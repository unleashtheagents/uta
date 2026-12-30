package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/browser"
)

// newBrowserCmd builds the `uta browser` command tree for zero-dependency
// headless Chrome DevTools Protocol (CDP) verification gates.
//
// Accepts zero arguments (for root.go registration) or an optional *App
// (for explicit injection in callers and tests).
func newBrowserCmd(apps ...*App) *cobra.Command {
	_ = apps

	cmd := &cobra.Command{
		Use:          "browser",
		Short:        "verify live web previews with a headless CDP browser gate",
		SilenceUsage: true,
		Long: `Run headless Chrome DevTools Protocol (CDP) verification gates against a
local preview or web URL without external browser-driver dependencies.

Checks navigate to the target URL, wait for Page.loadEventFired, capture
console errors, uncaught page exceptions, and failed HTTP (>= 400) network
requests, evaluate DOM selector and text assertions, and optionally save a
PNG screenshot.`,
	}

	cmd.AddCommand(newBrowserCheckCmd())
	return cmd
}

func newBrowserCheckCmd() *cobra.Command {
	var (
		assertSelectors []string
		assertText      []string
		failOnConsole   bool
		failOnNetwork   bool
		screenshotPath  string
		timeout         time.Duration
		chromePath      string
		wsURLOverride   string
		asJSON          bool
	)

	cmd := &cobra.Command{
		Use:          "check <url>",
		Short:        "load a URL in headless Chrome and verify DOM, text, console, and network health",
		SilenceUsage: true,
		Example: `  # Verify a local dev server renders cleanly with zero console or HTTP errors
  uta browser check http://127.0.0.1:3000 --assert-selector "#app" --assert-text "Dashboard" --fail-on-console --fail-on-network

  # Capture a PNG screenshot and emit machine-readable JSON for CI / verify gates
  uta browser check http://127.0.0.1:3000 --screenshot preview.png --timeout 20s --json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			targetURL := strings.TrimSpace(args[0])

			res, err := browser.Check(cmd.Context(), browser.CheckOptions{
				URL:                targetURL,
				ChromePath:         chromePath,
				AssertSelectors:    assertSelectors,
				AssertText:         assertText,
				FailOnConsoleError: failOnConsole,
				FailOnNetworkError: failOnNetwork,
				ScreenshotPath:     screenshotPath,
				Timeout:            timeout,
				WSURLOverride:      wsURLOverride,
			})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(res); err != nil {
					return err
				}
			} else {
				renderBrowserCheckReport(out, res)
			}

			if !res.Passed {
				return exitWith(1)
			}
			return nil
		},
	}

	cmd.Flags().StringArrayVar(&assertSelectors, "assert-selector", nil, "CSS selector that must match at least one element (repeatable)")
	cmd.Flags().StringArrayVar(&assertText, "assert-text", nil, "text substring that must appear in the rendered page (repeatable)")
	cmd.Flags().BoolVar(&failOnConsole, "fail-on-console", false, "fail check if any console error or uncaught page exception occurs")
	cmd.Flags().BoolVar(&failOnNetwork, "fail-on-network", false, "fail check if any network request fails or returns HTTP status >= 400")
	cmd.Flags().StringVar(&screenshotPath, "screenshot", "", "write a PNG screenshot of the loaded page to this path")
	cmd.Flags().DurationVar(&timeout, "timeout", browser.DefaultCheckTimeout, "maximum duration for browser launch, page load, and assertions")
	cmd.Flags().StringVar(&chromePath, "chrome", "", "explicit path to Chrome/Chromium executable (auto-detected by default)")
	cmd.Flags().StringVar(&wsURLOverride, "ws-url", "", "connect directly to an existing loopback CDP WebSocket URL instead of launching Chrome")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit structured CheckResult JSON")

	return cmd
}

func renderBrowserCheckReport(out io.Writer, res *browser.CheckResult) {
	status := "PASS"
	if !res.Passed {
		status = "FAIL"
	}
	fmt.Fprintf(out, "[browser] %s  %s (%dms)\n", status, res.URL, res.DurationMS)
	if res.Title != "" {
		fmt.Fprintf(out, "  title: %s\n", res.Title)
	}
	for _, a := range res.Assertions {
		mark := "ok"
		if !a.Passed {
			mark = "FAIL"
		}
		if a.Detail != "" {
			fmt.Fprintf(out, "  assert[%s] %s: %q (%s)\n", a.Kind, mark, a.Target, a.Detail)
		} else {
			fmt.Fprintf(out, "  assert[%s] %s: %q\n", a.Kind, mark, a.Target)
		}
	}
	if len(res.ConsoleErrors) > 0 {
		fmt.Fprintf(out, "  console errors (%d):\n", len(res.ConsoleErrors))
		for _, ce := range res.ConsoleErrors {
			if ce.URL != "" {
				fmt.Fprintf(out, "    - [%s] %s (%s:%d)\n", ce.Level, ce.Text, ce.URL, ce.Line)
			} else {
				fmt.Fprintf(out, "    - [%s] %s\n", ce.Level, ce.Text)
			}
		}
	}
	if len(res.PageErrors) > 0 {
		fmt.Fprintf(out, "  page errors (%d):\n", len(res.PageErrors))
		for _, pe := range res.PageErrors {
			fmt.Fprintf(out, "    - %s\n", pe)
		}
	}
	if len(res.NetworkFailures) > 0 {
		fmt.Fprintf(out, "  network failures (%d):\n", len(res.NetworkFailures))
		for _, nf := range res.NetworkFailures {
			switch {
			case nf.Status > 0:
				fmt.Fprintf(out, "    - %s %s -> HTTP %d %s\n", nf.Method, nf.URL, nf.Status, nf.StatusText)
			default:
				fmt.Fprintf(out, "    - %s %s -> %s\n", nf.Method, nf.URL, nf.ErrorText)
			}
		}
	}
	if res.ScreenshotPath != "" {
		fmt.Fprintf(out, "  screenshot: %s (%d bytes)\n", res.ScreenshotPath, res.ScreenshotBytes)
	}
	if len(res.FailureReasons) > 0 {
		fmt.Fprintf(out, "  failures: %s\n", strings.Join(res.FailureReasons, "; "))
	}
}
