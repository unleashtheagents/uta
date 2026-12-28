package eval

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/store"
)

// DefaultBudgetMultiplier scales recorded token and USD usage when
// computing regression ceilings for an exported eval case.
const DefaultBudgetMultiplier = 1.5

const (
	maxCapturedFailureLen = 120
	maxCapturedFailures   = 5
)

// ExportOptions controls how a recorded trajectory is turned into a
// deterministic eval Suite.
type ExportOptions struct {
	// Name overrides the generated suite name. Defaults to "export-<short-id>"
	// for single-session exports or "exported-regression-suite" for multi-session exports.
	Name string
	// CaseName overrides the generated case name (single-session exports).
	// Defaults to "session-<short-id>".
	CaseName string
	// BudgetMultiplier scales recorded tokens and USD cents to form the
	// regression ceiling. Zero defaults to DefaultBudgetMultiplier (1.5).
	BudgetMultiplier float64
	// NoRedact disables secret scrubbing via internal/redact. By default
	// (false), all secret-shaped strings are scrubbed before export.
	NoRedact bool
}

// SessionInput bundles one recorded session with its subtasks and events for
// single- or multi-session export.
type SessionInput struct {
	Session  store.Session
	Subtasks []store.Subtask
	Events   []store.EventRow
}

// ExportSubtask summarizes one subtask recorded in the source session.
type ExportSubtask struct {
	Title     string `json:"title"`
	Worker    string `json:"worker,omitempty"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	ErrorKind string `json:"error_kind,omitempty"`
}

// ExportMetadata carries non-assertion trajectory context captured alongside
// the Suite (observed tools, subtasks, usage, and failure error). It is
// rendered as YAML comments by MarshalArtifact so the exported file stays
// strictly compatible with LoadSuite's KnownFields(true) decoder.
type ExportMetadata struct {
	SourceSessionID  string          `json:"source_session_id"`
	SourceSessionIDs []string        `json:"source_session_ids,omitempty"`
	SourceStatus     string          `json:"source_status"`
	TokensIn         int64           `json:"tokens_in,omitempty"`
	TokensOut        int64           `json:"tokens_out,omitempty"`
	USDCents         int64           `json:"usd_cents,omitempty"`
	ObservedTools    []string        `json:"observed_tools,omitempty"`
	Subtasks         []ExportSubtask `json:"subtasks,omitempty"`
	FailureError     string          `json:"failure_error,omitempty"`
}

// ExportArtifact bundles the regression Suite with its source trajectory
// metadata and redaction summary.
type ExportArtifact struct {
	Suite      Suite
	Metadata   ExportMetadata
	Redactions redact.Result
}

// ExportSessionSuite converts a recorded session trajectory into a
// deterministic regression eval Suite. Secret redaction via internal/redact is
// enabled by default unless opts.NoRedact is true.
func ExportSessionSuite(sess store.Session, subtasks []store.Subtask, events []store.EventRow, opts ExportOptions) (Suite, error) {
	art, err := ExportSessionArtifact(sess, subtasks, events, opts)
	if err != nil {
		return Suite{}, err
	}
	return art.Suite, nil
}

// ExportSessionArtifact builds the regression Suite plus trajectory metadata
// and per-rule redaction counts for a single recorded session.
func ExportSessionArtifact(sess store.Session, subtasks []store.Subtask, events []store.EventRow, opts ExportOptions) (*ExportArtifact, error) {
	if strings.TrimSpace(sess.ID) == "" {
		return nil, errors.New("eval export: session id is required")
	}
	if strings.TrimSpace(sess.Goal) == "" {
		return nil, errors.New("eval export: session goal is empty")
	}

	mult := opts.BudgetMultiplier
	if mult == 0 {
		mult = DefaultBudgetMultiplier
	}
	if math.IsNaN(mult) || math.IsInf(mult, 0) || mult < 0 {
		return nil, fmt.Errorf("eval export: invalid budget multiplier %v (must be positive)", opts.BudgetMultiplier)
	}

	var redactions redact.Result
	scrub := func(s string) string {
		if opts.NoRedact || s == "" {
			return s
		}
		out, res := redact.String(s)
		redactions.Merge(res)
		return out
	}

	short := shortSessionID(sess.ID)
	suiteName := strings.TrimSpace(opts.Name)
	if suiteName == "" {
		suiteName = "export-" + short
	}
	caseName := strings.TrimSpace(opts.CaseName)
	if caseName == "" {
		caseName = "session-" + short
	}

	suiteName = scrub(suiteName)
	caseName = scrub(caseName)
	goal := scrub(strings.TrimSpace(sess.Goal))

	workers := deriveWorkers(sess, subtasks)
	tokensIn, tokensOut, usdCents := sumSubtaskUsage(subtasks)
	tools := extractObservedTools(events)
	for i := range tools {
		tools[i] = scrub(tools[i])
	}
	tools = dedupeStrings(tools)

	subSummaries := make([]ExportSubtask, 0, len(subtasks))
	for _, st := range subtasks {
		subSummaries = append(subSummaries, ExportSubtask{
			Title:     scrub(st.Title),
			Worker:    st.Worker,
			Status:    st.Status,
			Error:     scrub(st.Error),
			ErrorKind: st.ErrorKind,
		})
	}

	failures := extractFailureErrors(sess, subtasks, events)
	scrubbedFailures := make([]string, 0, len(failures))
	for _, f := range failures {
		f = strings.TrimSpace(scrub(f))
		if f != "" {
			scrubbedFailures = append(scrubbedFailures, truncateExport(f, maxCapturedFailureLen))
		}
	}
	scrubbedFailures = dedupeStrings(scrubbedFailures)
	if len(scrubbedFailures) > maxCapturedFailures {
		scrubbedFailures = scrubbedFailures[:maxCapturedFailures]
	}

	assert := Assertions{
		Status: "completed",
	}
	if isSuccessStatus(sess.Status) && sess.Status != "" {
		assert.Status = sess.Status
	}
	if len(scrubbedFailures) > 0 {
		assert.NotContains = scrubbedFailures
	}
	if gateCmd := extractFirstPassedGate(events); gateCmd != "" {
		assert.Gate = scrub(gateCmd)
	}

	totalTokens := tokensIn + tokensOut
	if totalTokens > 0 {
		assert.MaxTokens = scaleCeiling(totalTokens, mult)
	}
	if usdCents > 0 {
		assert.MaxUSDCents = scaleCeiling(usdCents, mult)
	}

	defaults := CaseDefaults{
		Mode: sess.ModeName,
	}
	if len(subtasks) > 0 {
		defaults.MaxSubtasks = len(subtasks)
	}

	suite := Suite{
		Version:  1,
		Name:     suiteName,
		Workers:  workers,
		Defaults: defaults,
		Cases: []Case{{
			Name:   caseName,
			Goal:   goal,
			Mode:   sess.ModeName,
			Assert: assert,
		}},
	}
	if err := suite.validate(); err != nil {
		return nil, fmt.Errorf("eval export: %w", err)
	}

	meta := ExportMetadata{
		SourceSessionID: sess.ID,
		SourceStatus:    sess.Status,
		TokensIn:        tokensIn,
		TokensOut:       tokensOut,
		USDCents:        usdCents,
		ObservedTools:   tools,
		Subtasks:        subSummaries,
	}
	if len(scrubbedFailures) > 0 {
		meta.FailureError = scrubbedFailures[0]
	}

	return &ExportArtifact{
		Suite:      suite,
		Metadata:   meta,
		Redactions: redactions,
	}, nil
}

// ExportSessionsArtifact converts one or more recorded sessions into a single
// deterministic regression eval Suite. Single-session inputs produce the exact
// output of ExportSessionArtifact; multi-session inputs combine each session
// into its own validated Case with deduplicated case names and merged metadata.
func ExportSessionsArtifact(inputs []SessionInput, opts ExportOptions) (*ExportArtifact, error) {
	if len(inputs) == 0 {
		return nil, errors.New("eval export: at least one session is required")
	}
	if len(inputs) == 1 {
		return ExportSessionArtifact(inputs[0].Session, inputs[0].Subtasks, inputs[0].Events, opts)
	}

	suiteName := strings.TrimSpace(opts.Name)
	if suiteName == "" {
		suiteName = "exported-regression-suite"
	}

	var redactions redact.Result
	if !opts.NoRedact {
		var res redact.Result
		suiteName, res = redact.String(suiteName)
		redactions.Merge(res)
	}

	combined := Suite{
		Version: 1,
		Name:    suiteName,
	}
	meta := ExportMetadata{
		SourceSessionID:  inputs[0].Session.ID,
		SourceSessionIDs: make([]string, 0, len(inputs)),
		SourceStatus:     "multi",
	}
	usedNames := map[string]bool{}
	var allTools []string

	for i, in := range inputs {
		itemOpts := opts
		itemOpts.Name = suiteName
		itemOpts.CaseName = ""
		art, err := ExportSessionArtifact(in.Session, in.Subtasks, in.Events, itemOpts)
		if err != nil {
			return nil, err
		}
		redactions.Merge(art.Redactions)

		c := art.Suite.Cases[0]
		if usedNames[c.Name] {
			c.Name = fmt.Sprintf("case-%d-%s", i+1, shortSessionID(in.Session.ID))
		}
		usedNames[c.Name] = true
		if len(art.Suite.Workers) > 0 {
			c.Workers = art.Suite.Workers
		}
		combined.Cases = append(combined.Cases, c)

		meta.SourceSessionIDs = append(meta.SourceSessionIDs, in.Session.ID)
		meta.TokensIn += art.Metadata.TokensIn
		meta.TokensOut += art.Metadata.TokensOut
		meta.USDCents += art.Metadata.USDCents
		allTools = append(allTools, art.Metadata.ObservedTools...)
		meta.Subtasks = append(meta.Subtasks, art.Metadata.Subtasks...)
		if meta.FailureError == "" && art.Metadata.FailureError != "" {
			meta.FailureError = art.Metadata.FailureError
		}
	}
	meta.ObservedTools = dedupeStrings(allTools)

	if err := combined.validate(); err != nil {
		return nil, fmt.Errorf("eval export: %w", err)
	}
	return &ExportArtifact{
		Suite:      combined,
		Metadata:   meta,
		Redactions: redactions,
	}, nil
}

// MarshalSuite serializes a Suite in "yaml" or "json" format.
func MarshalSuite(s Suite, format string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "yaml", "yml":
		return MarshalSuiteYAML(s)
	case "json":
		return MarshalSuiteJSON(s)
	default:
		return nil, fmt.Errorf("eval export: unknown format %q (want yaml or json)", format)
	}
}

// MarshalArtifact serializes an ExportArtifact in "yaml" (with descriptive
// trajectory comments that LoadSuite ignores) or "json" (strictly matching
// the eval.Suite schema so LoadSuite and json.Unmarshal both accept it).
func MarshalArtifact(art *ExportArtifact, format string) ([]byte, error) {
	if art == nil {
		return nil, errors.New("eval export: nil artifact")
	}
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "", "yaml", "yml":
		body, err := MarshalSuiteYAML(art.Suite)
		if err != nil {
			return nil, err
		}
		header := formatMetadataComments(art.Metadata)
		return append([]byte(header), body...), nil
	case "json":
		return MarshalSuiteJSON(art.Suite)
	default:
		return nil, fmt.Errorf("eval export: unknown format %q (want yaml or json)", format)
	}
}

// MarshalSuiteYAML serializes s to clean YAML with empty fields omitted.
func MarshalSuiteYAML(s Suite) ([]byte, error) {
	dto := toSuiteDTO(s)
	return yaml.Marshal(dto)
}

// MarshalSuiteJSON serializes s to pretty-printed JSON with snake_case keys
// matching the YAML schema and duration strings compatible with LoadSuite.
func MarshalSuiteJSON(s Suite) ([]byte, error) {
	dto := toSuiteDTO(s)
	data, err := json.MarshalIndent(dto, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// suiteDTO mirrors Suite with matching yaml/json snake_case tags, omitempty
// for clean fixtures, and string durations so JSON round-trips through
// LoadSuite (yaml.v3).
type suiteDTO struct {
	Version  int             `yaml:"version" json:"version"`
	Name     string          `yaml:"name,omitempty" json:"name,omitempty"`
	Workers  []string        `yaml:"workers,omitempty" json:"workers,omitempty"`
	Defaults caseDefaultsDTO `yaml:"defaults,omitempty" json:"defaults,omitempty"`
	Cases    []caseDTO       `yaml:"cases" json:"cases"`
}

type caseDefaultsDTO struct {
	Timeout     string `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	MaxSubtasks int    `yaml:"max_subtasks,omitempty" json:"max_subtasks,omitempty"`
	Mode        string `yaml:"mode,omitempty" json:"mode,omitempty"`
	Workdir     string `yaml:"workdir,omitempty" json:"workdir,omitempty"`
}

