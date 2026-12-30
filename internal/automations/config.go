package automations

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/sandbox"
	"github.com/unleashtheagents/uta/internal/trackers"
)

// Scope identifies whether an automation came from ~/.uta or a repository.
type Scope string

const (
	ScopeUser Scope = "user"
	ScopeRepo Scope = "repo"
)

// TriggerType classifies how an automation is fired.
type TriggerType string

const (
	TriggerCron    TriggerType = "cron"
	TriggerTracker TriggerType = "tracker"
	TriggerWebhook TriggerType = "webhook"
)

// ActionKind classifies what UTA workflow an automation executes.
type ActionKind string

const (
	ActionRun         ActionKind = "run"
	ActionRace        ActionKind = "race"
	ActionMemoryDream ActionKind = "memory_dream"
	ActionAudit       ActionKind = "audit"
)

// ErrUntrustedAutomation is returned whenever execution is attempted for a
// repo-local automation whose repository has not been explicitly trusted.
var ErrUntrustedAutomation = errors.New("automations: repository automation blocked (repository is untrusted)")

var automationNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

// TriggerSpec defines when an automation fires.
type TriggerSpec struct {
	Type     TriggerType `yaml:"type" json:"type"`
	Schedule string      `yaml:"schedule,omitempty" json:"schedule,omitempty"`
	TZ       string      `yaml:"tz,omitempty" json:"tz,omitempty"`
	Tracker  string      `yaml:"tracker,omitempty" json:"tracker,omitempty"`
	Label    string      `yaml:"label,omitempty" json:"label,omitempty"`
	Repo     string      `yaml:"repo,omitempty" json:"repo,omitempty"`
	Event    string      `yaml:"event,omitempty" json:"event,omitempty"`
}

// ActionSpec defines what an automation runs when triggered.
type ActionSpec struct {
	Kind         ActionKind `yaml:"kind" json:"kind"`
	GoalTemplate string     `yaml:"goal_template,omitempty" json:"goal_template,omitempty"`
	Worker       string     `yaml:"worker,omitempty" json:"worker,omitempty"`
	Workers      []string   `yaml:"workers,omitempty" json:"workers,omitempty"`
	VerifyCmd    string     `yaml:"verify_cmd,omitempty" json:"verify_cmd,omitempty"`
	Isolate      bool       `yaml:"isolate,omitempty" json:"isolate,omitempty"`
	MaxUSD       float64    `yaml:"max_usd,omitempty" json:"max_usd,omitempty"`
}

// AutomationSpec is a single declared automation rule.
type AutomationSpec struct {
	Name    string      `yaml:"name" json:"name"`
	Enabled bool        `yaml:"enabled" json:"enabled"`
	Trigger TriggerSpec `yaml:"trigger" json:"trigger"`
	Action  ActionSpec  `yaml:"action" json:"action"`

	// Discovery metadata populated by LoadConfig (not persisted in YAML).
	Scope   Scope  `yaml:"-" json:"scope,omitempty"`
	Source  string `yaml:"-" json:"source,omitempty"`
	Trusted bool   `yaml:"-" json:"trusted"`
}

// ValidationIssue describes a single schema or syntax issue in an automations
// YAML file.
type ValidationIssue struct {
	Severity string `json:"severity"` // "error" | "warning"
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
}

// ValidationResult summarizes validation of a single automations YAML file.
type ValidationResult struct {
	Path            string            `json:"path"`
	Exists          bool              `json:"exists"`
	Valid           bool              `json:"valid"`
	AutomationCount int               `json:"automation_count"`
	Issues          []ValidationIssue `json:"issues,omitempty"`
}

// SourceInfo reports one discovered automations.yaml file and its trust status.
type SourceInfo struct {
	Path    string `json:"path"`
	Scope   Scope  `json:"scope"`
	Trusted bool   `json:"trusted"`
	Count   int    `json:"count"`
	Error   string `json:"error,omitempty"`
}

