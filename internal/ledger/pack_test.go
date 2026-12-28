package ledger

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func governanceChain(secret string) (Session, []Event) {
	seal := Seal{
		SessionID:       "sess-gov-1",
		CreatedAtNano:   1_700_000_000_000_000_000,
		PrincipalID:     "sponsor@example.com",
		PrincipalSource: "env",
		Surface:         "cli",
	}
	kinds := []struct {
		kind    string
		payload string
	}{
		{"goal_received", `{"goal":"deploy service"}`},
		{"hitl_requested", `{"action":"run migration"}`},
		{"hitl_approved", `{"by":"sponsor@example.com"}`},
		{"capability_gate_denied", `{"tool":"net_raw"}`},
		{"sentinel_alert", `{"rule":"suspicious_flag"}`},
		{"gate_tampered", `{"file":"auth_test.go"}`},
		{"budget_warning", `{"pct":85}`},
		{"gate_passed", `{"cmd":"go test ./..."}`},
		{"judge_completed", `{"passed":true,"k":2,"n":3}`},
		{"subtask_stdout", fmt.Sprintf(`{"line":"cred=%s"}`, secret)},
	}
	prev := Genesis(seal)
	events := make([]Event, 0, len(kinds))
	for i, item := range kinds {
		pos := int64(i + 1)
		tsNano := seal.CreatedAtNano + pos*1_000_000
		d := EventData{
			SessionID: seal.SessionID,
			SubtaskID: "t1",
			Pos:       pos,
			Seq:       pos,
			TsNano:    tsNano,
			Kind:      item.kind,
			Payload:   []byte(item.payload),
		}
		h := EventHash(prev, d)
		events = append(events, Event{EventData: d, PrevHash: prev, Hash: h})
		prev = h
	}
	return Session{Seal: seal, Head: prev, Count: int64(len(events))}, events
}

func TestBuildPack_FrameworksRedactionAndControls(t *testing.T) {
	secret := strings.Join([]string{"AK", "IA", "IOSFODNN7EXAMPLE"}, "")
	sess, events := governanceChain(secret)
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Unix(1_700_001_000, 0).UTC()

	for _, fw := range []string{"eu-ai-act", "nist-ai-600-1", "nist-rmf", "soc2"} {
		pack, err := BuildPack(PackInput{
			Framework:   fw,
			Session:     sess,
			SessionGoal: "ship release with key " + secret,
			Events:      events,
			GeneratedAt: fixedTime,
			PrivateKey:  kp.Private,
		})
		if err != nil {
			t.Fatalf("BuildPack(%s): %v", fw, err)
		}
		if pack.Verification.Status != StatusVerified || pack.Verification.Unchecked != 1 {
			t.Fatalf("%s verification = %+v", fw, pack.Verification)
		}
		if !pack.Manifest.Signed || pack.Manifest.KeyID != PublicKeyID(kp.Public) {
			t.Fatalf("%s manifest signing = %+v", fw, pack.Manifest)
		}
		for name, content := range pack.Files {
			if strings.Contains(string(content), secret) {
				t.Fatalf("%s member %s leaked secret material", fw, name)
			}
		}
		if pack.Controls.Summary.Total != 5 || pack.Controls.Summary.Fail != 0 || pack.Controls.Summary.Pass != 5 {
			t.Fatalf("%s controls summary = %+v", fw, pack.Controls.Summary)
		}
		md := string(pack.Files[PackFileControlsMD])
		if !strings.Contains(md, "sponsor@example.com") || !strings.Contains(md, "Trajectory Seq Citations") {
			t.Errorf("%s controls.md missing expected citations:\n%s", fw, md)
		}
	}

	if _, err := NormalizeFramework("unknown-framework"); err == nil {
		t.Fatal("expected error on unknown framework")
	}
}

