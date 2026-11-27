package sandbox

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestHostEntries(t *testing.T) {
	for _, bad := range []string{
		"", "   ", "https://example.com", "example.com/path", "user@example.com", "exa mple.com",
		"example.com:0", "example.com:70000", "example.com:https", "*", "*.", "ex*mple.com", "*.*.example.com", "example.*",
	} {
		if r, err := parseHost(bad); err == nil {
			t.Errorf("%q was read as %+v", bad, r)
		}
	}
	for entry, c := range map[string]struct {
		yes, no []string
	}{
		"example.com": {
			yes: []string{"example.com:443", "example.com:80", "EXAMPLE.com:443", "example.com.:443"},
			no:  []string{"www.example.com:443", "example.org:443", "example.com:8443", "notexample.com:443", "example.com.evil.test:443", "example.com"},
		},
		"*.example.com": {
			yes: []string{"www.example.com:443", "a.b.example.com:80"},
			no:  []string{"example.com:443", "wwwexample.com:443", "www.example.com:8080", "example.com.evil.test:443"},
		},
		"Example.COM:8443": {
			yes: []string{"example.com:8443"},
			no:  []string{"example.com:443", "example.com:80"},
		},
		"*.example.com:*": {
			yes: []string{"db.example.com:5432", "www.example.com:443"},
			no:  []string{"example.com:5432"},
		},
		"10.0.0.7:5432": {
			yes: []string{"10.0.0.7:5432"},
			no:  []string{"10.0.0.7:443", "10.0.0.70:5432"},
		},
		"[::1]:8080": {
			yes: []string{"[::1]:8080"},
			no:  []string{"[::1]:443", "[::2]:8080"},
		},
	} {
		list, err := parseHosts([]string{entry})
		if err != nil {
			t.Errorf("%q: %v", entry, err)
			continue
		}
		for _, target := range c.yes {
			if !list.allows(target) {
				t.Errorf("%q does not allow %s", entry, target)
			}
		}
		for _, target := range c.no {
			if list.allows(target) {
				t.Errorf("%q allows %s", entry, target)
			}
		}
	}
	if (hostList{}).allows("example.com:443") {
		t.Error("an empty list allows a host")
	}
}

func TestHostsSetting(t *testing.T) {
	r := mustRules(t, "network: hosts\nhosts: [Example.com, '*.npmjs.org']\n", "hosts: [proxy.golang.org, example.com]\n")
	if r.Network != NetworkHosts || strings.Join(r.Hosts, " ") != "example.com *.npmjs.org proxy.golang.org" {
		t.Errorf("network=%s hosts=%v", r.Network, r.Hosts)
	}
	// A provider's section has a list of its own, added to the one for
	// commands.
	r = mustRules(t, "hosts: [example.com]\nproviders: {cli: {network: hosts, hosts: [api.cli.test]}}\n")
	own, why := r.forProvider("cli")
	if own == nil {
		t.Fatal(why)
	}
	if own.Network != NetworkHosts || strings.Join(own.Hosts, " ") != "example.com api.cli.test" || r.Network != NetworkLocal || len(r.Hosts) != 1 {
		t.Errorf("for the provider: network=%s hosts=%v; for commands: network=%s hosts=%v", own.Network, own.Hosts, r.Network, r.Hosts)
	}
	for name, src := range map[string]string{
		"an address of a page": "hosts: ['https://example.com/x']\n",
		"empty":                "hosts: ['']\n",
		"a bad port":           "hosts: ['example.com:x']\n",
		"in a section":         "providers: {cli: {hosts: ['a/b']}}\n",
		"a network not known":  "network: some\n",
	} {
		if _, err := FromYAML([]byte(src)); err == nil {
			t.Errorf("%s: no error for %q", name, src)
		}
	}
	if r := mustRules(t, "extends: none\n"); len(r.Hosts) != 0 {
		t.Errorf("extends: none keeps %v", r.Hosts)
	}
}

// internet stands in for the internet: every name leads to one of the
// given servers, by "host:port".
func internet(p *proxy, servers map[string]string) {
	p.dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		real, ok := servers[addr]
		if !ok {
			return nil, fmt.Errorf("no such host in this test: %s", addr)
		}
		return (&net.Dialer{}).DialContext(ctx, network, real)
	}
}

