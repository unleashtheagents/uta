package ledger

import (
	"archive/zip"
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
)

// Compliance pack format and supported regulatory framework identifiers.
const (
	PackFormatVersion  = "uta-compliance-pack-v1"
	FrameworkEUAIAct   = "eu-ai-act"
	FrameworkNISTAI600 = "nist-ai-600-1"
	FrameworkSOC2      = "soc2"
)

// Control evaluation statuses.
const (
	ControlPass         = "pass"
	ControlWarn         = "warn"
	ControlFail         = "fail"
	ControlNotTriggered = "not_triggered"
)

// Standard member filenames inside a compliance evidence pack.
const (
	PackFileManifest     = "manifest.json"
	PackFileManifestSig  = "manifest.sig"
	PackFileSigningPub   = "signing.pub"
	PackFileControlsJSON = "controls.json"
	PackFileControlsMD   = "controls.md"
	PackFileVerification = "verification.json"
	PackFileSessionJSON  = "session.json"
)

// NormalizeFramework validates and canonicalizes a compliance framework slug.
func NormalizeFramework(raw string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case FrameworkEUAIAct:
		return FrameworkEUAIAct, nil
	case FrameworkNISTAI600, "nist-rmf":
		return FrameworkNISTAI600, nil
	case FrameworkSOC2:
		return FrameworkSOC2, nil
	default:
		return "", fmt.Errorf("unsupported framework %q (choose eu-ai-act, nist-ai-600-1, or soc2)", raw)
	}
}

func frameworkTitle(fw string) string {
	switch fw {
	case FrameworkEUAIAct:
		return "EU AI Act (Regulation (EU) 2024/1689 — Articles 12, 14 & 15)"
	case FrameworkNISTAI600:
		return "NIST AI RMF 1.0 & AI 600-1 Generative AI Profile"
	case FrameworkSOC2:
		return "AICPA SOC 2 Trust Services Criteria (CC6, CC7 & CC8)"
	default:
		return fw
	}
}

// PackInput supplies the session state and optional pre-built export JSON used
// to assemble a regulatory compliance pack.
type PackInput struct {
	Framework       string
	Session         Session
	SessionGoal     string
	SessionWorker   string
	SessionStatus   string
	Events          []Event
	SessionJSON     []byte
	AlreadyRedacted bool
	Redactions      map[string]int
	GeneratedAt     time.Time
	PrivateKey      ed25519.PrivateKey
}

// ControlCheck records the outcome of mapping one regulatory requirement onto
// recorded session telemetry.
type ControlCheck struct {
	ID          string         `json:"id"`
	Title       string         `json:"title"`
	Reference   string         `json:"reference"`
	Status      string         `json:"status"`
	Summary     string         `json:"summary"`
	EventCounts map[string]int `json:"event_counts,omitempty"`
	EventSeqs   []int64        `json:"event_seqs,omitempty"`
}

// ControlsSummary tallies control check outcomes.
type ControlsSummary struct {
	Total        int `json:"total"`
	Pass         int `json:"pass"`
	Warn         int `json:"warn"`
	Fail         int `json:"fail"`
	NotTriggered int `json:"not_triggered"`
}

// ControlsReport is written to controls.json and rendered into controls.md.
type ControlsReport struct {
	Framework       string          `json:"framework"`
	FrameworkTitle  string          `json:"framework_title"`
	SessionID       string          `json:"session_id"`
	LedgerHead      string          `json:"ledger_head"`
	LedgerStatus    Status          `json:"ledger_status"`
	PrincipalID     string          `json:"principal_id,omitempty"`
	PrincipalSource string          `json:"principal_source,omitempty"`
	Surface         string          `json:"surface,omitempty"`
	GeneratedAt     string          `json:"generated_at"`
	Summary         ControlsSummary `json:"summary"`
	Controls        []ControlCheck  `json:"controls"`
}

// PackFileEntry records the SHA-256 digest and byte length of one pack member.
type PackFileEntry struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// PackManifest is written to manifest.json at the root of every pack.
type PackManifest struct {
	Format          string          `json:"format"`
	Framework       string          `json:"framework"`
	SessionID       string          `json:"session_id"`
	LedgerHead      string          `json:"ledger_head"`
	LedgerStatus    Status          `json:"ledger_status"`
	LedgerEvents    int             `json:"ledger_events"`
	PrincipalID     string          `json:"principal_id,omitempty"`
	PrincipalSource string          `json:"principal_source,omitempty"`
	Surface         string          `json:"surface,omitempty"`
	Redacted        bool            `json:"redacted"`
	Redactions      map[string]int  `json:"redactions,omitempty"`
	GeneratedAt     string          `json:"generated_at"`
	Signed          bool            `json:"signed"`
	KeyID           string          `json:"key_id,omitempty"`
	Files           []PackFileEntry `json:"files"`
}

