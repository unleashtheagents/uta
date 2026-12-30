package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// Client talks to a local uta daemon over its authenticated Unix domain socket
// (or loopback TCP transport on Windows). It is directly consumable by both
// CLI (`uta daemon` / `uta attach`) and `internal/web` (Web VT pane).
type Client struct {
	stateDir     string
	token        string
	baseURL      string
	rpcClient    *http.Client
	streamClient *http.Client
	rpcTr        *http.Transport
	streamTr     *http.Transport

	mu        sync.RWMutex
	principal string
	surface   string
}

// Dial connects to the local daemon for stateDir by loading the 0600 Bearer
// token from <stateDir>/daemon.token and validating the control socket/address.
func Dial(stateDir string) (*Client, error) {
	if strings.TrimSpace(stateDir) == "" {
		return nil, errors.New("stateDir is required")
	}

	rawToken, err := os.ReadFile(TokenPath(stateDir))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: token file not found", ErrDaemonNotRunning)
		}
		return nil, fmt.Errorf("read daemon token: %w", err)
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return nil, fmt.Errorf("%w: empty daemon token", ErrDaemonNotRunning)
	}

	if _, _, err := resolveDialTarget(stateDir); err != nil {
		return nil, err
	}

	dialFn := func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dialControl(ctx, stateDir)
	}

	rpcTr := &http.Transport{
		DialContext:         dialFn,
		MaxIdleConns:        8,
		IdleConnTimeout:     30 * time.Second,
		DisableCompression:  true,
		TLSHandshakeTimeout: 5 * time.Second,
	}
	streamTr := &http.Transport{
		DialContext:        dialFn,
		MaxIdleConns:       8,
		IdleConnTimeout:    30 * time.Second,
		DisableCompression: true,
	}

	return &Client{
		stateDir: stateDir,
		token:    token,
		baseURL:  controlBaseURL(),
		rpcTr:    rpcTr,
		streamTr: streamTr,
		rpcClient: &http.Client{
			Transport: rpcTr,
			Timeout:   15 * time.Second,
		},
		streamClient: &http.Client{
			Transport: streamTr,
			// No overall Timeout: SSE streams stay open until ctx or cancel().
		},
	}, nil
}

// SetPrincipal configures default audit principal and surface attribution sent
// with subsequent requests (spawn, attach stream, input).
func (c *Client) SetPrincipal(principal, surface string) {
	c.mu.Lock()
	c.principal = strings.TrimSpace(principal)
	c.surface = strings.TrimSpace(surface)
	c.mu.Unlock()
}

func (c *Client) attribution() (string, string) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.principal, c.surface
}

// Close releases idle HTTP transport connections.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	if c.rpcTr != nil {
		c.rpcTr.CloseIdleConnections()
	}
	if c.streamTr != nil {
		c.streamTr.CloseIdleConnections()
	}
	return nil
}

