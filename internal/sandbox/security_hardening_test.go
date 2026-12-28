package sandbox

import (
	"context"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPolicyAlwaysProtectsMCPAndHookConfigs(t *testing.T) {
	work := t.TempDir()
	rules := DefaultRules()
	pol := rules.resolve(Scope{Workdir: work, Tmp: t.TempDir(), Cache: t.TempDir(), UTAHome: t.TempDir()}, nil)
	for _, rel := range []string{
		".uta",
		".mcp.json",
		filepath.Join(".claude", "settings.json"),
		filepath.Join(".claude", "settings.local.json"),
		filepath.Join(".agents", "hooks.json"),
	} {
		target := filepath.Join(work, rel)
		if pol.Writable(target) {
			t.Errorf("%s must always be deny_write in compiled sandbox policy", rel)
		}
	}
}

func TestIsBlockedResolvedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "127.1.2.3", "::1",
		"169.254.169.254", "fe80::1",
		"10.0.0.1", "172.16.0.1", "192.168.1.1", "fc00::1",
		"0.0.0.0", "::",
	}
	for _, s := range blocked {
		if !isBlockedResolvedIP(net.ParseIP(s)) {
			t.Errorf("expected %s to be blocked as private/loopback/link-local", s)
		}
	}
	allowed := []string{"93.184.216.34", "1.1.1.1", "2606:2800:220:1:248:1893:25c8:1946"}
	for _, s := range allowed {
		if isBlockedResolvedIP(net.ParseIP(s)) {
			t.Errorf("expected public IP %s to be allowed", s)
		}
	}
}

func TestBwrapHardeningFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("bwrap is Linux-only")
	}
	root := tree(t, "work/", "home/.ssh/")
	at := func(rel string) string { return filepath.Join(root, filepath.FromSlash(rel)) }
	p := &Policy{Workdir: at("work"), Network: NetworkLocal}
	p.addRule(kindWrite, at("work"))
	p.addRule(kindDenyRead, at("home/.ssh"))
	args, _ := bwrapArgs(p, lookupPath)
	joined := " " + strings.Join(args, " ") + " "
	for _, want := range []string{" --cap-drop ALL ", " --unshare-uts ", " --size 1048576 --tmpfs " + at("home/.ssh") + " "} {
		if !strings.Contains(joined, want) {
			t.Errorf("bwrap args missing %q in: %s", want, joined)
		}
	}
}

func TestUncoveredProviderFiltersUnrelatedSecrets(t *testing.T) {
	t.Setenv("NEBIUS_API_KEY", "v1.supersecretnebiuskey1234567890")
	t.Setenv("TAVILY_API_KEY", "tvly-supersecrettavily123456")
	t.Setenv("OPENAI_API_KEY", "sk-openai-kept-for-codex-1234567890")

	sb := New(Options{UTAHome: t.TempDir()})
	cmd, err := sb.Provider(context.Background(), "codex", t.TempDir(), nil, "echo", "ok")
	if err != nil {
		t.Fatalf("Provider(codex): %v", err)
	}
	envMap := map[string]string{}
	for _, kv := range cmd.Env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			envMap[k] = v
		}
	}
	if _, leaked := envMap["NEBIUS_API_KEY"]; leaked {
		t.Errorf("NEBIUS_API_KEY leaked into uncovered codex provider")
	}
	if _, leaked := envMap["TAVILY_API_KEY"]; leaked {
		t.Errorf("TAVILY_API_KEY leaked into uncovered codex provider")
	}
	if got := envMap["OPENAI_API_KEY"]; got != "sk-openai-kept-for-codex-1234567890" {
		t.Errorf("OPENAI_API_KEY = %q, want preserved for codex", got)
	}
}