type caseDTO struct {
	Name    string        `yaml:"name" json:"name"`
	Goal    string        `yaml:"goal" json:"goal"`
	Workers []string      `yaml:"workers,omitempty" json:"workers,omitempty"`
	Mode    string        `yaml:"mode,omitempty" json:"mode,omitempty"`
	Workdir string        `yaml:"workdir,omitempty" json:"workdir,omitempty"`
	Timeout string        `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Assert  assertionsDTO `yaml:"assert" json:"assert"`
}

type assertionsDTO struct {
	Contains    []string `yaml:"contains,omitempty" json:"contains,omitempty"`
	NotContains []string `yaml:"not_contains,omitempty" json:"not_contains,omitempty"`
	Gate        string   `yaml:"gate,omitempty" json:"gate,omitempty"`
	MinChars    int      `yaml:"min_chars,omitempty" json:"min_chars,omitempty"`
	MaxUSDCents int64    `yaml:"max_usd_cents,omitempty" json:"max_usd_cents,omitempty"`
	MaxTokens   int64    `yaml:"max_tokens,omitempty" json:"max_tokens,omitempty"`
	Status      string   `yaml:"status,omitempty" json:"status,omitempty"`
}

func toSuiteDTO(s Suite) suiteDTO {
	var defaults caseDefaultsDTO
	if s.Defaults.Timeout > 0 {
		defaults.Timeout = s.Defaults.Timeout.String()
	}
	defaults.MaxSubtasks = s.Defaults.MaxSubtasks
	defaults.Mode = s.Defaults.Mode
	defaults.Workdir = s.Defaults.Workdir

	cases := make([]caseDTO, len(s.Cases))
	for i, c := range s.Cases {
		var timeout string
		if c.Timeout > 0 {
			timeout = c.Timeout.String()
		}
		cases[i] = caseDTO{
			Name:    c.Name,
			Goal:    c.Goal,
			Workers: c.Workers,
			Mode:    c.Mode,
			Workdir: c.Workdir,
			Timeout: timeout,
			Assert: assertionsDTO{
				Contains:    c.Assert.Contains,
				NotContains: c.Assert.NotContains,
				Gate:        c.Assert.Gate,
				MinChars:    c.Assert.MinChars,
				MaxUSDCents: c.Assert.MaxUSDCents,
				MaxTokens:   c.Assert.MaxTokens,
				Status:      c.Assert.Status,
			},
		}
	}
	return suiteDTO{
		Version:  s.Version,
		Name:     s.Name,
		Workers:  s.Workers,
		Defaults: defaults,
		Cases:    cases,
	}
}

func formatMetadataComments(meta ExportMetadata) string {
	var b strings.Builder
	if len(meta.SourceSessionIDs) > 1 {
		sanitized := make([]string, 0, len(meta.SourceSessionIDs))
		for _, id := range meta.SourceSessionIDs {
			sanitized = append(sanitized, sanitizeComment(id))
		}
		fmt.Fprintf(&b, "# Exported from %d sessions: %s\n", len(sanitized), strings.Join(sanitized, ", "))
	} else {
		fmt.Fprintf(&b, "# Exported from session %s (status=%s)\n",
			sanitizeComment(meta.SourceSessionID), sanitizeComment(meta.SourceStatus))
	}
	if meta.TokensIn > 0 || meta.TokensOut > 0 || meta.USDCents > 0 {
		fmt.Fprintf(&b, "# Recorded usage: tokens_in=%d tokens_out=%d usd_cents=%d\n",
			meta.TokensIn, meta.TokensOut, meta.USDCents)
	}
	if len(meta.ObservedTools) > 0 {
		fmt.Fprintf(&b, "# Observed tools: %s\n", sanitizeComment(strings.Join(meta.ObservedTools, ", ")))
	}
	if len(meta.Subtasks) > 0 {
		parts := make([]string, 0, len(meta.Subtasks))
		for _, st := range meta.Subtasks {
			label := sanitizeComment(st.Title)
			if st.Status != "" {
				label += " [" + sanitizeComment(st.Status) + "]"
			}
			parts = append(parts, label)
		}
		fmt.Fprintf(&b, "# Subtasks (%d): %s\n", len(meta.Subtasks), strings.Join(parts, "; "))
	}
	if meta.FailureError != "" {
		fmt.Fprintf(&b, "# Captured failure: %s\n", sanitizeComment(meta.FailureError))
	}
	return b.String()
}

func sanitizeComment(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), "\r", " "), "\n", " ")
}

func deriveWorkers(sess store.Session, subtasks []store.Subtask) []string {
	seen := map[string]bool{}
	var out []string
	add := func(w string) {
		w = strings.TrimSpace(w)
		if w != "" && w != "demo-director" && !seen[w] {
			seen[w] = true
			out = append(out, w)
		}
	}
	if sess.Worker != "" && sess.Worker != "demo-director" {
		add(sess.Worker)
		return out
	}
	for _, st := range subtasks {
		add(st.Worker)
	}
	sort.Strings(out)
	return out
}

func sumSubtaskUsage(subtasks []store.Subtask) (in, out, cents int64) {
	for _, st := range subtasks {
		if st.MetaJSON == "" || st.MetaJSON == "{}" {
			continue
		}
		var m struct {
			In    int64 `json:"tokens_in"`
			Out   int64 `json:"tokens_out"`
			Cents int64 `json:"usd_cents"`
		}
		if err := json.Unmarshal([]byte(st.MetaJSON), &m); err != nil {
			continue
		}
		in += m.In
		out += m.Out
		cents += m.Cents
	}
	return in, out, cents
}

func extractObservedTools(events []store.EventRow) []string {
	var tools []string
	for _, ev := range events {
		if ev.Kind != "subtask_tool_call" || len(ev.Payload) == 0 {
			continue
		}
		var m struct {
			Name     string `json:"name"`
			ToolName string `json:"tool_name"`
			Tool     string `json:"tool"`
		}
		if err := json.Unmarshal(ev.Payload, &m); err != nil {
			continue
		}
		switch {
		case m.Name != "":
			tools = append(tools, m.Name)
		case m.ToolName != "":
			tools = append(tools, m.ToolName)
		case m.Tool != "":
			tools = append(tools, m.Tool)
		}
	}
	return tools
}

func extractFirstPassedGate(events []store.EventRow) string {
	for _, ev := range events {
		if ev.Kind != "gate_passed" || len(ev.Payload) == 0 {
			continue
		}
		var m struct {
			Cmd string `json:"cmd"`
		}
		if err := json.Unmarshal(ev.Payload, &m); err == nil && strings.TrimSpace(m.Cmd) != "" {
			return strings.TrimSpace(m.Cmd)
		}
	}
	return ""
}

func extractFailureErrors(sess store.Session, subtasks []store.Subtask, events []store.EventRow) []string {
	var errs []string
	for _, ev := range events {
		if ev.Kind != "run_failed" || len(ev.Payload) == 0 {
			continue
		}
		var m struct {
			Error  string `json:"error"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(ev.Payload, &m); err != nil {
			continue
		}
		if m.Error != "" {
			errs = append(errs, m.Error)
		} else if m.Reason != "" {
			errs = append(errs, m.Reason)
		}
	}
	for _, st := range subtasks {
		if st.Error != "" {
			errs = append(errs, st.Error)
		}
	}
	if len(errs) == 0 && sess.Status != "" && !isSuccessStatus(sess.Status) && sess.Status != "running" && sess.Status != "pending" {
		errs = append(errs, sess.Status)
	}
	return errs
}

func isSuccessStatus(status string) bool {
	switch status {
	case "completed", "done", "ok":
		return true
	default:
		return false
	}
}

func scaleCeiling(recorded int64, multiplier float64) int64 {
	return int64(math.Ceil(float64(recorded) * multiplier))
}

func shortSessionID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func dedupeStrings(in []string) []string {
	seen := make(map[string]bool, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func truncateExport(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen]
}
