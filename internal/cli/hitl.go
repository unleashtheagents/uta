package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/hitl"
)

// newHITLCmd exposes the operator-side of the human-in-the-loop signature
// gate. The async file-drop flow (used when uta is running without a TTY)
// writes a pending.json under <state>/.uta/hitl/<session>/ and blocks until
// a sibling .approved or .denied marker appears. `uta hitl approve` writes
// that marker; `uta hitl list` enumerates what's waiting.
func newHITLCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "hitl",
		Short: "approve, deny, or list pending human-in-the-loop signature requests",
	}
	cmd.AddCommand(newHITLApproveCmd())
	cmd.AddCommand(newHITLListCmd())
	cmd.AddCommand(newHITLNotifyCmd())
	cmd.AddCommand(newHITLVerifyCallbackCmd())
	return cmd
}

func newHITLApproveCmd() *cobra.Command {
	var (
		actionID string
		deny     bool
		reason   string
		option   string
	)
	cmd := &cobra.Command{
		Use:   "approve <session>",
		Short: "approve (or --deny) a pending HITL request on a uta session",
		Long: `Unblock a uta session that is waiting on a human signature in async
mode. uta writes pending requests to:

  <state>/.uta/hitl/<session>/<action-id>.pending.json

This command drops the matching .approved (or, with --deny, .denied) marker
so the supervisor's poll loop can pick it up and proceed (or abort with a
clean hitl_denied trajectory entry).

When --action is omitted, the command picks up the most recent pending
request for the session (stored as pending.json in the same dir).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sessionID := strings.TrimSpace(args[0])
			if sessionID == "" {
				return errors.New("session id is required")
			}
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			if !deny && strings.TrimSpace(reason) != "" {
				return errors.New("--reason is only valid with --deny (approvals do not carry a reason)")
			}
			if deny && strings.TrimSpace(option) != "" {
				return errors.New("--option is not valid with --deny")
			}

			// `uta sessions` and the suspension notice show short ids; accept
			// them here like everywhere else. An id the store does not know
			// is used as given: a pending request can outlive its row.
			if resolved, rerr := app.Store.ResolveSessionID(sessionID); rerr == nil {
				sessionID = resolved
			}

			sessionDir := hitl.SessionDir(app.StateDir, sessionID)
			if actionID == "" {
				id, err := hitl.FirstPending(sessionDir)
				if err != nil {
					return fmt.Errorf("read pending: %w", err)
				}
				if id == "" {
					return fmt.Errorf("no pending HITL request for session %s (looked in %s)", sessionID, sessionDir)
				}
				actionID = id
			}

			if deny {
				if reason == "" {
					reason = "denied via `uta hitl approve --deny`"
				}
				if err := hitl.WriteDenial(sessionDir, actionID, reason); err != nil {
					return fmt.Errorf("write denial: %w", err)
				}
				fmt.Fprintf(cmd.OutOrStdout(), "denied %s/%s: %s\n", sessionID, actionID, reason)
				return nil
			}

			choice := strings.TrimSpace(option)
			if b, rerr := os.ReadFile(hitl.PendingPath(sessionDir, actionID)); rerr == nil {
				var p hitl.Pending
				if json.Unmarshal(b, &p) == nil && len(p.Options) > 0 {
					if choice == "" {
						return fmt.Errorf("gate choose requires --option (allowed: %s)", strings.Join(p.Options, ", "))
					}
					valid := false
					for _, o := range p.Options {
						if o == choice {
							valid = true
							break
						}
					}
					if !valid {
						return fmt.Errorf("option %q is not in allowed options [%s]", choice, strings.Join(p.Options, ", "))
					}
				}
			}

			if err := hitl.WriteApprovalChoice(sessionDir, actionID, choice); err != nil {
				return fmt.Errorf("write approval: %w", err)
			}
			if choice != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "approved %s/%s (option=%s)\n", sessionID, actionID, choice)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "approved %s/%s\n", sessionID, actionID)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&actionID, "action", "", "specific action id to approve (defaults to the session's most-recent pending request)")
	cmd.Flags().BoolVar(&deny, "deny", false, "deny instead of approve")
	cmd.Flags().StringVar(&reason, "reason", "", "optional reason recorded into the .denied marker (requires --deny)")
	cmd.Flags().StringVar(&option, "option", "", "chosen option for a `gate choose` request")
	return cmd
}

func newHITLListCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "list pending HITL signature requests across all sessions",
		Long: `Enumerate every session that has an outstanding HITL request
waiting on a human signature in async (file-drop) mode. Output includes the
session id, action id, action kind, severity, and prompt — enough to decide
whether to run "uta hitl approve" or "uta hitl approve --deny".`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			pending, err := hitl.ListPending(app.StateDir)
			if err != nil {
				return fmt.Errorf("list pending: %w", err)
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				if pending == nil {
					pending = []*hitl.Pending{}
				}
				return enc.Encode(pending)
			}

			if len(pending) == 0 {
				fmt.Fprintln(cmd.OutOrStdout(), "no pending HITL requests")
				return nil
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
			fmt.Fprintln(tw, "SESSION\tACTION_ID\tACTION\tSEVERITY\tREQUESTED\tPROMPT")
			for _, p := range pending {
				fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
					p.SessionID, p.ActionID, dashIfEmpty(p.Action),
					dashIfEmpty(p.Severity), dashIfEmpty(p.RequestedAt),
					truncateLine(p.Prompt, 60))
			}
			return tw.Flush()
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit JSON")
	return cmd
}

const hitlWebhookSecretEnv = "UTA_HITL_WEBHOOK_SECRET"

func newHITLNotifyCmd() *cobra.Command {
	var (
		webhookURL   string
		format       string
		sessionID    string
		actionID     string
		callbackBase string
		callbackTTL  time.Duration
		timeout      time.Duration
		dryRun       bool
	)
	cmd := &cobra.Command{
		Use:   "notify",
		Short: "send a redacted webhook/mobile push notification for a pending HITL request",
		Long: `Format and optionally deliver a pending HITL signature request to a
generic webhook, Slack Block Kit incoming webhook, Discord webhook, or ntfy
topic. Payloads are always scrubbed with internal/redact before output.

The HMAC signing secret is read strictly from the UTA_HITL_WEBHOOK_SECRET
environment variable (never from CLI flags). When UTA_HITL_WEBHOOK_SECRET is
set (at least 16 bytes), generic webhook payloads include X-UTA-Signature-256,
and --callback-base embeds expiring HMAC-signed approve/deny callback links.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			webhookURL = strings.TrimSpace(webhookURL)
			if webhookURL == "" {
				return errors.New("--url is required")
			}
			if err := hitl.ValidateWebhookURL(webhookURL); err != nil {
				return err
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			sid := strings.TrimSpace(sessionID)
			if sid != "" {
				if resolved, rerr := app.Store.ResolveSessionID(sid); rerr == nil {
					sid = resolved
				}
			}

			pending, err := resolvePendingForNotify(app.StateDir, sid, strings.TrimSpace(actionID))
			if err != nil {
				return err
			}

			secret := os.Getenv(hitlWebhookSecretEnv)
			if strings.TrimSpace(callbackBase) != "" && secret == "" {
				return fmt.Errorf("--callback-base requires %s to be set in the environment", hitlWebhookSecretEnv)
			}

			if dryRun {
				contentType, body, headers, err := hitl.FormatNotification(format, pending, hitl.NotifyOptions{
					Secret:       secret,
					CallbackBase: callbackBase,
					CallbackTTL:  callbackTTL,
				})
				if err != nil {
					return err
				}
				var decodedBody any = string(body)
				if strings.HasPrefix(contentType, "application/json") && json.Valid(body) {
					decodedBody = json.RawMessage(body)
				}
				preview := struct {
					Format      string            `json:"format"`
					URL         string            `json:"url"`
					ContentType string            `json:"content_type"`
					Headers     map[string]string `json:"headers"`
					Body        any               `json:"body"`
				}{
					Format:      strings.ToLower(strings.TrimSpace(format)),
					URL:         webhookURL,
					ContentType: contentType,
					Headers:     headers,
					Body:        decodedBody,
				}
				if preview.Format == "" {
					preview.Format = hitl.FormatWebhook
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(preview)
			}

			cfg := hitl.WebhookConfig{
				URL:          webhookURL,
				Format:       format,
				Secret:       secret,
				CallbackBase: callbackBase,
				CallbackTTL:  callbackTTL,
				Timeout:      timeout,
			}
			if err := hitl.SendWebhook(cmd.Context(), cfg, pending); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "notified %s/%s via %s\n", pending.SessionID, pending.ActionID, webhookURL)
			return nil
		},
	}
	cmd.Flags().StringVar(&webhookURL, "url", "", "target webhook URL (https:// required; http:// allowed only for loopback)")
	cmd.Flags().StringVar(&format, "format", hitl.FormatWebhook, "payload format: webhook|slack|discord|ntfy")
	cmd.Flags().StringVar(&sessionID, "session", "", "session id (optional when exactly one pending HITL request exists)")
	cmd.Flags().StringVar(&actionID, "action", "", "specific pending action id (requires --session)")
	cmd.Flags().StringVar(&callbackBase, "callback-base", "", "optional base URL for HMAC-signed approve/deny links (requires "+hitlWebhookSecretEnv+")")
	cmd.Flags().DurationVar(&callbackTTL, "callback-ttl", hitl.DefaultCallbackTTL, "lifetime of signed callback tokens")
	cmd.Flags().DurationVar(&timeout, "timeout", hitl.DefaultWebhookTimeout, "HTTP POST timeout")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "print the formatted payload and headers as JSON without sending")
	return cmd
}

