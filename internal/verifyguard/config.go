package verifyguard

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed default.yaml
var defaultYAML []byte

// FileName is the rules file a project or a user provides.
const FileName = "verifyguard.yaml"

// Config is a rules file.
type Config struct {
	Version int `yaml:"version"`
	// Extends is "default" (the built-in rules plus this file's) or "none"
	// (only this file's). Empty means "default".
	Extends string `yaml:"extends"`
	// Ignore lists paths the guard never looks at.
	Ignore []string `yaml:"ignore"`
	Groups []Group  `yaml:"groups"`
}

// Group is one set of files and the rules that hold for each of them.
type Group struct {
	Name  string   `yaml:"name"`
	Files []string `yaml:"files"`
	// Frozen: the file must not change or disappear.
	Frozen bool `yaml:"frozen"`
	// Keep: label -> regular expression whose match count must not go down.
	Keep map[string]string `yaml:"keep"`
	// Limit: label -> regular expression whose match count must not go up.
	Limit map[string]string `yaml:"limit"`
	// Disabled switches a group off; used to drop a built-in group by name.
	Disabled bool `yaml:"disabled"`
}

// counter is a compiled keep or limit rule.
type counter struct {
	label string
	re    *regexp.Regexp
}

// compiledGroup is a Group ready to match.
type compiledGroup struct {
	name   string
	files  []*regexp.Regexp
	frozen bool
	keep   []counter
	limit  []counter
}

// holdsContent reports whether files of this group are restored when a
// worker tampers with them. That is the case for the files that are checks
// themselves (frozen files and files with keep rules). A file that is only
// subject to a limit is ordinary code: the worker's fix may live in it, so
// the guard reports and never rewrites it.
func (g *compiledGroup) holdsContent() bool { return g.frozen || len(g.keep) > 0 }

func (g *compiledGroup) matches(rel string) bool {
	for _, re := range g.files {
		if re.MatchString(rel) {
			return true
		}
	}
	return false
}

// Rules is a validated, compiled configuration.
type Rules struct {
	ignore []*regexp.Regexp
	groups []compiledGroup
	// Source says where the rules came from, for messages.
	Source string
}

// Groups returns the names of the active groups, in order.
func (r *Rules) Groups() []string {
	names := make([]string, 0, len(r.groups))
	for _, g := range r.groups {
		names = append(names, g.name)
	}
	return names
}

func (r *Rules) ignored(rel string) bool {
	for _, re := range r.ignore {
		if re.MatchString(rel) || re.MatchString(rel+"/") {
			return true
		}
	}
	return false
}

// Default returns the built-in rules.
func Default() *Rules {
	cfg, err := parse(defaultYAML)
	if err != nil {
		panic("verifyguard: built-in rules do not parse: " + err.Error())
	}
	rules, err := compile(cfg)
	if err != nil {
		panic("verifyguard: built-in rules do not compile: " + err.Error())
	}
	rules.Source = "built-in rules"
	return rules
}

// Load returns the rules for a project: the first of
// <workdir>/.uta/verifyguard.yaml and <home>/verifyguard.yaml that exists,
// layered over the built-in rules unless it says `extends: none`. With no
// file, the built-in rules.
func Load(workdir, home string) (*Rules, error) {
	if workdir == "" {
		workdir = "."
	}
	candidates := []string{filepath.Join(workdir, ".uta", FileName)}
	if home != "" {
		candidates = append(candidates, filepath.Join(home, FileName))
	}
	for _, path := range candidates {
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("verify guard rules: %w", err)
		}
		rules, err := FromYAML(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		rules.Source = path
		return rules, nil
	}
	return Default(), nil
}

// FromYAML parses a rules file and layers it over the built-in rules unless
// it says `extends: none`.
func FromYAML(data []byte) (*Rules, error) {
	cfg, err := parse(data)
	if err != nil {
		return nil, err
	}
	switch strings.ToLower(strings.TrimSpace(cfg.Extends)) {
	case "", "default":
		base, err := parse(defaultYAML)
		if err != nil {
			return nil, err
		}
		cfg = merge(base, cfg)
	case "none":
	default:
		return nil, fmt.Errorf("extends: %q is not one of default, none", cfg.Extends)
	}
	return compile(cfg)
}