// LoadedConfig holds the merged user and repository automation specs along with
// trust metadata.
type LoadedConfig struct {
	Workdir     string           `json:"workdir"`
	UTAHome     string           `json:"uta_home"`
	RepoTrusted bool             `json:"repo_trusted"`
	Sources     []SourceInfo     `json:"sources"`
	Automations []AutomationSpec `json:"automations"`
}

// Find returns a copy of the first automation matching name.
func (c *LoadedConfig) Find(name string) (AutomationSpec, bool) {
	if c == nil {
		return AutomationSpec{}, false
	}
	want := strings.TrimSpace(name)
	for _, spec := range c.Automations {
		if spec.Name == want {
			return spec, true
		}
	}
	return AutomationSpec{}, false
}

// UserAutomationsFile returns ~/.uta/automations.yaml (or $UTA_HOME/automations.yaml).
func UserAutomationsFile(utaHome string) string {
	home := resolveUTAHome(utaHome)
	if home == "" {
		return ""
	}
	return filepath.Join(home, "automations.yaml")
}

// RepoAutomationsFile returns <repoDir>/.uta/automations.yaml.
func RepoAutomationsFile(repoDir string) string {
	if strings.TrimSpace(repoDir) == "" {
		return ""
	}
	return filepath.Join(repoDir, ".uta", "automations.yaml")
}

func resolveUTAHome(utaHome string) string {
	if h := strings.TrimSpace(utaHome); h != "" {
		return h
	}
	if h := strings.TrimSpace(os.Getenv("UTA_HOME")); h != "" {
		return h
	}
	if u, err := paths.UserHome(); err == nil && strings.TrimSpace(u) != "" {
		return filepath.Join(u, ".uta")
	}
	return ""
}

type rawAutomationSpec struct {
	Name    string      `yaml:"name"`
	Enabled *bool       `yaml:"enabled"`
	Trigger TriggerSpec `yaml:"trigger"`
	Action  ActionSpec  `yaml:"action"`
}

type rawAutomationsFile struct {
	Version     int                 `yaml:"version"`
	Automations []rawAutomationSpec `yaml:"automations"`
}

// ParseConfigYAML decodes an automations.yaml document (either a mapping with
// an `automations:` key or a top-level YAML sequence) into AutomationSpecs.
// Omitting `enabled` defaults to true.
func ParseConfigYAML(data []byte) ([]AutomationSpec, error) {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" {
		return nil, nil
	}

	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("automations: parse YAML: %w", err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return nil, nil
	}

	root := doc.Content[0]
	var rawList []rawAutomationSpec
	switch root.Kind {
	case yaml.SequenceNode:
		if err := root.Decode(&rawList); err != nil {
			return nil, fmt.Errorf("automations: decode YAML sequence: %w", err)
		}
	case yaml.MappingNode:
		var file rawAutomationsFile
		if err := root.Decode(&file); err != nil {
			return nil, fmt.Errorf("automations: decode YAML document: %w", err)
		}
		rawList = file.Automations
	default:
		return nil, fmt.Errorf("automations: expected YAML mapping or sequence at top level")
	}

	specs := make([]AutomationSpec, 0, len(rawList))
	for _, r := range rawList {
		enabled := true
		if r.Enabled != nil {
			enabled = *r.Enabled
		}
		spec := AutomationSpec{
			Name:    strings.TrimSpace(r.Name),
			Enabled: enabled,
			Trigger: normalizeTrigger(r.Trigger),
			Action:  normalizeAction(r.Action),
		}
		specs = append(specs, spec)
	}
	return specs, nil
}

func normalizeTrigger(t TriggerSpec) TriggerSpec {
	t.Type = TriggerType(strings.ToLower(strings.TrimSpace(string(t.Type))))
	t.Schedule = strings.TrimSpace(t.Schedule)
	t.TZ = strings.TrimSpace(t.TZ)
	t.Tracker = strings.ToLower(strings.TrimSpace(t.Tracker))
	t.Label = strings.TrimSpace(t.Label)
	t.Repo = strings.TrimSpace(t.Repo)
	t.Event = strings.TrimSpace(t.Event)
	return t
}