func resolvePendingForNotify(stateDir, sessionID, actionID string) (*hitl.Pending, error) {
	if sessionID == "" {
		if actionID != "" {
			return nil, errors.New("--action requires --session")
		}
		list, err := hitl.ListPending(stateDir)
		if err != nil {
			return nil, fmt.Errorf("list pending: %w", err)
		}
		switch len(list) {
		case 0:
			return nil, errors.New("no pending HITL requests")
		case 1:
			return list[0], nil
		default:
			return nil, fmt.Errorf("multiple pending HITL requests (%d); specify --session <id>", len(list))
		}
	}

	sessionDir := hitl.SessionDir(stateDir, sessionID)
	if actionID != "" {
		b, err := os.ReadFile(hitl.PendingPath(sessionDir, actionID))
		if err != nil {
			if os.IsNotExist(err) {
				return nil, fmt.Errorf("no pending HITL request %s/%s", sessionID, actionID)
			}
			return nil, fmt.Errorf("read pending: %w", err)
		}
		var p hitl.Pending
		if err := json.Unmarshal(b, &p); err != nil {
			return nil, fmt.Errorf("parse pending %s/%s: %w", sessionID, actionID, err)
		}
		return &p, nil
	}

	p, err := hitl.ReadPending(sessionDir)
	if err != nil {
		return nil, fmt.Errorf("read pending: %w", err)
	}
	if p == nil {
		return nil, fmt.Errorf("no pending HITL request for session %s (looked in %s)", sessionID, sessionDir)
	}
	return p, nil
}

