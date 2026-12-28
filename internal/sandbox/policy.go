package sandbox

import (
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
)

type ruleKind uint8

const (
	kindWrite ruleKind = iota
	kindRead
	kindDenyWrite
	kindDenyRead
)

type pathRule struct {
	path string
	kind ruleKind
	// entry is the rule as it is written and source where it is written,
	// for messages. Both are empty for a rule made in code.
	entry, source string
	// layer is the place of the source in the order the sources are read
	// in: the built-in rules, the user's file, the project's file.
	layer int
	// untrusted is set for rules loaded from an untrusted repo-local file.
	// Untrusted rules can only tighten the trusted baseline, never weaken it.
	untrusted bool
}

// alwaysLayer is the layer of the rules that hold whatever the rules files
// say: no file is read after them.
const alwaysLayer = math.MaxInt

// Always is the source of the rules that hold whatever the rules files say.
const Always = "always, not from a rules file"

// Scope is what the placeholders of a rules file stand for in one command.
type Scope struct {
	// Workdir is the directory the command runs in.
	Workdir string
	// Tmp is the private temporary directory, Cache the sandbox's cache.
	Tmp, Cache string
	// UTAHome is uta's own home; StateDir is where its database lives (a
	// project's .uta directory, or UTAHome).
	UTAHome, StateDir string
	// UserHome is what ~ stands for.
	UserHome string
	// RuntimeDir is $XDG_RUNTIME_DIR.
	RuntimeDir string
	// Proxy is the address of the proxy for "network: hosts", empty with
	// any other network.
	Proxy string
}

// Policy is a set of rules resolved for one working directory: every path
// is absolute and has its symbolic links resolved.
//
// Everything is readable and nothing is writable, except as the rules say.
// For any path the deepest rule that contains it decides. When two rules
// name the same path, the one that was written later decides (the built-in
// rules are read first, then the user's file, then the project's), and when
// both are written in the same place, the deny decides.
type Policy struct {
	Workdir      string
	Network      Network
	Tmp          string
	Cache        string
	GitDir       string
	GitCommonDir string
	// Env is the environment of a command, as KEY=value.
	Env []string
	// Seatbelt holds lines the rules add to the macOS profile.
	Seatbelt []string
	// Hosts are what "network: hosts" reaches.
	Hosts []string
	// grant is the right to reach them through the proxy, and via says
	// where the proxy is; both are nil with any other network.
	grant *grant
	via   *proxy

	rules []pathRule
}

// macOSKeychainPath is the user Keychain directory conditionally opened for
// interactive macOS OAuth provider sessions when no explicit API-key env var
// is configured (see keychain_unless_env in default.yaml).
const macOSKeychainPath = "~/Library/Keychains"