func normalizeAction(a ActionSpec) ActionSpec {
	a.Kind = ActionKind(strings.ToLower(strings.TrimSpace(string(a.Kind))))
	a.Worker = strings.TrimSpace(a.Worker)
	a.VerifyCmd = strings.TrimSpace(a.VerifyCmd)
	if len(a.Workers) > 0 {
		clean := make([]string, 0, len(a.Workers))
		for _, w := range a.Workers {
			if s := strings.TrimSpace(w); s != "" {
				clean = append(clean, s)
			}
		}
		a.Workers = clean
	}
	return a
}

// ValidateSpec validates a single AutomationSpec and returns all detected
// errors and warnings.
func ValidateSpec(spec AutomationSpec) []ValidationIssue {
	var issues []ValidationIssue
	prefix := spec.Name
	if prefix == "" {
		prefix = "<unnamed>"
	}
	addErr := func(field, msg string) {
		issues = append(issues, ValidationIssue{
			Severity: "error",
			Field:    prefix + "." + field,
			Message:  msg,
		})
	}
	addWarn := func(field, msg string) {
		issues = append(issues, ValidationIssue{
			Severity: "warning",
			Field:    prefix + "." + field,
			Message:  msg,
		})
	}

	if spec.Name == "" {
		addErr("name", "automation name is required")
	} else if !automationNameRe.MatchString(spec.Name) {
		addErr("name", fmt.Sprintf("invalid automation name %q (allowed: alphanumeric, '.', '_', '-')", spec.Name))
	}

	switch spec.Trigger.Type {
	case TriggerCron:
		if spec.Trigger.Schedule == "" {
			addErr("trigger.schedule", "cron trigger requires schedule")
		} else if _, err := ParseCronWithTZ(spec.Trigger.Schedule, spec.Trigger.TZ); err != nil {
			addErr("trigger.schedule", err.Error())
		}
	case TriggerTracker:
		if spec.Trigger.Tracker == "" {
			addErr("trigger.tracker", "tracker trigger requires tracker (github|gitlab|linear|jira)")
		} else if _, err := trackers.ResolveTracker(spec.Trigger.Tracker, trackers.TrackerConfig{}); err != nil {
			addErr("trigger.tracker", err.Error())
		}
		if spec.Trigger.Label == "" {
			addErr("trigger.label", "tracker trigger requires label")
		}
		if (spec.Trigger.Tracker == "github" || spec.Trigger.Tracker == "gh" ||
			spec.Trigger.Tracker == "gitlab" || spec.Trigger.Tracker == "gl") && spec.Trigger.Repo == "" {
			addErr("trigger.repo", fmt.Sprintf("%s tracker trigger requires repo", spec.Trigger.Tracker))
		}
	case TriggerWebhook:
		if spec.Trigger.Event == "" && spec.Trigger.Tracker == "" {
			addErr("trigger.event", "webhook trigger requires event or tracker (e.g. slack)")
		}
	default:
		addErr("trigger.type", fmt.Sprintf("invalid trigger type %q (valid: cron, tracker, webhook)", spec.Trigger.Type))
	}

	switch spec.Action.Kind {
	case ActionRun:
		if spec.Trigger.Type == TriggerCron && strings.TrimSpace(spec.Action.GoalTemplate) == "" {
			addErr("action.goal_template", "cron run action requires goal_template")
		}
	case ActionRace:
		if spec.Trigger.Type == TriggerCron && strings.TrimSpace(spec.Action.GoalTemplate) == "" {
			addErr("action.goal_template", "cron race action requires goal_template")
		}
		if len(spec.Action.Workers) < 2 {
			addWarn("action.workers", "race action works best with at least 2 workers")
		}
	case ActionMemoryDream, ActionAudit:
		// GoalTemplate optional for memory_dream and audit.
	default:
		addErr("action.kind", fmt.Sprintf("invalid action kind %q (valid: run, race, memory_dream, audit)", spec.Action.Kind))
	}

	if spec.Action.MaxUSD < 0 {
		addErr("action.max_usd", "max_usd must be >= 0")
	}

	return issues
}

