// Package sandbox confines what a model can do through the tools uta
// executes itself.
//
// A model that may run shell commands can do whatever the user can. Rules
// that match the text of a command do not change that: a command line says
// little about what it will do. The sandbox draws the line where it can be
// enforced, at the operating system:
//
//   - a command runs inside an OS sandbox (Seatbelt on macOS, bubblewrap on
//     Linux) that lets it write only where the rules say, hides the files
//     that hold credentials, and limits the network;
//   - the file tools (read_file, write_file, ...) obey the same path rules,
//     after resolving symbolic links, so they are not a way around it;
//   - the environment a command gets is filtered, so the keys uta itself
//     runs with do not reach it.
//
// What counts as a credential file, which variables are secrets and where
// build tools keep their caches is data (default.yaml), not code.
//
// A provider that is a CLI of its own (claude, agy) executes its own tools.
// There the whole CLI is run in the sandbox, where the rules have a section
// for the provider that gives it back what it cannot work without: its
// login, a place for its conversations, the network to its service.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/unleashtheagents/uta/internal/paths"
)

// MainWorkdirEnv names the variable the engine sets for a subtask that runs
// in a workspace of its own. The rules of the project are the ones of the
// directory the run was started in, not of the copy.
const MainWorkdirEnv = "UTA_MAIN_WORKDIR"

// Options configure a Sandbox.
type Options struct {
	// Mode, when not empty, decides over the mode in the rules files. It
	// carries the --sandbox flag and UTA_SANDBOX.
	Mode Mode
	// UTAHome is uta's home directory: the user's rules file is read from
	// it, the sandbox cache lives in it, and commands cannot read the rest.
	UTAHome string
	// StateDir is where uta's database lives. Commands cannot write it.
	StateDir string
	// Warn receives what a person should be told once per run. nil
	// discards it.
	Warn func(msg string)
}

// Sandbox builds confined commands and answers the file tools' questions.
// One Sandbox serves a whole uta process and is safe for concurrent use. A
// nil *Sandbox is valid and confines nothing.
type Sandbox struct {
	opts Options

	mu     sync.Mutex
	rules  map[string]*loadedRules
	warned map[string]bool
	tmp    string
	// proxy is the way out for commands with "network: hosts"; it is
	// started when the first one needs it.
	proxy *proxy
}

type loadedRules struct {
	rules *Rules
	err   error
}

// New returns a sandbox. Nothing is read or started until it is used.
func New(opts Options) *Sandbox {
	return &Sandbox{opts: opts, rules: map[string]*loadedRules{}, warned: map[string]bool{}}
}

var current atomic.Pointer[Sandbox]

// SetCurrent makes s the sandbox of this process: the one every tool, gate
// and verify command goes through. A front-end sets it once at start-up.
// Being process-wide is the point: a code path that runs a command cannot
// forget to ask for it.
func SetCurrent(s *Sandbox) { current.Store(s) }

// Current returns the sandbox of this process, or nil when none was set.
func Current() *Sandbox { return current.Load() }

// Close removes the private temporary directory.
func (s *Sandbox) Close() {
	if s == nil {
		return
	}
	s.mu.Lock()
	tmp, proxy := s.tmp, s.proxy
	s.tmp, s.proxy = "", nil
	s.mu.Unlock()
	if tmp != "" {
		_ = os.RemoveAll(tmp)
	}
	proxy.close()
}

// wayOut returns the proxy for commands with "network: hosts", starting it
// when this is the first.
func (s *Sandbox) wayOut() (*proxy, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.proxy == nil {
		p, err := startProxy()
		if err != nil {
			return nil, err
		}
		s.proxy = p
	}
	return s.proxy, nil
}

// rulesFor loads the rules of the project a command belongs to. They are
// read once and kept: what a run does must not depend on a rules file that
// changed while it ran.
func (s *Sandbox) rulesFor(workdir string, env []string) (*Rules, error) {
	root := workdir
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, MainWorkdirEnv+"="); ok && v != "" {
			root = v
		}
	}
	root = absolute(root, "")
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.rules[root]; ok {
		return l.rules, l.err
	}
	rules, err := Load(root, s.opts.UTAHome)
	s.rules[root] = &loadedRules{rules: rules, err: err}
	return rules, err
}

func (s *Sandbox) mode(rules *Rules) Mode {
	if s.opts.Mode != "" {
		return s.opts.Mode
	}
	return rules.Mode
}

func (s *Sandbox) warnOnce(key, msg string) {
	s.mu.Lock()
	seen := s.warned[key]
	s.warned[key] = true
	s.mu.Unlock()
	if !seen && s.opts.Warn != nil {
		s.opts.Warn(msg)
	}
}

