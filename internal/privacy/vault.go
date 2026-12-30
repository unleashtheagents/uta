package privacy

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/unleashtheagents/uta/internal/paths"
)

const (
	coreVaultFileVersion = 1
	coreSaltByteLen      = 2 // 4 uppercase hex characters
)

// VaultOptions configures a SessionVault.
type VaultOptions struct {
	// Mode selects "ephemeral" (default, in-memory only) or "persisted"
	// (0600 JSON stored under <UTAHome>/vault/<sha256(sessionID)>.json).
	Mode string
	// UTAHome is the root uta home directory used when Mode == "persisted".
	UTAHome string
	// Salt optionally overrides the 4-hex-char session salt (primarily for tests).
	// When empty, 2 cryptographically random bytes are generated via crypto/rand.
	Salt string
}

// RestoreStats reports placeholder restoration counts without ever exposing raw values.
type RestoreStats struct {
	RestoredCount  int            `json:"restored_count"`
	UnknownTokens  []string       `json:"unknown_tokens,omitempty"`
	CategoryCounts map[string]int `json:"category_counts,omitempty"`
	FallbackPlain  bool           `json:"fallback_plain,omitempty"`
}

func (r *RestoreStats) coreMerge(other RestoreStats) {
	r.RestoredCount += other.RestoredCount
	if len(other.UnknownTokens) > 0 {
		r.UnknownTokens = append(r.UnknownTokens, other.UnknownTokens...)
	}
	if len(other.CategoryCounts) > 0 {
		if r.CategoryCounts == nil {
			r.CategoryCounts = make(map[string]int, len(other.CategoryCounts))
		}
		for k, v := range other.CategoryCounts {
			r.CategoryCounts[k] += v
		}
	}
	if other.FallbackPlain {
		r.FallbackPlain = true
	}
}

// ShieldSummary reports aggregate per-category privacy counts.
// It NEVER contains raw sensitive values, session salts, or placeholder tokens.
type ShieldSummary struct {
	CategoryCounts map[string]int `json:"category_counts"`
	TotalVaulted   int            `json:"total_vaulted"`
	TotalOneWay    int            `json:"total_one_way"`
}

type coreVaultEntry struct {
	Token    string `json:"token"`
	Category string `json:"category"`
	Value    string `json:"value"`
}

type corePersistedVault struct {
	Version      int              `json:"version"`
	Salt         string           `json:"salt"`
	Entries      []coreVaultEntry `json:"entries"`
	Counters     map[string]int   `json:"counters"`
	OneWayCounts map[string]int   `json:"one_way_counts,omitempty"`
}

// SessionVault maintains a per-session salted reversible mapping between sensitive
// values and syntax-safe placeholders of the form __UTA_<SALT>_<CATEGORY>_<N>__.
//
// Token assignments are append-only and deterministic within a session so
// multi-turn prompt prefixes remain stable for provider prompt caching.
type SessionVault struct {
	mu          sync.RWMutex
	sessionID   string
	mode        string
	persistPath string
	salt        string
	prefix      string
	tokenRE     *regexp.Regexp
	driftRE     *regexp.Regexp

	valToToken map[string]string
	tokenToVal map[string][]byte // stored as []byte so Close() can zeroize backing memory
	tokenToCat map[string]string
	counters   map[string]int
	oneWay     map[string]int
	closed     bool
}

// VaultFilePath returns the deterministic 0600 storage path for a persisted
// session vault: <utaHome>/vault/<sha256(sessionID)>.json.
func VaultFilePath(utaHome, sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return filepath.Join(utaHome, "vault", hex.EncodeToString(sum[:])+".json")
}

