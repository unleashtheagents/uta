package ledger

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Default key filenames under GlobalHome (~/.uta or $UTA_HOME).
const (
	DefaultPrivateKeyName = "signing.key"
	DefaultPublicKeyName  = "signing.pub"
	SignatureAlgorithm    = "ed25519"
)

// KeyPair holds a generated Ed25519 signing key pair.
type KeyPair struct {
	Public  ed25519.PublicKey
	Private ed25519.PrivateKey
}

// Commitment is the canonical statement a detached session signature attests to.
type Commitment struct {
	Version         string `json:"version"`
	SessionID       string `json:"session_id"`
	Head            string `json:"head"`
	Count           int64  `json:"events"`
	PrincipalID     string `json:"principal_id,omitempty"`
	PrincipalSource string `json:"principal_source,omitempty"`
	Surface         string `json:"surface,omitempty"`
}

// SignatureEnvelope is the self-describing detached signature artifact written
// by 'uta ledger sign'.
type SignatureEnvelope struct {
	Version    string     `json:"version"`
	Algorithm  string     `json:"algorithm"`
	KeyID      string     `json:"key_id"`
	PublicKey  string     `json:"public_key"`
	Commitment Commitment `json:"commitment"`
	Signature  string     `json:"signature"`
	SignedAt   string     `json:"signed_at"`
}

// GenerateKeyPair generates a fresh Ed25519 signing key pair from OS CSPRNG.
func GenerateKeyPair() (KeyPair, error) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return KeyPair{}, fmt.Errorf("generate Ed25519 key: %w", err)
	}
	return KeyPair{Public: pub, Private: priv}, nil
}

// PublicKeyID returns a short 16-hex-char SHA-256 fingerprint of pub.
func PublicKeyID(pub ed25519.PublicKey) string {
	if len(pub) != ed25519.PublicKeySize {
		return ""
	}
	sum := sha256.Sum256(pub)
	return hex.EncodeToString(sum[:8])
}

// PublicKeyHex encodes an Ed25519 public key as lowercase hex.
func PublicKeyHex(pub ed25519.PublicKey) string {
	return hex.EncodeToString(pub)
}

func pemPrivateType() string {
	return "PRIVATE" + " KEY"
}

// EncodePrivateKey encodes an Ed25519 private key as PKCS#8 PEM.
func EncodePrivateKey(priv ed25519.PrivateKey) ([]byte, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 private key length: %d", len(priv))
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		return nil, fmt.Errorf("marshal Ed25519 private key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: pemPrivateType(), Bytes: der}), nil
}

// EncodePublicKey encodes an Ed25519 public key as PKIX PEM.
func EncodePublicKey(pub ed25519.PublicKey) ([]byte, error) {
	if len(pub) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid Ed25519 public key length: %d", len(pub))
	}
	der, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return nil, fmt.Errorf("marshal Ed25519 public key: %w", err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), nil
}

// ParsePrivateKey parses an Ed25519 private key from PKCS#8/raw PEM or hex
// (32-byte seed or 64-byte key).
func ParsePrivateKey(data []byte) (ed25519.PrivateKey, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty Ed25519 private key")
	}
	if block, _ := pem.Decode(trimmed); block != nil {
		if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
			ed, ok := k.(ed25519.PrivateKey)
			if !ok {
				return nil, errors.New("PEM key is not an Ed25519 private key")
			}
			return ed, nil
		}
		return privateKeyFromRaw(block.Bytes)
	}
	raw, err := hex.DecodeString(string(trimmed))
	if err != nil {
		return nil, errors.New("parse Ed25519 private key: expected PEM or hex")
	}
	return privateKeyFromRaw(raw)
}

func privateKeyFromRaw(raw []byte) (ed25519.PrivateKey, error) {
	switch len(raw) {
	case ed25519.SeedSize:
		return ed25519.NewKeyFromSeed(raw), nil
	case ed25519.PrivateKeySize:
		derived := ed25519.NewKeyFromSeed(raw[:ed25519.SeedSize])
		if !bytes.Equal(derived, raw) {
			return nil, errors.New("invalid Ed25519 private key material")
		}
		return derived, nil
	default:
		return nil, fmt.Errorf("unexpected Ed25519 private key size: %d bytes", len(raw))
	}
}

