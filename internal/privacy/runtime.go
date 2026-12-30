package privacy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultOllamaBaseURL is the default local Ollama HTTP API endpoint.
	DefaultOllamaBaseURL = "http://127.0.0.1:11434"

	rtOllamaProbeTimeout   = 1500 * time.Millisecond
	rtLlamaStartupTimeout  = 30 * time.Second
	rtLlamaHealthPollEvery = 50 * time.Millisecond
)

// rtLookPath is overridden in unit tests to keep PATH discovery hermetic.
var rtLookPath = exec.LookPath

// ResolveOllamaBaseURL returns explicit when non-empty, otherwise $OLLAMA_HOST
// (normalizing missing scheme to http://), otherwise DefaultOllamaBaseURL.
func ResolveOllamaBaseURL(explicit string) string {
	raw := strings.TrimSpace(explicit)
	if raw == "" {
		raw = strings.TrimSpace(os.Getenv("OLLAMA_HOST"))
	}
	if raw == "" {
		return DefaultOllamaBaseURL
	}
	if !strings.Contains(raw, "://") {
		raw = "http://" + raw
	}
	return strings.TrimRight(raw, "/")
}

// ProbeOllama queries GET {baseURL}/api/tags with a short timeout and returns
// whether Ollama is reachable together with its installed model names.
func ProbeOllama(ctx context.Context, baseURL string) (bool, []string) {
	endpoint := ResolveOllamaBaseURL(baseURL) + "/api/tags"
	probeCtx, cancel := context.WithTimeout(ctx, rtOllamaProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, nil
	}
	client := &http.Client{Timeout: rtOllamaProbeTimeout}
	resp, err := client.Do(req)
	if err != nil {
		return false, nil
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return false, nil
	}

	var payload struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&payload); err != nil {
		return false, nil
	}
	names := make([]string, 0, len(payload.Models))
	for _, m := range payload.Models {
		if n := strings.TrimSpace(m.Name); n != "" {
			names = append(names, n)
		}
	}
	return true, names
}

// ImportGGUFToOllama uploads a SHA-256-verified local GGUF file into Ollama's
// blob store (skipping upload if HEAD /api/blobs/sha256:<hex> already exists)
// and registers it as modelName via POST /api/create.
func ImportGGUFToOllama(ctx context.Context, baseURL, modelName, ggufPath, sha256Hex string, disableThinking bool) error {
	modelName = strings.TrimSpace(modelName)
	ggufPath = strings.TrimSpace(ggufPath)
	if modelName == "" {
		return errors.New("ollama model name is required")
	}
	if ggufPath == "" {
		return errors.New("gguf path is required")
	}

	st, err := os.Stat(ggufPath)
	if err != nil {
		return fmt.Errorf("stat gguf %s: %w", ggufPath, err)
	}
	if st.IsDir() {
		return fmt.Errorf("gguf path %s is a directory", ggufPath)
	}

	digest := hfNormalizeSHA256(sha256Hex)
	if digest == "" {
		digest, err = VerifyModelFile(ggufPath, "")
		if err != nil {
			return fmt.Errorf("hash gguf %s: %w", ggufPath, err)
		}
	}
	if !hfIsHexSHA256(digest) {
		return fmt.Errorf("invalid sha256 digest %q", sha256Hex)
	}

	base := ResolveOllamaBaseURL(baseURL)
	blobRef := "sha256:" + digest
	blobURL := base + "/api/blobs/" + url.PathEscape(blobRef)

	client := &http.Client{}

	// 1. Check whether Ollama already has this exact blob digest.
	headReq, err := http.NewRequestWithContext(ctx, http.MethodHead, blobURL, nil)
	if err != nil {
		return fmt.Errorf("build ollama blob HEAD request: %w", err)
	}
	headResp, err := client.Do(headReq)
	if err != nil {
		return fmt.Errorf("check ollama blob %s: %w", blobRef, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(headResp.Body, 4096))
	_ = headResp.Body.Close()

	// 2. Upload blob via streaming POST if missing.
	if headResp.StatusCode != http.StatusOK {
		f, oerr := os.Open(ggufPath)
		if oerr != nil {
			return fmt.Errorf("open gguf %s: %w", ggufPath, oerr)
		}
		uploadReq, rerr := http.NewRequestWithContext(ctx, http.MethodPost, blobURL, f)
		if rerr != nil {
			_ = f.Close()
			return fmt.Errorf("build ollama blob upload request: %w", rerr)
		}
		uploadReq.ContentLength = st.Size()
		uploadReq.Header.Set("Content-Type", "application/octet-stream")

		uploadResp, uerr := client.Do(uploadReq)
		_ = f.Close()
		if uerr != nil {
			return fmt.Errorf("upload gguf blob to ollama: %w", uerr)
		}
		errBody, _ := io.ReadAll(io.LimitReader(uploadResp.Body, 8192))
		_ = uploadResp.Body.Close()
		if uploadResp.StatusCode != http.StatusCreated && uploadResp.StatusCode != http.StatusOK {
			return fmt.Errorf("ollama blob upload failed (HTTP %d): %s", uploadResp.StatusCode, strings.TrimSpace(string(errBody)))
		}
	}

	// 3. Register model in Ollama via POST /api/create referencing the blob.
	createPayload := map[string]any{
		"model": modelName,
		"files": map[string]string{
			"model.gguf": blobRef,
		},
		"parameters": map[string]any{
			"temperature": 0,
		},
		"stream": false,
	}
	if disableThinking {
		createPayload["system"] = "/no_think\nExtract sensitive entities as strict JSON only."
	}

	bodyBytes, err := json.Marshal(createPayload)
	if err != nil {
		return fmt.Errorf("marshal ollama create request: %w", err)
	}
	createReq, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/create", bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("build ollama create request: %w", err)
	}
	createReq.Header.Set("Content-Type", "application/json")

	createResp, err := client.Do(createReq)
	if err != nil {
		return fmt.Errorf("ollama create %s: %w", modelName, err)
	}
	defer createResp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(createResp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("read ollama create response: %w", err)
	}
	if createResp.StatusCode >= 400 {
		return fmt.Errorf("ollama create %s failed (HTTP %d): %s", modelName, createResp.StatusCode, strings.TrimSpace(string(respBytes)))
	}

	// Handle both single-JSON and NDJSON streaming responses from Ollama.
	scanner := bufio.NewScanner(bytes.NewReader(respBytes))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		if jerr := json.Unmarshal([]byte(line), &ev); jerr == nil && ev.Error != "" {
			return fmt.Errorf("ollama create %s: %s", modelName, ev.Error)
		}
	}
	return nil
}