// NewSessionVault constructs a new SessionVault for sessionID.
// When opts.Mode == "persisted" and a vault file already exists for sessionID,
// the existing salt and append-only mappings are loaded so resumed sessions keep
// identical placeholders.
func NewSessionVault(sessionID string, opts VaultOptions) (*SessionVault, error) {
	mode := strings.ToLower(strings.TrimSpace(opts.Mode))
	if mode == "" {
		mode = VaultModeEphemeral
	}
	switch mode {
	case VaultModeEphemeral, VaultModePersisted:
	default:
		return nil, fmt.Errorf("invalid vault mode %q: expected ephemeral or persisted", mode)
	}

	var persistPath string
	if mode == VaultModePersisted {
		if strings.TrimSpace(sessionID) == "" {
			return nil, errors.New("persisted vault requires non-empty sessionID")
		}
		if strings.TrimSpace(opts.UTAHome) == "" {
			return nil, errors.New("persisted vault requires non-empty UTAHome")
		}
		persistPath = VaultFilePath(opts.UTAHome, sessionID)
	}

	v := &SessionVault{
		sessionID:   sessionID,
		mode:        mode,
		persistPath: persistPath,
		valToToken:  make(map[string]string),
		tokenToVal:  make(map[string][]byte),
		tokenToCat:  make(map[string]string),
		counters:    make(map[string]int),
		oneWay:      make(map[string]int),
	}

	// Attempt to resume an existing persisted vault before generating a fresh salt.
	if persistPath != "" {
		loaded, err := v.coreLoadPersisted()
		if err != nil {
			return nil, err
		}
		if loaded {
			return v, nil
		}
	}

	salt, err := coreResolveSalt(opts.Salt)
	if err != nil {
		return nil, err
	}
	v.coreInitSalt(salt)
	return v, nil
}

func coreResolveSalt(override string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(override))
	if s != "" {
		if len(s) != coreSaltByteLen*2 {
			return "", fmt.Errorf("invalid vault salt %q: must be 4 hex characters", override)
		}
		if _, err := hex.DecodeString(s); err != nil {
			return "", fmt.Errorf("invalid vault salt %q: must be valid hex", override)
		}
		return s, nil
	}
	var buf [coreSaltByteLen]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", fmt.Errorf("generate vault salt: %w", err)
	}
	return strings.ToUpper(hex.EncodeToString(buf[:])), nil
}

func (v *SessionVault) coreInitSalt(salt string) {
	v.salt = salt
	v.prefix = "__UTA_" + salt + "_"
	v.tokenRE = regexp.MustCompile(`__UTA_` + regexp.QuoteMeta(salt) + `_([A-Z0-9]+(?:_[A-Z0-9]+)*)_([0-9]+)__`)
	v.driftRE = regexp.MustCompile(`(?i)_{0,2}uta[_\-]` + regexp.QuoteMeta(salt) + `(?:[_\-][a-z0-9]+)*_{0,2}`)
}

// Salt returns the 4-hex-character session salt.
func (v *SessionVault) Salt() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.salt
}

// Prefix returns the session placeholder prefix ("__UTA_<SALT>_").
func (v *SessionVault) Prefix() string {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.prefix
}

// Tokenize returns the deterministic, append-only placeholder for value under
// category. Repeated calls for the same raw value always return the same token.
// Passing an already-issued placeholder from this vault returns it unchanged.
func (v *SessionVault) Tokenize(category, value string) string {
	if value == "" {
		return ""
	}
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.closed {
		return value
	}
	if _, isExistingToken := v.tokenToVal[value]; isExistingToken {
		return value
	}
	if tok, ok := v.valToToken[value]; ok {
		return tok
	}

	cat := SanitizeCategory(category)
	v.counters[cat]++
	n := v.counters[cat]
	tok := v.prefix + cat + "_" + strconv.Itoa(n) + "__"

	rawCopy := make([]byte, len(value))
	copy(rawCopy, value)

	v.valToToken[value] = tok
	v.tokenToVal[tok] = rawCopy
	v.tokenToCat[tok] = cat

	if v.mode == VaultModePersisted {
		_ = v.corePersistLocked()
	}
	return tok
}

