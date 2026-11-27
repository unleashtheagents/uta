package sandbox

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

//go:embed default.yaml
var defaultYAML []byte

// FileName is the rules file a project (.uta/sandbox.yaml) or a user
// (~/.uta/sandbox.yaml) provides.
const FileName = "sandbox.yaml"

// Mode says whether commands are confined.
type Mode string

const (
	// ModeOff runs everything as uta did before the sandbox existed.
	ModeOff Mode = "off"
	// ModeAuto confines commands where the system can, and says so once
	// where it cannot.
	ModeAuto Mode = "auto"
	// ModeRequire refuses to run a command that cannot be confined.
	ModeRequire Mode = "require"
)

// ParseMode reads a mode as written in a flag, a variable or a rules file.
// Empty is valid and means "not set here".
func ParseMode(s string) (Mode, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "off", "0", "false", "no", "none":
		return ModeOff, nil
	case "auto", "on", "1", "true", "yes":
		return ModeAuto, nil
	case "require", "required", "strict":
		return ModeRequire, nil
	}
	return "", fmt.Errorf("sandbox mode %q is not one of off, auto, require", s)
}

// Network says how far a command's network access reaches.
type Network string

const (
	// NetworkNone is no network at all.
	NetworkNone Network = "none"
	// NetworkLocal is the loopback interface only, which is what tests that
	// start a server on 127.0.0.1 need.
	NetworkLocal Network = "local"
	// NetworkFull is unrestricted.
	NetworkFull Network = "full"
)

func parseNetwork(s string) (Network, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "":
		return "", nil
	case "none", "off", "false", "no":
		return NetworkNone, nil
	case "local", "localhost", "loopback":
		return NetworkLocal, nil
	case "full", "on", "true", "yes":
		return NetworkFull, nil
	}
	return "", fmt.Errorf("network %q is not one of none, local, full", s)
}

// Config is a rules file.
type Config struct {
	Version int `yaml:"version"`
	// Extends is "default" (this file adds to what came before it) or "none"
	// (this file starts from nothing). Empty means "default".
	Extends string `yaml:"extends"`
	Mode    string `yaml:"mode"`
	Network string `yaml:"network"`
	// Checks: verify commands and workflow gates run in the sandbox too.
	Checks *bool `yaml:"checks"`
	// Write lists the paths a command may write. Everything else is
	// read-only.
	Write []string `yaml:"write"`
	// DenyWrite lists paths that stay read-only inside a writable path.
	DenyWrite []string `yaml:"deny_write"`
	// DenyRead lists paths a command cannot see.
	DenyRead []string `yaml:"deny_read"`
	// Read lists paths that are readable again inside a hidden path.
	Read []string  `yaml:"read"`
	Env  EnvConfig `yaml:"env"`
	// SecretFiles lists names of files that usually hold secrets. They are
	// not hidden; uta names the ones in the working directory that can be
	// read. A name that starts with "!" is taken off the list.
	SecretFiles []string `yaml:"secret_files"`
	// Diagnose lists known reasons why a sandbox that is installed does not
	// work on a system, and what to do about each.
	Diagnose []Diagnosis `yaml:"diagnose"`
}

// Diagnosis is one known reason why commands cannot be confined on a
// system. It applies when every condition it names holds; it must name at
// least one.
type Diagnosis struct {
	// Output is text in the message of the failed test command, matched
	// without regard to case.
	Output string `yaml:"output"`
	// File is a file that must exist. With Equals set, its content, without
	// surrounding white space, must be that value.
	File   string  `yaml:"file"`
	Equals *string `yaml:"equals"`
	// Env is a variable that must be set.
	Env string `yaml:"env"`
	// Say names the cause in one sentence; Fix says what to do about it and
	// may have several lines.
	Say string `yaml:"say"`
	Fix string `yaml:"fix"`
}

// EnvConfig is the part of a rules file about environment variables.
type EnvConfig struct {
	// Drop lists name patterns of variables a command does not get.
	Drop []string `yaml:"drop"`
	// Keep lists name patterns that are passed on even when Drop matches.
	Keep []string `yaml:"keep"`
	// Set gives variables a value; placeholders are expanded.
	Set map[string]string `yaml:"set"`
}

// Rules is a validated configuration: the built-in rules with the user's
// and the project's files layered over them.
type Rules struct {
	Mode    Mode
	Network Network
	Checks  bool

	Write, DenyWrite, DenyRead, Read []string

	EnvDrop, EnvKeep []string
	EnvSet           map[string]string

	// SecretFiles are name patterns of files that usually hold secrets.
	SecretFiles []string

	// Diagnose is tried in order when the sandbox does not work.
	Diagnose []Diagnosis

	// Sources lists where the rules came from, for messages.
	Sources []string

	// origin remembers for every path entry where it was written last.
	origin map[string]ruleOrigin
}