// Status queries GET /status.
func (c *Client) Status(ctx context.Context) (*DaemonStatus, error) {
	var st DaemonStatus
	if err := c.doJSON(ctx, http.MethodGet, "/status", nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// ListHosts queries GET /hosts.
func (c *Client) ListHosts(ctx context.Context) ([]HostInfo, error) {
	var hosts []HostInfo
	if err := c.doJSON(ctx, http.MethodGet, "/hosts", nil, &hosts); err != nil {
		return nil, err
	}
	if hosts == nil {
		hosts = []HostInfo{}
	}
	return hosts, nil
}

// GetHost queries GET /hosts/{id}.
func (c *Client) GetHost(ctx context.Context, hostID string) (*HostInfo, error) {
	var info HostInfo
	path := "/hosts/" + url.PathEscape(hostID)
	if err := c.doJSON(ctx, http.MethodGet, path, nil, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// Spawn starts a detached session host via POST /hosts.
func (c *Client) Spawn(ctx context.Context, req SpawnRequest) (*HostInfo, error) {
	var info HostInfo
	if err := c.doJSON(ctx, http.MethodPost, "/hosts", req, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// Scrollback fetches the exact ordered scrollback bytes via GET /hosts/{id}/scrollback.
func (c *Client) Scrollback(ctx context.Context, hostID string) ([]byte, error) {
	path := "/hosts/" + url.PathEscape(hostID) + "/scrollback"
	req, err := c.newRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.rpcClient.Do(req)
	if err != nil {
		return nil, classifyDialErr(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, parseHTTPError(resp)
	}
	return io.ReadAll(resp.Body)
}

// Stream opens an SSE stream to GET /hosts/{id}/stream, delivering initial
// scrollback followed by live output chunks over the returned channel. Calling
// the returned cancel function cleanly closes the stream and triggers server-
// side detach auditing. Stream waits until the server confirms subscription
// (ready event) so callers experience zero races between Stream() and input.
func (c *Client) Stream(ctx context.Context, hostID string) (<-chan []byte, func(), error) {
	return c.stream(ctx, hostID, false)
}

// StreamLive opens an SSE stream to GET /hosts/{id}/stream?skip_scrollback=1,
// delivering only live chunks emitted after subscription (useful when a caller
// such as web.DaemonController already fetched Scrollback separately).
func (c *Client) StreamLive(ctx context.Context, hostID string) (<-chan []byte, func(), error) {
	return c.stream(ctx, hostID, true)
}

func (c *Client) stream(ctx context.Context, hostID string, skipScrollback bool) (<-chan []byte, func(), error) {
	streamCtx, cancelCtx := context.WithCancel(ctx)
	path := "/hosts/" + url.PathEscape(hostID) + "/stream"
	if skipScrollback {
		path += "?skip_scrollback=1"
	}
	req, err := c.newRequest(streamCtx, http.MethodGet, path, nil)
	if err != nil {
		cancelCtx()
		return nil, nil, err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.streamClient.Do(req)
	if err != nil {
		cancelCtx()
		return nil, nil, classifyDialErr(err)
	}
	if resp.StatusCode != http.StatusOK {
		err := parseHTTPError(resp)
		_ = resp.Body.Close()
		cancelCtx()
		return nil, nil, err
	}

	var closeOnce sync.Once
	cancel := func() {
		closeOnce.Do(func() {
			cancelCtx()
			_ = resp.Body.Close()
		})
	}

	outCh := make(chan []byte, 64)
	reader := bufio.NewReaderSize(resp.Body, 64*1024)

	// Read synchronously until the server sends `ready` (after any initial
	// `scrollback` chunk) so Stream() returns only once subscribed on the server.
	for {
		evName, data, rerr := readSSEEvent(reader)
		if rerr != nil {
			close(outCh)
			cancel()
			if errors.Is(rerr, io.EOF) {
				return outCh, cancel, nil
			}
			return nil, nil, rerr
		}
		switch evName {
		case "scrollback", "chunk":
			if decoded, derr := decodeSSEChunk(data); derr == nil && len(decoded) > 0 {
				outCh <- decoded
			}
		case "ready":
			goto liveLoop
		case "exit":
			close(outCh)
			cancel()
			return outCh, cancel, nil
		}
	}

liveLoop:
	go func() {
		defer close(outCh)
		defer cancel()
		for {
			evName, data, rerr := readSSEEvent(reader)
			if rerr != nil {
				return
			}
			switch evName {
			case "chunk", "scrollback":
				decoded, derr := decodeSSEChunk(data)
				if derr != nil || len(decoded) == 0 {
					continue
				}
				select {
				case outCh <- decoded:
				case <-streamCtx.Done():
					return
				}
			case "exit":
				return
			}
		}
	}()

	return outCh, cancel, nil
}

// SendInput writes raw bytes to a running host's stdin via POST /hosts/{id}/input.
// The server scrubs secrets via internal/redact before passing to AuditHook.
func (c *Client) SendInput(ctx context.Context, hostID string, data []byte, principal string) error {
	if len(data) == 0 {
		return nil
	}
	defPrincipal, surface := c.attribution()
	if strings.TrimSpace(principal) == "" {
		principal = defPrincipal
	}
	payload := InputRequest{
		DataB64:   base64.StdEncoding.EncodeToString(data),
		Principal: principal,
		Surface:   surface,
	}
	path := "/hosts/" + url.PathEscape(hostID) + "/input"
	return c.doJSON(ctx, http.MethodPost, path, payload, nil)
}

// StopHost terminates a running host via POST /hosts/{id}/stop.
func (c *Client) StopHost(ctx context.Context, hostID string) error {
	path := "/hosts/" + url.PathEscape(hostID) + "/stop"
	return c.doJSON(ctx, http.MethodPost, path, nil, nil)
}

// Shutdown asks the daemon to shut down cleanly via POST /shutdown (stopping
// active hosts).
func (c *Client) Shutdown(ctx context.Context) error {
	return c.ShutdownWithOptions(ctx, false)
}

// ShutdownWithOptions asks the daemon to shut down cleanly via POST /shutdown,
// optionally leaving detached session hosts running when keepHosts is true.
func (c *Client) ShutdownWithOptions(ctx context.Context, keepHosts bool) error {
	return c.doJSON(ctx, http.MethodPost, "/shutdown", ShutdownRequest{KeepHosts: keepHosts}, nil)
}

func (c *Client) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	principal, surface := c.attribution()
	if principal != "" {
		req.Header.Set("X-UTA-Principal", principal)
	}
	if surface != "" {
		req.Header.Set("X-UTA-Surface", surface)
	}
	return req, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, reqBody any, respBody any) error {
	var bodyReader io.Reader
	if reqBody != nil {
		raw, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(raw)
	}

	req, err := c.newRequest(ctx, method, path, bodyReader)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.rpcClient.Do(req)
	if err != nil {
		return classifyDialErr(err)
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseHTTPError(resp)
	}
	if respBody == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(respBody)
}

func parseHTTPError(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var payload struct {
		Error string `json:"error"`
	}
	msg := strings.TrimSpace(string(raw))
	if json.Unmarshal(raw, &payload) == nil && payload.Error != "" {
		msg = payload.Error
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", ErrUnauthorized, msg)
	case http.StatusNotFound:
		return fmt.Errorf("%w: %s", ErrHostNotFound, msg)
	case http.StatusConflict:
		if strings.Contains(strings.ToLower(msg), "ambiguous") {
			return fmt.Errorf("%w: %s", ErrHostAmbiguous, msg)
		}
		return fmt.Errorf("%w: %s", ErrHostNotRunning, msg)
	default:
		if msg == "" {
			msg = resp.Status
		}
		return fmt.Errorf("daemon api (%d): %s", resp.StatusCode, msg)
	}
}

func classifyDialErr(err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, ErrDaemonNotRunning) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		return fmt.Errorf("%w: %v", ErrDaemonNotRunning, err)
	}
	return err
}

// readSSEEvent parses one Server-Sent Event frame using bufio.Reader so large
// base64 scrollback lines (>64 KiB) never exceed bufio.Scanner limits.
func readSSEEvent(r *bufio.Reader) (event string, data string, err error) {
	var dataLines []string
	hasFields := false

	for {
		line, rerr := r.ReadString('\n')
		if rerr != nil && len(line) == 0 {
			if errors.Is(rerr, io.EOF) && hasFields {
				return event, strings.Join(dataLines, "\n"), nil
			}
			return "", "", rerr
		}
		trimmed := strings.TrimRight(line, "\r\n")
		if trimmed == "" {
			if hasFields {
				return event, strings.Join(dataLines, "\n"), nil
			}
			if rerr != nil {
				return "", "", rerr
			}
			continue
		}
		if strings.HasPrefix(trimmed, ":") {
			// SSE comment / keepalive.
			if rerr != nil {
				return "", "", rerr
			}
			continue
		}
		field, value, _ := strings.Cut(trimmed, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "event":
			event = value
			hasFields = true
		case "data":
			dataLines = append(dataLines, value)
			hasFields = true
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) && hasFields {
				return event, strings.Join(dataLines, "\n"), nil
			}
			return "", "", rerr
		}
	}
}

func decodeSSEChunk(data string) ([]byte, error) {
	var p sseChunkPayload
	if err := json.Unmarshal([]byte(data), &p); err != nil {
		return nil, err
	}
	if p.DataB64 == "" {
		return nil, nil
	}
	return base64.StdEncoding.DecodeString(p.DataB64)
}