func TestWriteAndVerifyPack_DeterministicZipAndTamperDetection(t *testing.T) {
	sess, events := chain(4)
	kp, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	rogue, err := GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	fixedTime := time.Unix(1_700_002_000, 0).UTC()

	pack, err := BuildPack(PackInput{
		Framework:   FrameworkEUAIAct,
		Session:     sess,
		SessionGoal: "deterministic audit bundle",
		Events:      events,
		GeneratedAt: fixedTime,
		PrivateKey:  kp.Private,
	})
	if err != nil {
		t.Fatalf("BuildPack: %v", err)
	}

	tmp := t.TempDir()
	zipA := filepath.Join(tmp, "bundle-a.zip")
	zipB := filepath.Join(tmp, "bundle-b.zip")
	if err := WritePack(pack, zipA, fixedTime); err != nil {
		t.Fatalf("WritePack A: %v", err)
	}
	if err := WritePack(pack, zipB, fixedTime); err != nil {
		t.Fatalf("WritePack B: %v", err)
	}
	bytesA, _ := os.ReadFile(zipA)
	bytesB, _ := os.ReadFile(zipB)
	if !bytes.Equal(bytesA, bytesB) {
		t.Fatal("two identical pack builds produced different .zip bytes")
	}

	rep, err := VerifyPack(zipA, VerifyPackOptions{PublicKey: kp.Public})
	if err != nil || rep.Status != StatusVerified || !rep.SignatureVerified || rep.KeyID != PublicKeyID(kp.Public) {
		t.Fatalf("VerifyPack(zip): err=%v rep=%+v", err, rep)
	}

	// Directory pack round-trip + tamper matrix.
	dirPack := filepath.Join(tmp, "pack-dir")
	if err := WritePack(pack, dirPack, fixedTime); err != nil {
		t.Fatalf("WritePack(dir): %v", err)
	}
	rep, err = VerifyPack(dirPack, VerifyPackOptions{})
	if err != nil || rep.Status != StatusVerified || !rep.SignatureVerified {
		t.Fatalf("VerifyPack(dir): err=%v rep=%+v", err, rep)
	}

	// 1. Tamper with controls.md -> SHA-256 mismatch.
	tamperedDir := filepath.Join(tmp, "tampered-controls")
	if err := WritePack(pack, tamperedDir, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tamperedDir, PackFileControlsMD), []byte("# altered\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep, _ := VerifyPack(tamperedDir, VerifyPackOptions{}); rep.Status != StatusBroken || !containsProblem(rep.Problems, "SHA-256 mismatch") {
		t.Fatalf("expected SHA-256 mismatch, got %+v", rep)
	}

	// 2. Delete verification.json -> missing member.
	missingDir := filepath.Join(tmp, "missing-member")
	if err := WritePack(pack, missingDir, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(missingDir, PackFileVerification)); err != nil {
		t.Fatal(err)
	}
	if rep, _ := VerifyPack(missingDir, VerifyPackOptions{}); rep.Status != StatusBroken || !containsProblem(rep.Problems, "missing") {
		t.Fatalf("expected missing member failure, got %+v", rep)
	}

	// 3. Inject an unlisted file -> caught.
	extraDir := filepath.Join(tmp, "extra-file")
	if err := WritePack(pack, extraDir, fixedTime); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(extraDir, "injected.txt"), []byte("extra"), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep, _ := VerifyPack(extraDir, VerifyPackOptions{}); rep.Status != StatusBroken || !containsProblem(rep.Problems, "unlisted file") {
		t.Fatalf("expected unlisted file failure, got %+v", rep)
	}

	// 4. Rebuild manifest SHA-256 after editing controls.md without signing key -> manifest.sig fails.
	rehashedDir := filepath.Join(tmp, "rehashed-manifest")
	if err := WritePack(pack, rehashedDir, fixedTime); err != nil {
		t.Fatal(err)
	}
	newMD := []byte("# forged checklist\n")
	if err := os.WriteFile(filepath.Join(rehashedDir, PackFileControlsMD), newMD, 0o644); err != nil {
		t.Fatal(err)
	}
	forgedManifest := pack.Manifest
	forgedManifest.Files = append([]PackFileEntry(nil), pack.Manifest.Files...)
	for i := range forgedManifest.Files {
		if forgedManifest.Files[i].Path == PackFileControlsMD {
			forgedManifest.Files[i].SHA256 = sha256Hex(newMD)
			forgedManifest.Files[i].Size = int64(len(newMD))
		}
	}
	forgedManifestBytes, _ := json.MarshalIndent(forgedManifest, "", "  ")
	forgedManifestBytes = append(forgedManifestBytes, '\n')
	if err := os.WriteFile(filepath.Join(rehashedDir, PackFileManifest), forgedManifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	if rep, _ := VerifyPack(rehashedDir, VerifyPackOptions{}); rep.Status != StatusBroken || !containsProblem(rep.Problems, "Ed25519 verification failed") {
		t.Fatalf("expected Ed25519 signature failure on forged manifest, got %+v", rep)
	}

	// 5. Re-sign forged pack with rogue key -> caught when trusted --pub-key is supplied.
	roguePubPEM, _ := EncodePublicKey(rogue.Public)
	if err := os.WriteFile(filepath.Join(rehashedDir, PackFileSigningPub), roguePubPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range forgedManifest.Files {
		if forgedManifest.Files[i].Path == PackFileSigningPub {
			forgedManifest.Files[i].SHA256 = sha256Hex(roguePubPEM)
			forgedManifest.Files[i].Size = int64(len(roguePubPEM))
		}
	}
	forgedManifest.KeyID = PublicKeyID(rogue.Public)
	rogueManifestBytes, _ := marshalIndented(forgedManifest)
	if err := os.WriteFile(filepath.Join(rehashedDir, PackFileManifest), rogueManifestBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	rogueSig := ed25519.Sign(rogue.Private, packManifestSigningBytes(rogueManifestBytes))
	rogueSigLine := hex.EncodeToString(rogueSig) + "\n"
	if err := os.WriteFile(filepath.Join(rehashedDir, PackFileManifestSig), []byte(rogueSigLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if rep, _ := VerifyPack(rehashedDir, VerifyPackOptions{PublicKey: kp.Public}); rep.Status != StatusBroken {
		t.Fatalf("rogue key substitution escaped trusted PublicKey check: %+v", rep)
	}

	// 6. Tamper inside .zip archive directly -> caught.
	tamperedZip := filepath.Join(tmp, "tampered.zip")
	writeMutatedZip(t, zipA, tamperedZip, PackFileSessionJSON)
	if rep, _ := VerifyPack(tamperedZip, VerifyPackOptions{PublicKey: kp.Public}); rep.Status != StatusBroken {
		t.Fatalf("tampered zip passed VerifyPack: %+v", rep)
	}

	// 7. Unsigned pack verified with explicit PublicKey -> fails because manifest.sig is absent.
	unsignedPack, err := BuildPack(PackInput{
		Framework:   FrameworkSOC2,
		Session:     sess,
		Events:      events,
		GeneratedAt: fixedTime,
	})
	if err != nil {
		t.Fatal(err)
	}
	unsignedZip := filepath.Join(tmp, "unsigned.zip")
	if err := WritePack(unsignedPack, unsignedZip, fixedTime); err != nil {
		t.Fatal(err)
	}
	if rep, err := VerifyPack(unsignedZip, VerifyPackOptions{}); err != nil || rep.Status != StatusVerified || rep.Signed {
		t.Fatalf("unsigned pack without pubkey must verify hashes: err=%v rep=%+v", err, rep)
	}
	if rep, _ := VerifyPack(unsignedZip, VerifyPackOptions{PublicKey: kp.Public}); rep.Status != StatusBroken || !containsProblem(rep.Problems, "unsigned") {
		t.Fatalf("unsigned pack with required pubkey must fail: %+v", rep)
	}
}

func containsProblem(problems []string, sub string) bool {
	for _, p := range problems {
		if strings.Contains(p, sub) {
			return true
		}
	}
	return false
}

func writeMutatedZip(t *testing.T, srcZip, dstZip, targetMember string) {
	t.Helper()
	files, err := readZipBundle(srcZip)
	if err != nil {
		t.Fatal(err)
	}
	files[targetMember] = bytes.Replace(files[targetMember], []byte("step 1"), []byte("step Z"), 1)

	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, data := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dstZip, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}