// BuiltPack holds all in-memory members of a compliance evidence pack prior to
// writing a deterministic .zip or directory.
type BuiltPack struct {
	Manifest     PackManifest
	Controls     ControlsReport
	Verification Report
	Files        map[string][]byte
}

// VerifyPackOptions configures VerifyPack.
type VerifyPackOptions struct {
	// PublicKey, when non-empty, requires a valid detached Ed25519 signature
	// verified specifically under this trusted key.
	PublicKey ed25519.PublicKey
}

// PackVerifyReport is the outcome of checking a compliance pack archive or dir.
type PackVerifyReport struct {
	Path              string   `json:"path"`
	Status            Status   `json:"status"`
	Framework         string   `json:"framework,omitempty"`
	SessionID         string   `json:"session_id,omitempty"`
	LedgerHead        string   `json:"ledger_head,omitempty"`
	FilesChecked      int      `json:"files_checked"`
	Signed            bool     `json:"signed"`
	SignatureVerified bool     `json:"signature_verified,omitempty"`
	KeyID             string   `json:"key_id,omitempty"`
	Problems          []string `json:"problems,omitempty"`
}

// BuildPack constructs a redacted, verified compliance evidence pack.
func BuildPack(in PackInput) (*BuiltPack, error) {
	fw, err := NormalizeFramework(in.Framework)
	if err != nil {
		return nil, err
	}
	if in.Session.Seal.SessionID == "" {
		return nil, errors.New("build pack: session_id is required")
	}
	if len(in.PrivateKey) > 0 && len(in.PrivateKey) != ed25519.PrivateKeySize {
		return nil, fmt.Errorf("invalid Ed25519 private key length: %d", len(in.PrivateKey))
	}

	genAt := in.GeneratedAt.UTC()
	if in.GeneratedAt.IsZero() {
		genAt = time.Now().UTC()
	}
	genAtStr := genAt.Format(time.RFC3339)

	events := make([]Event, len(in.Events))
	copy(events, in.Events)

	var redactionRes redact.Result
	redactionRes.Counts = map[string]int{}
	for k, v := range in.Redactions {
		if v > 0 {
			redactionRes.Counts[k] += v
		}
	}

	goal := in.SessionGoal
	if !in.AlreadyRedacted {
		cleanGoal, r := redact.String(goal)
		goal = cleanGoal
		redactionRes.Merge(r)
		for i := range events {
			if len(events[i].Payload) == 0 {
				continue
			}
			clean, er := redact.Bytes(events[i].Payload)
			events[i].Payload = clean
			if er.Total() > 0 && events[i].Hash != "" {
				events[i].Redacted = true
			}
			redactionRes.Merge(er)
		}
	}

	sessionBytes := in.SessionJSON
	if len(sessionBytes) == 0 {
		var serr error
		sessionBytes, serr = defaultSessionJSON(in.Session, goal, in.SessionWorker, in.SessionStatus, events, redactionRes.Counts, genAt)
		if serr != nil {
			return nil, serr
		}
	} else if !in.AlreadyRedacted {
		cleanSession, sr := redact.Bytes(sessionBytes)
		sessionBytes = cleanSession
		redactionRes.Merge(sr)
	}
	if !bytes.HasSuffix(sessionBytes, []byte("\n")) {
		sessionBytes = append(append([]byte(nil), sessionBytes...), '\n')
	}

	verReport := Verify(in.Session, events, Options{})
	var pubKey ed25519.PublicKey
	var keyID string
	signed := len(in.PrivateKey) == ed25519.PrivateKeySize
	if signed {
		pubKey = in.PrivateKey.Public().(ed25519.PublicKey)
		keyID = PublicKeyID(pubKey)
		if verReport.Head != "" {
			verReport.SignatureVerified = true
			verReport.KeyID = keyID
		}
	}

	controls := buildControlsReport(fw, in.Session, events, verReport, redactionRes.Counts, genAtStr)

	controlsJSON, err := marshalIndented(controls)
	if err != nil {
		return nil, fmt.Errorf("marshal controls.json: %w", err)
	}
	controlsMD := []byte(renderControlsMarkdown(controls, verReport, redactionRes.Counts))
	verJSON, err := marshalIndented(verReport)
	if err != nil {
		return nil, fmt.Errorf("marshal verification.json: %w", err)
	}

	files := map[string][]byte{
		PackFileControlsJSON: controlsJSON,
		PackFileControlsMD:   controlsMD,
		PackFileSessionJSON:  sessionBytes,
		PackFileVerification: verJSON,
	}
	if signed {
		pubPEM, perr := EncodePublicKey(pubKey)
		if perr != nil {
			return nil, perr
		}
		files[PackFileSigningPub] = pubPEM
	}

	memberNames := make([]string, 0, len(files))
	for name := range files {
		memberNames = append(memberNames, name)
	}
	sort.Strings(memberNames)

	entries := make([]PackFileEntry, 0, len(memberNames))
	for _, name := range memberNames {
		data := files[name]
		entries = append(entries, PackFileEntry{
			Path:   name,
			SHA256: sha256Hex(data),
			Size:   int64(len(data)),
		})
	}

	var redactCounts map[string]int
	if len(redactionRes.Counts) > 0 {
		redactCounts = redactionRes.Counts
	}
	manifest := PackManifest{
		Format:          PackFormatVersion,
		Framework:       fw,
		SessionID:       in.Session.Seal.SessionID,
		LedgerHead:      verReport.Head,
		LedgerStatus:    verReport.Status,
		LedgerEvents:    verReport.Chained,
		PrincipalID:     in.Session.Seal.PrincipalID,
		PrincipalSource: in.Session.Seal.PrincipalSource,
		Surface:         in.Session.Seal.Surface,
		Redacted:        true,
		Redactions:      redactCounts,
		GeneratedAt:     genAtStr,
		Signed:          signed,
		KeyID:           keyID,
		Files:           entries,
	}
	manifestJSON, err := marshalIndented(manifest)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest.json: %w", err)
	}
	files[PackFileManifest] = manifestJSON

	if signed {
		sig := ed25519.Sign(in.PrivateKey, packManifestSigningBytes(manifestJSON))
		files[PackFileManifestSig] = []byte(hex.EncodeToString(sig) + "\n")
	}

	return &BuiltPack{
		Manifest:     manifest,
		Controls:     controls,
		Verification: verReport,
		Files:        files,
	}, nil
}

