package engine

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
)

const (
	// TeleportFormatVersion is the schema version stored in manifest.json.
	TeleportFormatVersion = 1

	// TeleportMaxBundleBytes caps the total uncompressed payload size extracted
	// from a teleport .tar.gz bundle (50 MiB) to defend against archive bombs.
	TeleportMaxBundleBytes int64 = 50 * 1024 * 1024

	// teleportMaxGzipStreamBytes allows small tar header/block padding overhead
	// above TeleportMaxBundleBytes while still stopping header-only gzip bombs.
	teleportMaxGzipStreamBytes int64 = TeleportMaxBundleBytes + 1024*1024
)

// Sentinel errors returned by ImportTeleportBundle and ExportTeleportBundle.
var (
	ErrTeleportInvalidArchive   = errors.New("teleport: invalid archive")
	ErrTeleportPathTraversal    = errors.New("teleport: unsafe archive path")
	ErrTeleportOversize         = errors.New("teleport: archive exceeds 50 MiB limit")
	ErrTeleportChecksumMismatch = errors.New("teleport: checksum mismatch")
)

// TeleportExportRequest configures ExportTeleportBundle.
type TeleportExportRequest struct {
	StateDir  string
	RepoDir   string
	SessionID string
	OutPath   string
	Store     *store.Store
	Blobs     *store.Blobs
}

// TeleportImportRequest configures ImportTeleportBundle.
type TeleportImportRequest struct {
	BundlePath string
	StateDir   string
	RepoDir    string
	ApplyPatch bool
	Force      bool
	Store      *store.Store
}

// TeleportManifest is stored in manifest.json inside every teleport bundle and
// returned by ExportTeleportBundle / ImportTeleportBundle.
type TeleportManifest struct {
	Version      int               `json:"version"`
	SessionID    string            `json:"session_id"`
	Goal         string            `json:"goal"`
	BaseCommit   string            `json:"base_commit,omitempty"`
	LedgerHead   string            `json:"ledger_head,omitempty"`
	CreatedAt    string            `json:"created_at"`
	EventCount   int               `json:"event_count"`
	HasPatch     bool              `json:"has_patch"`
	Redacted     bool              `json:"redacted"`
	Redactions   map[string]int    `json:"redactions,omitempty"`
	SHA256       map[string]string `json:"sha256"`
	BundlePath   string            `json:"bundle_path,omitempty"`
	PatchApplied bool              `json:"patch_applied,omitempty"`
}

type teleportLedgerState struct {
	PrincipalID     string `json:"principal_id,omitempty"`
	PrincipalSource string `json:"principal_source,omitempty"`
	Surface         string `json:"surface,omitempty"`
	Head            string `json:"head,omitempty"`
	Count           int64  `json:"count,omitempty"`
	Base            int64  `json:"base,omitempty"`
}

type teleportSubtaskRow struct {
	ID                string     `json:"id"`
	SessionID         string     `json:"session_id"`
	Ord               int        `json:"ord"`
	SpecID            string     `json:"spec_id,omitempty"`
	Title             string     `json:"title"`
	Worker            string     `json:"worker"`
	ProviderSessionID string     `json:"provider_session_id,omitempty"`
	Status            string     `json:"status"`
	StartedAt         *time.Time `json:"started_at,omitempty"`
	CompletedAt       *time.Time `json:"completed_at,omitempty"`
	ResultText        string     `json:"result_text,omitempty"`
	Error             string     `json:"error,omitempty"`
	ErrorKind         string     `json:"error_kind,omitempty"`
	MetaJSON          string     `json:"meta_json,omitempty"`
}

type teleportSessionPayload struct {
	ID           string               `json:"id"`
	Goal         string               `json:"goal"`
	Worker       string               `json:"worker"`
	Planner      string               `json:"planner,omitempty"`
	Status       string               `json:"status"`
	CreatedAt    time.Time            `json:"created_at"`
	CompletedAt  *time.Time           `json:"completed_at,omitempty"`
	WorkflowPath string               `json:"workflow_path,omitempty"`
	MetaJSON     string               `json:"meta_json,omitempty"`
	ModeName     string               `json:"mode_name,omitempty"`
	Surface      string               `json:"surface,omitempty"`
	FinalAnswer  string               `json:"final_answer,omitempty"`
	Ledger       *teleportLedgerState `json:"ledger,omitempty"`
	Subtasks     []teleportSubtaskRow `json:"subtasks,omitempty"`
}

