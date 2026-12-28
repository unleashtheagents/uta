package sandbox

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// "network: hosts" is the network between "this machine" and "everything":
// a command reaches this machine and the hosts the rules list, by name.
//
// The sandbox of the operating system cannot do that: it knows addresses,
// not names, and a name has many addresses that change. So the command gets
// the network of "local", and uta runs a proxy on this machine that is the
// only way out. The proxy sees the name a program asks for, both for plain
// requests and, without opening the connection, for encrypted ones, and
// connects only when the name is on the list.

// hostRule is one entry of hosts: in a rules file.
type hostRule struct {
	// name is the host in lower case. With wild set it is the part after
	// "*." and matches every name below it.
	name string
	wild bool
	// port is "" for the ports of the web (80 and 443), "*" for any, or a
	// number.
	port string
}

// parseHost reads an entry: "example.com", "*.example.com", either with
// ":8443" or ":*". An entry is a host, not an address of a page.
func parseHost(entry string) (hostRule, error) {
	s := strings.ToLower(strings.TrimSpace(entry))
	switch {
	case s == "":
		return hostRule{}, errors.New("an entry is empty")
	case strings.Contains(s, "://"), strings.ContainsAny(s, "/ \t@?#"):
		return hostRule{}, errors.New("an entry is a host name, as in example.com or *.example.com:8443")
	}
	var r hostRule
	host := s
	// A port follows the last colon, unless the colons are those of an
	// IPv6 address without brackets.
	if i := strings.LastIndexByte(s, ':'); i >= 0 && (strings.Count(s, ":") == 1 || strings.Contains(s, "]:")) {
		host, r.port = s[:i], s[i+1:]
		if r.port != "*" {
			if n, err := strconv.Atoi(r.port); err != nil || n < 1 || n > 65535 {
				return hostRule{}, fmt.Errorf("%q is not a port", r.port)
			}
		}
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if rest, ok := strings.CutPrefix(host, "*."); ok {
		r.wild, host = true, rest
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" || strings.Contains(host, "*") {
		return hostRule{}, errors.New("a * stands for the names below a host, as in *.example.com")
	}
	r.name = host
	return r, nil
}

func (r hostRule) matches(host, port string) bool {
	switch r.port {
	case "*":
	case "":
		if port != "80" && port != "443" {
			return false
		}
	default:
		if port != r.port {
			return false
		}
	}
	if r.wild {
		return strings.HasSuffix(host, "."+r.name)
	}
	return host == r.name
}

// hostList is the list of hosts a command may reach.
type hostList []hostRule

func parseHosts(entries []string) (hostList, error) {
	var list hostList
	for _, entry := range entries {
		r, err := parseHost(entry)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", entry, err)
		}
		list = append(list, r)
	}
	return list, nil
}

// allows reports whether the list names target, which is "host:port".
func (l hostList) allows(target string) bool {
	host, port, err := net.SplitHostPort(target)
	if err != nil {
		return false
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	for _, r := range l {
		if r.matches(host, port) {
			return true
		}
	}
	return false
}

// grant is the right to reach one list of hosts through the proxy. A
// command proves that it has it with the token, which it gets in the
// address of the proxy; commands with another list get another token.
type grant struct {
	token string
	hosts hostList

	mu      sync.Mutex
	refused []refusal
}

type refusal struct {
	target string
	at     time.Time
}

// refusedSince returns the hosts the proxy refused since t, each once.
func (g *grant) refusedSince(t time.Time) []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []string
	seen := map[string]bool{}
	for _, r := range g.refused {
		if !r.at.Before(t) && !seen[r.target] {
			seen[r.target] = true
			out = append(out, r.target)
		}
	}
	return out
}

func (g *grant) refuse(target string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	const keep = 200
	if len(g.refused) >= keep {
		g.refused = g.refused[len(g.refused)-keep/2:]
	}
	g.refused = append(g.refused, refusal{target: target, at: time.Now()})
}

