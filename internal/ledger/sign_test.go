package ledger

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestKeyPair_EncodeParseRoundTrip(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair: %v", err)
	}
	if id := PublicKeyID(kp.Public); len(id) != 16 {
		t.Fatalf("PublicKeyID = %q, want 16 hex chars", id)
	}
	if PublicKeyID(nil) != "" {
		t.Fatal("PublicKeyID(nil) must be empty")
	}

	privPEM, err := EncodePrivateKey(kp.Private)
	if err != nil {
		t.Fatalf("EncodePrivateKey: %v", err)
	}
	pubPEM, err := EncodePublicKey(kp.Public)
	if err != nil {
		t.Fatalf("EncodePublicKey: %v", err)
	}

	parsedPriv, err := ParsePrivateKey(privPEM)
	if err != nil || !parsedPriv.Equal(kp.Private) {
		t.Fatalf("ParsePrivateKey(PEM): err=%v", err)
	}
	parsedPub, err := ParsePublicKey(pubPEM)
	if err != nil || !parsedPub.Equal(kp.Public) {
		t.Fatalf("ParsePublicKey(PEM): err=%v", err)
	}

	// Hex seed, full hex private key, raw PEM seed, and hex public key forms.
	seedHex := hex.EncodeToString(kp.Private.Seed())
	if k, err := ParsePrivateKey([]byte(seedHex)); err != nil || !k.Equal(kp.Private) {
		t.Fatalf("ParsePrivateKey(seed hex): err=%v", err)
	}
	fullHex := hex.EncodeToString(kp.Private)
	if k, err := ParsePrivateKey([]byte(fullHex)); err != nil || !k.Equal(kp.Private) {
		t.Fatalf("ParsePrivateKey(full hex): err=%v", err)
	}
	rawSeedPEM := pem.EncodeToMemory(&pem.Block{Type: "UTA SEED", Bytes: kp.Private.Seed()})
	if k, err := ParsePrivateKey(rawSeedPEM); err != nil || !k.Equal(kp.Private) {
		t.Fatalf("ParsePrivateKey(raw PEM): err=%v", err)
	}
	pubHex := PublicKeyHex(kp.Public)
	if p, err := ParsePublicKey([]byte("ed25519:" + pubHex)); err != nil || !p.Equal(kp.Public) {
		t.Fatalf("ParsePublicKey(ed25519:hex): err=%v", err)
	}
	rawPubPEM := pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: kp.Public})
	if p, err := ParsePublicKey(rawPubPEM); err != nil || !p.Equal(kp.Public) {
		t.Fatalf("ParsePublicKey(raw PEM): err=%v", err)
	}

	for _, bad := range [][]byte{nil, []byte("not-a-key"), []byte("abcd")} {
		if _, err := ParsePrivateKey(bad); err == nil {
			t.Errorf("ParsePrivateKey(%q) succeeded unexpectedly", bad)
		}
		if _, err := ParsePublicKey(bad); err == nil {
			t.Errorf("ParsePublicKey(%q) succeeded unexpectedly", bad)
		}
	}
}