// through returns a client that reaches everything through the proxy at
// proxyURL.
func through(t *testing.T, proxyURL string) *http.Client {
	t.Helper()
	u, err := url.Parse(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{Proxy: http.ProxyURL(u), TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, DisableKeepAlives: true}
	t.Cleanup(tr.CloseIdleConnections)
	return &http.Client{Transport: tr, Timeout: 20 * time.Second}
}

func body(t *testing.T, resp *http.Response, err error) (int, string) {
	t.Helper()
	if err != nil {
		return 0, err.Error()
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(data)
}

func TestProxyLetsListedHostsThrough(t *testing.T) {
	var seen http.Header
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = r.Header.Clone()
		fmt.Fprintf(w, "plain %s %s", r.Host, r.URL.RequestURI())
	}))
	defer plain.Close()
	secure := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "secure "+r.Host) }))
	defer secure.Close()

	p, err := startProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	internet(p, map[string]string{
		"allowed.test:80":    plain.Listener.Addr().String(),
		"allowed.test:443":   secure.Listener.Addr().String(),
		"sub.wild.test:443":  secure.Listener.Addr().String(),
		"other.test:80":      plain.Listener.Addr().String(),
		"allowed.test:8080":  plain.Listener.Addr().String(),
		"unlisted.test:443":  secure.Listener.Addr().String(),
		"unreachable.test:1": "127.0.0.1:1",
	})
	g, proxyURL, err := p.grantFor([]string{"allowed.test", "*.wild.test", "unreachable.test:1"})
	if err != nil {
		t.Fatal(err)
	}
	client := through(t, proxyURL)
	started := time.Now()

	resp, err := client.Get("http://allowed.test/path?q=1")
	if code, text := body(t, resp, err); code != 200 || text != "plain allowed.test /path?q=1" {
		t.Errorf("a listed host, not encrypted: %d %q", code, text)
	}
	if seen.Get("Proxy-Authorization") != "" {
		t.Error("the token of the proxy was passed on to the server")
	}
	resp, err = client.Get("https://allowed.test/")
	if code, text := body(t, resp, err); code != 200 || text != "secure allowed.test" {
		t.Errorf("a listed host, encrypted: %d %q", code, text)
	}
	resp, err = client.Get("https://sub.wild.test/")
	if code, text := body(t, resp, err); code != 200 || text != "secure sub.wild.test" {
		t.Errorf("a host below a listed name: %d %q", code, text)
	}

	// Not on the list: refused, with words the note for a failed command
	// recognises, and remembered.
	resp, err = client.Get("http://other.test/")
	if code, text := body(t, resp, err); code != http.StatusForbidden || !strings.Contains(text, "uta sandbox") || !strings.Contains(text, "other.test:80") {
		t.Errorf("a host that is not listed, not encrypted: %d %q", code, text)
	}
	if _, err = client.Get("https://unlisted.test/"); err == nil || !strings.Contains(err.Error(), "Forbidden") {
		t.Errorf("a host that is not listed, encrypted: %v", err)
	}
	// A listed host on a port that is not: the list is about hosts and
	// ports.
	resp, err = client.Get("http://allowed.test:8080/")
	if code, _ := body(t, resp, err); code != http.StatusForbidden {
		t.Errorf("a listed host on another port: %d", code)
	}
	if got := strings.Join(g.refusedSince(started), " "); got != "other.test:80 unlisted.test:443 allowed.test:8080" {
		t.Errorf("refused = %q", got)
	}
	if got := g.refusedSince(time.Now().Add(time.Hour)); len(got) != 0 {
		t.Errorf("refused in the future: %v", got)
	}
	// A listed host that cannot be reached is the network's fault, not a
	// refusal.
	resp, err = client.Get("http://unreachable.test:1/")
	if code, text := body(t, resp, err); code != http.StatusBadGateway || !strings.Contains(text, "cannot reach") {
		t.Errorf("a listed host that is down: %d %q", code, text)
	}
}