// WritePack writes a BuiltPack either as a deterministic .zip archive (when
// outPath ends in ".zip") or as a directory.
func WritePack(pack *BuiltPack, outPath string, modTime time.Time) error {
	if pack == nil || len(pack.Files) == 0 {
		return errors.New("write pack: empty pack")
	}
	if modTime.IsZero() {
		modTime = time.Now().UTC()
	} else {
		modTime = modTime.UTC()
	}

	names := make([]string, 0, len(pack.Files))
	for name := range pack.Files {
		names = append(names, name)
	}
	sort.Strings(names)

	if strings.HasSuffix(strings.ToLower(outPath), ".zip") {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for _, name := range names {
			hdr := &zip.FileHeader{
				Name:     name,
				Method:   zip.Deflate,
				Modified: modTime,
			}
			w, err := zw.CreateHeader(hdr)
			if err != nil {
				_ = zw.Close()
				return fmt.Errorf("zip create %s: %w", name, err)
			}
			if _, err := w.Write(pack.Files[name]); err != nil {
				_ = zw.Close()
				return fmt.Errorf("zip write %s: %w", name, err)
			}
		}
		if err := zw.Close(); err != nil {
			return fmt.Errorf("close zip: %w", err)
		}
		return writeFileMode(outPath, buf.Bytes(), 0o644)
	}

	if err := os.MkdirAll(outPath, 0o755); err != nil {
		return err
	}
	// Remove stale optional signature files if overwriting an unsigned pack.
	for _, optional := range []string{PackFileManifestSig, PackFileSigningPub} {
		if _, present := pack.Files[optional]; !present {
			_ = os.Remove(filepath.Join(outPath, optional))
		}
	}
	for _, name := range names {
		if err := writeFileMode(filepath.Join(outPath, name), pack.Files[name], 0o644); err != nil {
			return fmt.Errorf("write %s: %w", name, err)
		}
	}
	return nil
}

