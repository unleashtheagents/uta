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
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ErrBlockedAddress is returned when the hosts proxy refuses a connection
// whose resolved destination IP is loopback, link-local/cloud metadata, or
// private/non-routable space (SSRF and DNS rebinding defense).
var ErrBlockedAddress = errors.New("destination IP address is blocked by sandbox proxy")

const (
	defaultMaxTunnels        = 64
	defaultTunnelIdleTimeout = 5 * time.Minute
	defaultTunnelMaxDuration = 30 * time.Minute
)

var (
	prefixThisNetwork = netip.MustParsePrefix("0.0.0.0/8")
	prefixCGNAT       = netip.MustParsePrefix("100.64.0.0/10")
	prefixReservedV4  = netip.MustParsePrefix("240.0.0.0/4")
	prefixNAT64       = netip.MustParsePrefix("64:ff9b::/96")
)

// isBlockedProxyIP reports whether addr must never be dialed by the sandbox
// proxy by default (loopback, link-local / cloud metadata, RFC1918/ULA private
// networks, unspecified, CGNAT, NAT64, multicast, and reserved/broadcast).
func isBlockedProxyIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	addr = addr.Unmap()
	if addr.IsUnspecified() ||
		addr.IsLoopback() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsPrivate() {
		return true
	}
	if addr.Is4() {
		return prefixThisNetwork.Contains(addr) ||
			prefixCGNAT.Contains(addr) ||
			prefixReservedV4.Contains(addr)
	}
	return prefixNAT64.Contains(addr)
}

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

	// AllowPrivateIPs disables the default SSRF/DNS-rebinding block on
	// loopback, link-local, and RFC1918 destinations. Intended ONLY for local
	// unit tests that dial httptest.NewServer on 127.0.0.1.
	AllowPrivateIPs bool

	// Tunnel resource caps (zero falls back to defaults).
	maxTunnels        int
	tunnelIdleTimeout time.Duration
	tunnelMaxDuration time.Duration

	closed     chan struct{}
	closeOnce  sync.Once
	mu         sync.Mutex
	grants     map[string]*grant // by the list they are for
	tunnels    int
}

func startProxy() (*proxy, error) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("sandbox: the proxy for network: hosts cannot listen: %w", err)
	}
	p := &proxy{
		tcp:               tcp,
		grants:            map[string]*grant{},
		closed:            make(chan struct{}),
		maxTunnels:        defaultMaxTunnels,
		tunnelIdleTimeout: defaultTunnelIdleTimeout,
		tunnelMaxDuration: defaultTunnelMaxDuration,
	}
	p.dial = p.safeDialContext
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

// safeDialContext connects to addr while validating the resolved IP address
// inside net.Dialer.Control immediately before connect(2), defeating both
// direct SSRF and DNS rebinding attacks.
func (p *proxy) safeDialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	d := &net.Dialer{
		Timeout: 30 * time.Second,
		Control: p.dialControl,
	}
	return d.DialContext(ctx, network, addr)
}

func (p *proxy) dialControl(_, address string, _ syscall.RawConn) error {
	if p.AllowPrivateIPs {
		return nil
	}
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("%w: invalid address %q", ErrBlockedAddress, address)
	}
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return fmt.Errorf("%w: invalid IP %q", ErrBlockedAddress, host)
	}
	if isBlockedProxyIP(ip) {
		return fmt.Errorf("%w: %s", ErrBlockedAddress, ip)
	}
	return nil
}

func (p *proxy) tryAcquireTunnel() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	limit := p.maxTunnels
	if limit <= 0 {
		limit = defaultMaxTunnels
	}
	if p.tunnels >= limit {
		return false
	}
	p.tunnels++
	return true
}

func (p *proxy) releaseTunnel() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.tunnels > 0 {
		p.tunnels--
	}
}

func (p *proxy) close() {
	if p == nil {
		return
	}
	p.closeOnce.Do(func() {
		if p.closed != nil {
			close(p.closed)
		}
	})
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
	if !p.tryAcquireTunnel() {
		http.Error(w, "uta sandbox: too many concurrent proxy connections", http.StatusTooManyRequests)
		return
	}
	defer p.releaseTunnel()

	upstream, err := p.dial(r.Context(), "tcp", target)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			http.Error(w, "uta sandbox: blocked connection to "+target+": "+err.Error(), http.StatusForbidden)
			return
		}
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

	var lastActivity atomic.Int64
	now := time.Now()
	lastActivity.Store(now.UnixNano())
	idleTimeout := p.tunnelIdleTimeout
	maxDuration := p.tunnelMaxDuration
	var hardDeadline time.Time
	if maxDuration > 0 {
		hardDeadline = now.Add(maxDuration)
	}

	tunnelDone := make(chan struct{})
	var watchdogWG sync.WaitGroup
	if idleTimeout > 0 || maxDuration > 0 || p.closed != nil {
		watchdogWG.Add(1)
		go func() {
			defer watchdogWG.Done()
			expire := func() {
				past := time.Unix(1, 0)
				_ = client.SetDeadline(past)
				_ = upstream.SetDeadline(past)
			}
			for {
				wait := time.Duration(-1)
				cur := time.Now()
				if !hardDeadline.IsZero() {
					rem := hardDeadline.Sub(cur)
					if rem <= 0 {
						expire()
						return
					}
					wait = rem
				}
				if idleTimeout > 0 {
					last := time.Unix(0, lastActivity.Load())
					rem := last.Add(idleTimeout).Sub(cur)
					if rem <= 0 {
						expire()
						return
					}
					if wait < 0 || rem < wait {
						wait = rem
					}
				}
				if wait < 0 {
					select {
					case <-tunnelDone:
						return
					case <-p.closed:
						expire()
						return
					}
				}
				timer := time.NewTimer(wait)
				select {
				case <-tunnelDone:
					timer.Stop()
					return
				case <-p.closed:
					timer.Stop()
					expire()
					return
				case <-timer.C:
				}
			}
		}()
	}

	done := make(chan struct{}, 2)
	go func() {
		// What the program sent before the tunnel stood comes first.
		io.Copy(activityWriter{w: upstream, last: &lastActivity}, buffered)
		closeWrite(upstream)
		done <- struct{}{}
	}()
	go func() {
		io.Copy(activityWriter{w: client, last: &lastActivity}, upstream)
		closeWrite(client)
		done <- struct{}{}
	}()
	<-done
	<-done
	close(tunnelDone)
	watchdogWG.Wait()
}

// activityWriter wraps a writer to record the time of the latest forwarded
// chunk without exposing io.ReaderFrom, ensuring idle tracking stays accurate.
type activityWriter struct {
	w    io.Writer
	last *atomic.Int64
}

func (a activityWriter) Write(p []byte) (int, error) {
	n, err := a.w.Write(p)
	if n > 0 {
		a.last.Store(time.Now().UnixNano())
	}
	return n, err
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
		ResponseHeaderTimeout: 30 * time.Second,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	resp, err := transport.RoundTrip(out)
	if err != nil {
		if errors.Is(err, ErrBlockedAddress) {
			http.Error(w, "uta sandbox: blocked connection to "+target+": "+err.Error(), http.StatusForbidden)
			return
		}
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