func TestProxyNeedsTheToken(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, "ok") }))
	defer server.Close()
	p, err := startProxy()
	if err != nil {
		t.Fatal(err)
	}
	defer p.close()
	internet(p, map[string]string{"a.test:80": server.Listener.Addr().String(), "b.test:80": server.Listener.Addr().String()})

	forA, urlA, err := p.grantFor([]string{"a.test"})
	if err != nil {
		t.Fatal(err)
	}
	forB, urlB, _ := p.grantFor([]string{"b.test"})
	again, urlAgain, _ := p.grantFor([]string{"a.test"})
	if forA == forB || urlA == urlB || again != forA || urlAgain != urlA {
		t.Fatal("one list, one grant; another list, another grant")
	}

	bare := fmt.Sprintf("http://127.0.0.1:%d", p.port())
	for name, proxyURL := range map[string]string{
		"no token":    bare,
		"wrong token": strings.Replace(urlA, forA.token, strings.Repeat("0", len(forA.token)), 1),
		"empty token": strings.Replace(urlA, forA.token, "", 1),
	} {
		resp, err := through(t, proxyURL).Get("http://a.test/")
		if code, _ := body(t, resp, err); code != http.StatusProxyAuthRequired {
			t.Errorf("%s: status %d, want %d", name, code, http.StatusProxyAuthRequired)
		}
	}
	// The token of one list does not open another.
	resp, err := through(t, urlA).Get("http://b.test/")
	if code, _ := body(t, resp, err); code != http.StatusForbidden {
		t.Errorf("the token for a.test reached b.test: %d", code)
	}
	resp, err = through(t, urlB).Get("http://b.test/")
	if code, text := body(t, resp, err); code != 200 || text != "ok" {
		t.Errorf("the token for b.test: %d %q", code, text)
	}

	// A request that is not one to a proxy.
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", p.port()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	auth := base64.StdEncoding.EncodeToString([]byte("uta:" + forA.token))
	fmt.Fprintf(conn, "GET /etc/passwd HTTP/1.1\r\nHost: a.test\r\nProxy-Authorization: Basic %s\r\n\r\n", auth)
	status, _ := bufio.NewReader(conn).ReadString('\n')
	if !strings.Contains(status, "400") {
		t.Errorf("a request without an address: %q", status)
	}
}

func TestHostsNetworkInThePolicy(t *testing.T) {
	work := tree(t, "a.txt")
	base := []string{"PATH=/bin", "HTTPS_PROXY=http://corp.test:3128", "NO_PROXY=corp.test"}
	const proxyURL = "http://uta:token@127.0.0.1:4321"

	r := mustRules(t, "network: hosts\nhosts: [example.com]\nenv: {set: {TOOL_PROXY: '{proxy}', ALWAYS: yes}}\n")
	p := r.resolve(Scope{Workdir: work, Proxy: proxyURL}, base)
	env := map[string]string{}
	for _, kv := range p.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	for _, name := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy", "TOOL_PROXY"} {
		if env[name] != proxyURL {
			t.Errorf("%s = %q, want the proxy", name, env[name])
		}
	}
	if !strings.Contains(env["NO_PROXY"], "127.0.0.1") || env["no_proxy"] != env["NO_PROXY"] || strings.Contains(env["NO_PROXY"], "corp.test") {
		t.Errorf("NO_PROXY = %q, no_proxy = %q", env["NO_PROXY"], env["no_proxy"])
	}
	if strings.Join(p.Hosts, " ") != "example.com" {
		t.Errorf("hosts = %v", p.Hosts)
	}

	// With any other network the variables are whatever they were: a proxy
	// the user's own network needs is not uta's to change.
	r = mustRules(t, "network: full\nenv: {set: {TOOL_PROXY: '{proxy}', ALWAYS: yes}}\n")
	p = r.resolve(Scope{Workdir: work}, base)
	joined := strings.Join(p.Env, "\n")
	if !strings.Contains(joined, "HTTPS_PROXY=http://corp.test:3128") || !strings.Contains(joined, "NO_PROXY=corp.test") ||
		strings.Contains(joined, "TOOL_PROXY") || !strings.Contains(joined, "ALWAYS=yes") {
		t.Errorf("environment with network: full = %q", p.Env)
	}

	hosts := mustRules(t, "network: hosts\nhosts: [example.com]\n").resolve(Scope{Workdir: work, Proxy: proxyURL}, nil)
	profile := seatbeltProfile(hosts)
	if !strings.Contains(profile, `(remote ip "localhost:*")`) || strings.Contains(profile, "(allow network*)") || !strings.Contains(profile, "com.apple.trustd") {
		t.Errorf("the profile for network: hosts must open this machine only, and let certificates be checked:\n%s", profile)
	}
	if args, _ := bwrapArgs(hosts, lookupPath); !strings.Contains(strings.Join(args, " "), "--unshare-net") {
		t.Error("network: hosts must give the sandbox a network of its own")
	}
}