// resolve turns rules into a policy for sc. base is the environment the
// command would otherwise inherit.
func (r *Rules) resolve(sc Scope, base []string) *Policy {
	sc.Workdir = canon(absolute(sc.Workdir, ""))
	p := &Policy{Workdir: sc.Workdir, Network: r.Network, Tmp: canon(sc.Tmp), Cache: canon(sc.Cache)}

	gitDir, gitCommon := gitDirs(sc.Workdir)
	p.GitDir, p.GitCommonDir = canon(gitDir), canon(gitCommon)
	vars := map[string]string{
		"home":           canon(sc.UserHome),
		"workdir":        sc.Workdir,
		"tmp":            p.Tmp,
		"cache":          p.Cache,
		"uta_home":       sc.UTAHome,
		"git_dir":        gitDir,
		"git_common_dir": gitCommon,
		"runtime_dir":    sc.RuntimeDir,
		"proxy":          sc.Proxy,
	}

	p.Env = r.environ(base, vars, p.Tmp)

	fixed := false
	add := func(kind ruleKind, entries ...string) {
		for _, entry := range entries {
			origin := ruleOrigin{source: Always, layer: alwaysLayer}
			if !fixed {
				origin = r.origin[originKey(kind, entry)]
			}
			for _, target := range expandEntry(entry, vars, sc) {
				p.addRuleFrom(kind, target, entry, origin)
			}
		}
	}
	add(kindWrite, r.Write...)
	add(kindRead, r.Read...)
	add(kindDenyWrite, r.DenyWrite...)
	add(kindDenyRead, r.DenyRead...)
	targetOS := r.targetOS
	if targetOS == "" {
		targetOS = runtime.GOOS
	}
	if targetOS == "darwin" && len(r.keychainUnlessEnv) > 0 && !anyEnvSet(p.Env, r.keychainUnlessEnv) {
		for _, target := range expandEntry(macOSKeychainPath, vars, sc) {
			p.addRuleFrom(kindRead, target, macOSKeychainPath, r.keychainOrigin)
			p.addRuleFrom(kindWrite, target, macOSKeychainPath, r.keychainOrigin)
		}
	}
	fixed = true

	// What follows does not depend on any rules file. A command needs
	// somewhere to put temporary files and caches, and it must not be able
	// to change what uta itself reads to decide what a model may do: the
	// permission rules and their hooks, these sandbox rules, the verify
	// guard's rules, and the database the audit ledger lives in.
	add(kindWrite, "{tmp}", "{cache}")
	always := ruleOrigin{source: Always, layer: alwaysLayer}
	p.addRuleFrom(kindDenyWrite, filepath.Join(sc.Workdir, ".uta"), "{workdir}/.uta", always)
	if sc.StateDir != "" {
		p.addRuleFrom(kindDenyWrite, absolute(sc.StateDir, sc.Workdir), "uta's database", always)
	}
	add(kindDenyRead, "{uta_home}")

	for _, line := range r.Seatbelt {
		if line, ok := expandPlaceholders(line, vars); ok {
			p.Seatbelt = append(p.Seatbelt, line)
		}
	}
	p.Hosts = append([]string(nil), r.Hosts...)
	if sc.Proxy != "" {
		// Programs take the way out from these variables. The ones that do
		// not have no other: the sandbox lets nothing else through. What is
		// on this machine is reached directly.
		direct := "localhost,127.0.0.1,::1"
		p.Env = setEnv(p.Env, "HTTPS_PROXY", sc.Proxy, "HTTP_PROXY", sc.Proxy, "https_proxy", sc.Proxy, "http_proxy", sc.Proxy,
			"NO_PROXY", direct, "no_proxy", direct)
	}
	return p
}

// anyEnvSet reports whether any variable in names has a non-empty,
// non-whitespace value in env. Later entries for the same variable override
// earlier ones.
func anyEnvSet(env []string, names []string) bool {
	if len(names) == 0 || len(env) == 0 {
		return false
	}
	want := make(map[string]bool, len(names))
	for _, name := range names {
		want[name] = true
	}
	effective := make(map[string]string, len(names))
	for _, kv := range env {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || !want[name] {
			continue
		}
		effective[name] = value
	}
	for _, value := range effective {
		if strings.TrimSpace(value) != "" {
			return true
		}
	}
	return false
}

// setEnv returns env with the given names set to the given values.
func setEnv(env []string, pairs ...string) []string {
	for i := 0; i+1 < len(pairs); i += 2 {
		name, value := pairs[i], pairs[i+1]
		found := false
		for j, kv := range env {
			if strings.HasPrefix(kv, name+"=") {
				env[j], found = name+"="+value, true
			}
		}
		if !found {
			env = append(env, name+"="+value)
		}
	}
	return env
}

// addRule records a rule for target. A deny also covers the name itself
// when the last element of the path is a symbolic link: otherwise the link
// could be replaced by a real file or directory of the same name.
func (p *Policy) addRule(kind ruleKind, target string) {
	p.addRuleFrom(kind, target, target, ruleOrigin{})
}

// addRuleFrom is addRule for a rule that came from a rules file: entry is
// what the file says and origin where it says it.
func (p *Policy) addRuleFrom(kind ruleKind, target, entry string, origin ruleOrigin) {
	if target == "" {
		return
	}
	resolved := canon(target)
	paths := []string{resolved}
	if kind == kindDenyWrite || kind == kindDenyRead {
		if literal := filepath.Join(canon(filepath.Dir(target)), filepath.Base(target)); literal != resolved {
			paths = append(paths, literal)
		}
	}
	for _, path := range paths {
		rule := pathRule{path: path, kind: kind, entry: entry, source: origin.source, layer: origin.layer, untrusted: origin.untrusted}
		dup := false
		for i, have := range p.rules {
			if have.kind == kind && have.path == path {
				// Two entries that come to the same path: the later one counts,
				// except an untrusted rule never replaces a trusted rule.
				if !(!have.untrusted && rule.untrusted) && ((have.untrusted && !rule.untrusted) || rule.layer > have.layer) {
					p.rules[i] = rule
				}
				dup = true
				break
			}
		}
		if !dup {
			p.rules = append(p.rules, rule)
		}
	}
}

