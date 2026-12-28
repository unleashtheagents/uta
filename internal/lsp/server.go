// Package lsp implements a minimal Language Server Protocol server over
// stdio: JSON-RPC 2.0 with Content-Length framing (the LSP base protocol)
// and just enough of the method surface for push diagnostics —
// initialize/initialized, textDocument/didOpen|didChange|didClose, and
// shutdown/exit — plus textDocument/formatting when a FormatFunc is
// wired. Spec: https://microsoft.github.io/language-server-protocol/.
//
// The package knows nothing about steer: a Server is a DiagnoseFunc plus
// framing. Whoever wires the server (internal/cli's `uta mission lsp`)
// decides what the diagnostics mean — the same registry posture as
// internal/mcp. Documents sync in full-text mode (TextDocumentSyncKind
// Full), so every didOpen/didChange hands DiagnoseFunc the whole source;
// the server keeps only the latest full text per open document, because
// formatting requests carry a URI but no text.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"unicode/utf8"
)

// LSP DiagnosticSeverity values.
const (
	SeverityError   = 1
	SeverityWarning = 2
)

// LSP CompletionItemKind values.
const (
	CompletionKindFunction = 3
	CompletionKindVariable = 6
	CompletionKindKeyword  = 14
	CompletionKindStruct   = 22
)

// maxContentLength bounds a single frame so a corrupt Content-Length
// header can't ask for an absurd allocation. 16 MiB matches the mcp
// server's scanner ceiling.
const maxContentLength = 16 * 1024 * 1024

// Position and Range use the protocol's zero-based lines and characters —
// converting from 1-based compiler positions is the caller's job.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Diagnostic is one squiggle: the subset of the protocol's Diagnostic
// shape that push-only diagnostics need.
type Diagnostic struct {
	Range    Range  `json:"range"`
	Severity int    `json:"severity,omitempty"`
	Source   string `json:"source,omitempty"`
	Message  string `json:"message"`
}

// TextEdit is one replacement. Formatting responses here always carry a
// single edit spanning the whole document — the standard shape for
// full-file formatters.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// MarkupContent is LSP's rich-text payload (kind = "markdown" or "plaintext").
type MarkupContent struct {
	Kind  string `json:"kind"`
	Value string `json:"value"`
}

// Hover is the response to textDocument/hover.
type Hover struct {
	Contents MarkupContent `json:"contents"`
	Range    *Range        `json:"range,omitempty"`
}

// FnTelemetry summarizes historical execution telemetry for one `.steer`
// agent fn across recorded subtasks.
type FnTelemetry struct {
	Calls         int     `json:"calls"`
	PassRate      float64 `json:"pass_rate"`
	P50Tokens     int64   `json:"p50_tokens"`
	P95Tokens     int64   `json:"p95_tokens"`
	AvgUSD        float64 `json:"avg_usd"`
	P50DurationMs int64   `json:"p50_duration_ms"`
}

// TelemetryFunc resolves historical telemetry for the named `.steer`
// agent fn. Returning nil (or Calls <= 0) omits the telemetry footer.
type TelemetryFunc func(name string) *FnTelemetry

// Location identifies a span inside a document URI (for textDocument/definition).
type Location struct {
	URI   string `json:"uri"`
	Range Range  `json:"range"`
}

// CompletionItem is one candidate returned by textDocument/completion.
type CompletionItem struct {
	Label         string         `json:"label"`
	Kind          int            `json:"kind,omitempty"`
	Detail        string         `json:"detail,omitempty"`
	Documentation *MarkupContent `json:"documentation,omitempty"`
	InsertText    string         `json:"insertText,omitempty"`
}

// DiagnoseFunc computes the full diagnostic set for one document state.
// It runs on every didOpen and didChange, so it should be pure and cheap
// (a parse + static check, never inference or I/O).
type DiagnoseFunc func(uri, text string) []Diagnostic