func parse(data []byte) (*Config, error) {
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Version != 0 && cfg.Version != 1 {
		return nil, fmt.Errorf("version %d is not supported (this uta reads version 1)", cfg.Version)
	}
	// Checked here, per file: layering a file over the built-in rules
	// replaces groups by name, which would hide a name used twice.
	names := map[string]bool{}
	for _, g := range cfg.Groups {
		name := strings.TrimSpace(g.Name)
		if name != "" && names[name] {
			return nil, fmt.Errorf("group %q is defined twice", name)
		}
		names[name] = true
	}
	return &cfg, nil
}

// merge layers over on top of base: ignores add up, a group with the name of
// a base group replaces it, other groups are appended.
func merge(base, over *Config) *Config {
	out := &Config{Version: 1}
	out.Ignore = append(append([]string{}, base.Ignore...), over.Ignore...)
	replaced := map[string]Group{}
	for _, g := range over.Groups {
		replaced[g.Name] = g
	}
	seen := map[string]bool{}
	for _, g := range base.Groups {
		if r, ok := replaced[g.Name]; ok {
			out.Groups = append(out.Groups, r)
		} else {
			out.Groups = append(out.Groups, g)
		}
		seen[g.Name] = true
	}
	for _, g := range over.Groups {
		if !seen[g.Name] {
			out.Groups = append(out.Groups, g)
			seen[g.Name] = true
		}
	}
	return out
}

func compile(cfg *Config) (*Rules, error) {
	rules := &Rules{}
	for _, pat := range cfg.Ignore {
		re, err := compileGlob(pat)
		if err != nil {
			return nil, fmt.Errorf("ignore: %w", err)
		}
		rules.ignore = append(rules.ignore, re)
	}
	names := map[string]bool{}
	for i, g := range cfg.Groups {
		name := strings.TrimSpace(g.Name)
		if name == "" {
			return nil, fmt.Errorf("group %d has no name", i+1)
		}
		if names[name] {
			return nil, fmt.Errorf("group %q is defined twice", name)
		}
		names[name] = true
		if g.Disabled {
			continue
		}
		if len(g.Files) == 0 {
			return nil, fmt.Errorf("group %q lists no files", name)
		}
		if !g.Frozen && len(g.Keep) == 0 && len(g.Limit) == 0 {
			return nil, fmt.Errorf("group %q has no rule: set frozen, keep or limit", name)
		}
		if g.Frozen && (len(g.Keep) > 0 || len(g.Limit) > 0) {
			return nil, fmt.Errorf("group %q is frozen; keep and limit have no effect on it", name)
		}
		cg := compiledGroup{name: name, frozen: g.Frozen}
		for _, pat := range g.Files {
			re, err := compileGlob(pat)
			if err != nil {
				return nil, fmt.Errorf("group %q: %w", name, err)
			}
			cg.files = append(cg.files, re)
		}
		var err error
		if cg.keep, err = compileCounters(g.Keep); err != nil {
			return nil, fmt.Errorf("group %q: keep: %w", name, err)
		}
		if cg.limit, err = compileCounters(g.Limit); err != nil {
			return nil, fmt.Errorf("group %q: limit: %w", name, err)
		}
		rules.groups = append(rules.groups, cg)
	}
	return rules, nil
}

func compileCounters(m map[string]string) ([]counter, error) {
	labels := make([]string, 0, len(m))
	for label := range m {
		labels = append(labels, label)
	}
	sort.Strings(labels)
	out := make([]counter, 0, len(labels))
	for _, label := range labels {
		if strings.TrimSpace(label) == "" {
			return nil, errors.New("a rule has an empty label")
		}
		re, err := regexp.Compile(m[label])
		if err != nil {
			return nil, fmt.Errorf("%q: %w", label, err)
		}
		out = append(out, counter{label: label, re: re})
	}
	return out, nil
}