type teleportEventLine struct {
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

// ExportTeleportBundle packs a secret-redacted, SHA-256-checksummed `.tar.gz`
// bundle containing manifest.json, session.json, trajectory.jsonl, and
// changes.patch for seamless local<->remote session handoff.
func ExportTeleportBundle(ctx context.Context, req TeleportExportRequest) (*TeleportManifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(req.SessionID) == "" {
		return nil, errors.New("teleport export: session_id is required")
	}

	st := req.Store
	var openedStore bool
	if st == nil {
		if strings.TrimSpace(req.StateDir) == "" {
			return nil, errors.New("teleport export: Store or StateDir is required")
		}
		var err error
		st, err = store.Open(paths.DB(req.StateDir))
		if err != nil {
			return nil, fmt.Errorf("teleport export: open store: %w", err)
		}
		openedStore = true
		defer st.Close()
	}
	_ = openedStore

	sessionID, err := st.ResolveSessionID(req.SessionID)
	if err != nil {
		return nil, fmt.Errorf("teleport export: resolve session: %w", err)
	}
	sess, err := st.GetSession(sessionID)
	if err != nil {
		return nil, fmt.Errorf("teleport export: read session %s: %w", sessionID, err)
	}

	var ledState *teleportLedgerState
	led, ledErr := st.LedgerSession(sessionID)
	if ledErr == nil && (led.Head != "" || led.PrincipalID != "" || led.Surface != "") {
		ledState = &teleportLedgerState{
			PrincipalID:     led.PrincipalID,
			PrincipalSource: led.PrincipalSource,
			Surface:         led.Surface,
			Head:            led.Head,
			Count:           led.Count,
			Base:            led.Base,
		}
	} else if ledErr != nil && !errors.Is(ledErr, sql.ErrNoRows) {
		return nil, fmt.Errorf("teleport export: read ledger state: %w", ledErr)
	}

	subtasks, err := st.SubtaskListBySession(sessionID, 0, 0)
	if err != nil {
		return nil, fmt.Errorf("teleport export: list subtasks: %w", err)
	}
	events, err := st.LedgerEvents(sessionID)
	if err != nil {
		return nil, fmt.Errorf("teleport export: list events: %w", err)
	}

	totalRedactions := redact.Result{Counts: map[string]int{}}
	scrubStr := func(s string) string {
		clean, res := redact.String(s)
		totalRedactions.Merge(res)
		return clean
	}

	// Optional final answer text from blobs (secret-scrubbed).
	var finalAnswer string
	if sess.FinalAnswerRef != "" {
		if req.Blobs != nil {
			var buf bytes.Buffer
			if err := req.Blobs.Get(sess.FinalAnswerRef, &buf); err == nil {
				finalAnswer = scrubStr(buf.String())
			}
		} else if data, err := os.ReadFile(sess.FinalAnswerRef); err == nil {
			finalAnswer = scrubStr(string(data))
		}
	}

	redactedGoal := scrubStr(sess.Goal)
	sessPayload := teleportSessionPayload{
		ID:           sess.ID,
		Goal:         redactedGoal,
		Worker:       sess.Worker,
		Planner:      sess.Planner,
		Status:       sess.Status,
		CreatedAt:    sess.CreatedAt.UTC(),
		CompletedAt:  sess.CompletedAt,
		WorkflowPath: sess.WorkflowPath,
		MetaJSON:     scrubStr(sess.MetaJSON),
		ModeName:     sess.ModeName,
		Surface:      sess.Surface,
		FinalAnswer:  finalAnswer,
		Ledger:       ledState,
		Subtasks:     make([]teleportSubtaskRow, 0, len(subtasks)),
	}
	for _, sub := range subtasks {
		sessPayload.Subtasks = append(sessPayload.Subtasks, teleportSubtaskRow{
			ID:                sub.ID,
			SessionID:         sub.SessionID,
			Ord:               sub.Ord,
			SpecID:            sub.SpecID,
			Title:             scrubStr(sub.Title),
			Worker:            sub.Worker,
			ProviderSessionID: sub.ProviderSessionID,
			Status:            sub.Status,
			StartedAt:         sub.StartedAt,
			CompletedAt:       sub.CompletedAt,
			ResultText:        scrubStr(sub.ResultText),
			Error:             scrubStr(sub.Error),
			ErrorKind:         sub.ErrorKind,
			MetaJSON:          scrubStr(sub.MetaJSON),
		})
	}

	sessionBytes, err := json.MarshalIndent(sessPayload, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("teleport export: marshal session.json: %w", err)
	}
	sessionBytes = append(sessionBytes, '\n')

	// Build secret-scrubbed trajectory.jsonl.
	var trajBuf bytes.Buffer
	for _, ev := range events {
		rawPayload := ev.Payload
		if len(bytes.TrimSpace(rawPayload)) == 0 {
			rawPayload = json.RawMessage("{}")
		}
		scrubbedPayload, res := redact.Bytes(rawPayload)
		totalRedactions.Merge(res)
		if !json.Valid(scrubbedPayload) {
			wrapped, _ := json.Marshal(map[string]string{"redacted_raw": string(scrubbedPayload)})
			scrubbedPayload = wrapped
		}
		line := teleportEventLine{
			SessionID: ev.SessionID,
			SubtaskID: ev.SubtaskID,
			Seq:       ev.Seq,
			Ts:        ev.Ts.UTC(),
			Kind:      ev.Kind,
			Payload:   json.RawMessage(scrubbedPayload),
			Pos:       ev.Pos,
			PrevHash:  ev.PrevHash,
			Hash:      ev.Hash,
			Redacted:  res.Total() > 0,
		}
		encoded, err := json.Marshal(line)
		if err != nil {
			return nil, fmt.Errorf("teleport export: marshal event seq=%d: %w", ev.Seq, err)
		}
		trajBuf.Write(encoded)
		trajBuf.WriteByte('\n')
	}
	trajBytes := trajBuf.Bytes()

	// Capture base commit and git diff vs HEAD if RepoDir is a git worktree.
	baseCommit, patchBytes, err := captureTeleportGitState(ctx, req.RepoDir)
	if err != nil {
		return nil, fmt.Errorf("teleport export: git state: %w", err)
	}

	now := time.Now().UTC()
	var redactionCounts map[string]int
	if totalRedactions.Total() > 0 {
		redactionCounts = totalRedactions.Counts
	}
	manifest := &TeleportManifest{
		Version:    TeleportFormatVersion,
		SessionID:  sess.ID,
		Goal:       redactedGoal,
		BaseCommit: baseCommit,
		LedgerHead: led.Head,
		CreatedAt:  now.Format(time.RFC3339),
		EventCount: len(events),
		HasPatch:   len(patchBytes) > 0,
		Redacted:   true,
		Redactions: redactionCounts,
		SHA256: map[string]string{
			"session.json":     teleportSHA256Hex(sessionBytes),
			"trajectory.jsonl": teleportSHA256Hex(trajBytes),
			"changes.patch":    teleportSHA256Hex(patchBytes),
		},
	}

	manifestBytes, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("teleport export: marshal manifest.json: %w", err)
	}
	manifestBytes = append(manifestBytes, '\n')

	outPath := strings.TrimSpace(req.OutPath)
	if outPath == "" {
		short := sess.ID
		if len(short) > 8 {
			short = short[:8]
		}
		baseDir := req.StateDir
		if baseDir == "" {
			baseDir = "."
		}
		outPath = filepath.Join(baseDir, fmt.Sprintf("teleport-%s.tar.gz", short))
	}

	members := []teleportArchiveMember{
		{Name: "manifest.json", Data: manifestBytes},
		{Name: "session.json", Data: sessionBytes},
		{Name: "trajectory.jsonl", Data: trajBytes},
		{Name: "changes.patch", Data: patchBytes},
	}
	if err := writeTeleportTarGz(outPath, members, now); err != nil {
		return nil, fmt.Errorf("teleport export: write bundle: %w", err)
	}

	manifest.BundlePath = outPath
	return manifest, nil
}