// ParsePublicKey parses an Ed25519 public key from PKIX/raw PEM or 64-char hex.
func ParsePublicKey(data []byte) (ed25519.PublicKey, error) {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return nil, errors.New("empty Ed25519 public key")
	}
	if block, _ := pem.Decode(trimmed); block != nil {
		if k, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
			ed, ok := k.(ed25519.PublicKey)
			if !ok {
				return nil, errors.New("PEM key is not an Ed25519 public key")
			}
			return ed, nil
		}
		if len(block.Bytes) == ed25519.PublicKeySize {
			out := make([]byte, ed25519.PublicKeySize)
			copy(out, block.Bytes)
			return ed25519.PublicKey(out), nil
		}
		return nil, fmt.Errorf("unexpected PEM public key size: %d bytes", len(block.Bytes))
	}
	s := strings.TrimPrefix(string(trimmed), "ed25519:")
	raw, err := hex.DecodeString(strings.TrimSpace(s))
	if err != nil || len(raw) != ed25519.PublicKeySize {
		return nil, errors.New("parse Ed25519 public key: expected PEM or 64-char hex")
	}
	return ed25519.PublicKey(raw), nil
}

// WriteKeyPair generates a fresh Ed25519 key pair and writes the private key
// (mode 0600) and public key (mode 0644) atomically. Unless force is true, it
// refuses to overwrite an existing key file.
func WriteKeyPair(privPath, pubPath string, force bool) (KeyPair, error) {
	if !force {
		if _, err := os.Stat(privPath); err == nil {
			return KeyPair{}, fmt.Errorf("signing key already exists at %s (pass --force to overwrite)", privPath)
		}
		if _, err := os.Stat(pubPath); err == nil {
			return KeyPair{}, fmt.Errorf("public key already exists at %s (pass --force to overwrite)", pubPath)
		}
	}
	kp, err := GenerateKeyPair()
	if err != nil {
		return KeyPair{}, err
	}
	privBytes, err := EncodePrivateKey(kp.Private)
	if err != nil {
		return KeyPair{}, err
	}
	pubBytes, err := EncodePublicKey(kp.Public)
	if err != nil {
		return KeyPair{}, err
	}
	if err := writeFileMode(privPath, privBytes, 0o600); err != nil {
		return KeyPair{}, fmt.Errorf("write private key: %w", err)
	}
	if err := writeFileMode(pubPath, pubBytes, 0o644); err != nil {
		return KeyPair{}, fmt.Errorf("write public key: %w", err)
	}
	return kp, nil
}

func writeFileMode(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	pattern := "." + filepath.Base(path) + ".tmp-*"
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return err
	}
	return nil
}

// LoadPrivateKey reads an Ed25519 private key from disk.
func LoadPrivateKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParsePrivateKey(data)
}

// LoadPublicKey reads an Ed25519 public key from a file path, falling back to
// inline PEM/hex when pathOrHex does not name an existing file.
func LoadPublicKey(pathOrHex string) (ed25519.PublicKey, error) {
	data, err := os.ReadFile(pathOrHex)
	if err != nil {
		if os.IsNotExist(err) {
			if pub, perr := ParsePublicKey([]byte(pathOrHex)); perr == nil {
				return pub, nil
			}
		}
		return nil, err
	}
	return ParsePublicKey(data)
}

// SessionCommitment builds the canonical head commitment for sess.
func SessionCommitment(sess Session) Commitment {
	return Commitment{
		Version:         Version,
		SessionID:       sess.Seal.SessionID,
		Head:            sess.Head,
		Count:           sess.Count,
		PrincipalID:     sess.Seal.PrincipalID,
		PrincipalSource: sess.Seal.PrincipalSource,
		Surface:         sess.Seal.Surface,
	}
}

// CanonicalBytes encodes the commitment with unambiguous length-prefixed
// framing so no field boundary shift can collide.
func (c Commitment) CanonicalBytes() []byte {
	ver := c.Version
	if ver == "" {
		ver = Version
	}
	h := &hasher{}
	h.str(ver + "/commitment")
	h.str(c.SessionID)
	h.str(strings.ToLower(strings.TrimSpace(c.Head)))
	h.num(c.Count)
	h.str(c.PrincipalID)
	h.str(c.PrincipalSource)
	h.str(c.Surface)
	return h.buf.Bytes()
}