// FormatFunc renders the canonical form of one document state. ok=false
// means the document cannot be formatted as-is (parse errors, constructs
// the formatter would drop) — the request answers null and the buffer
// stays untouched. Same purity bar as DiagnoseFunc.
type FormatFunc func(uri, text string) (formatted string, ok bool)

// HoverFunc computes hover documentation at pos (zero-based line and UTF-16
// character). Returning nil answers JSON null.
type HoverFunc func(uri, text string, pos Position) *Hover

// DefinitionFunc resolves definition targets at pos. Returning nil or empty
// answers JSON null.
type DefinitionFunc func(uri, text string, pos Position) []Location

// CompletionFunc computes completion items at pos. Returning nil or empty
// answers an empty JSON array [].
type CompletionFunc func(uri, text string, pos Position) []CompletionItem

// Server serves push diagnostics and optional editor features for one
// connection.
type Server struct {
	name       string
	version    string
	diagnose   DiagnoseFunc
	format     FormatFunc
	hover      HoverFunc
	telemetry  TelemetryFunc
	definition DefinitionFunc
	completion CompletionFunc
	docs       map[string]string
}

// NewServer constructs a server. The name and version appear in the
// initialize response's serverInfo.
func NewServer(name, version string, diagnose DiagnoseFunc) *Server {
	return &Server{name: name, version: version, diagnose: diagnose, docs: map[string]string{}}
}

// SetFormatter enables textDocument/formatting: the initialize response
// advertises documentFormattingProvider and requests answer with one
// whole-document TextEdit (or null when f declines or nothing changes).
// Call before Serve.
func (s *Server) SetFormatter(f FormatFunc) { s.format = f }

// SetHover enables textDocument/hover and advertises hoverProvider in
// initialize capabilities. Call before Serve.
func (s *Server) SetHover(f HoverFunc) { s.hover = f }

// SetTelemetry enables built-in textDocument/hover over `.steer` agent fn
// declarations and call sites (used when SetHover is not set), enriching
// hover cards with historical SQLite execution telemetry when fn returns data
// with Calls > 0. Call before Serve.
func (s *Server) SetTelemetry(fn TelemetryFunc) { s.telemetry = fn }

// SetDefinition enables textDocument/definition and advertises
// definitionProvider in initialize capabilities. Call before Serve.
func (s *Server) SetDefinition(f DefinitionFunc) { s.definition = f }

// SetCompletion enables textDocument/completion and advertises
// completionProvider in initialize capabilities. Call before Serve.
func (s *Server) SetCompletion(f CompletionFunc) { s.completion = f }

// message is the JSON-RPC 2.0 envelope; id+method is a request, method
// alone a notification, id + (result|error) a response.
type message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

const (
	codeParseError     = -32700
	codeMethodNotFound = -32601
	codeInternalError  = -32603
)

// Serve reads framed JSON-RPC messages from r, dispatches them, and writes
// responses and publishDiagnostics notifications to w. It returns on the
// exit notification, when r is closed (an editor that dies without the
// shutdown/exit dance is a clean hang-up, not an error), when ctx is done,
// or on an unrecoverable read/write error. Everything runs on the calling
// goroutine — diagnostics are synchronous, so there is nothing to overlap.
func (s *Server) Serve(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReader(r)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		payload, err := readFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		var msg message
		if err := json.Unmarshal(payload, &msg); err != nil {
			if werr := writeFrame(w, errorResponse(nil, codeParseError, "parse error: "+err.Error())); werr != nil {
				return werr
			}
			continue
		}
		if msg.Method == "exit" {
			return nil
		}
		for _, out := range s.handle(msg) {
			if err := writeFrame(w, out); err != nil {
				return err
			}
		}
	}
}

