package sandbox

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"runtime"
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
	// NetworkHosts is the loopback interface and the hosts the rules list
	// by name, through a proxy uta runs.
	NetworkHosts Network = "hosts"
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
	case "hosts", "listed", "allowlist":
		return NetworkHosts, nil
	case "full", "on", "true", "yes":
		return NetworkFull, nil
	}
	return "", fmt.Errorf("network %q is not one of none, local, hosts, full", s)
}

// Config is a rules file.
type Config struct {
	Version int `yaml:"version"`
	// Extends is "default" (this file adds to what came before it) or "none"
	// (this file starts from nothing). Empty means "default".
	Extends string `yaml:"extends"`
	Mode    string `yaml:"mode"`
	// Checks: verify commands and workflow gates run in the sandbox too.
	Checks *bool `yaml:"checks"`
	// Access is what a command may touch.
	Access `yaml:",inline"`
	// Providers adds to that for a provider that is a CLI of its own, by
	// the provider's name. The CLI of a provider that has a section here is
	// run in the sandbox, with the rules for commands and these.
	Providers map[string]ProviderConfig `yaml:"providers"`
	// SecretFiles lists names of files that usually hold secrets. They are
	// not hidden; uta names the ones in the working directory that can be
	// read. A name that starts with "!" is taken off the list.
	SecretFiles []string `yaml:"secret_files"`
	// Diagnose lists known reasons why a sandbox that is installed does not
	// work on a system, and what to do about each.
	Diagnose []Diagnosis `yaml:"diagnose"`
}

// Access is the part of a rules file that says what a program may touch:
// the network, paths, the environment. A rules file has one for commands,
// and one for each provider it names.
type Access struct {
	Network string `yaml:"network"`
	// Hosts lists the hosts "network: hosts" reaches, by name: example.com,
	// *.example.com, each with :port or :* if it is not a port of the web.
	Hosts []string `yaml:"hosts"`
	// Write lists the paths that may be written. Everything else is
	// read-only.
	Write []string `yaml:"write"`
	// DenyWrite lists paths that stay read-only inside a writable path.
	DenyWrite []string `yaml:"deny_write"`
	// DenyRead lists paths that cannot be seen.
	DenyRead []string `yaml:"deny_read"`
	// Read lists paths that are readable again inside a hidden path.
	Read []string  `yaml:"read"`
	Env  EnvConfig `yaml:"env"`
	// Seatbelt lists lines that are added to the macOS profile as they are
	// written, for what a path cannot say: a service of the system a
	// program has to reach. Placeholders are expanded.
	Seatbelt []string `yaml:"seatbelt"`
}

// ProviderConfig is the section of a rules file for one provider.
type ProviderConfig struct {
	// Confine says whether the provider's CLI runs in the sandbox. A
	// provider that has a section is confined unless this says no.
	Confine *bool `yaml:"confine"`
	// Systems lists the operating systems (as Go names them: darwin, linux)
	// the section is for. Empty means all. On another system the provider
	// is not confined: rules that were never tried on a system are more
	// likely to lock a CLI out of its own login than to protect anything.
	Systems []string `yaml:"systems"`
	// KeychainUnlessEnv lists environment variable names (e.g.
	// ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY, GOOGLE_API_KEY)
	// that supply explicit API credentials for this provider. When none of
	// the listed variables is set to a non-empty value in the command
	// environment, ~/Library/Keychains is granted read/write access on macOS
	// for interactive OAuth logins; when any listed variable is set, blanket
	// Keychain access is omitted so CI/API-key sessions never expose user
	// Keychain items.
	KeychainUnlessEnv []string `yaml:"keychain_unless_env,omitempty"`
	Access            `yaml:",inline"`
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
	Mode   Mode
	Checks bool

	// access is what a command may touch.
	access

	// Providers holds what the rules add for each provider that is a CLI of
	// its own.
	Providers map[string]*ProviderRules

	// SecretFiles are name patterns of files that usually hold secrets.
	SecretFiles []string

	// Diagnose is tried in order when the sandbox does not work.
	Diagnose []Diagnosis

	// Sources lists where the rules came from, for messages.
	Sources []string

	// Warnings records directives ignored when clamping untrusted
	// repository-local rules to monotonic tightening.
	Warnings []string
}

