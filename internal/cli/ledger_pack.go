package cli

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/export"
	"github.com/unleashtheagents/uta/internal/ledger"
)

func newLedgerPackCmd() *cobra.Command {
	var (
		framework string
		outPath   string
		outAlias  string
		sign      bool
		keyPath   string
		noBlobs   bool
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "pack <session-id>",
		Short: "export a redacted, framework-mapped compliance evidence pack (.zip or directory)",
		Long: `Build a self-contained compliance evidence pack for one session.

Exports the session with automatic secret redaction, verifies the SHA-256 event
hash chain, maps recorded telemetry (dispatch-principal attribution, human
oversight approvals, capability/sentinel/verifyguard guardrails, judge
evaluations, and budget bounds) onto a regulatory control checklist, and writes
manifest.json (with SHA-256 digests of every member), controls.md,
controls.json, verification.json, and session.json.

When --sign (or --key) is given, manifest.json is signed with Ed25519 into
manifest.sig alongside signing.pub.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if framework == "" {
				return errors.New("pass --framework eu-ai-act|nist-ai-600-1|soc2")
			}
			fw, err := ledger.NormalizeFramework(framework)
			if err != nil {
				return err
			}
			target := outPath
			if target == "" {
				target = outAlias
			}
			if target == "" {
				return errors.New("pass -o <bundle.zip|dir> to choose where to write the pack")
			}

			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()

			id, err := app.Store.ResolveSessionID(args[0])
			if err != nil {
				return err
			}

			var priv ed25519.PrivateKey
			if sign || keyPath != "" {
				resolvedKey := keyPath
				if resolvedKey == "" {
					resolvedKey = filepath.Join(app.GlobalHome, ledger.DefaultPrivateKeyName)
				}
				priv, err = ledger.LoadPrivateKey(resolvedKey)
				if err != nil {
					if os.IsNotExist(err) && keyPath == "" {
						return fmt.Errorf("signing key not found at %s; run 'uta ledger keygen' first or pass --key <path>", resolvedKey)
					}
					return fmt.Errorf("load signing key: %w", err)
				}
			}

			exp, err := export.Run(app.Store, app.Blobs.Dir, export.Options{
				SessionID:    id,
				IncludeBlobs: !noBlobs,
				NoRedact:     false,
			})
			if err != nil {
				return err
			}
			if len(exp.Sessions) != 1 {
				return fmt.Errorf("unexpected export session count: %d", len(exp.Sessions))
			}

			sess, events := ledgerFromExport(exp)
			checkRep := ledger.Verify(sess, events, ledger.Options{})
			if checkRep.Status == ledger.StatusBroken {
				return fmt.Errorf("cannot build compliance pack for broken session %s (%d problem(s))", shortID(id), len(checkRep.Problems))
			}

			sessionJSON, err := json.MarshalIndent(exp, "", "  ")
			if err != nil {
				return fmt.Errorf("marshal session export: %w", err)
			}
			sessionJSON = append(sessionJSON, '\n')

			sRow := exp.Sessions[0]
			now := time.Now().UTC()
			pack, err := ledger.BuildPack(ledger.PackInput{
				Framework:       fw,
				Session:         sess,
				SessionGoal:     sRow.Goal,
				SessionWorker:   sRow.Worker,
				SessionStatus:   sRow.Status,
				Events:          events,
				SessionJSON:     sessionJSON,
				AlreadyRedacted: true,
				Redactions:      exp.Header.Redactions,
				GeneratedAt:     now,
				PrivateKey:      priv,
			})
			if err != nil {
				return err
			}
			if err := ledger.WritePack(pack, target, now); err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"output":           target,
					"manifest":         pack.Manifest,
					"controls_summary": pack.Controls.Summary,
				})
			}
			sigLabel := "unsigned"
			if pack.Manifest.Signed {
				sigLabel = "signed (key " + pack.Manifest.KeyID + ")"
			}
			fmt.Fprintf(out, "packed %s -> %s  framework=%s  controls=%d/%d pass  %s\n",
				shortID(id), target, pack.Manifest.Framework,
				pack.Controls.Summary.Pass, pack.Controls.Summary.Total, sigLabel)
			return nil
		},
	}
	cmd.Flags().StringVar(&framework, "framework", "", "compliance framework: eu-ai-act|nist-ai-600-1|soc2")
	cmd.Flags().StringVarP(&outPath, "output", "o", "", "output .zip archive or directory path")
	cmd.Flags().StringVar(&outAlias, "out", "", "alias for --output")
	_ = cmd.Flags().MarkHidden("out")
	cmd.Flags().BoolVar(&sign, "sign", false, "sign manifest.json with Ed25519 and embed signing.pub")
	cmd.Flags().StringVar(&keyPath, "key", "", "Ed25519 private key path (implies --sign; default <UTA_HOME>/signing.key)")
	cmd.Flags().BoolVar(&noBlobs, "no-blobs", false, "skip inlining prompt/output blobs in session.json")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print pack summary as JSON")
	return cmd
}

func newLedgerVerifyPackCmd() *cobra.Command {
	var (
		pubKeyArg string
		asJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "verify-pack <bundle.zip|dir>",
		Short: "verify every member hash, ledger chain, and Ed25519 signature of a compliance pack",
		Long: `Check a compliance evidence pack (.zip archive or directory) produced by
'uta ledger pack'. Verifies every file's SHA-256 digest against manifest.json,
re-verifies the embedded session hash chain, rejects unlisted files, and checks
manifest.sig when the pack is signed or --pub-key is supplied.

Exit status is 1 when the pack is broken.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			var pub ed25519.PublicKey
			if pubKeyArg != "" {
				var err error
				pub, err = ledger.LoadPublicKey(pubKeyArg)
				if err != nil {
					return fmt.Errorf("load public key: %w", err)
				}
			}
			rep, err := ledger.VerifyPack(args[0], ledger.VerifyPackOptions{PublicKey: pub})
			if err != nil {
				return err
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(rep); err != nil {
					return err
				}
			} else if rep.Status == ledger.StatusVerified {
				line := fmt.Sprintf("%s  verified   framework=%s session=%s files=%d",
					rep.Path, rep.Framework, shortID(rep.SessionID), rep.FilesChecked)
				if rep.SignatureVerified {
					line += fmt.Sprintf(" signed (key %s)", rep.KeyID)
				}
				fmt.Fprintln(out, line)
			} else {
				fmt.Fprintf(out, "%s  BROKEN     %d problem(s)\n", rep.Path, len(rep.Problems))
				for _, p := range rep.Problems {
					fmt.Fprintf(out, "    %s\n", p)
				}
			}
			if rep.Status != ledger.StatusVerified {
				return exitWith(1)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&pubKeyArg, "pub-key", "", "trusted Ed25519 public key file (or hex) to verify manifest.sig against")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print verification report as JSON")
	return cmd
}

func ledgerFromExport(exp *export.Export) (ledger.Session, []ledger.Event) {
	sRow := exp.Sessions[0]
	ls := ledger.Session{
		Seal: sealFromExportSession(sRow),
	}
	if sRow.Ledger != nil {
		ls.Head = sRow.Ledger.Head
		ls.Count = sRow.Ledger.Count
	}
	events := make([]ledger.Event, 0, len(exp.Events))
	for _, ev := range exp.Events {
		if ev.SessionID != sRow.ID {
			continue
		}
		events = append(events, ledger.Event{
			EventData: ledger.EventData{
				SessionID: ev.SessionID,
				SubtaskID: ev.SubtaskID,
				Pos:       ev.Pos,
				Seq:       ev.Seq,
				TsNano:    ev.Ts.UnixNano(),
				Kind:      ev.Kind,
				Payload:   ev.Payload,
			},
			PrevHash: ev.PrevHash,
			Hash:     ev.Hash,
			Redacted: ev.Redacted && exp.Header.Redacted,
		})
	}
	return ls, events
}

func sealFromExportSession(sRow export.SessionRow) ledger.Seal {
	seal := ledger.Seal{
		SessionID:     sRow.ID,
		CreatedAtNano: sRow.CreatedAt.UnixNano(),
	}
	if sRow.Ledger != nil {
		seal.PrincipalID = sRow.Ledger.PrincipalID
		seal.PrincipalSource = sRow.Ledger.PrincipalSource
		seal.Surface = sRow.Ledger.Surface
		seal.Base = sRow.Ledger.Base
	}
	return seal
}