// RecordOneWay records count one-way redactions (for example, hard secrets
// scrubbed by internal/redact.String) in the vault audit summary.
func (v *SessionVault) RecordOneWay(category string, count int) {
	if count <= 0 {
		return
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.closed {
		return
	}
	cat := SanitizeCategory(category)
	v.oneWay[cat] += count
	if v.mode == VaultModePersisted {
		_ = v.corePersistLocked()
	}
}

// Restore replaces every known placeholder from this session in text back to its
// original sensitive value in a single pass.
func (v *SessionVault) Restore(text string) (string, RestoreStats) {
	if text == "" {
		return "", RestoreStats{}
	}
	v.mu.RLock()
	defer v.mu.RUnlock()

	if v.closed || !strings.Contains(text, v.prefix) {
		return text, RestoreStats{}
	}

	locs := v.tokenRE.FindAllStringSubmatchIndex(text, -1)
	if len(locs) == 0 {
		return text, RestoreStats{}
	}

	var b strings.Builder
	b.Grow(len(text))
	var stats RestoreStats
	last := 0

	for _, loc := range locs {
		start, end := loc[0], loc[1]
		b.WriteString(text[last:start])
		tok := text[start:end]
		if rawBytes, ok := v.tokenToVal[tok]; ok {
			b.Write(rawBytes)
			stats.RestoredCount++
			cat := v.tokenToCat[tok]
			if stats.CategoryCounts == nil {
				stats.CategoryCounts = make(map[string]int)
			}
			stats.CategoryCounts[cat]++
		} else {
			b.WriteString(tok)
			stats.UnknownTokens = append(stats.UnknownTokens, tok)
		}
		last = end
	}
	b.WriteString(text[last:])
	return b.String(), stats
}

// RestoreJSON unmarshals a JSON payload, recursively restores session
// placeholders inside string leaves and object keys, and remarshals valid JSON
// (without HTML-escaping <, >, &) so restored values containing quotes,
// backslashes, or newlines never corrupt tool call arguments.
//
// If raw is not valid JSON, RestoreJSON falls back cleanly to plain Restore.
func (v *SessionVault) RestoreJSON(raw string) (string, RestoreStats, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return raw, RestoreStats{}, nil
	}

	v.mu.RLock()
	closed := v.closed
	v.mu.RUnlock()

	if closed {
		return raw, RestoreStats{}, nil
	}

	val, ok := coreDecodeStrictJSON(trimmed)
	if !ok {
		restored, stats := v.Restore(raw)
		stats.FallbackPlain = true
		return restored, stats, nil
	}

	var total RestoreStats
	restoredVal := v.coreRestoreJSONValue(val, &total)
	if total.RestoredCount == 0 && len(total.UnknownTokens) == 0 {
		return raw, total, nil
	}

	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(restoredVal); err != nil {
		return "", total, fmt.Errorf("remarshal restored JSON: %w", err)
	}
	out := strings.TrimSuffix(buf.String(), "\n")
	return out, total, nil
}

func coreDecodeStrictJSON(raw string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil {
		return nil, false
	}
	// Reject trailing tokens after the first JSON value.
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return nil, false
	}
	return val, true
}

func (v *SessionVault) coreRestoreJSONValue(val any, stats *RestoreStats) any {
	switch x := val.(type) {
	case string:
		restored, st := v.Restore(x)
		stats.coreMerge(st)
		return restored
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = v.coreRestoreJSONValue(elem, stats)
		}
		return out
	case map[string]any:
		out := make(map[string]any, len(x))
		// Sort keys for deterministic stats ordering.
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			rk, kst := v.Restore(k)
			stats.coreMerge(kst)
			out[rk] = v.coreRestoreJSONValue(x[k], stats)
		}
		return out
	default:
		return val
	}
}

// DetectDrift finds partial, case-drifted, underscore-mangled, or unmapped
// placeholder-like strings referencing this session's salt (e.g., "uta_7f3a_org_1",
// "UTA_7F3A_ORG_1", "__UTA_7F3A_ORG_1_", or "__UTA_7F3A_ORG_99__") while ignoring
// exact valid vaulted placeholders. Callers can surface these as privacy warnings
// without corrupting output files.
func (v *SessionVault) DetectDrift(text string) []string {
	if text == "" {
		return nil
	}
	v.mu.RLock()
	defer v.mu.RUnlock()

	if v.closed || v.driftRE == nil {
		return nil
	}

	matches := v.driftRE.FindAllString(text, -1)
	if len(matches) == 0 {
		return nil
	}
	seen := make(map[string]bool, len(matches))
	var drifted []string
	for _, m := range matches {
		if _, known := v.tokenToVal[m]; known {
			continue
		}
		if !seen[m] {
			seen[m] = true
			drifted = append(drifted, m)
		}
	}
	return drifted
}