// PullHFViaOllama pulls a Hugging Face GGUF reference through Ollama's native
// POST /api/pull NDJSON streaming endpoint (e.g., "hf.co/user/repo:Q4_K_M").
func PullHFViaOllama(ctx context.Context, baseURL, hfRef string, progress func(status string, completed, total int64)) error {
	hfRef = strings.TrimSpace(hfRef)
	if hfRef == "" {
		return errors.New("huggingface reference is required")
	}
	low := strings.ToLower(hfRef)
	if !strings.HasPrefix(low, "hf.co/") && !strings.HasPrefix(low, "huggingface.co/") {
		hfRef = "hf.co/" + strings.TrimLeft(hfRef, "/")
	}

	payload, err := json.Marshal(map[string]any{
		"model":  hfRef,
		"stream": true,
	})
	if err != nil {
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ResolveOllamaBaseURL(baseURL)+"/api/pull", bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("build ollama pull request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("ollama pull %s: %w", hfRef, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("ollama pull %s failed (HTTP %d): %s", hfRef, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var ev struct {
			Status    string `json:"status"`
			Digest    string `json:"digest"`
			Total     int64  `json:"total"`
			Completed int64  `json:"completed"`
			Error     string `json:"error"`
		}
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return fmt.Errorf("parse ollama pull stream: %w", err)
		}
		if ev.Error != "" {
			return fmt.Errorf("ollama pull %s: %s", hfRef, ev.Error)
		}
		if progress != nil {
			progress(ev.Status, ev.Completed, ev.Total)
		}
	}
	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read ollama pull stream: %w", err)
	}
	return nil
}

// FindLlamaServer searches for the llama-server executable first under
// <utaHome>/bin/llama-server (or llama-server.exe on Windows) and then via PATH.
func FindLlamaServer(utaHome string) (string, bool) {
	binName := "llama-server"
	if runtime.GOOS == "windows" {
		binName = "llama-server.exe"
	}
	if strings.TrimSpace(utaHome) != "" {
		candidate := filepath.Join(utaHome, "bin", binName)
		if rtIsExecutableFile(candidate) {
			return candidate, true
		}
	}
	if p, err := rtLookPath(binName); err == nil && strings.TrimSpace(p) != "" {
		return p, true
	}
	if runtime.GOOS == "windows" {
		if p, err := rtLookPath("llama-server"); err == nil && strings.TrimSpace(p) != "" {
			return p, true
		}
	}
	return "", false
}

// LlamaServerOptions configures a locally managed llama-server sidecar process.
type LlamaServerOptions struct {
	BinPath        string
	UTAHome        string
	ModelPath      string
	Host           string
	Port           int
	Offline        bool
	StartupTimeout time.Duration
	ExtraArgs      []string
	Stderr         io.Writer
}