// ValidateFile parses and validates a single automations.yaml file.
func ValidateFile(path string) ValidationResult {
	res := ValidationResult{Path: path, Valid: true}
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			res.Exists = false
			res.Valid = true
			return res
		}
		res.Exists = true
		res.Valid = false
		res.Issues = append(res.Issues, ValidationIssue{
			Severity: "error",
			Message:  fmt.Sprintf("read file: %v", err),
		})
		return res
	}
	res.Exists = true

	specs, err := ParseConfigYAML(data)
	if err != nil {
		res.Valid = false
		res.Issues = append(res.Issues, ValidationIssue{
			Severity: "error",
			Message:  err.Error(),
		})
		return res
	}
	res.AutomationCount = len(specs)

	seen := map[string]bool{}
	for _, spec := range specs {
		if spec.Name != "" {
			if seen[spec.Name] {
				res.Issues = append(res.Issues, ValidationIssue{
					Severity: "error",
					Field:    spec.Name + ".name",
					Message:  fmt.Sprintf("duplicate automation name %q", spec.Name),
				})
			}
			seen[spec.Name] = true
		}
		res.Issues = append(res.Issues, ValidateSpec(spec)...)
	}
	for _, iss := range res.Issues {
		if iss.Severity == "error" {
			res.Valid = false
			break
		}
	}
	return res
}

// LoadConfig discovers and parses user (~/.uta/automations.yaml) and repo-local
// (<repoDir>/.uta/automations.yaml) automation files.
//
// Repo-local automations are ALWAYS checked against sandbox.IsRepoTrusted(repoDir, utaHome):
// untrusted repos are still returned for listing with Trusted: false, and are
// strictly refused at execution time.
func LoadConfig(repoDir, utaHome string) (*LoadedConfig, error) {
	home := resolveUTAHome(utaHome)
	repoTrusted := strings.TrimSpace(repoDir) != "" && sandbox.IsRepoTrusted(repoDir, home)

	cfg := &LoadedConfig{
		Workdir:     repoDir,
		UTAHome:     home,
		RepoTrusted: repoTrusted,
		Sources:     []SourceInfo{},
		Automations: []AutomationSpec{},
	}

	userPath := UserAutomationsFile(home)
	repoPath := RepoAutomationsFile(repoDir)

	loadSource := func(path string, scope Scope, trusted bool) {
		if path == "" {
			return
		}
		data, err := os.ReadFile(path)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return
			}
			cfg.Sources = append(cfg.Sources, SourceInfo{
				Path:    path,
				Scope:   scope,
				Trusted: trusted,
				Error:   err.Error(),
			})
			return
		}
		specs, err := ParseConfigYAML(data)
		if err != nil {
			cfg.Sources = append(cfg.Sources, SourceInfo{
				Path:    path,
				Scope:   scope,
				Trusted: trusted,
				Error:   err.Error(),
			})
			return
		}
		for i := range specs {
			specs[i].Scope = scope
			specs[i].Source = path
			specs[i].Trusted = trusted
		}
		cfg.Sources = append(cfg.Sources, SourceInfo{
			Path:    path,
			Scope:   scope,
			Trusted: trusted,
			Count:   len(specs),
		})
		cfg.Automations = append(cfg.Automations, specs...)
	}

	// User-level automations are always trusted.
	loadSource(userPath, ScopeUser, true)

	// Repo-local automations are gated by sandbox.IsRepoTrusted. Avoid loading
	// the same path twice if repo/.uta happens to equal utaHome.
	if repoPath != "" && !sameCleanPath(userPath, repoPath) {
		loadSource(repoPath, ScopeRepo, repoTrusted)
	}

	return cfg, nil
}

func sameCleanPath(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	aa, errA := filepath.Abs(a)
	bb, errB := filepath.Abs(b)
	if errA != nil || errB != nil {
		return filepath.Clean(a) == filepath.Clean(b)
	}
	return aa == bb
}