// handle dispatches one message and returns the frames to write, in order.
// Notifications that carry no reaction return nil.
func (s *Server) handle(msg message) []*message {
	isNotification := len(msg.ID) == 0 || string(msg.ID) == "null"
	switch msg.Method {
	case "initialize":
		return []*message{s.initializeResponse(msg.ID)}

	case "initialized":
		return nil

	case "textDocument/didOpen":
		var p struct {
			TextDocument struct {
				URI  string `json:"uri"`
				Text string `json:"text"`
			} `json:"textDocument"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil
		}
		s.docs[p.TextDocument.URI] = p.TextDocument.Text
		return []*message{s.publish(p.TextDocument.URI, p.TextDocument.Text)}

	case "textDocument/didChange":
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
			ContentChanges []struct {
				Text string `json:"text"`
			} `json:"contentChanges"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil || len(p.ContentChanges) == 0 {
			return nil
		}
		// Full sync (advertised in initialize): the last change carries
		// the entire document.
		text := p.ContentChanges[len(p.ContentChanges)-1].Text
		s.docs[p.TextDocument.URI] = text
		return []*message{s.publish(p.TextDocument.URI, text)}

	case "textDocument/didClose":
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return nil
		}
		delete(s.docs, p.TextDocument.URI)
		// Publish an empty set: editors keep stale squiggles unless told
		// the closed document is clean.
		return []*message{publishMessage(p.TextDocument.URI, nil)}

	case "textDocument/formatting":
		if s.format == nil {
			// Not advertised, so a spec-abiding client never sends it.
			return []*message{errorResponse(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)}
		}
		var p struct {
			TextDocument struct {
				URI string `json:"uri"`
			} `json:"textDocument"`
		}
		null := &message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("null")}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return []*message{null}
		}
		text, open := s.docs[p.TextDocument.URI]
		if !open {
			return []*message{null}
		}
		formatted, ok := s.format(p.TextDocument.URI, text)
		if !ok || formatted == text {
			return []*message{null}
		}
		b, err := json.Marshal([]TextEdit{{Range: wholeDocumentRange(text), NewText: formatted}})
		if err != nil {
			return []*message{errorResponse(msg.ID, codeInternalError, "marshal edits: "+err.Error())}
		}
		return []*message{{JSONRPC: "2.0", ID: msg.ID, Result: b}}

	case "textDocument/hover":
		if s.hover == nil && s.telemetry == nil {
			return []*message{errorResponse(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)}
		}
		var p textDocumentPositionParams
		null := &message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("null")}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return []*message{null}
		}
		text, open := s.docs[p.TextDocument.URI]
		if !open {
			return []*message{null}
		}
		var h *Hover
		if s.hover != nil {
			h = s.hover(p.TextDocument.URI, text, p.Position)
		} else {
			h = s.buildHover(text, p.Position)
		}
		if h == nil {
			return []*message{null}
		}
		b, err := json.Marshal(h)
		if err != nil {
			return []*message{errorResponse(msg.ID, codeInternalError, "marshal hover: "+err.Error())}
		}
		return []*message{{JSONRPC: "2.0", ID: msg.ID, Result: b}}

	case "textDocument/definition":
		if s.definition == nil {
			return []*message{errorResponse(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)}
		}
		var p textDocumentPositionParams
		null := &message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("null")}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return []*message{null}
		}
		text, open := s.docs[p.TextDocument.URI]
		if !open {
			return []*message{null}
		}
		locs := s.definition(p.TextDocument.URI, text, p.Position)
		if len(locs) == 0 {
			return []*message{null}
		}
		b, err := json.Marshal(locs)
		if err != nil {
			return []*message{errorResponse(msg.ID, codeInternalError, "marshal definition: "+err.Error())}
		}
		return []*message{{JSONRPC: "2.0", ID: msg.ID, Result: b}}

	case "textDocument/completion":
		if s.completion == nil {
			return []*message{errorResponse(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)}
		}
		var p textDocumentPositionParams
		empty := &message{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("[]")}
		if err := json.Unmarshal(msg.Params, &p); err != nil {
			return []*message{empty}
		}
		text, open := s.docs[p.TextDocument.URI]
		if !open {
			return []*message{empty}
		}
		items := s.completion(p.TextDocument.URI, text, p.Position)
		if items == nil {
			items = []CompletionItem{}
		}
		b, err := json.Marshal(items)
		if err != nil {
			return []*message{errorResponse(msg.ID, codeInternalError, "marshal completion: "+err.Error())}
		}
		return []*message{{JSONRPC: "2.0", ID: msg.ID, Result: b}}

	case "shutdown":
		return []*message{{JSONRPC: "2.0", ID: msg.ID, Result: json.RawMessage("null")}}

	default:
		if isNotification {
			// $/-prefixed and other unknown notifications are ignorable by spec.
			return nil
		}
		return []*message{errorResponse(msg.ID, codeMethodNotFound, "method not found: "+msg.Method)}
	}
}