// tmpDir returns the private temporary directory of this run, creating it
// when create is set. Commands of one run share it, so one can read what
// another left there.
func (s *Sandbox) tmpDir(create bool) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tmp != "" || !create {
		return s.tmp, nil
	}
	dir, err := os.MkdirTemp("", "uta-sandbox-")
	if err != nil {
		return "", fmt.Errorf("sandbox: %w", err)
	}
	s.tmp = dir
	return dir, nil
}

func (s *Sandbox) cacheDir() string {
	if s.opts.UTAHome == "" {
		return ""
	}
	return filepath.Join(s.opts.UTAHome, "sandbox-cache")
}

// policy resolves the rules for one working directory. With commands set
// it also prepares the directories a command needs.
func (s *Sandbox) policy(rules *Rules, workdir string, env []string, commands bool) (*Policy, error) {
	tmp, err := s.tmpDir(commands)
	if err != nil {
		return nil, err
	}
	cache := s.cacheDir()
	if commands && cache != "" {
		if err := os.MkdirAll(cache, 0o755); err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
	}
	userHome, _ := os.UserHomeDir()
	if h := os.Getenv("HOME"); h != "" {
		userHome = h
	}
	var base []string
	if commands {
		base = append(os.Environ(), env...)
	}
	runtimeDir := os.Getenv("XDG_RUNTIME_DIR")
	if runtimeDir == "" && runtime.GOOS == "linux" {
		runtimeDir = fmt.Sprintf("/run/user/%d", os.Geteuid())
	}
	scope := Scope{
		Workdir:    workdir,
		Tmp:        tmp,
		Cache:      cache,
		UTAHome:    s.opts.UTAHome,
		StateDir:   s.opts.StateDir,
		UserHome:   userHome,
		RuntimeDir: runtimeDir,
	}
	var via *proxy
	var right *grant
	if commands && rules.Network == NetworkHosts {
		if via, err = s.wayOut(); err != nil {
			return nil, err
		}
		if right, scope.Proxy, err = via.grantFor(rules.Hosts); err != nil {
			return nil, fmt.Errorf("sandbox: hosts: %w", err)
		}
	}
	pol := rules.resolve(scope, base)
	pol.via, pol.grant = via, right
	return pol, nil
}

// Command is a command ready to run.
type Command struct {
	*exec.Cmd
	// Confined names what confines the command at the operating system:
	// "seatbelt", "bwrap", or "" when nothing does.
	Confined string

	policy  *Policy
	release func()
	// made is when the command was made: what the proxy refused since is
	// what it refused this command, or one that ran beside it.
	made time.Time
	// uncovered is set for the CLI of a provider the rules do not confine.
	uncovered bool
}

// Release frees what was set up for the command. Call it once the command
// has finished, or was never started.
func (c *Command) Release() {
	if c != nil && c.release != nil {
		c.release()
		c.release = nil
	}
}

// Shell returns a command that runs script with the system shell in workdir.
func (s *Sandbox) Shell(ctx context.Context, workdir string, env []string, script string) (*Command, error) {
	shell := "/bin/sh"
	if runtime.GOOS == "windows" {
		shell = "sh"
	}
	return s.Command(ctx, workdir, env, shell, "-c", script)
}

// Label says how the command is confined, for the record: the name of the
// mechanism, "unconfined" when the sandbox is on but this system has
// nothing to confine with, and "" when the sandbox is off.
func (c *Command) Label() string {
	switch {
	case c == nil:
		return ""
	case c.uncovered:
		return "unconfined"
	case c.policy == nil:
		return ""
	case c.Confined != "":
		return c.Confined
	}
	return "unconfined"
}

// Command returns argv as a command that runs in workdir. env is added to
// the environment of this process before the rules filter it.
//
// With the sandbox off the command is exactly what uta ran before the
// sandbox existed. Otherwise it is confined, or, where the system has
// nothing to confine it with, runs with the filtered environment and
// without a terminal; in "require" mode that case is an error instead.
func (s *Sandbox) Command(ctx context.Context, workdir string, env []string, argv ...string) (*Command, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: empty command")
	}
	plain := func() *Command {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = workdir
		return &Command{Cmd: cmd}
	}
	if s == nil {
		return plain(), nil
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return nil, err
	}
	if s.mode(rules) == ModeOff {
		return plain(), nil
	}
	return s.confine(ctx, rules, workdir, env, argv)
}