// SignCommitment signs a session's canonical head commitment with priv.
func SignCommitment(priv ed25519.PrivateKey, c Commitment, now time.Time) (SignatureEnvelope, error) {
	if len(priv) != ed25519.PrivateKeySize {
		return SignatureEnvelope{}, fmt.Errorf("invalid Ed25519 private key length: %d", len(priv))
	}
	if c.SessionID == "" {
		return SignatureEnvelope{}, errors.New("sign commitment: session_id is empty")
	}
	if c.Head == "" {
		return SignatureEnvelope{}, errors.New("sign commitment: session has no head hash")
	}
	if c.Version == "" {
		c.Version = Version
	}
	c.Head = strings.ToLower(strings.TrimSpace(c.Head))
	if now.IsZero() {
		now = time.Now().UTC()
	}
	pub := priv.Public().(ed25519.PublicKey)
	sig := ed25519.Sign(priv, c.CanonicalBytes())
	return SignatureEnvelope{
		Version:    c.Version,
		Algorithm:  SignatureAlgorithm,
		KeyID:      PublicKeyID(pub),
		PublicKey:  PublicKeyHex(pub),
		Commitment: c,
		Signature:  hex.EncodeToString(sig),
		SignedAt:   now.UTC().Format(time.RFC3339),
	}, nil
}

// VerifyCommitment checks an Ed25519 detached signature over c.
func VerifyCommitment(pub ed25519.PublicKey, c Commitment, sig []byte) bool {
	if len(pub) != ed25519.PublicKeySize || len(sig) != ed25519.SignatureSize {
		return false
	}
	if c.SessionID == "" || c.Head == "" {
		return false
	}
	return ed25519.Verify(pub, c.CanonicalBytes(), sig)
}

// ParseSignature extracts a 64-byte Ed25519 signature from a JSON
// SignatureEnvelope, a 128-hex-char string, or 'uta ledger sign' text output.
func ParseSignature(data []byte) ([]byte, *SignatureEnvelope, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, nil, errors.New("empty signature")
	}
	if strings.HasPrefix(trimmed, "{") {
		var env SignatureEnvelope
		if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
			return nil, nil, fmt.Errorf("parse signature JSON: %w", err)
		}
		sig, err := decodeHexSignature(env.Signature)
		if err != nil {
			return nil, nil, err
		}
		return sig, &env, nil
	}
	for _, line := range strings.Split(trimmed, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "signature" {
			sig, err := decodeHexSignature(fields[1])
			if err != nil {
				return nil, nil, err
			}
			return sig, nil, nil
		}
	}
	sig, err := decodeHexSignature(trimmed)
	if err != nil {
		return nil, nil, err
	}
	return sig, nil, nil
}

func decodeHexSignature(s string) ([]byte, error) {
	s = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(s), "ed25519:"))
	raw, err := hex.DecodeString(s)
	if err != nil || len(raw) != ed25519.SignatureSize {
		return nil, errors.New("invalid Ed25519 signature: expected 128 hex characters or signature JSON")
	}
	return raw, nil
}

// LoadSignature reads a detached signature from a file path, falling back to
// inline hex when pathOrHex does not name an existing file.
func LoadSignature(pathOrHex string) ([]byte, *SignatureEnvelope, error) {
	data, err := os.ReadFile(pathOrHex)
	if err != nil {
		if os.IsNotExist(err) {
			if sig, env, perr := ParseSignature([]byte(pathOrHex)); perr == nil {
				return sig, env, nil
			}
		}
		return nil, nil, err
	}
	return ParseSignature(data)
}

// VerifyReportSignature checks a detached Ed25519 signature against the
// verified head and seal of rep, recording ProblemSignature on mismatch.
func VerifyReportSignature(rep Report, seal Seal, pub ed25519.PublicKey, sig []byte) Report {
	if len(pub) != ed25519.PublicKeySize {
		rep.Problems = append(rep.Problems, Problem{
			Code:   ProblemSignature,
			Detail: "invalid Ed25519 public key",
		})
		rep.Status = StatusBroken
		return rep
	}
	if rep.Head == "" {
		rep.Problems = append(rep.Problems, Problem{
			Code:   ProblemSignature,
			Detail: "cannot verify detached signature: this session is not chained",
		})
		rep.Status = StatusBroken
		return rep
	}
	c := Commitment{
		Version:         Version,
		SessionID:       seal.SessionID,
		Head:            rep.Head,
		Count:           int64(rep.Chained),
		PrincipalID:     seal.PrincipalID,
		PrincipalSource: seal.PrincipalSource,
		Surface:         seal.Surface,
	}
	keyID := PublicKeyID(pub)
	if !VerifyCommitment(pub, c, sig) {
		rep.Problems = append(rep.Problems, Problem{
			Code:   ProblemSignature,
			Detail: fmt.Sprintf("the detached Ed25519 signature does not match this session's commitment (key %s)", keyID),
		})
		rep.Status = StatusBroken
		return rep
	}
	rep.SignatureVerified = true
	rep.KeyID = keyID
	return rep
}