// expandEntry turns one entry of a rules file into absolute paths: none
// when a placeholder has no value, several when it is a pattern.
func expandEntry(entry string, vars map[string]string, sc Scope) []string {
	entry, ok := expandPlaceholders(entry, vars)
	if !ok {
		return nil
	}
	if entry == "~" || strings.HasPrefix(entry, "~/") {
		if sc.UserHome == "" {
			return nil
		}
		entry = filepath.Join(sc.UserHome, strings.TrimPrefix(entry, "~"))
	}
	entry = absolute(entry, sc.Workdir)
	if !strings.ContainsAny(entry, "*?[") {
		return []string{entry}
	}
	matches, err := filepath.Glob(entry)
	if err != nil {
		return nil
	}
	sort.Strings(matches)
	return matches
}

// expandPlaceholders replaces {name}; ok is false when a name is unknown or
// has no value here.
func expandPlaceholders(s string, vars map[string]string) (string, bool) {
	var b strings.Builder
	for {
		i := strings.IndexByte(s, '{')
		if i < 0 {
			b.WriteString(s)
			return b.String(), true
		}
		j := strings.IndexByte(s[i:], '}')
		if j < 0 {
			b.WriteString(s)
			return b.String(), true
		}
		value, known := vars[s[i+1:i+j]]
		if !known {
			// Not a placeholder: a path may contain braces.
			b.WriteString(s[:i+j+1])
			s = s[i+j+1:]
			continue
		}
		if value == "" {
			return "", false
		}
		b.WriteString(s[:i])
		b.WriteString(value)
		s = s[i+j+1:]
	}
}

func absolute(p, base string) string {
	if p == "" {
		p = "."
	}
	if !filepath.IsAbs(p) {
		if base == "" {
			if abs, err := filepath.Abs(p); err == nil {
				return abs
			}
		}
		p = filepath.Join(base, p)
	}
	return filepath.Clean(p)
}