// Provider returns argv as the command that runs the CLI of the provider
// called name in workdir. env is added to the environment of this process.
//
// A provider that is a CLI of its own runs its own tools: what its model
// does, the CLI does. So the whole CLI runs in the sandbox, with the rules
// for commands and what the rules add for this provider (its own login
// files, the network to its service). The commands it starts inherit that.
//
// Where the rules do not confine the provider (it has no section, or the
// section is not for this system), the CLI runs as it did before the
// sandbox existed; in "require" mode that is an error instead.
func (s *Sandbox) Provider(ctx context.Context, name, workdir string, env []string, argv ...string) (*Command, error) {
	if len(argv) == 0 {
		return nil, errors.New("sandbox: empty command")
	}
	asBefore := func() *Command {
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		cmd.Dir = workdir
		if len(env) > 0 {
			cmd.Env = append(os.Environ(), env...)
		}
		return &Command{Cmd: cmd}
	}
	if s == nil {
		return asBefore(), nil
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return nil, err
	}
	mode := s.mode(rules)
	if mode == ModeOff {
		return asBefore(), nil
	}
	// A model is about to be given this directory, through the CLI's tools.
	s.noteSecrets(rules, workdir, env)
	own, why := rules.forProvider(name)
	if own == nil {
		if mode == ModeRequire {
			return nil, fmt.Errorf("sandbox: a sandbox is required, and %s", why)
		}
		c := asBefore()
		// Even when no OS sandbox profile covers this provider, avoid leaking
		// unrelated secrets into known built-in CLIs, and never leak keys
		// loaded from ~/.uta/credentials.env into arbitrary uncovered CLIs.
		if ownKeys := providerOwnEnvKeys(name); len(ownKeys) > 0 {
			filteredRules := &Rules{
				access: access{
					EnvDrop: append([]string(nil), rules.EnvDrop...),
					EnvKeep: append(append([]string(nil), rules.EnvKeep...), ownKeys...),
				},
			}
			c.Env = filteredRules.environ(append(os.Environ(), env...), map[string]string{"workdir": workdir}, os.TempDir())
		} else if loaded := paths.LoadedCredentialKeys(); len(loaded) > 0 {
			var scrubbed []string
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				if loaded[k] {
					continue
				}
				scrubbed = append(scrubbed, kv)
			}
			c.Env = append(scrubbed, env...)
		}
		c.uncovered = true
		return c, nil
	}
	return s.confine(ctx, own, workdir, env, argv)
}

func providerOwnEnvKeys(name string) []string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "claude":
		return []string{"ANTHROPIC_API_KEY", "ANTHROPIC_*", "CLAUDE_*"}
	case "codex":
		return []string{"OPENAI_API_KEY", "OPENAI_*", "CODEX_*"}
	case "gemini":
		return []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "GEMINI_*", "GOOGLE_CLOUD_*"}
	case "agy":
		return []string{"GEMINI_API_KEY", "GOOGLE_API_KEY", "AGY_*", "ANTIGRAVITY_*"}
	default:
		return nil
	}
}

// confine returns argv as a command under rules, which are on.
func (s *Sandbox) confine(ctx context.Context, rules *Rules, workdir string, env []string, argv []string) (*Command, error) {
	mode := s.mode(rules)
	pol, err := s.policy(rules, workdir, env, true)
	if err != nil {
		return nil, err
	}

	be, missing := working(rules)
	if missing != nil {
		if mode == ModeRequire {
			return nil, fmt.Errorf("sandbox: a sandbox is required, and %s", missing.sentence())
		}
		s.warnOnce("unconfined", "sandbox: commands run unconfined: "+missing.sentence()+
			" Their environment is still filtered and the file tools still follow the rules. --sandbox off silences this.")
		cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
		return finish(&Command{Cmd: cmd, policy: pol, made: time.Now()}), nil
	}

	c := &Command{Confined: be.name, policy: pol, made: time.Now()}
	switch be.name {
	case backendSeatbelt:
		args := append([]string{"-p", seatbeltProfile(pol), "--"}, argv...)
		c.Cmd = exec.CommandContext(ctx, be.bin, args...)
	case backendBwrap:
		release, err := holdDir(filepath.Join(pol.Workdir, ".uta"))
		if err != nil {
			return nil, fmt.Errorf("sandbox: %w", err)
		}
		c.release = release
		// Protected paths that do not exist cannot be mounted over; `uta
		// sandbox show` lists them.
		args, _ := bwrapArgs(pol, lookupPath)
		if pol.via != nil {
			// The sandbox has a network of its own. The command is started
			// through a bridge from that network to the proxy's socket; the
			// bridge is this program, which the rules may hide, and so is
			// shown again, like the socket.
			start, err := bridgeArgv(pol.via.port(), pol.via.socket())
			if err != nil {
				release()
				return nil, err
			}
			self := canon(start[0])
			args = append(args, "--ro-bind", self, self, "--ro-bind", pol.via.dir, pol.via.dir)
			start[0] = self
			argv = append(start, argv...)
		}
		c.Cmd = exec.CommandContext(ctx, be.bin, append(append(args, "--"), argv...)...)
	}
	return finish(c), nil
}