// access is what a set of rules lets a program touch.
type access struct {
	Network Network
	// Hosts are what "network: hosts" reaches.
	Hosts []string

	Write, DenyWrite, DenyRead, Read []string

	EnvDrop, EnvKeep []string
	EnvSet           map[string]string

	// Seatbelt holds lines for the macOS profile, as they are written.
	Seatbelt []string

	// keychainUnlessEnv holds conditional macOS Keychain bypass env vars
	// copied from a provider section into resolved provider rules. targetOS
	// records the OS the provider rules were resolved for (default runtime.GOOS).
	keychainUnlessEnv []string
	keychainOrigin    ruleOrigin
	targetOS          string

	// origin remembers for every path entry where it was written last.
	origin map[string]ruleOrigin
}

// ProviderRules is what the rules add for one provider.
type ProviderRules struct {
	Confine           bool
	Systems           []string
	KeychainUnlessEnv []string
	keychainOrigin    ruleOrigin
	access
}

// forSystem reports whether the section applies to goos.
func (p *ProviderRules) forSystem(goos string) bool {
	if len(p.Systems) == 0 {
		return true
	}
	for _, system := range p.Systems {
		if strings.EqualFold(system, goos) {
			return true
		}
	}
	return false
}

// here reports whether the section is for the system uta runs on.
func (p *ProviderRules) here() bool {
	return p.forSystem(runtime.GOOS)
}

// forProvider returns the rules for the CLI of a provider: the rules for
// commands with the provider's section added. When the rules do not confine
// the provider, rules is nil and why says why not.
func (r *Rules) forProvider(name string) (rules *Rules, why string) {
	return r.forProviderOn(name, runtime.GOOS)
}

func (r *Rules) forProviderOn(name, goos string) (rules *Rules, why string) {
	p := r.Providers[name]
	switch {
	case p == nil:
		return nil, fmt.Sprintf("the rules have no section for the provider %q (providers: in a rules file)", name)
	case !p.Confine:
		return nil, fmt.Sprintf("the rules say not to confine the provider %q (confine: false)", name)
	case !p.forSystem(goos):
		return nil, fmt.Sprintf("the rules for the provider %q are for %s, and this is %s", name, strings.Join(p.Systems, ", "), goos)
	}
	out := *r
	out.access = r.access.with(&p.access)
	out.access.targetOS = goos
	if len(p.KeychainUnlessEnv) > 0 {
		out.access.keychainUnlessEnv = append([]string(nil), p.KeychainUnlessEnv...)
		out.access.keychainOrigin = p.keychainOrigin
	}
	return &out, ""
}

// with returns a with what b adds. Where both name the same entry, the one
// that was written later counts.
func (a *access) with(b *access) access {
	out := access{
		Network:   a.Network,
		Hosts:     append([]string(nil), a.Hosts...),
		Write:     append([]string(nil), a.Write...),
		DenyWrite: append([]string(nil), a.DenyWrite...),
		DenyRead:  append([]string(nil), a.DenyRead...),
		Read:      append([]string(nil), a.Read...),
		EnvDrop:   append([]string(nil), a.EnvDrop...),
		EnvKeep:   append([]string(nil), a.EnvKeep...),
		Seatbelt:  append([]string(nil), a.Seatbelt...),
		EnvSet:    map[string]string{},
		origin:    map[string]ruleOrigin{},
	}
	if b.Network != "" {
		out.Network = b.Network
	}
	for _, list := range []struct {
		to   *[]string
		from []string
	}{
		{&out.Write, b.Write}, {&out.DenyWrite, b.DenyWrite}, {&out.DenyRead, b.DenyRead}, {&out.Read, b.Read},
		{&out.EnvDrop, b.EnvDrop}, {&out.EnvKeep, b.EnvKeep}, {&out.Seatbelt, b.Seatbelt}, {&out.Hosts, b.Hosts},
	} {
		for _, entry := range list.from {
			*list.to = appendUnique(*list.to, entry)
		}
	}
	for _, m := range []map[string]string{a.EnvSet, b.EnvSet} {
		for name, value := range m {
			out.EnvSet[name] = value
		}
	}
	for _, m := range []map[string]ruleOrigin{a.origin, b.origin} {
		for key, origin := range m {
			have, ok := out.origin[key]
			switch {
			case !ok:
				out.origin[key] = origin
			case !have.untrusted && origin.untrusted:
				// Never let an untrusted layer replace a trusted origin.
			case (have.untrusted && !origin.untrusted) || origin.layer > have.layer:
				out.origin[key] = origin
			}
		}
	}
	return out
}