func (s *Server) initializeResponse(id json.RawMessage) *message {
	// TextDocumentSyncKind.Full — the client sends whole documents, so
	// DiagnoseFunc never needs incremental patching.
	caps := map[string]any{"textDocumentSync": 1}
	if s.format != nil {
		caps["documentFormattingProvider"] = true
	}
	if s.hover != nil || s.telemetry != nil {
		caps["hoverProvider"] = true
	}
	if s.definition != nil {
		caps["definitionProvider"] = true
	}
	if s.completion != nil {
		caps["completionProvider"] = map[string]any{
			"triggerCharacters": []string{"@", "$", "("},
		}
	}
	result := map[string]any{
		"capabilities": caps,
		"serverInfo":   map[string]any{"name": s.name, "version": s.version},
	}
	b, err := json.Marshal(result)
	if err != nil {
		return errorResponse(id, codeInternalError, "marshal initialize result: "+err.Error())
	}
	return &message{JSONRPC: "2.0", ID: id, Result: b}
}

// publish runs the diagnose function over one document state and wraps the
// result in a publishDiagnostics notification.
func (s *Server) publish(uri, text string) *message {
	var diags []Diagnostic
	if s.diagnose != nil {
		diags = s.diagnose(uri, text)
	}
	return publishMessage(uri, diags)
}

func publishMessage(uri string, diags []Diagnostic) *message {
	if diags == nil {
		// The spec wants an array; a JSON null would trip strict clients.
		diags = []Diagnostic{}
	}
	params, err := json.Marshal(map[string]any{"uri": uri, "diagnostics": diags})
	if err != nil {
		return errorResponse(nil, codeInternalError, "marshal diagnostics: "+err.Error())
	}
	return &message{JSONRPC: "2.0", Method: "textDocument/publishDiagnostics", Params: params}
}

// wholeDocumentRange spans text from its first character through its
// last, so one TextEdit replaces the entire document. Character offsets
// are UTF-16 code units, the protocol's default position encoding.
func wholeDocumentRange(text string) Range {
	last := text
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		last = text[i+1:]
	}
	n := 0
	for _, r := range last {
		n++
		if r > 0xFFFF {
			n++ // surrogate pair
		}
	}
	return Range{End: Position{Line: strings.Count(text, "\n"), Character: n}}
}

// readFrame reads one base-protocol frame: header lines terminated by an
// empty line, then exactly Content-Length bytes of payload. Header names
// are case-insensitive; everything but Content-Length is ignored.
func readFrame(br *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && strings.TrimSpace(line) != "" {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		line = strings.TrimRight(line, "\r\n")
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if !ok {
			return nil, fmt.Errorf("lsp: malformed header %q", line)
		}
		if strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			n, err := strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return nil, fmt.Errorf("lsp: bad Content-Length %q", strings.TrimSpace(value))
			}
			length = n
		}
	}
	if length < 0 {
		return nil, errors.New("lsp: frame missing Content-Length header")
	}
	if length > maxContentLength {
		return nil, fmt.Errorf("lsp: Content-Length %d exceeds %d-byte limit", length, maxContentLength)
	}
	buf := make([]byte, length)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func writeFrame(w io.Writer, msg *message) error {
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "Content-Length: %d\r\n\r\n", len(b)); err != nil {
		return err
	}
	_, err = w.Write(b)
	return err
}