func TestHostsAreSaidWhereTheNetworkIs(t *testing.T) {
	work := tree(t, ".uta/sandbox.yaml")
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte("network: hosts\nhosts: [example.com, '*.golang.org']\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fakeBackend(t, backend{name: backendSeatbelt, bin: seatbeltPath})
	selfTestMu.Lock()
	selfTestDone[seatbeltPath] = nil
	selfTestMu.Unlock()
	t.Cleanup(func() { selfTestMu.Lock(); delete(selfTestDone, seatbeltPath); selfTestMu.Unlock() })
	sb := New(Options{UTAHome: tree(t, "x")})
	defer sb.Close()

	if got := sb.Describe(work, nil); !strings.Contains(got, "example.com, *.golang.org") || !strings.Contains(got, "$HTTPS_PROXY") {
		t.Errorf("what the model is told: %q", got)
	}
	st, err := sb.Status(work, nil)
	if err != nil || st.Network != NetworkHosts || strings.Join(st.Hosts, " ") != "example.com *.golang.org" {
		t.Errorf("status: %+v, %v", st, err)
	}

	c, err := sb.Shell(context.Background(), work, nil, "true")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Release()
	env := strings.Join(c.Env, "\n")
	if !strings.Contains(env, "HTTPS_PROXY=http://uta:") || !strings.Contains(env, "@127.0.0.1:") {
		t.Errorf("the command was not given the proxy: %q", c.Env)
	}
	// Nothing refused: an ordinary failure gets no note.
	if c.Hint("FAIL: got 1, want 2") != "" {
		t.Error("an ordinary failure got a note")
	}
	// What the proxy refused this command is named, whatever the program
	// made of the refusal.
	c.policy.grant.refuse("example.org:443")
	if got := c.Hint("error: request failed"); !strings.Contains(got, "The proxy refused example.org:443") || !strings.Contains(got, "example.com, *.golang.org") {
		t.Errorf("hint = %q", got)
	}
	// Two commands with the same list share the proxy and the token.
	c2, err := sb.Shell(context.Background(), work, nil, "true")
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Release()
	if c2.policy.grant != c.policy.grant || c2.policy.via != c.policy.via {
		t.Error("a second command got a proxy of its own")
	}
	// The proxy goes with the sandbox.
	port := c.policy.via.port()
	sb.Close()
	if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
		conn.Close()
		t.Error("the proxy still listens after the sandbox was closed")
	}
}

// The bridge: a program that listens on a port, passes every connection on
// to a socket, and runs a command.
func TestBridge(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the bridge is for a sandbox with a network of its own; Windows has none")
	}
	dir, err := os.MkdirTemp("", "uta-bridge-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	socket := filepath.Join(dir, "s")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Skip("no sockets in the file system here:", err)
	}
	defer ln.Close()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				line, _ := bufio.NewReader(conn).ReadString('\n')
				fmt.Fprint(conn, "echo "+line)
			}()
		}
	}()
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprint(free.Addr().(*net.TCPAddr).Port)
	free.Close()

	var errs strings.Builder
	run := func(args ...string) int { return Bridge(args, &errs) }
	// The command talks to the port and gets what the socket answers.
	script := `exec 3<>/dev/tcp/127.0.0.1/` + port + ` && echo hello >&3 && read -r answer <&3 && [ "$answer" = "echo hello" ]`
	if _, err := os.Stat("/bin/bash"); err == nil {
		if code := run(port, socket, "--", "/bin/bash", "-c", script); code != 0 {
			t.Errorf("a command behind the bridge did not reach the socket: exit %d %s", code, errs.String())
		}
	}
	if code := run(port, socket, "--", "/bin/sh", "-c", "exit 7"); code != 7 {
		t.Errorf("the exit code of the command = %d, want 7", code)
	}
	if code := run(port, socket, "--", "/bin/sh", "-c", "kill -TERM $$"); code != 128+15 {
		t.Errorf("a command ended by a signal = %d, want %d", code, 128+15)
	}
	if code := run(port, socket, "--", filepath.Join(dir, "no-such-program")); code != 127 {
		t.Errorf("a command that is not there = %d, want 127", code)
	}
	for _, args := range [][]string{nil, {port}, {port, socket, "x", "true"}, {port, socket, "--"}} {
		if code := run(args...); code != 2 {
			t.Errorf("Bridge(%v) = %d, want 2", args, code)
		}
	}
	// A port that is taken: the command is not run without its way out.
	busy, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	marker := filepath.Join(dir, "ran")
	if code := run(fmt.Sprint(busy.Addr().(*net.TCPAddr).Port), socket, "--", "/bin/sh", "-c", "echo x > "+marker); code != 126 {
		t.Errorf("a port that is taken = %d, want 126", code)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the command ran although the bridge could not listen")
	}
}