// ManagedLlamaServer owns a running local llama-server child process bound to
// loopback and exposing an OpenAI-compatible /v1/chat/completions endpoint.
type ManagedLlamaServer struct {
	cmd       *exec.Cmd
	host      string
	port      int
	endpoint  string
	modelPath string

	done    chan struct{}
	waitErr error

	closeOnce sync.Once
	closeErr  error
}

// StartLlamaServer launches llama-server on loopback with the verified GGUF
// model, waits for GET /health to return HTTP 200 OK, and returns a handle
// whose Close() terminates and reaps the child process cleanly.
func StartLlamaServer(ctx context.Context, opts LlamaServerOptions) (*ManagedLlamaServer, error) {
	modelPath := strings.TrimSpace(opts.ModelPath)
	if modelPath == "" {
		return nil, errors.New("llama-server requires ModelPath")
	}
	st, err := os.Stat(modelPath)
	if err != nil {
		return nil, fmt.Errorf("stat model %s: %w", modelPath, err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("model path %s is a directory", modelPath)
	}

	binPath := strings.TrimSpace(opts.BinPath)
	if binPath == "" {
		found, ok := FindLlamaServer(opts.UTAHome)
		if !ok {
			return nil, errors.New("llama-server binary not found in <utaHome>/bin or PATH")
		}
		binPath = found
	}

	host := strings.TrimSpace(opts.Host)
	if host == "" {
		host = "127.0.0.1"
	}

	port := opts.Port
	if port == 0 {
		p, perr := rtReserveLoopbackPort(host)
		if perr != nil {
			return nil, fmt.Errorf("allocate llama-server port: %w", perr)
		}
		port = p
	}

	args := []string{
		"--host", host,
		"--port", strconv.Itoa(port),
		"-m", modelPath,
	}
	if opts.Offline {
		args = append(args, "--offline")
	}
	args = append(args, opts.ExtraArgs...)

	cmd := exec.Command(binPath, args...)
	cmd.Stdout = io.Discard
	if opts.Stderr != nil {
		cmd.Stderr = opts.Stderr
	} else {
		cmd.Stderr = io.Discard
	}

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start llama-server: %w", err)
	}

	srv := &ManagedLlamaServer{
		cmd:       cmd,
		host:      host,
		port:      port,
		endpoint:  "http://" + net.JoinHostPort(host, strconv.Itoa(port)),
		modelPath: modelPath,
		done:      make(chan struct{}),
	}

	go func() {
		srv.waitErr = cmd.Wait()
		close(srv.done)
	}()

	timeout := opts.StartupTimeout
	if timeout <= 0 {
		timeout = rtLlamaStartupTimeout
	}
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	if err := srv.rtWaitHealthy(waitCtx); err != nil {
		_ = srv.Close()
		return nil, fmt.Errorf("llama-server health check failed: %w", err)
	}

	return srv, nil
}

// Endpoint returns the base HTTP URL of the managed llama-server instance
// (e.g., "http://127.0.0.1:54321").
func (s *ManagedLlamaServer) Endpoint() string {
	if s == nil {
		return ""
	}
	return s.endpoint
}

// OpenAIEndpoint returns the OpenAI-compatible API base URL (".../v1").
func (s *ManagedLlamaServer) OpenAIEndpoint() string {
	if s == nil || s.endpoint == "" {
		return ""
	}
	return s.endpoint + "/v1"
}

// PID returns the OS process ID of the running llama-server, or 0 if unavailable.
func (s *ManagedLlamaServer) PID() int {
	if s == nil || s.cmd == nil || s.cmd.Process == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

// Close terminates the managed llama-server process cleanly and waits for exit.
func (s *ManagedLlamaServer) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		select {
		case <-s.done:
			return
		default:
		}
		if s.cmd == nil || s.cmd.Process == nil {
			return
		}
		// Try graceful interrupt first; fall back to Kill on Windows or timeout.
		if err := s.cmd.Process.Signal(os.Interrupt); err != nil {
			_ = s.cmd.Process.Kill()
			<-s.done
			return
		}
		select {
		case <-s.done:
			return
		case <-time.After(2 * time.Second):
			if kerr := s.cmd.Process.Kill(); kerr != nil && !errors.Is(kerr, os.ErrProcessDone) {
				s.closeErr = kerr
			}
			<-s.done
		}
	})
	return s.closeErr
}

