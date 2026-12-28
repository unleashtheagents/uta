package cli

import (
	"crypto/ed25519"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/export"
	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/store"
)

func newLedgerCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "ledger",
		Short: "check that a session's recorded events were not changed",
		Long: `Every event uta records carries the hash of the event before it, and the
first event of a session is chained to who started the session and how. The
ledger commands check, sign, and package that chain.

  uta ledger verify latest          # one session
  uta ledger verify --all           # every session in this database
  uta ledger verify --file run.json # an export file, without a database
  uta ledger head latest            # the hash a session's chain ends in
  uta ledger keygen                 # generate an Ed25519 signing key pair
  uta ledger sign latest            # sign a session's head commitment
  uta ledger pack latest --framework eu-ai-act -o pack.zip --sign

A chain kept on the same disk as the data it protects shows edits made by
someone who did not rebuild it. To also catch a rebuilt chain, store the
head hash somewhere else ('--expect <hash>') or sign it with 'uta ledger sign'
and verify against your public key ('--pub-key'). See docs/ledger.md.`,
	}
	cmd.AddCommand(
		newLedgerVerifyCmd(),
		newLedgerHeadCmd(),
		newLedgerKeygenCmd(),
		newLedgerSignCmd(),
		newLedgerPackCmd(),
		newLedgerVerifyPackCmd(),
	)
	return cmd
}