// ImportTeleportBundle validates a `.tar.gz` teleport bundle against path
// traversal, symlink/non-regular entries, archive bombs (> 50 MiB), and
// SHA-256 checksum mismatches; restores session metadata, subtasks, and
// trajectory events into the store; and optionally applies changes.patch via
// `git apply --check` + `git apply`.
func ImportTeleportBundle(ctx context.Context, req TeleportImportRequest) (*TeleportManifest, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	bundlePath := strings.TrimSpace(req.BundlePath)
	if bundlePath == "" {
		return nil, errors.New("teleport import: bundle_path is required")
	}

	files, err := readAndValidateTeleportTarGz(bundlePath)
	if err != nil {
		return nil, err
	}

	manifestRaw, ok := files["manifest.json"]
	if !ok {
		return nil, fmt.Errorf("%w: missing manifest.json", ErrTeleportInvalidArchive)
	}
	var manifest TeleportManifest
	if err := json.Unmarshal(manifestRaw, &manifest); err != nil {
		return nil, fmt.Errorf("%w: parse manifest.json: %v", ErrTeleportInvalidArchive, err)
	}
	if manifest.Version != TeleportFormatVersion {
		return nil, fmt.Errorf("%w: unsupported teleport bundle version %d (expected %d)",
			ErrTeleportInvalidArchive, manifest.Version, TeleportFormatVersion)
	}
	if strings.TrimSpace(manifest.SessionID) == "" {
		return nil, fmt.Errorf("%w: manifest.json missing session_id", ErrTeleportInvalidArchive)
	}
	if len(manifest.SHA256) == 0 {
		return nil, fmt.Errorf("%w: manifest.json missing sha256 checksums", ErrTeleportInvalidArchive)
	}
	for _, required := range []string{"session.json", "trajectory.jsonl"} {
		if _, listed := manifest.SHA256[required]; !listed {
			return nil, fmt.Errorf("%w: manifest.json missing sha256 entry for %s", ErrTeleportChecksumMismatch, required)
		}
	}

	// Verify every checksum in manifest.json and reject any unlisted file.
	names := make([]string, 0, len(manifest.SHA256))
	for name := range manifest.SHA256 {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if err := validateTeleportTarPath(name); err != nil {
			return nil, err
		}
		data, exists := files[name]
		if !exists {
			return nil, fmt.Errorf("%w: manifest references missing member %q", ErrTeleportChecksumMismatch, name)
		}
		want := strings.ToLower(strings.TrimSpace(manifest.SHA256[name]))
		got := teleportSHA256Hex(data)
		if len(want) != 64 || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			return nil, fmt.Errorf("%w: %s (got %s, want %s)", ErrTeleportChecksumMismatch, name, got, want)
		}
	}
	for name := range files {
		if name == "manifest.json" {
			continue
		}
		if _, listed := manifest.SHA256[name]; !listed {
			return nil, fmt.Errorf("%w: unexpected archive member %q not listed in manifest.json", ErrTeleportInvalidArchive, name)
		}
	}

	var sessPayload teleportSessionPayload
	if err := json.Unmarshal(files["session.json"], &sessPayload); err != nil {
		return nil, fmt.Errorf("%w: parse session.json: %v", ErrTeleportInvalidArchive, err)
	}
	if sessPayload.ID != manifest.SessionID {
		return nil, fmt.Errorf("%w: session.json id %q does not match manifest session_id %q",
			ErrTeleportInvalidArchive, sessPayload.ID, manifest.SessionID)
	}

	events, err := parseTeleportTrajectory(files["trajectory.jsonl"], manifest.SessionID)
	if err != nil {
		return nil, err
	}

	st := req.Store
	if st == nil {
		if strings.TrimSpace(req.StateDir) == "" {
			return nil, errors.New("teleport import: Store or StateDir is required")
		}
		st, err = store.Open(paths.DB(req.StateDir))
		if err != nil {
			return nil, fmt.Errorf("teleport import: open store: %w", err)
		}
		defer st.Close()
	}

	// Pre-validate patch before mutating the store if ApplyPatch is requested so
	// a bad patch never leaves half-applied state.
	patchBytes := files["changes.patch"]
	if req.ApplyPatch && len(patchBytes) > 0 {
		if strings.TrimSpace(req.RepoDir) == "" {
			return nil, errors.New("teleport import: RepoDir is required when ApplyPatch is true")
		}
		if err := gitApplyPatchCheck(ctx, req.RepoDir, patchBytes); err != nil {
			return nil, fmt.Errorf("teleport import: patch check failed: %w", err)
		}
	}

	// Persist session, subtasks, and trajectory events in one transaction.
	if err := restoreTeleportSession(st, req.StateDir, sessPayload, events, manifest.Redacted, req.Force); err != nil {
		return nil, err
	}

	if req.ApplyPatch && len(patchBytes) > 0 {
		if err := gitApplyPatch(ctx, req.RepoDir, patchBytes); err != nil {
			return nil, fmt.Errorf("teleport import: apply patch: %w", err)
		}
		manifest.PatchApplied = true
	}

	manifest.EventCount = len(events)
	manifest.BundlePath = bundlePath
	return &manifest, nil
}