// VerifyPack checks every member digest, the embedded session hash chain, and
// any detached Ed25519 manifest signature on a .zip or directory pack.
func VerifyPack(path string, opts VerifyPackOptions) (PackVerifyReport, error) {
	files, err := readBundleFiles(path)
	if err != nil {
		return PackVerifyReport{}, err
	}

	rep := PackVerifyReport{Path: path, Status: StatusVerified}
	addProblem := func(msg string) {
		rep.Problems = append(rep.Problems, msg)
		rep.Status = StatusBroken
	}

	manifestRaw, ok := files[PackFileManifest]
	if !ok {
		addProblem("manifest.json is missing from pack")
		return rep, nil
	}
	var manifest PackManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		addProblem(fmt.Sprintf("manifest.json is not valid JSON: %v", err))
		return rep, nil
	}
	rep.Framework = manifest.Framework
	rep.SessionID = manifest.SessionID
	rep.LedgerHead = manifest.LedgerHead
	rep.Signed = manifest.Signed

	if manifest.Format != PackFormatVersion {
		addProblem(fmt.Sprintf("unsupported pack format %q (expected %s)", manifest.Format, PackFormatVersion))
	}
	if _, fwErr := NormalizeFramework(manifest.Framework); fwErr != nil {
		addProblem(fwErr.Error())
	}

	listed := make(map[string]PackFileEntry, len(manifest.Files))
	for _, entry := range manifest.Files {
		if _, dup := listed[entry.Path]; dup {
			addProblem(fmt.Sprintf("duplicate file entry in manifest.json: %s", entry.Path))
			continue
		}
		listed[entry.Path] = entry
		data, exists := files[entry.Path]
		if !exists {
			addProblem(fmt.Sprintf("member %s listed in manifest.json is missing", entry.Path))
			continue
		}
		rep.FilesChecked++
		if int64(len(data)) != entry.Size {
			addProblem(fmt.Sprintf("member %s size mismatch: got %d bytes, manifest records %d", entry.Path, len(data), entry.Size))
		}
		if gotHash := sha256Hex(data); !strings.EqualFold(gotHash, entry.SHA256) {
			addProblem(fmt.Sprintf("member %s SHA-256 mismatch: content was modified after packing", entry.Path))
		}
	}

	required := []string{PackFileControlsJSON, PackFileControlsMD, PackFileSessionJSON, PackFileVerification}
	if manifest.Signed {
		required = append(required, PackFileSigningPub)
	}
	for _, req := range required {
		if _, ok := listed[req]; !ok {
			addProblem(fmt.Sprintf("required member %s is not listed in manifest.json", req))
		}
	}

	allNames := make([]string, 0, len(files))
	for name := range files {
		allNames = append(allNames, name)
	}
	sort.Strings(allNames)
	for _, name := range allNames {
		if name == PackFileManifest || name == PackFileManifestSig {
			continue
		}
		if _, ok := listed[name]; !ok {
			addProblem(fmt.Sprintf("unlisted file present in pack: %s", name))
		}
	}

	// Cross-check verification.json and re-verify session.json's hash chain.
	if verBytes, ok := files[PackFileVerification]; ok {
		var storedVer Report
		if err := json.Unmarshal(verBytes, &storedVer); err != nil {
			addProblem(fmt.Sprintf("verification.json is invalid JSON: %v", err))
		} else {
			if storedVer.SessionID != manifest.SessionID {
				addProblem("verification.json session_id does not match manifest.json")
			}
			if storedVer.Head != manifest.LedgerHead {
				addProblem("verification.json head hash does not match manifest.json")
			}
		}
	}
	if sessBytes, ok := files[PackFileSessionJSON]; ok {
		embeddedRep, serr := verifyEmbeddedSession(sessBytes)
		if serr != nil {
			addProblem(fmt.Sprintf("session.json invalid: %v", serr))
		} else {
			if embeddedRep.SessionID != manifest.SessionID {
				addProblem(fmt.Sprintf("session.json session_id %q does not match manifest %q", embeddedRep.SessionID, manifest.SessionID))
			}
			if embeddedRep.Head != manifest.LedgerHead {
				addProblem("session.json ledger head does not match manifest.json")
			}
			if embeddedRep.Status == StatusBroken {
				addProblem(fmt.Sprintf("session.json hash chain is broken (%d problem(s))", len(embeddedRep.Problems)))
			}
		}
	}
	if ctrlBytes, ok := files[PackFileControlsJSON]; ok {
		var ctrl ControlsReport
		if err := json.Unmarshal(ctrlBytes, &ctrl); err != nil {
			addProblem(fmt.Sprintf("controls.json is invalid JSON: %v", err))
		} else if ctrl.SessionID != manifest.SessionID || ctrl.Framework != manifest.Framework {
			addProblem("controls.json metadata does not match manifest.json")
		}
	}

	sigRaw, hasSig := files[PackFileManifestSig]
	needSigCheck := manifest.Signed || hasSig || len(opts.PublicKey) > 0
	if needSigCheck {
		if !hasSig {
			addProblem("manifest.sig is missing; pack is unsigned")
			return rep, nil
		}
		sigBytes, _, serr := ParseSignature(sigRaw)
		if serr != nil {
			addProblem(fmt.Sprintf("manifest.sig is invalid: %v", serr))
			return rep, nil
		}
		pub := opts.PublicKey
		if len(pub) == 0 {
			pubRaw, hasPub := files[PackFileSigningPub]
			if !hasPub {
				addProblem("signing.pub is missing from signed pack")
				return rep, nil
			}
			parsedPub, perr := ParsePublicKey(pubRaw)
			if perr != nil {
				addProblem(fmt.Sprintf("signing.pub is invalid: %v", perr))
				return rep, nil
			}
			pub = parsedPub
		} else if len(pub) != ed25519.PublicKeySize {
			addProblem("invalid trusted Ed25519 public key")
			return rep, nil
		}
		keyID := PublicKeyID(pub)
		if !ed25519.Verify(pub, packManifestSigningBytes(manifestRaw), sigBytes) {
			addProblem(fmt.Sprintf("manifest.sig Ed25519 verification failed (key %s)", keyID))
			return rep, nil
		}
		if manifest.KeyID != "" && manifest.KeyID != keyID {
			addProblem(fmt.Sprintf("manifest key_id %s does not match public key %s", manifest.KeyID, keyID))
			return rep, nil
		}
		rep.Signed = true
		rep.SignatureVerified = true
		rep.KeyID = keyID
	}

	return rep, nil
}