// ruleOrigin is where a path entry was written: the name of the source, for
// messages, and its place in the order the sources are read in. When two
// entries name the same path, the one written later decides.
type ruleOrigin struct {
	source    string
	layer     int
	untrusted bool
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
//
// Unless workdir is explicitly trusted (via UTA_TRUST_REPO=1 or
// <home>/trusted_repos.json), the project file <workdir>/.uta/sandbox.yaml is
// clamped so it can only monotonically tighten the active policy.
func Load(workdir, home string) (*Rules, error) {
	return LoadWithConfig(workdir, home, "")
}

// LoadWithConfig is Load with an optional explicit user-supplied rules file
// (such as --sandbox-config), loaded as a trusted layer after
// <home>/sandbox.yaml and before <workdir>/.uta/sandbox.yaml.
func LoadWithConfig(workdir, home, configFile string) (*Rules, error) {
	if workdir == "" {
		workdir = "."
	}
	layers := []layer{{name: "built-in rules", data: defaultYAML}}
	var trustedCanon []string
	if home != "" {
		uf := UserFile(home)
		data, err := os.ReadFile(uf)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("sandbox rules: %w", err)
		}
		if err == nil {
			layers = append(layers, layer{name: uf, data: data})
			trustedCanon = append(trustedCanon, normalizeTrustPath(uf))
		}
	}
	if strings.TrimSpace(configFile) != "" {
		data, err := os.ReadFile(configFile)
		if err != nil {
			return nil, fmt.Errorf("sandbox rules: %w", err)
		}
		layers = append(layers, layer{name: configFile, data: data})
		trustedCanon = append(trustedCanon, normalizeTrustPath(configFile))
	}
	pf := ProjectFile(workdir)
	pfCanon := normalizeTrustPath(pf)
	duplicateTrusted := false
	for _, tc := range trustedCanon {
		if sameTrustPath(pfCanon, tc) {
			duplicateTrusted = true
			break
		}
	}
	if !duplicateTrusted {
		data, err := os.ReadFile(pf)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("sandbox rules: %w", err)
		}
		if err == nil {
			layers = append(layers, layer{
				name:      pf,
				data:      data,
				untrusted: !IsRepoTrusted(workdir, home),
			})
		}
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
	name      string
	data      []byte
	untrusted bool
}

// fresh returns rules that say nothing yet, with the settings at their
// defaults.
func fresh() *Rules {
	return &Rules{Mode: ModeAuto, Checks: true, access: access{Network: NetworkLocal}, Providers: map[string]*ProviderRules{}}
}

func modeStrictness(m Mode) int {
	switch m {
	case ModeOff:
		return 0
	case ModeAuto:
		return 1
	case ModeRequire:
		return 2
	default:
		return 1
	}
}

func networkWidth(n Network) int {
	switch n {
	case NetworkNone:
		return 0
	case NetworkLocal:
		return 1
	case NetworkHosts:
		return 2
	case NetworkFull:
		return 3
	default:
		return 1
	}
}