func newHITLVerifyCallbackCmd() *cobra.Command {
	var (
		token  string
		apply  bool
		asJSON bool
	)
	cmd := &cobra.Command{
		Use:   "verify-callback",
		Short: "verify (and optionally --apply) an HMAC-signed HITL callback token",
		Long: `Verify an HMAC-SHA256 signed callback token produced by "uta hitl notify
--callback-base". Reads the signing secret from UTA_HITL_WEBHOOK_SECRET.

With --apply, writes the matching .approved or .denied marker only if the
per-action pending file is still on disk. Note: long-running HTTP receivers
should additionally enforce replay protection with hitl.NonceCache.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			secret := os.Getenv(hitlWebhookSecretEnv)
			tok := strings.TrimSpace(token)
			if tok == "-" {
				b, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), 64*1024))
				if err != nil {
					return fmt.Errorf("read token from stdin: %w", err)
				}
				tok = strings.TrimSpace(string(b))
			}

			action, err := hitl.VerifySignedAction(secret, tok, time.Now().UTC())
			if err != nil {
				return err
			}

			if apply {
				app, err := newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()

				sessionID := action.SessionID
				if resolved, rerr := app.Store.ResolveSessionID(sessionID); rerr == nil {
					sessionID = resolved
				}
				sessionDir := hitl.SessionDir(app.StateDir, sessionID)
				b, rerr := os.ReadFile(hitl.PendingPath(sessionDir, action.ActionID))
				if rerr != nil {
					if os.IsNotExist(rerr) {
						return fmt.Errorf("no pending HITL request %s/%s (already resolved or missing)", sessionID, action.ActionID)
					}
					return fmt.Errorf("read pending: %w", rerr)
				}
				var p hitl.Pending
				if err := json.Unmarshal(b, &p); err != nil {
					return fmt.Errorf("parse pending %s/%s: %w", sessionID, action.ActionID, err)
				}

				if action.Decision == "deny" {
					reason := strings.TrimSpace(action.Reason)
					if reason == "" {
						reason = "denied via signed webhook callback"
					}
					if err := hitl.WriteDenial(sessionDir, action.ActionID, reason); err != nil {
						return fmt.Errorf("write denial: %w", err)
					}
				} else {
					choice := strings.TrimSpace(action.Option)
					if len(p.Options) > 0 {
						if choice == "" {
							return fmt.Errorf("gate choose requires option (allowed: %s)", strings.Join(p.Options, ", "))
						}
						valid := false
						for _, o := range p.Options {
							if o == choice {
								valid = true
								break
							}
						}
						if !valid {
							return fmt.Errorf("option %q is not in allowed options [%s]", choice, strings.Join(p.Options, ", "))
						}
					}
					if err := hitl.WriteApprovalChoice(sessionDir, action.ActionID, choice); err != nil {
						return fmt.Errorf("write approval: %w", err)
					}
				}
			}

			if asJSON {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(action)
			}
			verb := "verified"
			if apply {
				verb = "applied"
			}
			if action.Option != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s/%s (option=%s)\n", verb, action.Decision, action.SessionID, action.ActionID, action.Option)
			} else {
				fmt.Fprintf(cmd.OutOrStdout(), "%s %s %s/%s\n", verb, action.Decision, action.SessionID, action.ActionID)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&token, "token", "", "signed callback token (use - to read from stdin)")
	cmd.Flags().BoolVar(&apply, "apply", false, "write the .approved or .denied marker if the pending action still exists")
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit verified action as JSON")
	return cmd
}