type teleportArchiveMember struct {
	Name string
	Data []byte
}

func writeTeleportTarGz(outPath string, members []teleportArchiveMember, modTime time.Time) error {
	dir := filepath.Dir(outPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	tmp, err := os.CreateTemp(dir, ".teleport-*.tar.gz.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}

	gzw := gzip.NewWriter(tmp)
	gzw.ModTime = modTime
	tw := tar.NewWriter(gzw)

	for _, m := range members {
		hdr := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     m.Name,
			Size:     int64(len(m.Data)),
			Mode:     0o600,
			ModTime:  modTime,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			cleanup()
			return err
		}
		if _, err := tw.Write(m.Data); err != nil {
			cleanup()
			return err
		}
	}
	if err := tw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := gzw.Close(); err != nil {
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, outPath); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// limitedCountReader caps total uncompressed bytes read from a gzip stream and
// returns ErrTeleportOversize the instant the cap is exceeded.
type limitedCountReader struct {
	r     io.Reader
	limit int64
	read  int64
}

func (l *limitedCountReader) Read(p []byte) (int, error) {
	rem := l.limit - l.read
	if rem <= 0 {
		var probe [1]byte
		n, err := l.r.Read(probe[:])
		if n > 0 {
			return 0, ErrTeleportOversize
		}
		if err != nil {
			return 0, err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > rem {
		p = p[:rem]
	}
	n, err := l.r.Read(p)
	l.read += int64(n)
	return n, err
}

func readAndValidateTeleportTarGz(bundlePath string) (map[string][]byte, error) {
	f, err := os.Open(bundlePath)
	if err != nil {
		return nil, fmt.Errorf("teleport import: open bundle: %w", err)
	}
	defer f.Close()

	gzr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("%w: open gzip stream: %v", ErrTeleportInvalidArchive, err)
	}
	defer gzr.Close()

	lcr := &limitedCountReader{r: gzr, limit: teleportMaxGzipStreamBytes}
	tr := tar.NewReader(lcr)

	files := make(map[string][]byte)
	var totalPayload int64

	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if errors.Is(err, ErrTeleportOversize) {
			return nil, ErrTeleportOversize
		}
		if err != nil {
			return nil, fmt.Errorf("%w: read tar header: %v", ErrTeleportInvalidArchive, err)
		}

		// Reject symlinks, hardlinks, directories, devices, FIFOs, etc.
		switch hdr.Typeflag {
		case tar.TypeReg, tar.TypeRegA:
			// ok
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("%w: symlink/hardlink entry %q is forbidden", ErrTeleportPathTraversal, hdr.Name)
		default:
			return nil, fmt.Errorf("%w: unsupported non-regular tar entry %q (type %d)", ErrTeleportInvalidArchive, hdr.Name, hdr.Typeflag)
		}

		if err := validateTeleportTarPath(hdr.Name); err != nil {
			return nil, err
		}
		if _, dup := files[hdr.Name]; dup {
			return nil, fmt.Errorf("%w: duplicate archive entry %q", ErrTeleportInvalidArchive, hdr.Name)
		}

		if hdr.Size < 0 || hdr.Size > TeleportMaxBundleBytes || totalPayload+hdr.Size > TeleportMaxBundleBytes {
			return nil, fmt.Errorf("%w: entry %q pushes uncompressed size past %d bytes", ErrTeleportOversize, hdr.Name, TeleportMaxBundleBytes)
		}

		remaining := TeleportMaxBundleBytes - totalPayload
		data, err := io.ReadAll(io.LimitReader(tr, remaining+1))
		if errors.Is(err, ErrTeleportOversize) {
			return nil, ErrTeleportOversize
		}
		if err != nil {
			return nil, fmt.Errorf("%w: read %q: %v", ErrTeleportInvalidArchive, hdr.Name, err)
		}
		if int64(len(data)) > remaining {
			return nil, fmt.Errorf("%w: uncompressed bundle exceeds %d bytes", ErrTeleportOversize, TeleportMaxBundleBytes)
		}
		totalPayload += int64(len(data))
		files[hdr.Name] = data
	}

	return files, nil
}

// validateTeleportTarPath rejects absolute paths, parent-directory traversal
// (`..`), backslashes, Windows drive letters, null bytes, and uncleaned paths.
func validateTeleportTarPath(name string) error {
	if name == "" {
		return fmt.Errorf("%w: empty entry name", ErrTeleportPathTraversal)
	}
	if strings.ContainsRune(name, '\x00') {
		return fmt.Errorf("%w: null byte in entry %q", ErrTeleportPathTraversal, name)
	}
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("%w: backslash not permitted in entry %q", ErrTeleportPathTraversal, name)
	}
	if strings.HasPrefix(name, "/") {
		return fmt.Errorf("%w: absolute path %q is forbidden", ErrTeleportPathTraversal, name)
	}
	if len(name) >= 2 && name[1] == ':' && ((name[0] >= 'a' && name[0] <= 'z') || (name[0] >= 'A' && name[0] <= 'Z')) {
		return fmt.Errorf("%w: drive-qualified path %q is forbidden", ErrTeleportPathTraversal, name)
	}
	for _, seg := range strings.Split(name, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return fmt.Errorf("%w: unsafe path segment %q in %q", ErrTeleportPathTraversal, seg, name)
		}
	}
	if path.Clean(name) != name {
		return fmt.Errorf("%w: non-canonical path %q", ErrTeleportPathTraversal, name)
	}
	return nil
}