func newLedgerVerifyCmd() *cobra.Command {
	var (
		all       bool
		file      string
		expect    string
		pubKeyArg string
		sigArg    string
		asJSON    bool
		maxShown  int
	)
	cmd := &cobra.Command{
		Use:   "verify [session-id...]",
		Short: "recompute the hash chain and report where it breaks",
		Long: `Recompute the hash chain of one or more sessions and report every place
where it does not hold: an event whose content was changed, events that are
missing, events that were inserted or reordered, and a changed principal.

When --pub-key or --sig is given, also verifies the Ed25519 detached signature
over the session's head commitment.

A session recorded before the ledger existed is reported as "unchained":
nothing can be said about it. Events whose payload was scrubbed by a
redacted export are counted as unchecked; their place in the chain is still
verified.

Exit status is 1 when any session is broken.`,
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			switch {
			case file != "" && (all || len(args) > 0):
				return errors.New("--file checks an export file; do not combine it with --all or session ids")
			case all && len(args) > 0:
				return errors.New("--all and session ids are mutually exclusive")
			case file == "" && !all && len(args) == 0:
				return errors.New("name a session (or 'latest'), or pass --all or --file <export>")
			case expect != "" && (all || len(args) > 1):
				return errors.New("--expect applies to exactly one session")
			case sigArg != "" && (all || len(args) > 1):
				return errors.New("--sig applies to exactly one session")
			case file != "" && pubKeyArg != "" && sigArg == "":
				return errors.New("--file with --pub-key requires --sig <signature>")
			}
			expect = strings.ToLower(strings.TrimSpace(expect))

			var reports []ledger.Report
			if file != "" {
				exp, err := readExportFile(cmd, file)
				if err != nil {
					return err
				}
				if expect != "" && len(exp.Sessions) != 1 {
					return fmt.Errorf("--expect applies to exactly one session; the file holds %d", len(exp.Sessions))
				}
				if sigArg != "" && len(exp.Sessions) != 1 {
					return fmt.Errorf("--sig applies to exactly one session; the file holds %d", len(exp.Sessions))
				}
				reports = export.VerifyLedger(exp)
				if expect != "" {
					reports[0] = withExpectedHead(reports[0], expect)
				}
				if sigArg != "" {
					pub, err := resolveVerifyPublicKey(pubKeyArg, "")
					if err != nil {
						return err
					}
					sigBytes, _, err := ledger.LoadSignature(sigArg)
					if err != nil {
						return fmt.Errorf("load signature: %w", err)
					}
					seal := sealFromExportSession(exp.Sessions[0])
					reports[0] = ledger.VerifyReportSignature(reports[0], seal, pub, sigBytes)
				}
			} else {
				app, err := newApp(cmd.Context())
				if err != nil {
					return err
				}
				defer app.Close()

				var pub ed25519.PublicKey
				if pubKeyArg != "" || sigArg != "" {
					pub, err = resolveVerifyPublicKey(pubKeyArg, app.GlobalHome)
					if err != nil {
						return err
					}
				}
				var explicitSig []byte
				if sigArg != "" {
					explicitSig, _, err = ledger.LoadSignature(sigArg)
					if err != nil {
						return fmt.Errorf("load signature: %w", err)
					}
				}

				ids, err := ledgerSessionIDs(app.Store, args, all)
				if err != nil {
					return err
				}
				for _, id := range ids {
					if pubKeyArg == "" && sigArg == "" {
						rep, err := verifyStoredSession(app.Store, id, expect)
						if err != nil {
							return err
						}
						reports = append(reports, rep)
						continue
					}
					rep, seal, err := verifyStoredSessionWithSeal(app.Store, id, expect)
					if err != nil {
						return err
					}
					switch {
					case sigArg != "":
						rep = ledger.VerifyReportSignature(rep, seal, pub, explicitSig)
					case pubKeyArg != "":
						sidecar := sessionSignaturePath(app.StateDir, id)
						sigBytes, _, serr := ledger.LoadSignature(sidecar)
						if serr != nil {
							if os.IsNotExist(serr) {
								rep.Problems = append(rep.Problems, ledger.Problem{
									Code:   ledger.ProblemSignature,
									Detail: "no detached signature found for this session (run 'uta ledger sign')",
								})
								rep.Status = ledger.StatusBroken
							} else {
								rep.Problems = append(rep.Problems, ledger.Problem{
									Code:   ledger.ProblemSignature,
									Detail: fmt.Sprintf("invalid detached signature file: %v", serr),
								})
								rep.Status = ledger.StatusBroken
							}
						} else {
							rep = ledger.VerifyReportSignature(rep, seal, pub, sigBytes)
						}
					}
					reports = append(reports, rep)
				}
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				if err := enc.Encode(reports); err != nil {
					return err
				}
			} else {
				printLedgerReports(out, reports, maxShown)
			}
			for _, r := range reports {
				if r.Status == ledger.StatusBroken {
					return exitWith(1)
				}
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "verify every session in this database")
	cmd.Flags().StringVar(&file, "file", "", "verify an export file written by 'uta exportdb' ('-' for stdin)")
	cmd.Flags().StringVar(&expect, "expect", "", "head hash recorded elsewhere; the chain must end in exactly this hash")
	cmd.Flags().StringVar(&pubKeyArg, "pub-key", "", "Ed25519 public key file (or hex) to verify detached signature(s)")
	cmd.Flags().StringVar(&sigArg, "sig", "", "detached Ed25519 signature file (or hex) to verify against one session")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the reports as JSON")
	cmd.Flags().IntVar(&maxShown, "max-problems", 10, "problems to print per session (0 = all)")
	return cmd
}

func newLedgerHeadCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "head <session-id>",
		Short: "print the hash a session's chain ends in, and who the session is attributed to",
		Long: `Print the head hash of a session's chain: one value that stands for every
event recorded so far, in order, and for the principal the session is
attributed to. Keep it outside this machine (a ticket, a commit message, a
telemetry backend) and pass it to 'uta ledger verify --expect' later.`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: completeSessionIDs,
		RunE: func(cmd *cobra.Command, args []string) error {
			app, err := newApp(cmd.Context())
			if err != nil {
				return err
			}
			defer app.Close()
			id, err := app.Store.ResolveSessionID(args[0])
			if err != nil {
				return err
			}
			led, err := app.Store.LedgerSession(id)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"session_id":       led.ID,
					"head":             led.Head,
					"events":           led.Count,
					"principal":        led.PrincipalID,
					"principal_source": led.PrincipalSource,
					"surface":          led.Surface,
				})
			}
			if led.Head == "" {
				fmt.Fprintf(out, "session %s was recorded before the ledger existed; it has no chain.\n", shortID(led.ID))
				return nil
			}
			fmt.Fprintf(out, "session    %s\n", led.ID)
			fmt.Fprintf(out, "head       %s\n", led.Head)
			fmt.Fprintf(out, "events     %d\n", led.Count)
			fmt.Fprintf(out, "principal  %s\n", describePrincipal(led.PrincipalID, led.PrincipalSource))
			fmt.Fprintf(out, "surface    %s\n", nonEmptyOr(led.Surface, "-"))
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print as JSON")
	return cmd
}

// ledgerSessionIDs resolves the sessions a verify call names.
func ledgerSessionIDs(st *store.Store, args []string, all bool) ([]string, error) {
	if all {
		rows, err := st.ListSessions(0, 0, "")
		if err != nil {
			return nil, err
		}
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		return ids, nil
	}
	ids := make([]string, 0, len(args))
	for _, a := range args {
		id, err := st.ResolveSessionID(a)
		if err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, nil
}

// verifyStoredSession checks one session in the database.
func verifyStoredSession(st *store.Store, id, expect string) (ledger.Report, error) {
	rep, _, err := verifyStoredSessionWithSeal(st, id, expect)
	return rep, err
}

func verifyStoredSessionWithSeal(st *store.Store, id, expect string) (ledger.Report, ledger.Seal, error) {
	led, err := st.LedgerSession(id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ledger.Report{}, ledger.Seal{}, fmt.Errorf("session not found: %s", id)
		}
		return ledger.Report{}, ledger.Seal{}, err
	}
	rows, err := st.LedgerEvents(id)
	if err != nil {
		return ledger.Report{}, ledger.Seal{}, err
	}
	events := make([]ledger.Event, 0, len(rows))
	for _, r := range rows {
		events = append(events, ledger.Event{
			EventData: ledger.EventData{
				SessionID: r.SessionID,
				SubtaskID: r.SubtaskID,
				Pos:       r.Pos,
				Seq:       r.Seq,
				TsNano:    r.Ts.UnixNano(),
				Kind:      r.Kind,
				Payload:   r.Payload,
			},
			PrevHash: r.PrevHash,
			Hash:     r.Hash,
		})
	}
	seal := led.Seal()
	rep := ledger.Verify(
		ledger.Session{Seal: seal, Head: led.Head, Count: led.Count},
		events,
		ledger.Options{ContentUnknown: led.Origin == "import-redacted", ExpectHead: expect},
	)
	return rep, seal, nil
}