func build(layers ...layer) (*Rules, error) {
	r := fresh()
	for i, l := range layers {
		cfg, err := parse(l.data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", l.name, err)
		}
		switch strings.ToLower(strings.TrimSpace(cfg.Extends)) {
		case "", "default":
		case "none":
			if l.untrusted {
				r.Warnings = appendUnique(r.Warnings, "extends: none ignored")
			} else {
				// Start again from nothing; the settings keep their defaults.
				r = fresh()
			}
		default:
			return nil, fmt.Errorf("%s: extends: %q is not one of default, none", l.name, cfg.Extends)
		}
		if err := r.apply(cfg, l.name, i, l.untrusted); err != nil {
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
// layer is its place in the order the files are read in. When untrusted is
// true, only monotonic tightening directives are applied and weakening
// directives are recorded in r.Warnings.
func (r *Rules) apply(cfg *Config, source string, layer int, untrusted bool) error {
	mode, err := ParseMode(cfg.Mode)
	if err != nil {
		return err
	}
	if mode != "" {
		if untrusted && modeStrictness(mode) < modeStrictness(r.Mode) {
			r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("mode: %s ignored (cannot weaken %s)", mode, r.Mode))
		} else {
			r.Mode = mode
		}
	}
	if cfg.Checks != nil {
		if untrusted && r.Checks && !*cfg.Checks {
			r.Warnings = appendUnique(r.Warnings, "checks: false ignored")
		} else {
			r.Checks = *cfg.Checks
		}
	}
	// What a file says for a provider is read after what it says for
	// commands, so on the same path the provider's section decides.
	if err := r.access.add(&cfg.Access, r.access.Network, source, 2*layer, untrusted, &r.Warnings); err != nil {
		return err
	}
	names := make([]string, 0, len(cfg.Providers))
	for name := range cfg.Providers {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if strings.TrimSpace(name) == "" || name != strings.TrimSpace(name) {
			return fmt.Errorf("providers: %q is not a provider's name", name)
		}
		pc := cfg.Providers[name]
		if pc.Systems != nil {
			for _, system := range pc.Systems {
				if strings.TrimSpace(system) == "" {
					return fmt.Errorf("providers.%s: systems: a name is empty", name)
				}
			}
		}
		if pc.KeychainUnlessEnv != nil {
			for _, envName := range pc.KeychainUnlessEnv {
				if envName == "" || strings.ContainsAny(envName, "= \t\n\x00") {
					return fmt.Errorf("providers.%s: keychain_unless_env: %q is not a variable name", name, envName)
				}
			}
		}
		p := r.Providers[name]
		if untrusted {
			if p == nil {
				// Validate syntax so malformed files still report errors,
				// without creating new provider exemptions from untrusted repos.
				var scratch access
				if err := scratch.add(&pc.Access, r.access.Network, source+", providers."+name, 2*layer+1, false, nil); err != nil {
					return fmt.Errorf("providers.%s: %w", name, err)
				}
				r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("providers.%s ignored", name))
				continue
			}
			if pc.Confine != nil {
				if p.Confine && !*pc.Confine {
					r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("providers.%s: confine: false ignored", name))
				} else {
					p.Confine = *pc.Confine
				}
			}
			if pc.Systems != nil {
				r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("providers.%s: systems ignored", name))
			}
			if pc.KeychainUnlessEnv != nil {
				r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("providers.%s: keychain_unless_env ignored", name))
			}
			baseNet := p.Network
			if baseNet == "" {
				baseNet = r.access.Network
			}
			if err := p.access.add(&pc.Access, baseNet, source+", providers."+name, 2*layer+1, true, &r.Warnings); err != nil {
				return fmt.Errorf("providers.%s: %w", name, err)
			}
			continue
		}
		if p == nil {
			p = &ProviderRules{Confine: true}
			r.Providers[name] = p
		}
		if pc.Confine != nil {
			p.Confine = *pc.Confine
		}
		if pc.Systems != nil {
			p.Systems = pc.Systems
		}
		if pc.KeychainUnlessEnv != nil {
			if len(pc.KeychainUnlessEnv) == 0 {
				p.KeychainUnlessEnv = nil
				p.keychainOrigin = ruleOrigin{}
			} else {
				for _, envName := range pc.KeychainUnlessEnv {
					p.KeychainUnlessEnv = appendUnique(p.KeychainUnlessEnv, envName)
				}
				p.keychainOrigin = ruleOrigin{source: source + ", providers." + name, layer: 2*layer + 1}
			}
		}
		if err := p.access.add(&pc.Access, p.Network, source+", providers."+name, 2*layer+1, false, nil); err != nil {
			return fmt.Errorf("providers.%s: %w", name, err)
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
		if untrusted && strings.HasPrefix(pat, "!") {
			r.Warnings = appendUnique(r.Warnings, fmt.Sprintf("secret_files: %q ignored", pat))
			continue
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
			return fmt.Errorf("diagnose: %q has equals without file", d.Say)
		}
		r.Diagnose = append(r.Diagnose, d)
	}
	return nil
}