func TestWriteKeyPair_PermissionsAndForce(t *testing.T) {
	dir := t.TempDir()
	privPath := filepath.Join(dir, DefaultPrivateKeyName)
	pubPath := filepath.Join(dir, DefaultPublicKeyName)

	kp1, err := WriteKeyPair(privPath, pubPath, false)
	if err != nil {
		t.Fatalf("WriteKeyPair: %v", err)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(privPath)
		if err != nil {
			t.Fatalf("stat private key: %v", err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Errorf("private key perm = %04o, want 0600", perm)
		}
	}

	if _, err := WriteKeyPair(privPath, pubPath, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected overwrite refusal without --force, got %v", err)
	}

	kp2, err := WriteKeyPair(privPath, pubPath, true)
	if err != nil {
		t.Fatalf("WriteKeyPair(force): %v", err)
	}
	if kp1.Public.Equal(kp2.Public) {
		t.Fatal("forced keygen did not replace key pair")
	}

	loadedPriv, err := LoadPrivateKey(privPath)
	if err != nil || !loadedPriv.Equal(kp2.Private) {
		t.Fatalf("LoadPrivateKey: %v", err)
	}
	loadedPub, err := LoadPublicKey(pubPath)
	if err != nil || !loadedPub.Equal(kp2.Public) {
		t.Fatalf("LoadPublicKey(file): %v", err)
	}
	inlinePub, err := LoadPublicKey(PublicKeyHex(kp2.Public))
	if err != nil || !inlinePub.Equal(kp2.Public) {
		t.Fatalf("LoadPublicKey(hex): %v", err)
	}
}

func TestSignAndVerifyCommitment_EveryFieldBound(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	other, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}

	sess, events := chain(4)
	c := SessionCommitment(sess)
	now := time.Unix(1_700_000_100, 0).UTC()
	env, err := SignCommitment(kp.Private, c, now)
	if err != nil {
		t.Fatalf("SignCommitment: %v", err)
	}

	sigBytes, parsedEnv, err := ParseSignature([]byte(mustJSON(t, env)))
	if err != nil || parsedEnv == nil || parsedEnv.KeyID != PublicKeyID(kp.Public) {
		t.Fatalf("ParseSignature(JSON): err=%v env=%+v", err, parsedEnv)
	}
	if !VerifyCommitment(kp.Public, c, sigBytes) {
		t.Fatal("valid signature failed VerifyCommitment")
	}
	if VerifyCommitment(other.Public, c, sigBytes) {
		t.Fatal("wrong public key accepted signature")
	}

	// ParseSignature also accepts raw hex and CLI key-value output.
	if raw, _, err := ParseSignature([]byte(env.Signature)); err != nil || !VerifyCommitment(kp.Public, c, raw) {
		t.Fatalf("ParseSignature(hex): %v", err)
	}
	cliText := fmt.Sprintf("session    %s\nsignature  %s\n", sess.Seal.SessionID, env.Signature)
	if raw, _, err := ParseSignature([]byte(cliText)); err != nil || !VerifyCommitment(kp.Public, c, raw) {
		t.Fatalf("ParseSignature(cli text): %v", err)
	}

	mutations := []func(*Commitment){
		func(m *Commitment) { m.Version = "uta-ledger-v2" },
		func(m *Commitment) { m.SessionID = "sess-2" },
		func(m *Commitment) { m.Head = strings.Repeat("b", 64) },
		func(m *Commitment) { m.Count++ },
		func(m *Commitment) { m.PrincipalID = "attacker@example.com" },
		func(m *Commitment) { m.PrincipalSource = "env" },
		func(m *Commitment) { m.Surface = "mcp" },
	}
	for i, mutate := range mutations {
		cp := c
		mutate(&cp)
		if VerifyCommitment(kp.Public, cp, sigBytes) {
			t.Errorf("mutation %d still verified", i)
		}
	}

	// Field-boundary collision check.
	a := Commitment{SessionID: "ab", Head: "cd", Count: 1}
	b := Commitment{SessionID: "a", Head: "bcd", Count: 1}
	if string(a.CanonicalBytes()) == string(b.CanonicalBytes()) {
		t.Error("commitment field boundaries are ambiguous")
	}

	// VerifyReportSignature catches a rebuilt chain even when internal hashes match.
	rep := Verify(sess, events, Options{})
	rep = VerifyReportSignature(rep, sess.Seal, kp.Public, sigBytes)
	if rep.Status != StatusVerified || !rep.SignatureVerified || rep.KeyID != PublicKeyID(kp.Public) {
		t.Fatalf("intact signed report = %+v", rep)
	}

	events[1].Payload = []byte(`{"line":"rewritten"}`)
	prev := events[0].Hash
	for i := 1; i < len(events); i++ {
		events[i].PrevHash = prev
		events[i].Hash = EventHash(prev, events[i].EventData)
		prev = events[i].Hash
	}
	sess.Head = prev
	rebuilt := Verify(sess, events, Options{})
	if rebuilt.Status != StatusVerified {
		t.Fatalf("rebuilt chain was not internally valid: %+v", rebuilt)
	}
	rebuilt = VerifyReportSignature(rebuilt, sess.Seal, kp.Public, sigBytes)
	if rebuilt.Status != StatusBroken || codes(rebuilt) != "signature@0" {
		t.Fatalf("rebuilt chain escaped signature check: %+v", rebuilt)
	}
}

func TestVerifyReportSignature_UnchainedAndInvalidKey(t *testing.T) {
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	unchained := Verify(Session{Seal: Seal{SessionID: "old"}}, nil, Options{})
	unchained = VerifyReportSignature(unchained, Seal{SessionID: "old"}, kp.Public, make([]byte, ed25519.SignatureSize))
	if unchained.Status != StatusBroken || codes(unchained) != "signature@0" {
		t.Fatalf("unchained report = %+v", unchained)
	}

	sess, events := chain(1)
	rep := VerifyReportSignature(Verify(sess, events, Options{}), sess.Seal, ed25519.PublicKey("short"), make([]byte, ed25519.SignatureSize))
	if rep.Status != StatusBroken || codes(rep) != "signature@0" {
		t.Fatalf("short pubkey report = %+v", rep)
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