// proxy is the way out for commands with "network: hosts". One serves a
// whole uta process.
type proxy struct {
	tcp net.Listener
	// unix is a second door, for a sandbox that has a network of its own
	// (Linux) and so cannot reach the first: a socket is a file, and files
	// are shared. dir holds it.
	unix net.Listener
	dir  string
	srv  *http.Server

	// dial connects to a host. It is a field so that tests can stand in for
	// the internet.
	dial func(ctx context.Context, network, addr string) (net.Conn, error)

	mu     sync.Mutex
	grants map[string]*grant // by the list they are for
}

func startProxy() (*proxy, error) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("sandbox: the proxy for network: hosts cannot listen: %w", err)
	}
	p := &proxy{tcp: tcp, grants: map[string]*grant{}}
	p.dial = safeHostDial
	p.srv = &http.Server{Handler: http.HandlerFunc(p.serve), ReadHeaderTimeout: 30 * time.Second}
	if needsBridge {
		// The directory is the proxy's alone: a socket in a directory a
		// command can write could be replaced by the command.
		dir, err := os.MkdirTemp("", "uta-sandbox-net-")
		if err == nil {
			p.dir = dir
			p.unix, err = net.Listen("unix", filepath.Join(dir, "proxy.sock"))
		}
		if err != nil {
			tcp.Close()
			if dir != "" {
				os.RemoveAll(dir)
			}
			return nil, fmt.Errorf("sandbox: the proxy for network: hosts cannot listen: %w", err)
		}
		go p.srv.Serve(p.unix)
	}
	go p.srv.Serve(tcp)
	return p, nil
}

// safeHostDial dials addr while preventing DNS-rebinding or malicious A/AAAA
// records on allowlisted hostnames from pivoting through the host proxy into
// host loopback, cloud metadata (169.254.169.254), or private RFC1918/ULA nets.
// Literal IP targets explicitly listed in `hosts:` are still permitted.
func safeHostDial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	explicitIP := net.ParseIP(strings.Trim(host, "[]")) != nil
	d := &net.Dialer{
		Timeout: 30 * time.Second,
		Control: func(_, resolvedAddr string, _ syscall.RawConn) error {
			if explicitIP {
				return nil
			}
			rHost, _, herr := net.SplitHostPort(resolvedAddr)
			if herr != nil {
				return herr
			}
			ip := net.ParseIP(strings.Trim(rHost, "[]"))
			if ip == nil || isBlockedResolvedIP(ip) {
				return fmt.Errorf("sandbox: proxy refused resolved private/loopback address %s for %s", rHost, host)
			}
			return nil
		},
	}
	return d.DialContext(ctx, network, addr)
}

func isBlockedResolvedIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	if ip4 := ip.To4(); ip4 != nil {
		ip = ip4
	}
	return ip.IsLoopback() ||
		ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsPrivate()
}

func (p *proxy) close() {
	if p == nil {
		return
	}
	p.srv.Close()
	if p.dir != "" {
		os.RemoveAll(p.dir)
	}
}

// port is the port commands reach the proxy on. A sandbox with a network of
// its own listens on the same number inside (see Bridge).
func (p *proxy) port() int { return p.tcp.Addr().(*net.TCPAddr).Port }

// socket is the path of the second door, empty where there is none.
func (p *proxy) socket() string {
	if p.unix == nil {
		return ""
	}
	return filepath.Join(p.dir, "proxy.sock")
}

// grantFor returns the grant for a list of hosts, the same one for the same
// list, and the address a command reaches the proxy at with it.
func (p *proxy) grantFor(entries []string) (*grant, string, error) {
	hosts, err := parseHosts(entries)
	if err != nil {
		return nil, "", err
	}
	key := strings.Join(entries, "\n")
	p.mu.Lock()
	defer p.mu.Unlock()
	g := p.grants[key]
	if g == nil {
		secret := make([]byte, 16)
		if _, err := rand.Read(secret); err != nil {
			return nil, "", err
		}
		g = &grant{token: hex.EncodeToString(secret), hosts: hosts}
		p.grants[key] = g
	}
	return g, fmt.Sprintf("http://uta:%s@127.0.0.1:%d", g.token, p.port()), nil
}