// ruleOrigin is where a path entry was written: the name of the source, for
// messages, and its place in the order the sources are read in. When two
// entries name the same path, the one written later decides.
type ruleOrigin struct {
	source string
	layer  int
}

// kindNames are the kinds of path rules as a rules file spells them.
var kindNames = map[ruleKind]string{
	kindWrite: "write", kindDenyWrite: "deny_write", kindDenyRead: "deny_read", kindRead: "read",
}

func originKey(kind ruleKind, entry string) string { return kindNames[kind] + "\x00" + entry }

// sourceOf returns the name of the source a path entry was written in last.
func (r *Rules) sourceOf(kind ruleKind, entry string) string {
	return r.origin[originKey(kind, entry)].source
}

// DefaultRules returns the built-in rules.
func DefaultRules() *Rules {
	r, err := build(layer{name: "built-in rules", data: defaultYAML})
	if err != nil {
		panic("sandbox: built-in rules are not valid: " + err.Error())
	}
	return r
}

// UserFile is the rules file under uta's home.
func UserFile(home string) string { return filepath.Join(home, FileName) }

// ProjectFile is the rules file of the project in workdir.
func ProjectFile(workdir string) string { return filepath.Join(workdir, ".uta", FileName) }

// Load returns the rules for a working directory: the built-in rules, then
// <home>/sandbox.yaml, then <workdir>/.uta/sandbox.yaml, each adding to the
// ones before it.
func Load(workdir, home string) (*Rules, error) {
	if workdir == "" {
		workdir = "."
	}
	layers := []layer{{name: "built-in rules", data: defaultYAML}}
	var files []string
	if home != "" {
		files = append(files, UserFile(home))
	}
	files = append(files, ProjectFile(workdir))
	for _, file := range files {
		data, err := os.ReadFile(file)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("sandbox rules: %w", err)
		}
		layers = append(layers, layer{name: file, data: data})
	}
	return build(layers...)
}

// FromYAML builds rules from the built-in rules and the given files, in
// order.
func FromYAML(files ...[]byte) (*Rules, error) {
	layers := []layer{{name: "built-in rules", data: defaultYAML}}
	for i, data := range files {
		layers = append(layers, layer{name: fmt.Sprintf("file %d", i+1), data: data})
	}
	return build(layers...)
}

type layer struct {
	name string
	data []byte
}

func build(layers ...layer) (*Rules, error) {
	r := &Rules{Mode: ModeAuto, Network: NetworkLocal, Checks: true, EnvSet: map[string]string{}}
	for i, l := range layers {
		cfg, err := parse(l.data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", l.name, err)
		}
		switch strings.ToLower(strings.TrimSpace(cfg.Extends)) {
		case "", "default":
		case "none":
			// Start again from nothing; the settings keep their defaults.
			r = &Rules{Mode: ModeAuto, Network: NetworkLocal, Checks: true, EnvSet: map[string]string{}}
		default:
			return nil, fmt.Errorf("%s: extends: %q is not one of default, none", l.name, cfg.Extends)
		}
		if err := r.apply(cfg, l.name, i); err != nil {
			return nil, fmt.Errorf("%s: %w", l.name, err)
		}
		r.Sources = append(r.Sources, l.name)
	}
	return r, nil
}