func (s *ManagedLlamaServer) rtWaitHealthy(ctx context.Context) error {
	healthURL := s.endpoint + "/health"
	client := &http.Client{Timeout: 500 * time.Millisecond}
	ticker := time.NewTicker(rtLlamaHealthPollEvery)
	defer ticker.Stop()

	checkOnce := func() bool {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return resp.StatusCode == http.StatusOK
	}

	if checkOnce() {
		return nil
	}
	for {
		select {
		case <-s.done:
			if s.waitErr != nil {
				return fmt.Errorf("process exited before becoming healthy: %w", s.waitErr)
			}
			return errors.New("process exited before becoming healthy")
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if checkOnce() {
				return nil
			}
		}
	}
}

// RuntimeStatus summarizes local SLM runtime readiness for hybrid privacy mode.
type RuntimeStatus struct {
	OllamaURL          string           `json:"ollama_url"`
	OllamaAvailable    bool             `json:"ollama_available"`
	OllamaModels       []string         `json:"ollama_models"`
	LlamaServerPath    string           `json:"llama_server_path,omitempty"`
	LlamaServerFound   bool             `json:"llama_server_found"`
	InstalledModels    []InstalledModel `json:"installed_models"`
	RecommendedMode    string           `json:"recommended_mode"`
	RecommendedRuntime string           `json:"recommended_runtime"`
}

// ResolveOllamaModelName chooses the best local Ollama model tag for preset by
// checking <utaHome>/models/manifest.json, matching tags advertised by Ollama's
// /api/tags, and falling back to OllamaModelTag(spec) or preset itself.
func ResolveOllamaModelName(utaHome, preset string, ollamaModels []string) string {
	preset = strings.TrimSpace(preset)
	if preset == "" {
		preset = DefaultModel().ID
	}

	candidates := make([]string, 0, 4)
	if utaHome != "" {
		if m, err := LoadModelManifest(utaHome); err == nil {
			if entry, ok := m.Models[preset]; ok && strings.TrimSpace(entry.OllamaModel) != "" {
				candidates = append(candidates, strings.TrimSpace(entry.OllamaModel))
			}
		}
	}
	if spec, ok := LookupModel(preset); ok {
		candidates = append(candidates, OllamaModelTag(spec))
	}
	candidates = append(candidates, preset)

	if len(ollamaModels) > 0 {
		for _, cand := range candidates {
			lowCand := strings.ToLower(cand)
			for _, avail := range ollamaModels {
				lowAvail := strings.ToLower(strings.TrimSpace(avail))
				if lowAvail == lowCand || lowAvail == lowCand+":latest" {
					return strings.TrimSpace(avail)
				}
			}
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return preset
}

// DetectRuntimeStatus inspects local Ollama reachability, llama-server binary
// availability, and verified cached GGUF models under utaHome.
func DetectRuntimeStatus(ctx context.Context, utaHome, ollamaURL string) RuntimeStatus {
	resolvedOllama := ResolveOllamaBaseURL(ollamaURL)
	ollamaOK, ollamaModels := ProbeOllama(ctx, resolvedOllama)
	if ollamaModels == nil {
		ollamaModels = []string{}
	}
	llamaPath, llamaFound := FindLlamaServer(utaHome)
	installed, _ := ListInstalledModels(utaHome)
	if installed == nil {
		installed = []InstalledModel{}
	}

	hasVerifiedLocal := false
	for _, m := range installed {
		if m.Verified {
			hasVerifiedLocal = true
			break
		}
	}

	recRuntime := "none"
	switch {
	case ollamaOK:
		recRuntime = "ollama"
	case llamaFound:
		recRuntime = "llama-server"
	}

	recMode := "deterministic"
	if (ollamaOK && (hasVerifiedLocal || len(ollamaModels) > 0)) || (llamaFound && hasVerifiedLocal) {
		recMode = "hybrid"
	}

	return RuntimeStatus{
		OllamaURL:          resolvedOllama,
		OllamaAvailable:    ollamaOK,
		OllamaModels:       ollamaModels,
		LlamaServerPath:    llamaPath,
		LlamaServerFound:   llamaFound,
		InstalledModels:    installed,
		RecommendedMode:    recMode,
		RecommendedRuntime: recRuntime,
	}
}

func rtIsExecutableFile(path string) bool {
	st, err := os.Stat(path)
	if err != nil || st.IsDir() {
		return false
	}
	if runtime.GOOS == "windows" {
		return true
	}
	return st.Mode()&0o111 != 0
}

func rtReserveLoopbackPort(host string) (int, error) {
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		return 0, err
	}
	addr, ok := ln.Addr().(*net.TCPAddr)
	_ = ln.Close()
	if !ok || addr.Port <= 0 {
		return 0, errors.New("could not determine ephemeral TCP port")
	}
	return addr.Port, nil
}