// grantOf returns the grant a request was made with, or nil.
func (p *proxy) grantOf(r *http.Request) *grant {
	scheme, value, ok := strings.Cut(r.Header.Get("Proxy-Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return nil
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(value))
	if err != nil {
		return nil
	}
	_, token, _ := strings.Cut(string(raw), ":")
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.grants {
		if subtle.ConstantTimeCompare([]byte(g.token), []byte(token)) == 1 {
			return g
		}
	}
	return nil
}

// refusalText is what a program that asked for a host off the list is told.
// The words "uta sandbox" are what the note for a failed command looks for.
func refusalText(target string) string {
	return "uta sandbox: " + target + " is not on the list of hosts a command may reach here (hosts: in the sandbox rules)\n"
}

func (p *proxy) serve(w http.ResponseWriter, r *http.Request) {
	g := p.grantOf(r)
	if g == nil {
		w.Header().Set("Proxy-Authenticate", `Basic realm="uta sandbox"`)
		http.Error(w, "uta sandbox: this proxy is for the commands uta runs", http.StatusProxyAuthRequired)
		return
	}
	target := r.Host
	if r.Method != http.MethodConnect {
		if r.URL == nil || !r.URL.IsAbs() || r.URL.Scheme != "http" {
			http.Error(w, "uta sandbox: not a request to a proxy", http.StatusBadRequest)
			return
		}
		target = r.URL.Host
	}
	if _, _, err := net.SplitHostPort(target); err != nil {
		port := "80"
		if r.Method == http.MethodConnect {
			port = "443"
		}
		target = net.JoinHostPort(strings.Trim(target, "[]"), port)
	}
	if !g.hosts.allows(target) {
		g.refuse(target)
		http.Error(w, refusalText(target), http.StatusForbidden)
		return
	}
	if r.Method == http.MethodConnect {
		p.tunnel(w, r, target)
		return
	}
	p.forward(w, r, target)
}

// tunnel connects a program to a host and passes on what they say. For an
// encrypted connection the proxy never sees more than the name.
func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request, target string) {
	upstream, err := p.dial(r.Context(), "tcp", target)
	if err != nil {
		http.Error(w, "uta sandbox: cannot reach "+target+": "+err.Error(), http.StatusBadGateway)
		return
	}
	defer upstream.Close()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "uta sandbox: cannot tunnel", http.StatusInternalServerError)
		return
	}
	client, buffered, err := hijacker.Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := client.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n")); err != nil {
		return
	}
	done := make(chan struct{}, 2)
	go func() {
		// What the program sent before the tunnel stood comes first.
		io.Copy(upstream, buffered)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(client, upstream)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
}

func closeWrite(c net.Conn) {
	if half, ok := c.(interface{ CloseWrite() error }); ok {
		half.CloseWrite()
	}
}

// hopHeaders are for one connection and are not passed on.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

// forward passes on a request that is not encrypted.
func (p *proxy) forward(w http.ResponseWriter, r *http.Request, target string) {
	out := r.Clone(r.Context())
	out.RequestURI = ""
	out.URL = &url.URL{Scheme: "http", Host: r.URL.Host, Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	transport := &http.Transport{
		// The host was checked; where the connection goes is decided here
		// and not by a proxy named in the environment.
		Proxy: nil,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return p.dial(ctx, network, target)
		},
		DisableKeepAlives: true,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(out)
	if err != nil {
		http.Error(w, "uta sandbox: cannot reach "+target+": "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for name, values := range resp.Header {
		for _, v := range values {
			w.Header().Add(name, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}