func parse(data []byte) (*Config, error) {
	var cfg Config
	if len(bytes.TrimSpace(data)) == 0 {
		return &cfg, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil {
		return nil, err
	}
	if cfg.Version != 0 && cfg.Version != 1 {
		return nil, fmt.Errorf("version %d is not supported (this uta reads version 1)", cfg.Version)
	}
	return &cfg, nil
}

// apply adds one rules file to r. source names the file, for messages, and
// layer is its place in the order the files are read in.
func (r *Rules) apply(cfg *Config, source string, layer int) error {
	mode, err := ParseMode(cfg.Mode)
	if err != nil {
		return err
	}
	if mode != "" {
		r.Mode = mode
	}
	network, err := parseNetwork(cfg.Network)
	if err != nil {
		return err
	}
	if network != "" {
		r.Network = network
	}
	if cfg.Checks != nil {
		r.Checks = *cfg.Checks
	}
	if r.origin == nil {
		r.origin = map[string]ruleOrigin{}
	}
	for _, list := range []struct {
		kind ruleKind
		in   []string
		out  *[]string
	}{
		{kindWrite, cfg.Write, &r.Write},
		{kindDenyWrite, cfg.DenyWrite, &r.DenyWrite},
		{kindDenyRead, cfg.DenyRead, &r.DenyRead},
		{kindRead, cfg.Read, &r.Read},
	} {
		name := kindNames[list.kind]
		for _, entry := range list.in {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				return fmt.Errorf("%s: an entry is empty", name)
			}
			if _, err := filepath.Match(entry, ""); err != nil {
				return fmt.Errorf("%s: %q: %w", name, entry, err)
			}
			*list.out = appendUnique(*list.out, entry)
			// A file that repeats an entry makes it its own: it then decides
			// over what the files between said about the same path.
			r.origin[originKey(list.kind, entry)] = ruleOrigin{source: source, layer: layer}
		}
	}
	for _, list := range []struct {
		name string
		in   []string
		out  *[]string
	}{
		{"env.drop", cfg.Env.Drop, &r.EnvDrop},
		{"env.keep", cfg.Env.Keep, &r.EnvKeep},
	} {
		for _, pat := range list.in {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				return fmt.Errorf("%s: a pattern is empty", list.name)
			}
			if _, err := path.Match(strings.ToUpper(pat), ""); err != nil {
				return fmt.Errorf("%s: %q: %w", list.name, pat, err)
			}
			*list.out = appendUnique(*list.out, pat)
		}
	}
	for _, pat := range cfg.SecretFiles {
		pat = strings.TrimSpace(pat)
		name := strings.TrimPrefix(pat, "!")
		switch {
		case name == "":
			return errors.New("secret_files: a name is empty")
		case strings.ContainsAny(name, `/\`):
			return fmt.Errorf("secret_files: %q is a path; the list holds file names (hide a path with deny_read)", pat)
		}
		if _, err := path.Match(name, ""); err != nil {
			return fmt.Errorf("secret_files: %q: %w", pat, err)
		}
		r.SecretFiles = appendUnique(r.SecretFiles, pat)
	}
	for _, d := range cfg.Diagnose {
		d.Say, d.Fix = strings.TrimSpace(d.Say), strings.TrimSpace(d.Fix)
		if d.Say == "" {
			return errors.New("diagnose: an entry says nothing (say:)")
		}
		if d.Output == "" && d.File == "" && d.Env == "" {
			return fmt.Errorf("diagnose: %q names no condition (output, file or env)", d.Say)
		}
		if d.Equals != nil && d.File == "" {
			return fmt.Errorf("diagnose: %q has equals: without file:", d.Say)
		}
		r.Diagnose = append(r.Diagnose, d)
	}
	names := make([]string, 0, len(cfg.Env.Set))
	for name := range cfg.Env.Set {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if name == "" || strings.ContainsAny(name, "= \t\n\x00") {
			return fmt.Errorf("env.set: %q is not a variable name", name)
		}
		r.EnvSet[name] = cfg.Env.Set[name]
	}
	return nil
}

func appendUnique(list []string, s string) []string {
	for _, have := range list {
		if have == s {
			return list
		}
	}
	return append(list, s)
}

// Template is a commented starter file for `uta sandbox init`.
const Template = `# Sandbox rules for this repository (docs/sandbox.md). They add to uta's
# built-in rules; run 'uta sandbox show' to see the result.
#
# Paths are absolute, start with ~/ or are relative to this repository.
# The deeper path decides. On the same path this file decides over the
# built-in rules and over ~/.uta/sandbox.yaml; within one file a deny decides.
version: 1

# off | auto | require. "require" refuses to run a command that cannot be confined.
# mode: auto

# none | local (this machine only) | full
# network: local

# Verify commands and workflow gates run in the sandbox too.
# checks: true

# More places a command may write. The repository, $TMPDIR and uta's
# sandbox cache are writable already.
# write:
#   - "../shared-fixtures"

# Places inside a writable path that stay read-only.
# deny_write:
#   - "migrations"

# Places a command, and the file tools, cannot see.
# deny_read:
#   - ".env*"
#   - "secrets"

# Places that are readable again although a rule hides them.
# read:
#   - "~/.config/gh"

# Names of files that usually hold secrets, added to uta's own list. Such
# files are not hidden: uta names the ones a model can read here, until you
# hide them (deny_read) or accept them (read). "!name" takes a name off the list.
# secret_files:
#   - "*.token"
#   - "!*.pem"

# env:
#   keep: ["MY_TEST_TOKEN"]     # passed on although its name looks like a secret
#   drop: ["INTERNAL_*"]
#   set:
#     CI: "true"
`