// add adds what one rules file says about access. source names where it is
// said, and layer is the place of that in the order things are read in.
// When untrusted is true, weakening directives are ignored and recorded in
// warnings.
func (a *access) add(cfg *Access, baseNet Network, source string, layer int, untrusted bool, warnings *[]string) error {
	warn := func(msg string) {
		if warnings != nil {
			*warnings = appendUnique(*warnings, msg)
		}
	}
	network, err := parseNetwork(cfg.Network)
	if err != nil {
		return err
	}
	narrowedFromFull := false
	if network != "" {
		if untrusted && networkWidth(network) > networkWidth(baseNet) {
			warn(fmt.Sprintf("network: %s ignored (cannot widen %s)", network, baseNet))
		} else {
			if baseNet == NetworkFull && network == NetworkHosts {
				narrowedFromFull = true
			}
			a.Network = network
		}
	}
	for _, entry := range cfg.Hosts {
		entry = strings.TrimSpace(entry)
		if _, err := parseHost(entry); err != nil {
			return fmt.Errorf("hosts: %q: %w", entry, err)
		}
		if untrusted && !narrowedFromFull {
			warn(fmt.Sprintf("hosts: %q ignored", entry))
			continue
		}
		a.Hosts = appendUnique(a.Hosts, strings.ToLower(entry))
	}
	if a.origin == nil {
		a.origin = map[string]ruleOrigin{}
	}
	if a.EnvSet == nil {
		a.EnvSet = map[string]string{}
	}
	for _, list := range []struct {
		kind ruleKind
		in   []string
		out  *[]string
	}{
		{kindWrite, cfg.Write, &a.Write},
		{kindDenyWrite, cfg.DenyWrite, &a.DenyWrite},
		{kindDenyRead, cfg.DenyRead, &a.DenyRead},
		{kindRead, cfg.Read, &a.Read},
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
			if untrusted && (list.kind == kindWrite || list.kind == kindRead) && !isWithinWorkdirEntry(entry) {
				warn(fmt.Sprintf("%s: %q ignored (outside workdir)", name, entry))
				continue
			}
			*list.out = appendUnique(*list.out, entry)
			// A file that repeats an entry makes it its own: it then decides
			// over what the files between said about the same path, unless an
			// untrusted layer tries to overwrite a trusted origin.
			key := originKey(list.kind, entry)
			if have, ok := a.origin[key]; !untrusted || !ok || have.untrusted {
				a.origin[key] = ruleOrigin{source: source, layer: layer, untrusted: untrusted}
			}
		}
	}
	for _, list := range []struct {
		name string
		in   []string
		out  *[]string
		keep bool
	}{
		{"env.drop", cfg.Env.Drop, &a.EnvDrop, false},
		{"env.keep", cfg.Env.Keep, &a.EnvKeep, true},
	} {
		for _, pat := range list.in {
			pat = strings.TrimSpace(pat)
			if pat == "" {
				return fmt.Errorf("%s: a pattern is empty", list.name)
			}
			if _, err := path.Match(strings.ToUpper(pat), ""); err != nil {
				return fmt.Errorf("%s: %q: %w", list.name, pat, err)
			}
			if untrusted && list.keep {
				warn(fmt.Sprintf("env.keep: %q ignored", pat))
				continue
			}
			*list.out = appendUnique(*list.out, pat)
		}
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
		if untrusted {
			warn(fmt.Sprintf("env.set: %q ignored", name))
			continue
		}
		a.EnvSet[name] = cfg.Env.Set[name]
	}
	for _, line := range cfg.Seatbelt {
		line = strings.TrimSpace(line)
		if err := checkSeatbelt(line); err != nil {
			return fmt.Errorf("seatbelt: %q: %w", line, err)
		}
		if untrusted {
			warn("seatbelt rules ignored")
			continue
		}
		a.Seatbelt = appendUnique(a.Seatbelt, line)
	}
	return nil
}

