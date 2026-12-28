package cli

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/paths"
)

func newLedgerKeygenCmd() *cobra.Command {
	var (
		force   bool
		outPath string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "keygen",
		Short: "generate an Ed25519 key pair for signing ledger heads and compliance packs",
		Long: `Generate an Ed25519 signing key pair using Go's standard library CSPRNG.
By default, the private key is written with mode 0600 to <UTA_HOME>/signing.key
and the public key to <UTA_HOME>/signing.pub. Keep the public key (or its hex
fingerprint) outside the machine that runs uta so a rebuilt database cannot
forge a signature.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var globalHome string
			if outPath == "" {
				var err error
				globalHome, err = paths.Home()
				if err != nil {
					return fmt.Errorf("resolve global home: %w", err)
				}
			}
			privPath, pubPath := resolveKeygenPaths(globalHome, outPath)
			kp, err := ledger.WriteKeyPair(privPath, pubPath, force)
			if err != nil {
				return err
			}
			keyID := ledger.PublicKeyID(kp.Public)
			pubHex := ledger.PublicKeyHex(kp.Public)
			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"algorithm":        ledger.SignatureAlgorithm,
					"key_id":           keyID,
					"private_key_path": privPath,
					"public_key_path":  pubPath,
					"public_key_hex":   pubHex,
				})
			}
			fmt.Fprintf(out, "private_key  %s\n", privPath)
			fmt.Fprintf(out, "public_key   %s\n", pubPath)
			fmt.Fprintf(out, "key_id       %s\n", keyID)
			fmt.Fprintf(out, "public_hex   %s\n", pubHex)
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "overwrite an existing key pair")
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "output directory or key path prefix (default <UTA_HOME>/signing.{key,pub})")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print key metadata as JSON")
	return cmd
}

func newLedgerSignCmd() *cobra.Command {
	var (
		keyPath string
		outPath string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:   "sign <session-id>",
		Short: "sign a session's verified head commitment with Ed25519",
		Long: `Verify a session's hash chain and produce a detached Ed25519 signature over its
canonical head commitment (ledger version, session id, head hash, chained event
count, principal, and surface).

The signature is stored alongside the state directory under ledger/<session>.sig
and optionally written to -o/--out so 'uta ledger verify --pub-key' can check it
later.`,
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
			rep, seal, err := verifyStoredSessionWithSeal(app.Store, id, "")
			if err != nil {
				return err
			}
			switch rep.Status {
			case ledger.StatusUnchained:
				return fmt.Errorf("cannot sign session %s: session has no hash chain", shortID(id))
			case ledger.StatusBroken:
				return fmt.Errorf("cannot sign session %s: ledger chain is broken (%d problem(s))", shortID(id), len(rep.Problems))
			}

			resolvedKey := keyPath
			if resolvedKey == "" {
				resolvedKey = filepath.Join(app.GlobalHome, ledger.DefaultPrivateKeyName)
			}
			priv, err := ledger.LoadPrivateKey(resolvedKey)
			if err != nil {
				if os.IsNotExist(err) && keyPath == "" {
					return fmt.Errorf("signing key not found at %s; run 'uta ledger keygen' first or pass --key <path>", resolvedKey)
				}
				return fmt.Errorf("load signing key: %w", err)
			}

			commitment := ledger.Commitment{
				Version:         ledger.Version,
				SessionID:       seal.SessionID,
				Head:            rep.Head,
				Count:           int64(rep.Chained),
				PrincipalID:     seal.PrincipalID,
				PrincipalSource: seal.PrincipalSource,
				Surface:         seal.Surface,
			}
			env, err := ledger.SignCommitment(priv, commitment, time.Now().UTC())
			if err != nil {
				return err
			}

			sigJSON, err := json.MarshalIndent(env, "", "  ")
			if err != nil {
				return err
			}
			sigJSON = append(sigJSON, '\n')

			sidecar := sessionSignaturePath(app.StateDir, id)
			if err := os.MkdirAll(filepath.Dir(sidecar), 0o755); err != nil {
				return err
			}
			if err := paths.WriteFileAtomic(sidecar, sigJSON, 0o644); err != nil {
				return fmt.Errorf("write signature file: %w", err)
			}
			reportedPath := sidecar
			if outPath != "" {
				if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
					return err
				}
				if err := paths.WriteFileAtomic(outPath, sigJSON, 0o644); err != nil {
					return fmt.Errorf("write %s: %w", outPath, err)
				}
				reportedPath = outPath
			}

			out := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(out)
				enc.SetIndent("", "  ")
				return enc.Encode(map[string]any{
					"version":        env.Version,
					"algorithm":      env.Algorithm,
					"key_id":         env.KeyID,
					"public_key":     env.PublicKey,
					"commitment":     env.Commitment,
					"signature":      env.Signature,
					"signed_at":      env.SignedAt,
					"signature_path": reportedPath,
				})
			}
			fmt.Fprintf(out, "session    %s\n", env.Commitment.SessionID)
			fmt.Fprintf(out, "head       %s\n", env.Commitment.Head)
			fmt.Fprintf(out, "events     %d\n", env.Commitment.Count)
			fmt.Fprintf(out, "key_id     %s\n", env.KeyID)
			fmt.Fprintf(out, "signature  %s\n", env.Signature)
			fmt.Fprintf(out, "sig_file   %s\n", reportedPath)
			return nil
		},
	}
	cmd.Flags().StringVar(&keyPath, "key", "", "path to Ed25519 private key (default <UTA_HOME>/signing.key)")
	cmd.Flags().StringVarP(&outPath, "out", "o", "", "also write the detached signature JSON to this file")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print the signature envelope as JSON")
	return cmd
}

func resolveKeygenPaths(globalHome, outFlag string) (privPath, pubPath string) {
	if outFlag == "" {
		return filepath.Join(globalHome, ledger.DefaultPrivateKeyName),
			filepath.Join(globalHome, ledger.DefaultPublicKeyName)
	}
	if info, err := os.Stat(outFlag); err == nil && info.IsDir() {
		return filepath.Join(outFlag, ledger.DefaultPrivateKeyName),
			filepath.Join(outFlag, ledger.DefaultPublicKeyName)
	}
	if strings.HasSuffix(outFlag, ".key") {
		base := strings.TrimSuffix(outFlag, ".key")
		return outFlag, base + ".pub"
	}
	return outFlag, outFlag + ".pub"
}

func sessionSignaturePath(stateDir, sessionID string) string {
	safe := true
	for i := 0; i < len(sessionID); i++ {
		c := sessionID[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.') {
			safe = false
			break
		}
	}
	name := sessionID
	if !safe || name == "" || name == "." || name == ".." {
		name = "hex-" + hex.EncodeToString([]byte(sessionID))
	}
	sigName := name + ".sig"
	return filepath.Join(stateDir, "ledger", sigName)
}