func errorResponse(id json.RawMessage, code int, msg string) *message {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return &message{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: msg}}
}

type textDocumentPositionParams struct {
	TextDocument struct {
		URI string `json:"uri"`
	} `json:"textDocument"`
	Position Position `json:"position"`
}

// UTF16ToByteOffset converts a zero-based UTF-16 code-unit column on a single
// line into a clamped byte index in line.
func UTF16ToByteOffset(line string, utf16Col int) int {
	if utf16Col <= 0 {
		return 0
	}
	units := 0
	for idx, r := range line {
		if units >= utf16Col {
			return idx
		}
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return len(line)
}

// ByteToUTF16Offset converts a zero-based byte index on a single line into a
// zero-based UTF-16 code-unit column.
func ByteToUTF16Offset(line string, byteCol int) int {
	if byteCol <= 0 {
		return 0
	}
	if byteCol > len(line) {
		byteCol = len(line)
	}
	units := 0
	for _, r := range line[:byteCol] {
		if r > 0xFFFF {
			units += 2
		} else {
			units++
		}
	}
	return units
}

// PathToURI converts a local filesystem path (Unix "/a/b" or Windows
// `C:\a\b` / `\\server\share\a`) into a canonical file:// URI
// ("file:///a/b", "file:///C:/a/b", "file://server/share/a").
func PathToURI(fsPath string) string {
	if fsPath == "" {
		return ""
	}
	slash := strings.ReplaceAll(fsPath, "\\", "/")
	if strings.HasPrefix(slash, "//") {
		rest := strings.TrimPrefix(slash, "//")
		host, tail, _ := strings.Cut(rest, "/")
		return "file://" + host + "/" + escapeURIPathSegments(tail, false)
	}
	hasDrive := len(slash) >= 2 && isASCIIAlpha(slash[0]) && slash[1] == ':'
	trimmed := strings.TrimPrefix(slash, "/")
	escaped := escapeURIPathSegments(trimmed, hasDrive)
	return "file:///" + escaped
}

func escapeURIPathSegments(p string, preserveFirstDrive bool) string {
	if p == "" {
		return ""
	}
	parts := strings.Split(p, "/")
	for i, seg := range parts {
		if i == 0 && preserveFirstDrive && len(seg) == 2 && isASCIIAlpha(seg[0]) && seg[1] == ':' {
			continue
		}
		parts[i] = url.PathEscape(seg)
	}
	return strings.Join(parts, "/")
}

// URIToPath converts a file:// URI into a local path. Supports Unix paths
// ("file:///Users/alice/m.steer"), Windows drive URIs ("file:///C:/dir/m.steer"
// and VS Code's percent-encoded "file:///c%3A/dir/m.steer"), and UNC URIs
// ("file://server/share/m.steer"). On Windows, slashes become native
// backslashes via filepath.FromSlash.
func URIToPath(rawURI string) (string, bool) {
	u, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(u.Scheme, "file") {
		return "", false
	}
	decoded, err := url.PathUnescape(u.Path)
	if err != nil {
		decoded = u.Path
	}
	host, _ := url.PathUnescape(u.Host)
	switch {
	case host != "" && !strings.EqualFold(host, "localhost"):
		if len(host) == 2 && isASCIIAlpha(host[0]) && host[1] == ':' {
			decoded = host + decoded
		} else {
			decoded = "//" + host + decoded
		}
	case len(decoded) >= 3 && decoded[0] == '/' && isASCIIAlpha(decoded[1]) && decoded[2] == ':':
		decoded = decoded[1:]
	}
	if decoded == "" {
		return "", false
	}
	if runtime.GOOS == "windows" {
		return filepath.FromSlash(decoded), true
	}
	return decoded, true
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

type steerTokKind int

const (
	stIdent steerTokKind = iota + 1
	stLParen
	stRParen
	stOther
)

type steerTok struct {
	kind      steerTokKind
	text      string
	line      int
	startChar int
	endChar   int
	startOff  int
	endOff    int
}

func isSteerIdentStart(r rune) bool {
	return r == '_' || (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z')
}

func isSteerIdentPart(r rune) bool {
	return isSteerIdentStart(r) || (r >= '0' && r <= '9')
}

func utf16Units(r rune) int {
	if r > 0xFFFF {
		return 2
	}
	return 1
}

// scanSteerTokens scans `.steer` source into lightweight tokens with
// 0-based line numbers and UTF-16 column offsets, skipping `#!` shebangs,
// `//` line comments, `"..."` strings, and `"""..."""` prompt blocks so
// hover resolution never misfires inside comments or literal text.
func scanSteerTokens(src string) []steerTok {
	var toks []steerTok
	off := 0
	line := 0
	col := 0

	advance := func() rune {
		r, w := utf8.DecodeRuneInString(src[off:])
		off += w
		if r == '\n' {
			line++
			col = 0
		} else {
			col += utf16Units(r)
		}
		return r
	}

	if strings.HasPrefix(src, "#!") {
		for off < len(src) && src[off] != '\n' {
			advance()
		}
	}

	for off < len(src) {
		r, _ := utf8.DecodeRuneInString(src[off:])
		switch {
		case r == ' ' || r == '\t' || r == '\r' || r == '\n':
			advance()
		case strings.HasPrefix(src[off:], "//"):
			for off < len(src) && src[off] != '\n' {
				advance()
			}
		case strings.HasPrefix(src[off:], `"""`):
			advance()
			advance()
			advance()
			for off < len(src) {
				if strings.HasPrefix(src[off:], `"""`) {
					advance()
					advance()
					advance()
					break
				}
				advance()
			}
		case r == '"':
			advance()
			for off < len(src) {
				ch := advance()
				if ch == '\\' && off < len(src) {
					advance()
					continue
				}
				if ch == '"' || ch == '\n' {
					break
				}
			}
		case isSteerIdentStart(r):
			startOff, startLine, startCol := off, line, col
			for off < len(src) {
				nr, _ := utf8.DecodeRuneInString(src[off:])
				if !isSteerIdentPart(nr) {
					break
				}
				advance()
			}
			toks = append(toks, steerTok{
				kind:      stIdent,
				text:      src[startOff:off],
				line:      startLine,
				startChar: startCol,
				endChar:   col,
				startOff:  startOff,
				endOff:    off,
			})
		case r == '(':
			startOff, startLine, startCol := off, line, col
			advance()
			toks = append(toks, steerTok{
				kind:      stLParen,
				text:      "(",
				line:      startLine,
				startChar: startCol,
				endChar:   col,
				startOff:  startOff,
				endOff:    off,
			})
		case r == ')':
			startOff, startLine, startCol := off, line, col
			advance()
			toks = append(toks, steerTok{
				kind:      stRParen,
				text:      ")",
				line:      startLine,
				startChar: startCol,
				endChar:   col,
				startOff:  startOff,
				endOff:    off,
			})
		default:
			startOff, startLine, startCol := off, line, col
			advance()
			toks = append(toks, steerTok{
				kind:      stOther,
				text:      src[startOff:off],
				line:      startLine,
				startChar: startCol,
				endChar:   col,
				startOff:  startOff,
				endOff:    off,
			})
		}
	}
	return toks
}

func extractAgentFnDecls(src string, toks []steerTok) map[string]string {
	decls := map[string]string{}
	for i := 0; i+2 < len(toks); i++ {
		if toks[i].kind != stIdent || toks[i].text != "agent" {
			continue
		}
		if toks[i+1].kind != stIdent || toks[i+1].text != "fn" {
			continue
		}
		if toks[i+2].kind != stIdent {
			continue
		}
		name := toks[i+2].text
		startOff := toks[i].startOff
		endOff := len(src)
		for j := i + 3; j < len(toks); j++ {
			if toks[j].kind == stIdent {
				switch toks[j].text {
				case "prompt", "agent", "mission", "type":
					endOff = toks[j].startOff
					j = len(toks)
				}
			}
		}
		header := strings.TrimSpace(src[startOff:endOff])
		if header != "" {
			decls[name] = header
		}
	}
	return decls
}

func (s *Server) buildHover(text string, pos Position) *Hover {
	toks := scanSteerTokens(text)
	idx := -1
	for i, tok := range toks {
		if tok.kind == stIdent && tok.line == pos.Line && pos.Character >= tok.startChar && pos.Character < tok.endChar {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	tok := toks[idx]
	isDecl := idx >= 2 &&
		toks[idx-2].kind == stIdent && toks[idx-2].text == "agent" &&
		toks[idx-1].kind == stIdent && toks[idx-1].text == "fn"
	isCall := false
	if !isDecl && idx+1 < len(toks) && toks[idx+1].kind == stLParen {
		switch {
		case tok.text == "any" && idx >= 1 && toks[idx-1].kind == stIdent && toks[idx-1].text == "worker":
		case tok.text == "dry" && idx >= 1 && toks[idx-1].kind == stIdent && toks[idx-1].text == "until":
		default:
			isCall = true
		}
	}
	if !isDecl && !isCall {
		return nil
	}

	decls := extractAgentFnDecls(text, toks)
	decl, hasDecl := decls[tok.text]
	var tel *FnTelemetry
	if s.telemetry != nil {
		tel = s.telemetry(tok.text)
	}
	hasTel := tel != nil && tel.Calls > 0
	if !hasDecl && !hasTel {
		return nil
	}

	header := decl
	if !hasDecl {
		header = "agent fn " + tok.text
	}
	md := "```steer\n" + header + "\n```"
	if hasTel {
		md += "\n\n" + FormatTelemetryFooter(tel)
	}
	r := Range{
		Start: Position{Line: tok.line, Character: tok.startChar},
		End:   Position{Line: tok.line, Character: tok.endChar},
	}
	return &Hover{
		Contents: MarkupContent{Kind: "markdown", Value: md},
		Range:    &r,
	}
}

// FormatTelemetryFooter renders historical agent fn telemetry as a compact
// Markdown footer line for LSP hover cards.
func FormatTelemetryFooter(tel *FnTelemetry) string {
	if tel == nil || tel.Calls <= 0 {
		return ""
	}
	callWord := "calls"
	if tel.Calls == 1 {
		callWord = "call"
	}
	pct := tel.PassRate
	if pct >= 0 && pct <= 1.0 {
		pct *= 100.0
	}
	if pct < 0 {
		pct = 0
	} else if pct > 100 {
		pct = 100
	}
	return fmt.Sprintf(
		"**Historical Telemetry** (%d %s): pass %.0f%% · p50 %s tok / p95 %s tok · avg $%.4f · p50 %s",
		tel.Calls,
		callWord,
		math.Round(pct),
		formatIntCommas(tel.P50Tokens),
		formatIntCommas(tel.P95Tokens),
		tel.AvgUSD,
		formatDurationMs(tel.P50DurationMs),
	)
}

func formatIntCommas(n int64) string {
	neg := n < 0
	if neg {
		n = -n
	}
	s := strconv.FormatInt(n, 10)
	if len(s) <= 3 {
		if neg {
			return "-" + s
		}
		return s
	}
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
		if len(s) > rem {
			b.WriteByte(',')
		}
	}
	for i := rem; i < len(s); i += 3 {
		if i > rem {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	return b.String()
}

func formatDurationMs(ms int64) string {
	if ms < 0 {
		ms = 0
	}
	if ms >= 1000 {
		return fmt.Sprintf("%.1fs", float64(ms)/1000.0)
	}
	return fmt.Sprintf("%dms", ms)
}