var knownPlaceholders = map[string]bool{
	"home": true, "workdir": true, "tmp": true, "cache": true,
	"uta_home": true, "git_dir": true, "git_common_dir": true,
	"runtime_dir": true, "proxy": true,
}

// isWithinWorkdirEntry reports whether a path rule entry syntactically stays
// inside {workdir} (no absolute path, no ~, no .. traversal, and no
// placeholder pointing outside {workdir}).
func isWithinWorkdirEntry(entry string) bool {
	if entry == "" {
		return false
	}
	if entry == "~" || strings.HasPrefix(entry, "~/") || strings.HasPrefix(entry, `~\`) {
		return false
	}
	check := entry
	if check == "{workdir}" {
		return true
	}
	if rest, ok := strings.CutPrefix(check, "{workdir}/"); ok {
		check = rest
	} else if rest, ok := strings.CutPrefix(check, `{workdir}\`); ok {
		check = rest
	}
	for s := check; ; {
		i := strings.IndexByte(s, '{')
		if i < 0 {
			break
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			break
		}
		if knownPlaceholders[s[i+1:i+j]] {
			return false
		}
		s = s[i+j+1:]
	}
	if filepath.IsAbs(check) || strings.HasPrefix(check, "/") || strings.HasPrefix(check, `\`) {
		return false
	}
	if len(check) >= 2 && check[1] == ':' {
		return false
	}
	cleaned := path.Clean(strings.ReplaceAll(check, `\`, "/"))
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") || strings.HasPrefix(cleaned, "/") {
		return false
	}
	return true
}

// checkSeatbelt reports whether line can be a line of a Seatbelt profile:
// one expression in parentheses that are closed again. A line that is not
// would make the whole profile invalid, and then no command could start.
func checkSeatbelt(line string) error {
	if !strings.HasPrefix(line, "(") {
		return errors.New("a line of a profile starts with (")
	}
	depth, inString := 0, false
	for i := 0; i < len(line); i++ {
		switch c := line[i]; {
		case inString && c == '\\':
			i++
		case c == '"':
			inString = !inString
		case inString:
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 && i != len(line)-1 {
				return errors.New("more than one expression; write one line for each")
			}
			if depth < 0 {
				return errors.New("a ) without its (")
			}
		}
	}
	if inString {
		return errors.New("a string is not closed")
	}
	if depth != 0 {
		return errors.New("a ( is not closed")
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

# none | local (this machine only) | hosts (this machine and the hosts
# listed under hosts:) | full
# network: local
# hosts:
#   - "proxy.golang.org"
#   - "*.npmjs.org"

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

# A provider that is a CLI of its own (docs/sandbox.md). uta has sections
# for claude, agy, codex and gemini on macOS and Linux; a section here adds
# to them or starts one.
# providers:
#   claude:
#     confine: false              # run this CLI as before the sandbox
#   mycli:
#     network: full
#     read: ["~/.mycli"]
#     write: ["~/.mycli/sessions"]
#     env: {keep: ["MYCLI_API_KEY"]}

# env:
#   keep: ["MY_TEST_TOKEN"]     # passed on although its name looks like a secret
#   drop: ["INTERNAL_*"]
#   set:
#     CI: "true"
`