// Summary returns ONLY per-category counts (never raw sensitive values or tokens).
func (v *SessionVault) Summary() ShieldSummary {
	v.mu.RLock()
	defer v.mu.RUnlock()

	counts := make(map[string]int, len(v.counters)+len(v.oneWay))
	totalVaulted := 0
	for cat, n := range v.counters {
		if n > 0 {
			counts[cat] += n
			totalVaulted += n
		}
	}
	totalOneWay := 0
	for cat, n := range v.oneWay {
		if n > 0 {
			counts[cat] += n
			totalOneWay += n
		}
	}
	return ShieldSummary{
		CategoryCounts: counts,
		TotalVaulted:   totalVaulted,
		TotalOneWay:    totalOneWay,
	}
}

// Close persists the vault (when VaultMode == "persisted") and zeroizes all
// in-memory mappings and backing byte buffers.
func (v *SessionVault) Close() error {
	v.mu.Lock()
	defer v.mu.Unlock()

	if v.closed {
		return nil
	}

	var persistErr error
	if v.mode == VaultModePersisted {
		persistErr = v.corePersistLocked()
	}

	for tok, raw := range v.tokenToVal {
		clear(raw)
		delete(v.tokenToVal, tok)
	}
	clear(v.valToToken)
	clear(v.tokenToCat)
	clear(v.counters)
	clear(v.oneWay)

	v.tokenToVal = nil
	v.valToToken = nil
	v.tokenToCat = nil
	v.counters = nil
	v.oneWay = nil
	v.closed = true

	return persistErr
}

func (v *SessionVault) corePersistLocked() error {
	if v.persistPath == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(v.persistPath), 0o700); err != nil {
		return fmt.Errorf("create vault directory: %w", err)
	}

	entries := make([]coreVaultEntry, 0, len(v.tokenToVal))
	for tok, raw := range v.tokenToVal {
		entries = append(entries, coreVaultEntry{
			Token:    tok,
			Category: v.tokenToCat[tok],
			Value:    string(raw),
		})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].Token < entries[j].Token
	})

	counters := make(map[string]int, len(v.counters))
	for k, n := range v.counters {
		counters[k] = n
	}
	oneWay := make(map[string]int, len(v.oneWay))
	for k, n := range v.oneWay {
		oneWay[k] = n
	}

	doc := corePersistedVault{
		Version:      coreVaultFileVersion,
		Salt:         v.salt,
		Entries:      entries,
		Counters:     counters,
		OneWayCounts: oneWay,
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal persisted vault: %w", err)
	}
	defer clear(data)
	return paths.WriteFileAtomic(v.persistPath, data, 0o600)
}

func (v *SessionVault) coreLoadPersisted() (bool, error) {
	data, err := os.ReadFile(v.persistPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("read persisted vault: %w", err)
	}
	defer clear(data)

	var doc corePersistedVault
	if err := json.Unmarshal(data, &doc); err != nil {
		return false, fmt.Errorf("parse persisted vault: %w", err)
	}
	salt, err := coreResolveSalt(doc.Salt)
	if err != nil {
		return false, fmt.Errorf("invalid persisted vault salt: %w", err)
	}
	v.coreInitSalt(salt)

	for _, e := range doc.Entries {
		if e.Token == "" || e.Value == "" {
			continue
		}
		rawCopy := make([]byte, len(e.Value))
		copy(rawCopy, e.Value)
		cat := SanitizeCategory(e.Category)
		v.valToToken[e.Value] = e.Token
		v.tokenToVal[e.Token] = rawCopy
		v.tokenToCat[e.Token] = cat
	}
	for k, n := range doc.Counters {
		v.counters[SanitizeCategory(k)] = n
	}
	for k, n := range doc.OneWayCounts {
		v.oneWay[SanitizeCategory(k)] = n
	}
	return true, nil
}