// finish sets what every command of an active sandbox gets.
func finish(c *Command) *Command {
	c.Dir = c.policy.Workdir
	c.Env = c.policy.Env
	c.SysProcAttr = isolateProcess(c.SysProcAttr)
	cmd := c.Cmd
	c.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return killGroup(cmd.Process.Pid)
	}
	// Something the command started may outlive it and keep the output
	// pipe open; do not wait for that forever.
	c.WaitDelay = 2 * time.Second
	return c
}

func lookupPath(target string) (exists, dir, link bool) {
	info, err := os.Lstat(target)
	if err != nil {
		return false, false, false
	}
	return true, info.IsDir(), info.Mode()&os.ModeSymlink != 0
}

// Checks reports whether verify commands and workflow gates of the project
// in workdir run in the sandbox. A rules file that cannot be read counts as
// yes: the command then fails with the reason instead of running unconfined.
func (s *Sandbox) Checks(workdir string, env []string) bool {
	if s == nil {
		return false
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return true
	}
	return s.mode(rules) != ModeOff && rules.Checks
}

// DeniedError is a file tool's request the rules do not allow.
type DeniedError struct {
	Path  string
	Write bool
}

func (e *DeniedError) Error() string {
	if e.Write {
		return fmt.Sprintf("the sandbox does not allow writing %s", e.Path)
	}
	return fmt.Sprintf("the sandbox does not allow reading %s", e.Path)
}

// CheckRead reports whether a file tool working in workdir may read target.
// Symbolic links are resolved first: a link in the working directory that
// points at a hidden file is as unreadable as the file.
func (s *Sandbox) CheckRead(workdir string, env []string, target string) error {
	return s.check(workdir, env, target, false)
}

// CheckWrite is CheckRead for writing.
func (s *Sandbox) CheckWrite(workdir string, env []string, target string) error {
	return s.check(workdir, env, target, true)
}

func (s *Sandbox) check(workdir string, env []string, target string, write bool) error {
	if s == nil {
		return nil
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return err
	}
	if s.mode(rules) == ModeOff {
		return nil
	}
	pol, err := s.policy(rules, workdir, env, false)
	if err != nil {
		return err
	}
	resolved := pol.Resolve(target)
	if write && !pol.Writable(resolved) || !write && !pol.Readable(resolved) {
		return &DeniedError{Path: target, Write: write}
	}
	return nil
}

// Guard answers many questions about paths in one working directory
// without resolving the rules again for each. A nil *Guard allows
// everything.
type Guard struct{ pol *Policy }

// Guard returns the guard for workdir; it is nil when the sandbox is off.
func (s *Sandbox) Guard(workdir string, env []string) (*Guard, error) {
	if s == nil {
		return nil, nil
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return nil, err
	}
	if s.mode(rules) == ModeOff {
		return nil, nil
	}
	pol, err := s.policy(rules, workdir, env, false)
	if err != nil {
		return nil, err
	}
	return &Guard{pol: pol}, nil
}

// Resolve returns target with its symbolic links resolved.
func (g *Guard) Resolve(target string) string {
	if g == nil {
		return target
	}
	return g.pol.Resolve(target)
}

// Readable reports whether target may be read. resolved says that target
// already is what Resolve returns, which saves resolving it again for every
// file of a directory walk.
func (g *Guard) Readable(target string, resolved bool) bool {
	if g == nil {
		return true
	}
	if !resolved {
		target = g.pol.Resolve(target)
	}
	return g.pol.Readable(target)
}