func parseTeleportTrajectory(raw []byte, expectedSessionID string) ([]teleportEventLine, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	var events []teleportEventLine
	reader := bufio.NewReader(bytes.NewReader(raw))
	lineNum := 0
	for {
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("%w: read trajectory.jsonl: %v", ErrTeleportInvalidArchive, err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineNum++
			var ev teleportEventLine
			if uerr := json.Unmarshal(trimmed, &ev); uerr != nil {
				return nil, fmt.Errorf("%w: parse trajectory.jsonl line %d: %v", ErrTeleportInvalidArchive, lineNum, uerr)
			}
			if ev.SessionID != "" && ev.SessionID != expectedSessionID {
				return nil, fmt.Errorf("%w: trajectory.jsonl line %d session_id %q does not match %q",
					ErrTeleportInvalidArchive, lineNum, ev.SessionID, expectedSessionID)
			}
			if ev.SessionID == "" {
				ev.SessionID = expectedSessionID
			}
			events = append(events, ev)
		}
		if errors.Is(err, io.EOF) {
			break
		}
	}
	return events, nil
}

func restoreTeleportSession(st *store.Store, stateDir string, sess teleportSessionPayload, events []teleportEventLine, redacted bool, force bool) error {
	_, err := st.GetSession(sess.ID)
	switch {
	case err == nil:
		if !force {
			return fmt.Errorf("teleport import: session %s already exists (pass --force to replace)", sess.ID)
		}
	case errors.Is(err, sql.ErrNoRows):
		// clean insert
	default:
		return fmt.Errorf("teleport import: probe session %s: %w", sess.ID, err)
	}

	var finalAnswerRef string
	if sess.FinalAnswer != "" && strings.TrimSpace(stateDir) != "" {
		if blobsDir, berr := paths.Blobs(stateDir); berr == nil {
			blobs := store.NewBlobs(blobsDir)
			if ref, perr := blobs.Put([]byte(sess.FinalAnswer), "txt"); perr == nil {
				finalAnswerRef = ref
			}
		}
	}

	tx, err := st.DB.Begin()
	if err != nil {
		return fmt.Errorf("teleport import: begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	if force {
		if _, err := tx.Exec(`DELETE FROM sessions WHERE id = ?`, sess.ID); err != nil {
			return fmt.Errorf("teleport import: replace existing session %s: %w", sess.ID, err)
		}
	}

	led := teleportLedgerState{}
	origin := "import"
	if redacted {
		origin = "import-redacted"
	}
	if sess.Ledger != nil {
		led = *sess.Ledger
	} else {
		led.Surface = sess.Surface
	}
	if led.Count == 0 && len(events) > 0 {
		led.Count = int64(len(events))
	}

	metaJSON := sess.MetaJSON
	if strings.TrimSpace(metaJSON) == "" {
		metaJSON = "{}"
	}
	var completedNs any
	if sess.CompletedAt != nil {
		completedNs = sess.CompletedAt.UnixNano()
	}

	_, err = tx.Exec(
		`INSERT INTO sessions (id, goal, worker, planner, status, created_at, completed_at, final_answer_ref, workflow_path, meta_json, mode_name,
		                       principal_id, principal_source, surface, ledger_head, ledger_count, ledger_base, ledger_origin)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.ID, sess.Goal, sess.Worker, teleportNullableStr(sess.Planner), sess.Status,
		sess.CreatedAt.UnixNano(), completedNs, teleportNullableStr(finalAnswerRef),
		teleportNullableStr(sess.WorkflowPath), metaJSON, teleportNullableStr(sess.ModeName),
		led.PrincipalID, led.PrincipalSource, led.Surface, led.Head, led.Count, led.Base, origin,
	)
	if err != nil {
		return fmt.Errorf("teleport import: insert session %s: %w", sess.ID, err)
	}

	for _, sub := range sess.Subtasks {
		var startedNs, subCompletedNs any
		if sub.StartedAt != nil {
			startedNs = sub.StartedAt.UnixNano()
		}
		if sub.CompletedAt != nil {
			subCompletedNs = sub.CompletedAt.UnixNano()
		}
		subMeta := sub.MetaJSON
		if strings.TrimSpace(subMeta) == "" {
			subMeta = "{}"
		}
		_, err := tx.Exec(
			`INSERT INTO subtasks (id, session_id, ord, spec_id, title, prompt_ref, worker, provider_session_id, status, started_at, completed_at, result_text, raw_output_ref, error, error_kind, meta_json)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sub.ID, sess.ID, sub.Ord, teleportNullableStr(sub.SpecID), sub.Title, "",
			sub.Worker, teleportNullableStr(sub.ProviderSessionID), sub.Status,
			startedNs, subCompletedNs, teleportNullableStr(sub.ResultText), nil,
			teleportNullableStr(sub.Error), teleportNullableStr(sub.ErrorKind), subMeta,
		)
		if err != nil {
			return fmt.Errorf("teleport import: insert subtask %s: %w", sub.ID, err)
		}
	}

	for _, ev := range events {
		payload := ev.Payload
		if len(bytes.TrimSpace(payload)) == 0 {
			payload = json.RawMessage("{}")
		}
		_, err := tx.Exec(
			`INSERT INTO trajectory_events (session_id, subtask_id, seq, ts, kind, payload_json, ledger_pos, prev_hash, event_hash)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			sess.ID, teleportNullableStr(ev.SubtaskID), ev.Seq, ev.Ts.UnixNano(), ev.Kind,
			string(payload), ev.Pos, ev.PrevHash, ev.Hash,
		)
		if err != nil {
			return fmt.Errorf("teleport import: insert event seq=%d: %w", ev.Seq, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("teleport import: commit tx: %w", err)
	}
	committed = true
	return nil
}

func captureTeleportGitState(ctx context.Context, repoDir string) (baseCommit string, patch []byte, err error) {
	repoDir = strings.TrimSpace(repoDir)
	if repoDir == "" {
		return "", nil, nil
	}
	checkCmd := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "--is-inside-work-tree")
	out, checkErr := checkCmd.Output()
	if checkErr != nil || strings.TrimSpace(string(out)) != "true" {
		return "", nil, nil
	}

	headOut, headErr := exec.CommandContext(ctx, "git", "-C", repoDir, "rev-parse", "HEAD").Output()
	if headErr == nil {
		baseCommit = strings.TrimSpace(string(headOut))
	}

	var diffArgs []string
	if baseCommit != "" {
		diffArgs = []string{"-C", repoDir, "diff", "--binary", "HEAD"}
	} else {
		diffArgs = []string{"-C", repoDir, "diff", "--binary", "--cached"}
	}
	diffCmd := exec.CommandContext(ctx, "git", diffArgs...)
	var stdout, stderr bytes.Buffer
	diffCmd.Stdout = &stdout
	diffCmd.Stderr = &stderr
	if err := diffCmd.Run(); err != nil {
		return baseCommit, nil, fmt.Errorf("git diff: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return baseCommit, stdout.Bytes(), nil
}

func gitApplyPatchCheck(ctx context.Context, repoDir string, patch []byte) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "apply", "--check", "-")
	cmd.Stdin = bytes.NewReader(patch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git apply --check failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func gitApplyPatch(ctx context.Context, repoDir string, patch []byte) error {
	cmd := exec.CommandContext(ctx, "git", "-C", repoDir, "apply", "-")
	cmd.Stdin = bytes.NewReader(patch)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git apply failed: %w (%s)", err, strings.TrimSpace(stderr.String()))
	}
	return nil
}

func teleportSHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func teleportNullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}