func resolveVerifyPublicKey(pubKeyArg, globalHome string) (ed25519.PublicKey, error) {
	if pubKeyArg != "" {
		pub, err := ledger.LoadPublicKey(pubKeyArg)
		if err != nil {
			return nil, fmt.Errorf("load public key: %w", err)
		}
		return pub, nil
	}
	if globalHome == "" {
		var err error
		globalHome, err = paths.Home()
		if err != nil {
			return nil, fmt.Errorf("resolve global home: %w", err)
		}
	}
	defaultPub := filepath.Join(globalHome, ledger.DefaultPublicKeyName)
	pub, err := ledger.LoadPublicKey(defaultPub)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("public key not found at %s; pass --pub-key <path> or run 'uta ledger keygen'", defaultPub)
		}
		return nil, fmt.Errorf("load public key: %w", err)
	}
	return pub, nil
}

// withExpectedHead adds the --expect check to a report built without it.
func withExpectedHead(rep ledger.Report, expect string) ledger.Report {
	if rep.Head == expect {
		return rep
	}
	detail := fmt.Sprintf("the chain ends in %s, not in the expected %s", shortHash(rep.Head), shortHash(expect))
	if rep.Head == "" {
		detail = "a head hash was expected, but this session is not chained"
	}
	rep.Problems = append(rep.Problems, ledger.Problem{Code: ledger.ProblemExpect, Detail: detail})
	rep.Status = ledger.StatusBroken
	return rep
}

func readExportFile(cmd *cobra.Command, path string) (*export.Export, error) {
	var r io.Reader
	if path == "-" {
		r = cmd.InOrStdin()
	} else {
		f, err := os.Open(path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	var exp export.Export
	if err := json.NewDecoder(r).Decode(&exp); err != nil {
		return nil, fmt.Errorf("parse export: %w", err)
	}
	return &exp, nil
}

func printLedgerReports(out io.Writer, reports []ledger.Report, maxShown int) {
	var verified, unchained, broken int
	for _, r := range reports {
		switch r.Status {
		case ledger.StatusVerified:
			verified++
			line := fmt.Sprintf("%s  verified   %d event(s), head %s", shortID(r.SessionID), r.Chained, shortHash(r.Head))
			if r.Unchained > 0 {
				line += fmt.Sprintf(", %d from before the chain", r.Unchained)
			}
			if r.Unchecked > 0 {
				line += fmt.Sprintf(", content of %d not checked (redacted)", r.Unchecked)
			}
			if r.SignatureVerified {
				line += fmt.Sprintf(", signed (key %s)", r.KeyID)
			}
			fmt.Fprintln(out, line)
		case ledger.StatusUnchained:
			unchained++
			fmt.Fprintf(out, "%s  unchained  %d event(s) recorded before the ledger existed\n", shortID(r.SessionID), r.Events)
		default:
			broken++
			fmt.Fprintf(out, "%s  BROKEN     %d problem(s) in %d event(s)\n", shortID(r.SessionID), len(r.Problems), r.Events)
			for i, p := range r.Problems {
				if maxShown > 0 && i == maxShown {
					fmt.Fprintf(out, "    ... and %d more (--max-problems 0 shows all)\n", len(r.Problems)-maxShown)
					break
				}
				where := "session"
				if p.Pos > 0 {
					where = fmt.Sprintf("event %d (seq %d, %s)", p.Pos, p.Seq, p.Kind)
				}
				fmt.Fprintf(out, "    %s: %s\n", where, p.Detail)
			}
		}
	}
	if len(reports) > 1 {
		fmt.Fprintf(out, "\n%d session(s): %d verified, %d unchained, %d broken\n", len(reports), verified, unchained, broken)
	}
}

func describePrincipal(id, source string) string {
	switch {
	case id == "" && source == "":
		return "- (not recorded)"
	case id == "":
		return fmt.Sprintf("- (%s)", source)
	default:
		return fmt.Sprintf("%s (declared by %s)", id, source)
	}
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	if h == "" {
		return "-"
	}
	return h
}

func nonEmptyOr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