// Describe says in one sentence, for a model, how its commands are
// confined in workdir. It is empty when they are not.
func (s *Sandbox) Describe(workdir string, env []string) string {
	if s == nil {
		return ""
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil || s.mode(rules) == ModeOff {
		return ""
	}
	// This is where a model is given the tools of this working directory,
	// so it is the moment to say what it will be able to read.
	s.noteSecrets(rules, workdir, env)
	if _, missing := working(rules); missing != nil {
		return ""
	}
	return "Commands run in a sandbox: " + limits(rules.Network, rules.Hosts) + " Use $TMPDIR for scratch files."
}

// noteSecrets says, once per project and run, that the working directory
// holds files that look like secrets and that nothing keeps a model from
// reading them. The files are those of workdir; the project is the one the
// rules belong to, so the copies a run works in do not each say it again.
func (s *Sandbox) noteSecrets(rules *Rules, workdir string, env []string) {
	if s.opts.Warn == nil || len(rules.SecretFiles) == 0 {
		return
	}
	s.mu.Lock()
	key := "secrets"
	for i, r := range s.rules {
		if r.rules == rules {
			key += ":" + i
		}
	}
	seen := s.warned[key]
	s.warned[key] = true
	s.mu.Unlock()
	if seen {
		return
	}
	pol, err := s.policy(rules, workdir, env, false)
	if err != nil {
		return
	}
	found := pol.secretFiles(rules.SecretFiles)
	if len(found.Files) == 0 {
		return
	}
	const shown = 3
	names := found.Files
	more := ""
	if len(names) > shown {
		more = fmt.Sprintf(" and %d more", len(names)-shown)
		names = names[:shown]
	}
	count := fmt.Sprintf("%d files here look like secrets and a model can read them", len(found.Files))
	if len(found.Files) == 1 {
		count = "1 file here looks like a secret and a model can read it"
	}
	s.opts.Warn(fmt.Sprintf("sandbox: %s: %s%s. What a model reads goes to its provider. Hide a file with deny_read or accept it with read in %s; `uta sandbox show` lists them.",
		count, strings.Join(names, ", "), more, filepath.Join(".uta", FileName)))
}

func limits(n Network, hosts []string) string {
	net := "the network is limited to this machine."
	switch n {
	case NetworkNone:
		net = "there is no network."
	case NetworkFull:
		net = "the network is open."
	case NetworkHosts:
		if len(hosts) == 0 {
			break
		}
		const shown = 8
		names, more := hosts, ""
		if len(names) > shown {
			names, more = names[:shown], fmt.Sprintf(" and %d more", len(hosts)-shown)
		}
		net = "the network is limited to this machine and, through the proxy in $HTTPS_PROXY, these hosts: " + strings.Join(names, ", ") + more + "."
	}
	return "they can write only where the operator allows (normally the working directory and $TMPDIR), files that hold credentials are hidden, and " + net
}

// Explain says what the rules decide about each target for a command in
// workdir, and which rule decides. It answers for the rules as they are,
// also when the sandbox is off.
func (s *Sandbox) Explain(workdir string, env []string, targets ...string) ([]Explanation, error) {
	return s.ExplainFor("", workdir, env, targets...)
}

// ExplainFor is Explain for the CLI of a provider; an empty name means a
// command.
func (s *Sandbox) ExplainFor(provider, workdir string, env []string, targets ...string) ([]Explanation, error) {
	if s == nil {
		return nil, errors.New("sandbox: there are no rules to explain")
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return nil, err
	}
	if provider != "" {
		own, why := rules.forProvider(provider)
		if own == nil {
			return nil, errors.New("sandbox: " + why)
		}
		rules = own
	}
	pol, err := s.policy(rules, workdir, env, true)
	if err != nil {
		return nil, err
	}
	out := make([]Explanation, 0, len(targets))
	for _, target := range targets {
		out = append(out, pol.Explain(target))
	}
	return out, nil
}

// fileDenials are what a command prints when it was kept from a file, and
// otherDenials what it prints when it was kept from the network.
var (
	fileDenials = []string{
		"operation not permitted", "read-only file system", "permission denied", "eperm", "eacces", "erofs",
	}
	otherDenials = []string{
		"could not resolve host", "name resolution", "no such host", "network is unreachable",
	}
)

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// Hint returns a note to add to the output of a confined command that
// failed in a way the sandbox may have caused, and "" otherwise. A model
// that is not told will try to work around the sandbox instead of the task.
//
// Where the output names a file the rules protect, the note names the file
// and the rule: "the sandbox may be the cause" leaves a model guessing
// which of its steps to change.
func (c *Command) Hint(output string) string {
	if c == nil || c.Confined == "" || c.policy == nil {
		return ""
	}
	blamed := c.policy.blame(output)
	// What the proxy refused while the command ran is known, not guessed.
	refused := c.policy.grant.refusedSince(c.made)
	lower := strings.ToLower(output)
	if len(blamed) == 0 && len(refused) == 0 && !containsAny(lower, fileDenials) && !containsAny(lower, otherDenials) {
		return ""
	}
	note := "[uta sandbox] This command ran in a sandbox: " + limits(c.policy.Network, c.policy.Hosts)
	for _, b := range blamed {
		note += " " + b
	}
	if len(refused) > 0 {
		const shown = 5
		more := ""
		if len(refused) > shown {
			refused, more = refused[:shown], fmt.Sprintf(" and %d more", len(refused)-shown)
		}
		note += " The proxy refused " + strings.Join(refused, ", ") + more + ": not on the list of hosts."
	}
	return note + " If the error above comes from that, do not try to get around it: work inside the working directory, or say which access the task needs."
}

// ProviderNote returns what to add to the error of a provider's CLI that
// failed while it was confined, and "" when it was not confined. A CLI that
// is kept from its login fails with words about logging in, and nothing in
// them points at the sandbox; so whoever reads the failure is told that
// there was one, what it refused if that is known, and how to find out.
func (c *Command) ProviderNote(name, output string) string {
	if c == nil || c.Confined == "" || c.policy == nil {
		return ""
	}
	note := fmt.Sprintf("\n[uta sandbox] The CLI of the provider %q ran in the sandbox (%s).", name, c.Confined)
	for _, b := range c.policy.blame(output) {
		note += " " + b
	}
	if refused := c.policy.grant.refusedSince(c.made); len(refused) > 0 {
		const shown = 5
		more := ""
		if len(refused) > shown {
			refused, more = refused[:shown], fmt.Sprintf(" and %d more", len(refused)-shown)
		}
		note += " The proxy refused " + strings.Join(refused, ", ") + more + ": not on the list of hosts."
	}
	return note + fmt.Sprintf(" If the CLI works outside uta, `uta sandbox exec --provider %s -- <its command>` shows what the sandbox keeps from it, and `confine: false` in its section of the sandbox rules runs it as before.", name)
}

// blameLimits bound the work blame does on the output of one command.
const (
	blameLines    = 200
	blameWords    = 600
	blameFindings = 3
)

// blame looks in the output of a failed command for files the rules
// protect, and returns a sentence for each: which file and which rule. A
// hidden file is named wherever it appears; a file that cannot be written
// only when its line reports a refusal, because most files cannot be
// written and most mentions of them have nothing to do with that.
func (p *Policy) blame(output string) []string {
	lines := strings.Split(output, "\n")
	if len(lines) > blameLines {
		lines = lines[len(lines)-blameLines:]
	}
	var found []string
	words := map[string]bool{}
	paths := map[string]bool{}
	// The end of the output first: that is where the error is.
	for i := len(lines) - 1; i >= 0 && len(found) < blameFindings; i-- {
		lower := strings.ToLower(lines[i])
		refused := containsAny(lower, fileDenials)
		// bubblewrap keeps .uta from being created by holding the name, so
		// there the refusal reads "File exists".
		held := refused || strings.Contains(lower, "file exists")
		for n, word := range strings.FieldsFunc(lines[i], notInAPath) {
			// "/bin/sh: file: Operation not permitted": the line starts with
			// the program that reports, which is not the file it reports.
			reporter := n == 0 && strings.HasSuffix(word, ":")
			word = strings.TrimRight(word, ":.")
			if word == "" || len(word) > 1024 || words[word] {
				continue
			}
			if reporter && isProgram(p.Resolve(word)) {
				continue
			}
			if len(words) >= blameWords || len(found) >= blameFindings {
				return found
			}
			words[word] = true
			e := p.Explain(word)
			if paths[e.Resolved] {
				continue
			}
			var sentence string
			switch {
			case !e.Read.Allowed:
				sentence = fmt.Sprintf("The rules hide %s: %s.", e.Resolved, e.Read.Rule)
			case !e.Write.Allowed && held && e.Write.Rule != nil:
				sentence = fmt.Sprintf("%s can be read but not written: %s.", e.Resolved, e.Write.Rule)
			case !e.Write.Allowed && refused && strings.ContainsRune(word, filepath.Separator):
				sentence = fmt.Sprintf("%s can be read but not written: no rule allows writing there.", e.Resolved)
			default:
				continue
			}
			paths[e.Resolved] = true
			found = append(found, sentence)
		}
	}
	return found
}

// isProgram reports whether path is a file that can be executed.
func isProgram(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// notInAPath reports whether r separates the words of an error message: a
// space, a quote, a bracket. A colon does not: it ends a path in
// "sh: /etc/x: Operation not permitted" and is cut off afterwards.
func notInAPath(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("'\"`‘’“”()[]<>{},;=", r) || r == 0
}

// Status describes the sandbox for one working directory, for people.
type Status struct {
	// Provider is the provider whose CLI the status is for; empty for a
	// command.
	Provider string `json:"provider,omitempty"`
	Mode     Mode   `json:"mode"`
	// Backend is what confines commands here ("seatbelt", "bwrap"), empty
	// when nothing can; Reason then says why.
	Backend  string `json:"backend,omitempty"`
	Confined bool   `json:"confined"`
	Reason   string `json:"reason,omitempty"`
	// NoRules is set when the status is for a provider the rules do not
	// confine; Reason says why not. Nothing else then describes its CLI.
	NoRules bool `json:"no_rules,omitempty"`
	// Cause and Fix are what the rules know about Reason: why this system
	// cannot confine a command, and what to do about it.
	Cause   string  `json:"cause,omitempty"`
	Fix     string  `json:"fix,omitempty"`
	Network Network `json:"network"`
	// Hosts are what "network: hosts" reaches.
	Hosts   []string `json:"hosts,omitempty"`
	Checks  bool     `json:"checks"`
	Workdir string   `json:"workdir"`
	Sources []string `json:"sources"`
	View
	// Unprotected lists paths the rules protect but this system's sandbox
	// cannot, because they do not exist yet: a command could create them.
	Unprotected []string `json:"unprotected,omitempty"`
	// Secrets are the files in the working directory that look like secrets
	// and that no rule decides about.
	Secrets SecretFiles `json:"secret_files"`
	// EnvDropped names the variables of the current environment a command
	// does not get; EnvSet lists the ones it gets a value for.
	EnvDropped []string          `json:"env_dropped"`
	EnvSet     map[string]string `json:"env_set"`
}

// Status reports how commands in workdir are confined. It runs the
// self-test, so "confined" means a probe command really was.
func (s *Sandbox) Status(workdir string, env []string) (Status, error) {
	return s.StatusFor("", workdir, env)
}

// StatusFor is Status for the CLI of a provider; an empty name means a
// command.
func (s *Sandbox) StatusFor(provider, workdir string, env []string) (Status, error) {
	if s == nil {
		return Status{Provider: provider, Mode: ModeOff, Workdir: workdir}, nil
	}
	rules, err := s.rulesFor(workdir, env)
	if err != nil {
		return Status{}, err
	}
	uncovered := ""
	if provider != "" && s.mode(rules) != ModeOff {
		if own, why := rules.forProvider(provider); own != nil {
			rules = own
		} else {
			uncovered = why
		}
	}
	st := Status{Provider: provider, Mode: s.mode(rules), Network: rules.Network, Checks: rules.Checks, Sources: rules.Sources, EnvSet: map[string]string{}}
	if uncovered != "" {
		// The CLI runs as it did before the sandbox existed: nothing of the
		// rules below would describe it.
		st.Reason, st.NoRules = uncovered, true
		st.Workdir = canon(absolute(workdir, ""))
		return st, nil
	}
	pol, err := s.policy(rules, workdir, env, true)
	if err != nil {
		return st, err
	}
	st.Workdir = pol.Workdir
	st.View = pol.View()
	if rules.Network == NetworkHosts {
		st.Hosts = pol.Hosts
	}
	kept := map[string]string{}
	for _, kv := range pol.Env {
		name, value, _ := strings.Cut(kv, "=")
		kept[name] = value
	}
	for _, kv := range append(os.Environ(), env...) {
		name, value, _ := strings.Cut(kv, "=")
		if got, ok := kept[name]; !ok {
			st.EnvDropped = append(st.EnvDropped, name)
		} else if got != value {
			st.EnvSet[name] = got
		}
	}
	for name, value := range kept {
		if _, inherited := os.LookupEnv(name); !inherited {
			st.EnvSet[name] = value
		}
	}
	sort.Strings(st.EnvDropped)
	if st.Mode == ModeOff {
		st.Reason = "the sandbox is off"
		return st, nil
	}
	st.Secrets = pol.secretFiles(rules.SecretFiles)
	be, missing := working(rules)
	if missing != nil {
		st.Reason, st.Cause, st.Fix = missing.reason, missing.cause, missing.fix
		return st, nil
	}
	st.Backend, st.Confined = be.name, true
	if be.name == backendBwrap {
		_, st.Unprotected = bwrapArgs(pol, lookupPath)
	}
	return st, nil
}

const (
	backendSeatbelt = "seatbelt"
	backendBwrap    = "bwrap"
)

// backend is what this system offers to confine a command.
type backend struct {
	name string
	bin  string
	err  error
}

// detect finds the backend. It is a variable so tests can replace it.
var detect = func() backend {
	switch runtime.GOOS {
	case "darwin":
		if _, err := os.Stat(seatbeltPath); err != nil {
			return backend{err: fmt.Errorf("%s is missing", seatbeltPath)}
		}
		return backend{name: backendSeatbelt, bin: seatbeltPath}
	case "linux":
		bin, err := exec.LookPath("bwrap")
		if err != nil {
			return backend{err: errors.New("bubblewrap (bwrap) is not installed")}
		}
		return backend{name: backendBwrap, bin: bin}
	}
	return backend{err: fmt.Errorf("there is no sandbox for %s yet", runtime.GOOS)}
}

// unavailable says why commands cannot be confined on this system.
type unavailable struct {
	// reason is what failed; cause and fix are what the rules know about
	// it, and are empty when they know nothing.
	reason, cause, fix string
}

// sentence is the reason, the cause and where to find the fix, as one line.
func (u *unavailable) sentence() string {
	msg := u.reason + "."
	if u.cause != "" {
		msg += " " + u.cause
	}
	if u.fix != "" {
		msg += " `uta sandbox show` says what to do."
	}
	return msg
}

// working returns the backend that confines commands on this system, or
// why there is none: nothing installed, or what is installed failed its
// self-test.
func working(rules *Rules) (backend, *unavailable) {
	be := detect()
	if be.err == nil {
		be.err = be.selfTest()
	}
	if be.err == nil {
		return be, nil
	}
	missing := &unavailable{reason: be.err.Error()}
	if d := rules.diagnose(missing.reason); d != nil {
		missing.cause, missing.fix = d.Say, d.Fix
		if exe, err := os.Executable(); err == nil {
			missing.fix = strings.ReplaceAll(missing.fix, "{exe}", canon(exe))
		}
	}
	return be, missing
}

// system is what a diagnosis may look at. It is a variable so that tests
// can describe a system they do not run on.
var system = struct {
	readFile func(string) ([]byte, error)
	exists   func(string) bool
	getenv   func(string) string
}{
	readFile: os.ReadFile,
	exists:   func(p string) bool { _, err := os.Lstat(p); return err == nil },
	getenv:   os.Getenv,
}

// diagnose returns the first known reason that applies to a sandbox that
// failed with message, or nil.
func (r *Rules) diagnose(message string) *Diagnosis {
	message = strings.ToLower(message)
	for i := range r.Diagnose {
		d := &r.Diagnose[i]
		if d.Output != "" && !strings.Contains(message, strings.ToLower(d.Output)) {
			continue
		}
		if d.Env != "" && system.getenv(d.Env) == "" {
			continue
		}
		if d.File != "" && d.Equals == nil && !system.exists(d.File) {
			// Only its presence counts; a directory or a file that cannot be
			// read is present too.
			continue
		}
		if d.File != "" && d.Equals != nil {
			data, err := system.readFile(d.File)
			if err != nil || strings.TrimSpace(string(data)) != strings.TrimSpace(*d.Equals) {
				continue
			}
		}
		return d
	}
	return nil
}

var (
	selfTestMu   sync.Mutex
	selfTestDone = map[string]error{}
)

// selfTest confines one probe command and checks that the confinement
// held: the command must be able to write where it may and must fail to
// write where it may not. A sandbox that is installed but does not work
// (uta itself running inside another sandbox, a container without the
// privileges bubblewrap needs) must not be reported as one: a sandbox that
// confines nothing is worse than none, because it is believed.
func (b backend) selfTest() error {
	selfTestMu.Lock()
	defer selfTestMu.Unlock()
	if err, done := selfTestDone[b.bin]; done {
		return err
	}
	err := b.probe()
	selfTestDone[b.bin] = err
	return err
}

func (b backend) probe() error {
	root, err := os.MkdirTemp("", "uta-sandbox-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(root)
	root = canon(root)
	inside, outside := filepath.Join(root, "in"), filepath.Join(root, "out")
	for _, dir := range []string{inside, outside} {
		if err := os.Mkdir(dir, 0o755); err != nil {
			return err
		}
	}
	pol := &Policy{Workdir: inside, Network: NetworkNone}
	pol.addRule(kindWrite, inside)

	script := `echo ok > allowed && { echo no > "$1" ; } 2>/dev/null; exit 0`
	argv := []string{"/bin/sh", "-c", script, "sh", filepath.Join(outside, "denied")}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	switch b.name {
	case backendSeatbelt:
		cmd = exec.CommandContext(ctx, b.bin, append([]string{"-p", seatbeltProfile(pol), "--"}, argv...)...)
	case backendBwrap:
		args, _ := bwrapArgs(pol, lookupPath)
		cmd = exec.CommandContext(ctx, b.bin, append(append(args, "--"), argv...)...)
	default:
		return errors.New("no sandbox")
	}
	cmd.Dir = inside
	out, runErr := cmd.CombinedOutput()
	_, allowedErr := os.Stat(filepath.Join(inside, "allowed"))
	_, deniedErr := os.Stat(filepath.Join(outside, "denied"))
	switch {
	case runErr != nil || allowedErr != nil:
		detail := strings.TrimSpace(string(out))
		if detail == "" && runErr != nil {
			detail = runErr.Error()
		}
		return fmt.Errorf("%s cannot confine a command here (%s)", b.name, firstLine(detail))
	case deniedErr == nil:
		return fmt.Errorf("%s ran a command but did not confine it", b.name)
	}
	return nil
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}