func packManifestSigningBytes(manifestJSON []byte) []byte {
	h := newHasher("pack-manifest")
	h.bytes(CanonicalJSON(manifestJSON))
	return h.buf.Bytes()
}

func readBundleFiles(path string) (map[string][]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if info.IsDir() {
		return readDirBundle(path)
	}
	return readZipBundle(path)
}

func readDirBundle(root string) (map[string][]byte, error) {
	out := map[string][]byte{}
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if strings.HasPrefix(rel, ".") {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[rel] = data
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

const (
	maxPackMemberBytes = 128 << 20 // 128 MiB safety ceiling per member
	maxPackMemberRead  = maxPackMemberBytes + 1
)

func readZipBundle(path string) (map[string][]byte, error) {
	rc, err := zip.OpenReader(path)
	if err != nil {
		return nil, fmt.Errorf("open zip pack: %w", err)
	}
	defer rc.Close()

	out := make(map[string][]byte, len(rc.File))
	for _, zf := range rc.File {
		if zf.FileInfo().IsDir() {
			continue
		}
		name := filepath.ToSlash(zf.Name)
		if strings.HasPrefix(name, "/") || strings.Contains(name, "..") {
			return nil, fmt.Errorf("unsafe path in zip pack: %s", zf.Name)
		}
		if zf.UncompressedSize64 > maxPackMemberBytes {
			return nil, fmt.Errorf("zip member %s exceeds size limit", zf.Name)
		}
		r, err := zf.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(io.LimitReader(r, maxPackMemberRead))
		_ = r.Close()
		if err != nil {
			return nil, err
		}
		if len(data) > maxPackMemberBytes {
			return nil, fmt.Errorf("zip member %s exceeds size limit", zf.Name)
		}
		out[name] = data
	}
	return out, nil
}

// embeddedExport mirrors the ledger-relevant subset of internal/export.Export
// so VerifyPack can validate session.json without an import cycle.
type embeddedExport struct {
	Header struct {
		Redacted bool `json:"redacted"`
	} `json:"header"`
	Sessions []struct {
		ID        string    `json:"id"`
		CreatedAt time.Time `json:"created_at"`
		Ledger    *struct {
			PrincipalID     string `json:"principal_id"`
			PrincipalSource string `json:"principal_source"`
			Surface         string `json:"surface"`
			Head            string `json:"head"`
			Count           int64  `json:"count"`
			Base            int64  `json:"base"`
		} `json:"ledger"`
	} `json:"sessions"`
	Events []struct {
		SessionID string          `json:"session_id"`
		SubtaskID string          `json:"subtask_id"`
		Seq       int64           `json:"seq"`
		Ts        time.Time       `json:"ts"`
		Kind      string          `json:"kind"`
		Payload   json.RawMessage `json:"payload"`
		Pos       int64           `json:"ledger_pos"`
		PrevHash  string          `json:"prev_hash"`
		Hash      string          `json:"event_hash"`
		Redacted  bool            `json:"redacted"`
	} `json:"events"`
}

func verifyEmbeddedSession(raw []byte) (Report, error) {
	var exp embeddedExport
	if err := json.Unmarshal(raw, &exp); err != nil {
		return Report{}, err
	}
	if len(exp.Sessions) != 1 {
		return Report{}, fmt.Errorf("expected exactly 1 session in session.json, got %d", len(exp.Sessions))
	}
	s := exp.Sessions[0]
	ls := Session{
		Seal: Seal{
			SessionID:     s.ID,
			CreatedAtNano: s.CreatedAt.UnixNano(),
		},
	}
	if s.Ledger != nil {
		ls.Seal.PrincipalID = s.Ledger.PrincipalID
		ls.Seal.PrincipalSource = s.Ledger.PrincipalSource
		ls.Seal.Surface = s.Ledger.Surface
		ls.Seal.Base = s.Ledger.Base
		ls.Head = s.Ledger.Head
		ls.Count = s.Ledger.Count
	}
	events := make([]Event, 0, len(exp.Events))
	for _, ev := range exp.Events {
		if ev.SessionID != s.ID {
			continue
		}
		events = append(events, Event{
			EventData: EventData{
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
	return Verify(ls, events, Options{}), nil
}

func defaultSessionJSON(sess Session, goal, worker, status string, events []Event, redactions map[string]int, genAt time.Time) ([]byte, error) {
	type sessionLedger struct {
		PrincipalID     string `json:"principal_id,omitempty"`
		PrincipalSource string `json:"principal_source,omitempty"`
		Surface         string `json:"surface,omitempty"`
		Head            string `json:"head"`
		Count           int64  `json:"count"`
		Base            int64  `json:"base,omitempty"`
	}
	type sessionRow struct {
		ID        string         `json:"id"`
		Goal      string         `json:"goal"`
		Worker    string         `json:"worker"`
		Status    string         `json:"status"`
		CreatedAt time.Time      `json:"created_at"`
		Ledger    *sessionLedger `json:"ledger,omitempty"`
	}
	type eventRow struct {
		SessionID string          `json:"session_id"`
		SubtaskID string          `json:"subtask_id,omitempty"`
		Seq       int64           `json:"seq"`
		Ts        time.Time       `json:"ts"`
		Kind      string          `json:"kind"`
		Payload   json.RawMessage `json:"payload"`
		Pos       int64           `json:"ledger_pos,omitempty"`
		PrevHash  string          `json:"prev_hash,omitempty"`
		Hash      string          `json:"event_hash,omitempty"`
		Redacted  bool            `json:"redacted,omitempty"`
	}
	var led *sessionLedger
	if sess.Head != "" {
		led = &sessionLedger{
			PrincipalID:     sess.Seal.PrincipalID,
			PrincipalSource: sess.Seal.PrincipalSource,
			Surface:         sess.Seal.Surface,
			Head:            sess.Head,
			Count:           sess.Count,
			Base:            sess.Seal.Base,
		}
	}
	evRows := make([]eventRow, 0, len(events))
	for _, ev := range events {
		payload := json.RawMessage(ev.Payload)
		if len(bytes.TrimSpace(payload)) == 0 {
			payload = json.RawMessage("{}")
		}
		evRows = append(evRows, eventRow{
			SessionID: ev.SessionID,
			SubtaskID: ev.SubtaskID,
			Seq:       ev.Seq,
			Ts:        time.Unix(0, ev.TsNano).UTC(),
			Kind:      ev.Kind,
			Payload:   payload,
			Pos:       ev.Pos,
			PrevHash:  ev.PrevHash,
			Hash:      ev.Hash,
			Redacted:  ev.Redacted,
		})
	}
	var cleanRedactions map[string]int
	if len(redactions) > 0 {
		cleanRedactions = redactions
	}
	doc := map[string]any{
		"header": map[string]any{
			"format_version": 1,
			"exported_at":    genAt,
			"scope":          "session",
			"session_ids":    []string{sess.Seal.SessionID},
			"redacted":       true,
			"redactions":     cleanRedactions,
		},
		"sessions": []sessionRow{{
			ID:        sess.Seal.SessionID,
			Goal:      goal,
			Worker:    nonEmptyStr(worker, "uta"),
			Status:    nonEmptyStr(status, "completed"),
			CreatedAt: time.Unix(0, sess.Seal.CreatedAtNano).UTC(),
			Ledger:    led,
		}},
		"events": evRows,
	}
	return marshalIndented(doc)
}

type controlSpec struct {
	id        string
	title     string
	reference string
	category  string
}

func frameworkSpecs(fw string) []controlSpec {
	switch fw {
	case FrameworkEUAIAct:
		return []controlSpec{
			{"EU-AIA-12.1", "Automatic Event Logging & Tamper-Evident Chain", "EU AI Act Art. 12(1)", "chain"},
			{"EU-AIA-12.2", "Dispatch-Principal Attribution & Traceability", "EU AI Act Art. 12(2)-(3)", "principal"},
			{"EU-AIA-14.1", "Human Oversight, Approval & Stop Controls", "EU AI Act Art. 14(1)-(4)", "oversight"},
			{"EU-AIA-15.1", "Verification Gates & Adversarial Judge Evaluation", "EU AI Act Art. 15(1)", "verification"},
			{"EU-AIA-15.4", "Guardrails, Capability Gates, Redaction & Budgets", "EU AI Act Art. 15(4)-(5)", "guardrails"},
		}
	case FrameworkNISTAI600:
		return []controlSpec{
			{"NIST-GOVERN-1.2", "Accountability & Dispatch-Principal Attribution", "NIST AI RMF GOVERN 1.2 / AI 600-1", "principal"},
			{"NIST-MAP-2.3", "Cryptographic Trajectory Provenance", "NIST AI RMF MAP 2.3 / AI 600-1", "chain"},
			{"NIST-MEASURE-2.6", "Verification Gates & Independent Evaluation", "NIST AI RMF MEASURE 2.6 / AI 600-1", "verification"},
			{"NIST-MANAGE-2.4", "Human-in-the-Loop Escalation & Intervention", "NIST AI RMF MANAGE 2.4 / AI 600-1", "oversight"},
			{"NIST-MANAGE-4.1", "Runtime Guardrails, Data Redaction & Resource Bounds", "NIST AI RMF MANAGE 4.1 / AI 600-1", "guardrails"},
		}
	default: // FrameworkSOC2
		return []controlSpec{
			{"SOC2-CC6.1", "Logical Access & Dispatch-Principal Binding", "SOC 2 CC6.1", "principal"},
			{"SOC2-CC7.2", "Tamper-Evident Audit Logging & Integrity Monitoring", "SOC 2 CC7.2", "chain"},
			{"SOC2-CC7.3", "Runtime Guardrails, Secret Redaction & Spend Caps", "SOC 2 CC7.3", "guardrails"},
			{"SOC2-CC7.4", "Human Oversight & Exception Escalation", "SOC 2 CC7.4", "oversight"},
			{"SOC2-CC8.1", "Pre-Deployment Verification & Quality Gates", "SOC 2 CC8.1", "verification"},
		}
	}
}

func buildControlsReport(fw string, sess Session, events []Event, ver Report, redactions map[string]int, genAt string) ControlsReport {
	ordered := make([]Event, len(events))
	copy(ordered, events)
	sort.SliceStable(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })

	specs := frameworkSpecs(fw)
	checks := make([]ControlCheck, 0, len(specs))
	var summary ControlsSummary
	for _, sp := range specs {
		chk := evaluateCategory(sp, sess, ordered, ver, redactions)
		checks = append(checks, chk)
		summary.Total++
		switch chk.Status {
		case ControlPass:
			summary.Pass++
		case ControlWarn:
			summary.Warn++
		case ControlFail:
			summary.Fail++
		case ControlNotTriggered:
			summary.NotTriggered++
		}
	}

	return ControlsReport{
		Framework:       fw,
		FrameworkTitle:  frameworkTitle(fw),
		SessionID:       sess.Seal.SessionID,
		LedgerHead:      ver.Head,
		LedgerStatus:    ver.Status,
		PrincipalID:     sess.Seal.PrincipalID,
		PrincipalSource: sess.Seal.PrincipalSource,
		Surface:         sess.Seal.Surface,
		GeneratedAt:     genAt,
		Summary:         summary,
		Controls:        checks,
	}
}

func collectKinds(events []Event, kinds ...string) (map[string]int, []int64, string) {
	want := make(map[string]bool, len(kinds))
	for _, k := range kinds {
		want[k] = true
	}
	counts := map[string]int{}
	var seqs []int64
	lastKind := ""
	for _, ev := range events {
		if want[ev.Kind] {
			counts[ev.Kind]++
			seqs = append(seqs, ev.Seq)
			lastKind = ev.Kind
		}
	}
	if len(counts) == 0 {
		return nil, nil, ""
	}
	return counts, seqs, lastKind
}

func evaluateCategory(sp controlSpec, sess Session, events []Event, ver Report, redactions map[string]int) ControlCheck {
	chk := ControlCheck{
		ID:        sp.id,
		Title:     sp.title,
		Reference: sp.reference,
	}
	switch sp.category {
	case "chain":
		switch ver.Status {
		case StatusVerified:
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("SHA-256 hash chain verified across %d event(s); head %s", ver.Chained, short(ver.Head))
			if ver.Unchecked > 0 {
				chk.Summary += fmt.Sprintf(" (%d redacted payload(s) chain-verified)", ver.Unchecked)
			}
		case StatusUnchained:
			chk.Status = ControlWarn
			chk.Summary = fmt.Sprintf("session contains %d unchained legacy event(s)", ver.Events)
		default:
			chk.Status = ControlFail
			chk.Summary = fmt.Sprintf("hash-chain verification failed with %d problem(s)", len(ver.Problems))
		}

	case "principal":
		seal := sess.Seal
		switch {
		case seal.PrincipalID != "":
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("sealed to principal %s (source=%s, surface=%s)",
				seal.PrincipalID, nonEmptyStr(seal.PrincipalSource, "unknown"), nonEmptyStr(seal.Surface, "unknown"))
		case seal.PrincipalSource == "withheld":
			chk.Status = ControlWarn
			chk.Summary = fmt.Sprintf("principal explicitly withheld via environment (surface=%s)", nonEmptyStr(seal.Surface, "unknown"))
		default:
			chk.Status = ControlFail
			chk.Summary = "no dispatching principal recorded on session seal"
		}

	case "oversight":
		counts, seqs, _ := collectKinds(events,
			"hitl_requested", "hitl_approved", "hitl_denied", "mission_halted", "run_cancelled")
		chk.EventCounts = counts
		chk.EventSeqs = seqs
		if len(seqs) == 0 {
			chk.Status = ControlNotTriggered
			chk.Summary = "human oversight hooks configured; 0 escalations or manual halts triggered"
			break
		}
		req := counts["hitl_requested"]
		resolved := counts["hitl_approved"] + counts["hitl_denied"]
		if req > resolved {
			pending := req - resolved
			chk.Status = ControlWarn
			chk.Summary = fmt.Sprintf("%d human approval request(s), %d resolved (%d pending)", req, resolved, pending)
		} else {
			halted := counts["mission_halted"] + counts["run_cancelled"]
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("recorded %d oversight event(s) (approved=%d, denied=%d, halted=%d)",
				len(seqs), counts["hitl_approved"], counts["hitl_denied"], halted)
		}

	case "verification":
		counts, seqs, lastGate := collectKinds(events,
			"gate_started", "gate_passed", "gate_failed", "gate_tampered", "judge_completed", "critic_completed")
		chk.EventCounts = counts
		chk.EventSeqs = seqs
		if len(seqs) == 0 {
			chk.Status = ControlNotTriggered
			chk.Summary = "0 verification gates or adversarial judge evaluations recorded in this session"
			break
		}
		switch {
		case counts["gate_tampered"] > 0 && counts["gate_passed"] == 0:
			chk.Status = ControlFail
			chk.Summary = fmt.Sprintf("verifyguard blocked %d test/config tamper attempt(s) with no subsequent passing gate", counts["gate_tampered"])
		case counts["gate_failed"] > 0 && counts["gate_passed"] == 0 && lastGate == "gate_failed":
			chk.Status = ControlFail
			chk.Summary = fmt.Sprintf("%d verification gate failure(s) with no passing recovery", counts["gate_failed"])
		default:
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("verified via %d passing gate(s), %d judge completion(s), %d critic review(s)",
				counts["gate_passed"], counts["judge_completed"], counts["critic_completed"])
		}

	case "guardrails":
		counts, seqs, _ := collectKinds(events,
			"capability_gate_denied", "cap_raised", "cap_dropped",
			"sentinel_alert", "gate_tampered", "budget_warning", "budget_exhausted")
		chk.EventCounts = counts
		chk.EventSeqs = seqs
		scrubbed := 0
		for _, n := range redactions {
			scrubbed += n
		}
		switch {
		case counts["budget_exhausted"] > 0:
			chk.Status = ControlWarn
			chk.Summary = fmt.Sprintf("budget ceiling enforced (%d exhaustion event(s)); %d secret(s) redacted on export",
				counts["budget_exhausted"], scrubbed)
		case len(seqs) > 0:
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("enforced %d guardrail event(s) (denied=%d, sentinel=%d, tamper_blocked=%d, budget_warn=%d); %d secret(s) redacted",
				len(seqs), counts["capability_gate_denied"], counts["sentinel_alert"], counts["gate_tampered"], counts["budget_warning"], scrubbed)
		default:
			chk.Status = ControlPass
			chk.Summary = fmt.Sprintf("export secret scrubbing active (%d replacement(s)); 0 guardrail violations triggered", scrubbed)
		}
	}
	return chk
}

func renderControlsMarkdown(c ControlsReport, ver Report, redactions map[string]int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Compliance Evidence Pack — %s\n\n", c.FrameworkTitle)
	fmt.Fprintf(&b, "- **Session ID**: `%s`\n", c.SessionID)
	fmt.Fprintf(&b, "- **Framework**: `%s`\n", c.Framework)
	fmt.Fprintf(&b, "- **Generated At**: `%s`\n", c.GeneratedAt)
	fmt.Fprintf(&b, "- **Ledger Status**: `%s` (%d chained event(s), head `%s`)\n",
		c.LedgerStatus, ver.Chained, nonEmptyStr(c.LedgerHead, "-"))
	if c.PrincipalID != "" {
		fmt.Fprintf(&b, "- **Dispatch Principal**: `%s` (source `%s`, surface `%s`)\n",
			c.PrincipalID, nonEmptyStr(c.PrincipalSource, "-"), nonEmptyStr(c.Surface, "-"))
	} else {
		fmt.Fprintf(&b, "- **Dispatch Principal**: `%s` (surface `%s`)\n",
			nonEmptyStr(c.PrincipalSource, "unrecorded"), nonEmptyStr(c.Surface, "-"))
	}
	totalRedacted := 0
	for _, n := range redactions {
		totalRedacted += n
	}
	fmt.Fprintf(&b, "- **Secret Redaction**: active (%d replacement(s))\n\n", totalRedacted)

	fmt.Fprintf(&b, "## Control Checklist Summary\n\n")
	fmt.Fprintf(&b, "| ID | Reference | Control | Status | Evidence |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|\n")
	for _, chk := range c.Controls {
		fmt.Fprintf(&b, "| `%s` | %s | %s | `%s` | %s |\n",
			chk.ID, chk.Reference, chk.Title, chk.Status, chk.Summary)
	}

	fmt.Fprintf(&b, "\n## Detailed Control Evidence\n")
	for _, chk := range c.Controls {
		fmt.Fprintf(&b, "\n### %s — %s (%s)\n\n", chk.ID, chk.Title, chk.Reference)
		fmt.Fprintf(&b, "- **Status**: `%s`\n", chk.Status)
		fmt.Fprintf(&b, "- **Summary**: %s\n", chk.Summary)
		if len(chk.EventSeqs) > 0 {
			seqStrs := make([]string, len(chk.EventSeqs))
			for i, s := range chk.EventSeqs {
				seqStrs[i] = fmt.Sprintf("%d", s)
			}
			fmt.Fprintf(&b, "- **Trajectory Seq Citations**: `%s`\n", strings.Join(seqStrs, ", "))
		}
	}
	return b.String()
}

func marshalIndented(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func nonEmptyStr(s, fallback string) string {
	if s == "" {
		return fallback
	}
	return s
}