// canon resolves the symbolic links of p. For a path that does not exist
// yet, the part that does exist is resolved and the rest appended: the OS
// checks the path a file would really get.
func canon(p string) string {
	if p == "" {
		return ""
	}
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; {
		if resolved, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

// foldCase is true where the usual file system does not tell A from a.
var foldCase = runtime.GOOS == "darwin" || runtime.GOOS == "windows"

// within reports whether p is root or lies below it.
func within(p, root string) bool {
	if foldCase {
		p, root = strings.ToLower(p), strings.ToLower(root)
	}
	if p == root {
		return true
	}
	if !strings.HasSuffix(root, string(filepath.Separator)) {
		root += string(filepath.Separator)
	}
	return strings.HasPrefix(p, root)
}

// Readable reports whether a command may read p. p must be absolute with
// its symbolic links resolved (see Resolve).
func (p *Policy) Readable(target string) bool {
	allowed, _ := p.decideRead(target)
	return allowed
}

// decideRead is Readable with the rule that decided, which is nil when no
// rule names the path or a directory above it.
func (p *Policy) decideRead(target string) (allowed bool, by *pathRule) {
	if ok, trustedBy := p.decideReadSet(target, true); !ok {
		return false, trustedBy
	}
	return p.decideReadSet(target, false)
}

func (p *Policy) decideReadSet(target string, trustedOnly bool) (allowed bool, by *pathRule) {
	allowed = true
	for i := range p.rules {
		r := &p.rules[i]
		if trustedOnly && r.untrusted {
			continue
		}
		if r.kind == kindDenyWrite || !within(target, r.path) {
			continue
		}
		if deny := r.kind == kindDenyRead; outranks(r, deny, by, !allowed) {
			allowed, by = !deny, r
		}
	}
	return allowed, by
}

// outranks reports whether rule r, which denies or allows, decides over
// the rule that decided so far: Always rules beat file rules regardless of
// depth, then the deeper path, then the rule that was written later, then
// the deny.
func outranks(r *pathRule, deny bool, best *pathRule, bestDenies bool) bool {
	switch {
	case best == nil:
		return true
	case (r.layer == alwaysLayer) != (best.layer == alwaysLayer):
		return r.layer == alwaysLayer
	case len(r.path) != len(best.path):
		return len(r.path) > len(best.path)
	case r.layer != best.layer:
		return r.layer > best.layer
	}
	return deny && !bestDenies
}

// Writable reports whether a command may write p. A hidden path is not
// writable either.
func (p *Policy) Writable(target string) bool {
	allowed, _ := p.decideWrite(target)
	return allowed
}

// decideWrite is Writable with the rule that decided.
func (p *Policy) decideWrite(target string) (allowed bool, by *pathRule) {
	if ok, trustedBy := p.decideWriteSet(target, true); !ok {
		return false, trustedBy
	}
	return p.decideWriteSet(target, false)
}

func (p *Policy) decideWriteSet(target string, trustedOnly bool) (allowed bool, by *pathRule) {
	for i := range p.rules {
		r := &p.rules[i]
		if trustedOnly && r.untrusted {
			continue
		}
		if r.kind == kindRead || !within(target, r.path) {
			continue
		}
		if deny := r.kind != kindWrite; outranks(r, deny, by, by != nil && !allowed) {
			allowed, by = !deny, r
		}
	}
	return allowed, by
}

// RuleRef names a rule in words a person can find in a rules file.
type RuleRef struct {
	// Kind is write, deny_write, read or deny_read.
	Kind string `json:"kind"`
	// Entry is the rule as it is written, Path the path it names here.
	Entry string `json:"entry"`
	Path  string `json:"path"`
	// Source is where it is written: "built-in rules", a file, or Always.
	Source string `json:"source"`
}

func (r *RuleRef) String() string {
	if r.Source == "" {
		return fmt.Sprintf("%s %q", r.Kind, r.Entry)
	}
	return fmt.Sprintf("%s %q (%s)", r.Kind, r.Entry, r.Source)
}

// Verdict is what the rules decide about reading or writing one path. Rule
// is the rule that decided; it is nil when none names the path or a
// directory above it, and then what holds without rules holds: the path
// can be read and cannot be written.
type Verdict struct {
	Allowed bool     `json:"allowed"`
	Rule    *RuleRef `json:"rule,omitempty"`
}

// Explanation is what the rules decide about one path, and why.
type Explanation struct {
	// Path is the path as it was asked about; Resolved is absolute, with
	// symbolic links resolved, which is what the rules are applied to.
	Path     string  `json:"path"`
	Resolved string  `json:"resolved"`
	Read     Verdict `json:"read"`
	Write    Verdict `json:"write"`
}

// Explain says what the policy decides about target and which rules decide.
func (p *Policy) Explain(target string) Explanation {
	e := Explanation{Path: target, Resolved: p.Resolve(target)}
	ref := func(r *pathRule) *RuleRef {
		if r == nil {
			return nil
		}
		return &RuleRef{Kind: kindNames[r.kind], Entry: r.entry, Path: r.path, Source: r.source}
	}
	var by *pathRule
	e.Read.Allowed, by = p.decideRead(e.Resolved)
	// A rule that makes a path writable also makes it readable, but it is
	// only the reason the path can be read where something would hide it.
	if by != nil && by.kind == kindWrite && !p.hides(e.Resolved) {
		by = nil
	}
	e.Read.Rule = ref(by)
	e.Write.Allowed, by = p.decideWrite(e.Resolved)
	e.Write.Rule = ref(by)
	return e
}

// hides reports whether some rule hides target or a directory above it,
// whatever a deeper rule then decides.
func (p *Policy) hides(target string) bool {
	for _, r := range p.rules {
		if r.kind == kindDenyRead && within(target, r.path) {
			return true
		}
	}
	return false
}

// Resolve returns target as the policy sees it: absolute, relative to the
// working directory when it is not, with symbolic links resolved.
func (p *Policy) Resolve(target string) string {
	return canon(absolute(target, p.Workdir))
}

// paths returns every path a rule names, parents before children. Both
// enforcers apply them in this order, so the rule for a child is applied
// after the rule for its parent and overrides it.
func (p *Policy) paths() []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range p.rules {
		if !seen[r.path] {
			seen[r.path] = true
			out = append(out, r.path)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if len(out[i]) != len(out[j]) {
			return len(out[i]) < len(out[j])
		}
		return out[i] < out[j]
	})
	return out
}

// guardedParents returns the writable directories above a path that is
// protected. A rule that names a path stops protecting the file when a
// directory above it is renamed, so these must stay where they are.
func (p *Policy) guardedParents() []string {
	seen := map[string]bool{}
	var out []string
	for _, target := range p.paths() {
		if p.Writable(target) {
			continue
		}
		for dir := filepath.Dir(target); dir != filepath.Dir(dir) && p.Writable(dir); dir = filepath.Dir(dir) {
			if !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
		}
	}
	sort.Strings(out)
	return out
}

// hiddenParents returns the hidden directories above a path that is
// readable. Tools that walk a path from the top (mkdir -p, realpath) look
// at each of them; they may see that the directory exists, and nothing more.
func (p *Policy) hiddenParents() []string {
	seen := map[string]bool{}
	var out []string
	for _, target := range p.paths() {
		if !p.Readable(target) {
			continue
		}
		for dir := filepath.Dir(target); dir != filepath.Dir(dir); dir = filepath.Dir(dir) {
			if !p.Readable(dir) && !seen[dir] {
				seen[dir] = true
				out = append(out, dir)
			}
		}
	}
	sort.Strings(out)
	return out
}

// View is a policy as lists, for people.
type View struct {
	Writable []string `json:"writable"`
	ReadOnly []string `json:"read_only"`
	Hidden   []string `json:"hidden"`
}

// View lists what the policy makes writable, what it keeps read-only inside
// a writable path, and what it hides. Paths that do not exist are left out
// of the last two: there is nothing to protect.
func (p *Policy) View() View {
	var v View
	for _, target := range p.paths() {
		_, err := os.Lstat(target)
		exists := err == nil
		switch {
		case !p.Readable(target):
			if exists {
				v.Hidden = append(v.Hidden, target)
			}
		case p.Writable(target):
			if target == p.Workdir {
				v.Writable = append([]string{target}, v.Writable...)
			} else {
				v.Writable = append(v.Writable, target)
			}
		default:
			if parent := filepath.Dir(target); exists && parent != target && p.Writable(parent) {
				v.ReadOnly = append(v.ReadOnly, target)
			}
		}
	}
	return v
}

// gitDirs finds the git directory of the repository dir is in, and the
// directory shared by all its worktrees. Both are empty outside a
// repository. It reads what git wrote and does not run git.
func gitDirs(dir string) (gitDir, commonDir string) {
	for {
		dotgit := filepath.Join(dir, ".git")
		if info, err := os.Lstat(dotgit); err == nil {
			if info.IsDir() {
				return dotgit, dotgit
			}
			data, err := os.ReadFile(dotgit)
			if err != nil {
				return "", ""
			}
			line := strings.TrimSpace(strings.SplitN(string(data), "\n", 2)[0])
			target, ok := strings.CutPrefix(line, "gitdir:")
			if !ok {
				return "", ""
			}
			gitDir = absolute(strings.TrimSpace(target), dir)
			commonDir = gitDir
			if data, err := os.ReadFile(filepath.Join(gitDir, "commondir")); err == nil {
				commonDir = absolute(strings.TrimSpace(string(data)), gitDir)
			}
			return gitDir, commonDir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ""
		}
		dir = parent
	}
}

// environ returns the environment of a sandboxed command: base without the
// variables the rules drop, with the ones they set.
func (r *Rules) environ(base []string, vars map[string]string, tmp string) []string {
	matches := func(patterns []string, name string) bool {
		name = strings.ToUpper(name)
		for _, pat := range patterns {
			if ok, _ := path.Match(strings.ToUpper(pat), name); ok {
				return true
			}
		}
		return false
	}
	index := map[string]int{}
	var out []string
	put := func(name, value string) {
		if i, ok := index[name]; ok {
			out[i] = name + "=" + value
			return
		}
		index[name] = len(out)
		out = append(out, name+"="+value)
	}
	for _, kv := range base {
		name, value, ok := strings.Cut(kv, "=")
		if !ok || name == "" {
			continue
		}
		if matches(r.EnvDrop, name) && !matches(r.EnvKeep, name) {
			continue
		}
		put(name, value)
	}
	names := make([]string, 0, len(r.EnvSet))
	for name := range r.EnvSet {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if value, ok := expandPlaceholders(r.EnvSet[name], vars); ok {
			put(name, value)
		}
	}
	if tmp != "" {
		put("TMPDIR", tmp)
	}
	return out
}
