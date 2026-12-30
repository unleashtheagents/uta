package privacy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/redact"
)

// ErrLocalExtractorUnavailable is returned when ModeHybrid is active with
// FailClosed enabled (default) and the local Stage 2 SLM extractor fails or
// returns invalid output.
var ErrLocalExtractorUnavailable = errors.New("local privacy extractor unavailable")

// Span priority tiers governing overlap resolution:
// SECRET > EMAIL > HOST/IP > PHONE/SSN/CC > CUSTOM > ORG/PERSON/PROJECT/ID.
const (
	PrioritySecret = 100
	PriorityEmail  = 90
	PriorityHost   = 80
	PriorityPII    = 70
	PriorityCustom = 60
	PriorityEntity = 50
)

const (
	coreDefaultSLMChunkBytes = 4096
	coreDefaultSLMTimeout    = 15 * time.Second
	coreDefaultSLMEndpoint   = "http://127.0.0.1:11434/v1/chat/completions"
	coreMaxSLMResponseBytes  = 2 << 20 // 2 MiB safety cap
)

// Span represents a located sensitive substring in an input text.
type Span struct {
	Start    int    `json:"start"`
	End      int    `json:"end"`
	Text     string `json:"text"`
	Type     string `json:"type"`
	Priority int    `json:"priority"`
}

// SpanExtractor locates sensitive spans in text without rewriting the text itself.
type SpanExtractor interface {
	ExtractSpans(ctx context.Context, text string) ([]Span, error)
}

var (
	coreRedactedMarkerRE = regexp.MustCompile(`\[REDACTED:[a-z0-9-]+\]`)
	coreVaultTokenAnyRE  = regexp.MustCompile(`__UTA_[0-9A-F]{4}_[A-Z0-9]+(?:_[A-Z0-9]+)*_[0-9]+__`)
	coreInternalHostRE   = regexp.MustCompile(`(?i)[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)*\.(?:internal|local|corp|lan)`)
	coreIPv4RE           = regexp.MustCompile(`\d{1,3}\.\d{1,3}\.\d{1,3}\.\d{1,3}`)
	coreThinkTagRE       = regexp.MustCompile(`(?is)<think>.*?</think>`)
)

// coreSLMAllowedTypes restricts Stage 2 SLM output categories to known entity kinds.
var coreSLMAllowedTypes = map[string]bool{
	"PERSON":  true,
	"ORG":     true,
	"EMAIL":   true,
	"HOST":    true,
	"PROJECT": true,
	"ID":      true,
}

// coreDisallowedSLMTokens prevents tiny local models from ever tagging bare
// programming language keywords or common stdlib/protocol tokens as entities.
var coreDisallowedSLMTokens = map[string]bool{
	"if": true, "else": true, "for": true, "while": true, "do": true,
	"func": true, "function": true, "def": true, "class": true, "struct": true,
	"interface": true, "type": true, "package": true, "import": true, "export": true,
	"from": true, "return": true, "yield": true, "break": true, "continue": true,
	"switch": true, "case": true, "default": true, "select": true, "defer": true,
	"go": true, "chan": true, "map": true, "range": true, "var": true, "let": true,
	"const": true, "static": true, "public": true, "private": true, "protected": true,
	"void": true, "new": true, "this": true, "self": true, "super": true,
	"try": true, "catch": true, "finally": true, "throw": true, "raise": true,
	"async": true, "await": true, "true": true, "false": true, "nil": true,
	"null": true, "none": true, "undefined": true, "nan": true,
	"int": true, "int8": true, "int16": true, "int32": true, "int64": true,
	"uint": true, "uint8": true, "uint16": true, "uint32": true, "uint64": true,
	"float": true, "float32": true, "float64": true, "bool": true, "boolean": true,
	"byte": true, "rune": true, "string": true, "bytes": true, "error": true,
	"any": true, "object": true, "array": true, "list": true, "dict": true,
	"err": true, "ctx": true, "fmt": true, "json": true, "yaml": true,
	"http": true, "https": true, "tcp": true, "udp": true, "utf8": true,
	"localhost": true, "sql": true, "where": true, "table": true, "index": true,
	"insert": true, "update": true, "delete": true, "create": true, "drop": true,
	"main": true, "test": true, "todo": true, "fixme": true, "echo": true,
}

// ResolveSpans resolves overlapping candidate spans by choosing highest-priority
// (and longest within equal priority) spans first, skipping overlapping ranges,
// and returning accepted spans sorted by ascending Start offset.
func ResolveSpans(spans []Span) []Span {
	if len(spans) == 0 {
		return nil
	}
	cands := make([]Span, 0, len(spans))
	for _, sp := range spans {
		if sp.Start < 0 || sp.End <= sp.Start {
			continue
		}
		cands = append(cands, sp)
	}
	if len(cands) == 0 {
		return nil
	}

	sort.Slice(cands, func(i, j int) bool {
		if cands[i].Priority != cands[j].Priority {
			return cands[i].Priority > cands[j].Priority
		}
		li := cands[i].End - cands[i].Start
		lj := cands[j].End - cands[j].Start
		if li != lj {
			return li > lj
		}
		return cands[i].Start < cands[j].Start
	})

	accepted := make([]Span, 0, len(cands))
	for _, c := range cands {
		overlap := false
		for _, a := range accepted {
			if c.Start < a.End && a.Start < c.End {
				overlap = true
				break
			}
		}
		if !overlap {
			accepted = append(accepted, c)
		}
	}

	sort.Slice(accepted, func(i, j int) bool {
		return accepted[i].Start < accepted[j].Start
	})
	return accepted
}

type coreByteRange struct {
	start int
	end   int
}

func coreFindProtectedRanges(text string) []coreByteRange {
	var ranges []coreByteRange
	for _, loc := range coreRedactedMarkerRE.FindAllStringIndex(text, -1) {
		ranges = append(ranges, coreByteRange{start: loc[0], end: loc[1]})
	}
	for _, loc := range coreVaultTokenAnyRE.FindAllStringIndex(text, -1) {
		ranges = append(ranges, coreByteRange{start: loc[0], end: loc[1]})
	}
	return ranges
}

func coreOverlapsRange(start, end int, ranges []coreByteRange) bool {
	for _, r := range ranges {
		if start < r.end && r.start < end {
			return true
		}
	}
	return false
}

func coreIsASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func coreIsASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func coreIsASCIIAlnum(b byte) bool {
	return coreIsASCIIAlpha(b) || coreIsASCIIDigit(b)
}

// DeterministicExtractor implements Stage 1 deterministic span extraction:
//   - PII via internal/redact.ScanPII (email, credit card, SSN, phone)
//   - Internal hostnames (*.internal, *.local, *.corp, *.lan)
//   - RFC1918 private IPv4 addresses (10/8, 172.16/12, 192.168/16; never loopback)
//   - Custom literal and regex terms from .uta/privacy.yaml
type DeterministicExtractor struct {
	customTerms []CustomTerm
}

// NewDeterministicExtractor constructs a Stage 1 extractor from customTerms.
func NewDeterministicExtractor(customTerms []CustomTerm) (*DeterministicExtractor, error) {
	compiled := make([]CustomTerm, len(customTerms))
	copy(compiled, customTerms)
	for i := range compiled {
		if _, err := compiled[i].Compile(); err != nil {
			return nil, fmt.Errorf("custom_terms[%d]: %w", i, err)
		}
	}
	return &DeterministicExtractor{customTerms: compiled}, nil
}

// ExtractSpans finds all deterministic sensitive spans in text.
func (d *DeterministicExtractor) ExtractSpans(_ context.Context, text string) ([]Span, error) {
	if text == "" {
		return nil, nil
	}

	protected := coreFindProtectedRanges(text)
	var spans []Span

	// 1. Deterministic PII via internal/redact.ScanPII.
	for _, m := range redact.ScanPII(text) {
		if coreOverlapsRange(m.Start, m.End, protected) {
			continue
		}
		typ, prio := coreMapPIIType(m.Type)
		spans = append(spans, Span{
			Start:    m.Start,
			End:      m.End,
			Text:     m.Value,
			Type:     typ,
			Priority: prio,
		})
	}

	// 2. Internal hostnames (*.internal, *.local, *.corp, *.lan).
	for _, loc := range coreInternalHostRE.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if coreOverlapsRange(start, end, protected) {
			continue
		}
		if !coreValidHostBoundaries(text, start, end) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Text:     text[start:end],
			Type:     "HOST",
			Priority: PriorityHost,
		})
	}

	// 3. RFC1918 private IPv4 addresses (excluding loopback 127.0.0.1 etc.).
	for _, loc := range coreIPv4RE.FindAllStringIndex(text, -1) {
		start, end := loc[0], loc[1]
		if coreOverlapsRange(start, end, protected) {
			continue
		}
		if !coreValidIPv4Boundaries(text, start, end) {
			continue
		}
		candidate := text[start:end]
		if !coreIsRFC1918IPv4(candidate) {
			continue
		}
		spans = append(spans, Span{
			Start:    start,
			End:      end,
			Text:     candidate,
			Type:     "IP",
			Priority: PriorityHost,
		})
	}

	// 4. Custom literal & regex terms from .uta/privacy.yaml.
	for _, term := range d.customTerms {
		cat := term.NormalizedType()
		if term.compiledLiteral != nil {
			checkLeft := len(term.Value) > 0 && coreIsASCIIAlnum(term.Value[0])
			checkRight := len(term.Value) > 0 && coreIsASCIIAlnum(term.Value[len(term.Value)-1])
			for _, loc := range term.compiledLiteral.FindAllStringIndex(text, -1) {
				start, end := loc[0], loc[1]
				if start >= end || coreOverlapsRange(start, end, protected) {
					continue
				}
				if checkLeft && start > 0 && coreIsASCIIAlnum(text[start-1]) {
					continue
				}
				if checkRight && end < len(text) && coreIsASCIIAlnum(text[end]) {
					continue
				}
				spans = append(spans, Span{
					Start:    start,
					End:      end,
					Text:     text[start:end],
					Type:     cat,
					Priority: PriorityCustom,
				})
			}
		}
		if term.compiledPattern != nil {
			for _, loc := range term.compiledPattern.FindAllStringIndex(text, -1) {
				start, end := loc[0], loc[1]
				if start >= end || coreOverlapsRange(start, end, protected) {
					continue
				}
				spans = append(spans, Span{
					Start:    start,
					End:      end,
					Text:     text[start:end],
					Type:     cat,
					Priority: PriorityCustom,
				})
			}
		}
	}

	return spans, nil
}

func coreMapPIIType(t redact.PIIType) (string, int) {
	switch t {
	case redact.PIIEmail:
		return "EMAIL", PriorityEmail
	case redact.PIICreditCard:
		return "CREDIT_CARD", PriorityPII
	case redact.PIISSN:
		return "SSN", PriorityPII
	case redact.PIIPhone:
		return "PHONE", PriorityPII
	default:
		return SanitizeCategory(string(t)), PriorityPII
	}
}

func coreValidHostBoundaries(text string, start, end int) bool {
	if start > 0 {
		prev := text[start-1]
		if coreIsASCIIAlnum(prev) || prev == '-' || prev == '_' {
			return false
		}
		if prev == '.' && start >= 2 && coreIsASCIIAlnum(text[start-2]) {
			return false
		}
	}
	if end < len(text) {
		next := text[end]
		if coreIsASCIIAlnum(next) || next == '-' || next == '_' {
			return false
		}
		if next == '.' && end+1 < len(text) && coreIsASCIIAlnum(text[end+1]) {
			return false
		}
	}
	return true
}

func coreValidIPv4Boundaries(text string, start, end int) bool {
	if start > 0 {
		prev := text[start-1]
		if coreIsASCIIAlnum(prev) || prev == '_' {
			return false
		}
		if prev == '.' && start >= 2 && coreIsASCIIAlnum(text[start-2]) {
			return false
		}
	}
	if end < len(text) {
		next := text[end]
		if coreIsASCIIAlnum(next) || next == '_' {
			return false
		}
		if next == '.' && end+1 < len(text) && coreIsASCIIAlnum(text[end+1]) {
			return false
		}
	}
	return true
}

func coreIsRFC1918IPv4(s string) bool {
	parts := strings.Split(s, ".")
	if len(parts) != 4 {
		return false
	}
	var octets [4]int
	for i, p := range parts {
		if len(p) == 0 || (len(p) > 1 && p[0] == '0') {
			return false
		}
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 || n > 255 {
			return false
		}
		octets[i] = n
	}
	if octets[0] == 10 {
		return true
	}
	if octets[0] == 172 && octets[1] >= 16 && octets[1] <= 31 {
		return true
	}
	if octets[0] == 192 && octets[1] == 168 {
		return true
	}
	return false
}

// LocalSLMOptions configures Stage 2 local OpenAI-compatible SLM span extraction.
type LocalSLMOptions struct {
	// Endpoint is the base URL or full /v1/chat/completions URL of the local
	// Ollama or llama-server instance (defaults to http://127.0.0.1:11434/v1/chat/completions).
	Endpoint string
	// Model is the local model identifier sent in the chat completions request.
	Model string
	// Client overrides the HTTP client used to call the local server.
	Client *http.Client
	// MaxChunkBytes bounds each chunk sent to the local SLM (default 4096).
	MaxChunkBytes int
	// DisableThinking disables reasoning tokens (sends think: false and Qwen3
	// /no_think hint). Defaults to true when nil.
	DisableThinking *bool
	// APIKey optionally sets an Authorization Bearer header if the local server requires one.
	APIKey string
}

// LocalSLMExtractor calls a local OpenAI-compatible chat completions endpoint
// asking ONLY for JSON entity spans, then strictly verifies in Go that every
// returned entity occurs verbatim in the original chunk before emitting a Span.
type LocalSLMExtractor struct {
	endpoint        string
	model           string
	client          *http.Client
	maxChunkBytes   int
	disableThinking bool
	apiKey          string
}

// NewLocalSLMExtractor constructs a Stage 2 local SLM span extractor.
func NewLocalSLMExtractor(opts LocalSLMOptions) *LocalSLMExtractor {
	endpoint := coreNormalizeChatEndpoint(opts.Endpoint)
	model := strings.TrimSpace(opts.Model)
	if model == "" {
		model = DefaultModelPreset
	}
	client := opts.Client
	if client == nil {
		client = &http.Client{Timeout: coreDefaultSLMTimeout}
	}
	chunkBytes := opts.MaxChunkBytes
	if chunkBytes <= 0 {
		chunkBytes = coreDefaultSLMChunkBytes
	}
	disableThinking := true
	if opts.DisableThinking != nil {
		disableThinking = *opts.DisableThinking
	}
	return &LocalSLMExtractor{
		endpoint:        endpoint,
		model:           model,
		client:          client,
		maxChunkBytes:   chunkBytes,
		disableThinking: disableThinking,
		apiKey:          strings.TrimSpace(opts.APIKey),
	}
}

func coreNormalizeChatEndpoint(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return coreDefaultSLMEndpoint
	}
	s = strings.TrimRight(s, "/")
	if strings.HasSuffix(s, "/chat/completions") {
		return s
	}
	if strings.HasSuffix(s, "/v1") {
		return s + "/chat/completions"
	}
	return s + "/v1/chat/completions"
}

type coreTextChunk struct {
	offset int
	text   string
}

func coreChunkText(text string, maxBytes int) []coreTextChunk {
	if text == "" {
		return nil
	}
	if maxBytes <= 0 {
		maxBytes = coreDefaultSLMChunkBytes
	}
	var chunks []coreTextChunk
	offset := 0
	for offset < len(text) {
		end := offset + maxBytes
		if end >= len(text) {
			end = len(text)
		} else {
			// Back up to a valid UTF-8 rune start.
			for end > offset && !utf8.RuneStart(text[end]) {
				end--
			}
			// Prefer splitting at a newline or whitespace boundary inside the second half.
			minSplit := offset + maxBytes/2
			splitAt := -1
			for i := end - 1; i >= minSplit; i-- {
				if text[i] == '\n' {
					splitAt = i + 1
					break
				}
			}
			if splitAt == -1 {
				for i := end - 1; i >= minSplit; i-- {
					if text[i] == ' ' || text[i] == '\t' {
						splitAt = i + 1
						break
					}
				}
			}
			if splitAt > offset {
				end = splitAt
			}
			if end == offset {
				_, size := utf8.DecodeRuneInString(text[offset:])
				if size <= 0 {
					size = 1
				}
				end = offset + size
			}
		}
		chunks = append(chunks, coreTextChunk{offset: offset, text: text[offset:end]})
		offset = end
	}
	return chunks
}

type coreChatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type coreJSONSchemaSpec struct {
	Name   string         `json:"name"`
	Strict bool           `json:"strict"`
	Schema map[string]any `json:"schema"`
}

type coreResponseFormat struct {
	Type       string              `json:"type"`
	JSONSchema *coreJSONSchemaSpec `json:"json_schema,omitempty"`
}

type coreChatRequest struct {
	Model          string              `json:"model"`
	Messages       []coreChatMessage   `json:"messages"`
	Temperature    float64             `json:"temperature"`
	Stream         bool                `json:"stream"`
	Think          *bool               `json:"think,omitempty"`
	ResponseFormat *coreResponseFormat `json:"response_format,omitempty"`
}

type coreChatResponse struct {
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
}

type coreSLMEntity struct {
	Text string `json:"text"`
	Type string `json:"type"`
}

type coreSLMOutput struct {
	Entities []coreSLMEntity `json:"entities"`
}

func coreBuildEntitySchema() *coreResponseFormat {
	return &coreResponseFormat{
		Type: "json_schema",
		JSONSchema: &coreJSONSchemaSpec{
			Name:   "privacy_entities",
			Strict: true,
			Schema: map[string]any{
				"type":                 "object",
				"additionalProperties": false,
				"required":             []string{"entities"},
				"properties": map[string]any{
					"entities": map[string]any{
						"type": "array",
						"items": map[string]any{
							"type":                 "object",
							"additionalProperties": false,
							"required":             []string{"text", "type"},
							"properties": map[string]any{
								"text": map[string]any{"type": "string"},
								"type": map[string]any{
									"type": "string",
									"enum": []string{"PERSON", "ORG", "EMAIL", "HOST", "PROJECT", "ID"},
								},
							},
						},
					},
				},
			},
		},
	}
}

// ExtractSpans chunks text to bounded sizes, queries the local OpenAI-compatible
// endpoint with strict json_schema output, and verifies every returned entity
// occurs verbatim in the original chunk before turning it into a Span.
func (e *LocalSLMExtractor) ExtractSpans(ctx context.Context, text string) ([]Span, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	chunks := coreChunkText(text, e.maxChunkBytes)
	var allSpans []Span
	for _, chunk := range chunks {
		if strings.TrimSpace(chunk.text) == "" {
			continue
		}
		spans, err := e.coreExtractChunk(ctx, chunk)
		if err != nil {
			return nil, err
		}
		allSpans = append(allSpans, spans...)
	}
	return allSpans, nil
}

func (e *LocalSLMExtractor) coreExtractChunk(ctx context.Context, chunk coreTextChunk) ([]Span, error) {
	sysPrompt := "Extract sensitive entities from the user text as JSON matching {\"entities\":[{\"text\":\"...\",\"type\":\"PERSON|ORG|EMAIL|HOST|PROJECT|ID\"}]}. Return ONLY exact verbatim substrings that appear in the input text. Never include programming keywords, syntax punctuation, or text not verbatim in the input."
	if e.disableThinking {
		sysPrompt = "/no_think\n" + sysPrompt
	}

	reqBody := coreChatRequest{
		Model: e.model,
		Messages: []coreChatMessage{
			{Role: "system", Content: sysPrompt},
			{Role: "user", Content: chunk.text},
		},
		Temperature:    0,
		Stream:         false,
		ResponseFormat: coreBuildEntitySchema(),
	}
	if e.disableThinking {
		reqBody.Think = BoolPtr(false)
	}

	payload, err := json.Marshal(reqBody)
	if err != nil {
		return nil, fmt.Errorf("%w: marshal request: %v", ErrLocalExtractorUnavailable, err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.endpoint, bytes.NewReader(payload))
	if err != nil {
		return nil, fmt.Errorf("%w: build request: %v", ErrLocalExtractorUnavailable, err)
	}
	req.Header.Set("Content-Type", "application/json")
	if e.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+e.apiKey)
	}

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: request %s failed: %v", ErrLocalExtractorUnavailable, e.endpoint, err)
	}
	defer resp.Body.Close()

	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, coreMaxSLMResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("%w: read response: %v", ErrLocalExtractorUnavailable, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("%w: endpoint %s returned HTTP %d", ErrLocalExtractorUnavailable, e.endpoint, resp.StatusCode)
	}

	var chatResp coreChatResponse
	if err := json.Unmarshal(bodyBytes, &chatResp); err != nil {
		return nil, fmt.Errorf("%w: decode chat response: %v", ErrLocalExtractorUnavailable, err)
	}
	if len(chatResp.Choices) == 0 {
		return nil, fmt.Errorf("%w: empty choices in local SLM response", ErrLocalExtractorUnavailable)
	}

	content := coreCleanSLMJSON(chatResp.Choices[0].Message.Content)
	var parsed coreSLMOutput
	if err := json.Unmarshal([]byte(content), &parsed); err != nil {
		return nil, fmt.Errorf("%w: invalid entity JSON from local SLM: %v", ErrLocalExtractorUnavailable, err)
	}

	return coreVerifySLMEntities(chunk, parsed.Entities), nil
}

func coreCleanSLMJSON(content string) string {
	s := strings.TrimSpace(coreThinkTagRE.ReplaceAllString(content, ""))
	if strings.HasPrefix(s, "```") {
		if idx := strings.IndexByte(s, '\n'); idx >= 0 {
			s = s[idx+1:]
		}
		if end := strings.LastIndex(s, "```"); end >= 0 {
			s = s[:end]
		}
		s = strings.TrimSpace(s)
	}
	return s
}

func coreVerifySLMEntities(chunk coreTextChunk, entities []coreSLMEntity) []Span {
	if len(entities) == 0 {
		return nil
	}
	protected := coreFindProtectedRanges(chunk.text)
	var spans []Span

	for _, ent := range entities {
		entType := SanitizeCategory(ent.Type)
		if !coreSLMAllowedTypes[entType] {
			continue
		}
		val := strings.TrimSpace(ent.Text)
		if !coreIsValidSLMEntityText(val) {
			continue
		}

		// Anti-hallucination guard: locate EVERY exact verbatim occurrence in chunk.text.
		// Any hallucinated or paraphrased entity not literally present is silently dropped.
		checkLeft := coreIsASCIIAlnum(val[0])
		checkRight := coreIsASCIIAlnum(val[len(val)-1])

		searchFrom := 0
		for searchFrom <= len(chunk.text)-len(val) {
			rel := strings.Index(chunk.text[searchFrom:], val)
			if rel < 0 {
				break
			}
			start := searchFrom + rel
			end := start + len(val)
			searchFrom = start + 1

			if coreOverlapsRange(start, end, protected) {
				continue
			}
			if checkLeft && start > 0 && coreIsASCIIAlnum(chunk.text[start-1]) {
				continue
			}
			if checkRight && end < len(chunk.text) && coreIsASCIIAlnum(chunk.text[end]) {
				continue
			}
			spans = append(spans, Span{
				Start:    chunk.offset + start,
				End:      chunk.offset + end,
				Text:     val,
				Type:     entType,
				Priority: PriorityEntity,
			})
		}
	}
	return spans
}

func coreIsValidSLMEntityText(val string) bool {
	trimmed := strings.TrimSpace(val)
	if trimmed == "" || trimmed != val {
		return false
	}
	if utf8.RuneCountInString(val) < 2 {
		return false
	}
	if strings.Contains(val, "[REDACTED:") || strings.Contains(val, "__UTA_") {
		return false
	}
	hasAlnum := false
	for _, r := range val {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			hasAlnum = true
			break
		}
	}
	if !hasAlnum {
		return false
	}
	if coreDisallowedSLMTokens[strings.ToLower(val)] {
		return false
	}
	return true
}

// AnonymizeStats reports counts and warnings from a single Shield.Anonymize call
// without ever containing raw sensitive values.
type AnonymizeStats struct {
	Mode             Mode           `json:"mode"`
	SpansApplied     int            `json:"spans_applied"`
	OneWayRedacted   int            `json:"one_way_redacted"`
	CategoryCounts   map[string]int `json:"category_counts,omitempty"`
	LocalSLMDegraded bool           `json:"local_slm_degraded,omitempty"`
	Warnings         []string       `json:"warnings,omitempty"`
}

// Shield orchestrates Stage 1 deterministic extraction, optional Stage 2 local
// SLM span extraction, salted reversible vaulting, and streaming/JSON restoration.
type Shield struct {
	cfg            Config
	vault          *SessionVault
	deterministic  *DeterministicExtractor
	localExtractor SpanExtractor
}

// NewShield constructs a Privacy Shield for sessionID using cfg.
// In ModeHybrid, if localExtractor is nil, a default LocalSLMExtractor pointing
// at cfg.Endpoint / cfg.ModelPreset is constructed automatically.
func NewShield(sessionID string, cfg Config, localExtractor SpanExtractor) (*Shield, error) {
	if err := cfg.NormalizeAndValidate(); err != nil {
		return nil, err
	}

	utaHome := cfg.UTAHome
	if cfg.EffectiveVaultMode() == VaultModePersisted && strings.TrimSpace(utaHome) == "" {
		h, err := paths.Home()
		if err != nil {
			return nil, fmt.Errorf("resolve uta home for persisted vault: %w", err)
		}
		utaHome = h
	}

	vault, err := NewSessionVault(sessionID, VaultOptions{
		Mode:    cfg.EffectiveVaultMode(),
		UTAHome: utaHome,
	})
	if err != nil {
		return nil, err
	}

	det, err := NewDeterministicExtractor(cfg.CustomTerms)
	if err != nil {
		_ = vault.Close()
		return nil, err
	}

	local := localExtractor
	if cfg.Mode == ModeHybrid && local == nil {
		local = NewLocalSLMExtractor(LocalSLMOptions{
			Endpoint:        cfg.Endpoint,
			Model:           cfg.EffectiveModelPreset(),
			DisableThinking: BoolPtr(true),
		})
	}

	return &Shield{
		cfg:            cfg,
		vault:          vault,
		deterministic:  det,
		localExtractor: local,
	}, nil
}

// Config returns a copy of the shield's active configuration.
func (s *Shield) Config() Config {
	return s.cfg
}

// Vault returns the underlying SessionVault.
func (s *Shield) Vault() *SessionVault {
	return s.vault
}

// Anonymize scrubs hard secrets one-way (when PreserveSecretsOneWay is true)
// and replaces reversible sensitive spans with salted session placeholders.
// In ModeHybrid with FailClosed enabled (default), any Stage 2 local SLM error
// returns ErrLocalExtractorUnavailable instead of silently leaking entities.
func (s *Shield) Anonymize(ctx context.Context, text string) (string, AnonymizeStats, error) {
	stats := AnonymizeStats{Mode: s.cfg.Mode}
	if !s.cfg.Mode.Enabled() || text == "" {
		return text, stats, nil
	}

	working := text
	if s.cfg.PreserveSecrets() {
		var redRes redact.Result
		working, redRes = redact.String(working)
		if n := redRes.Total(); n > 0 {
			s.vault.RecordOneWay("SECRET_ONEWAY", n)
			stats.OneWayRedacted = n
			if stats.CategoryCounts == nil {
				stats.CategoryCounts = make(map[string]int)
			}
			stats.CategoryCounts["SECRET_ONEWAY"] += n
		}
	}

	spans, err := s.deterministic.ExtractSpans(ctx, working)
	if err != nil {
		return "", stats, err
	}

	if s.cfg.Mode == ModeHybrid {
		if s.localExtractor == nil {
			if s.cfg.IsFailClosed() {
				return "", stats, fmt.Errorf("%w: no local extractor configured", ErrLocalExtractorUnavailable)
			}
			stats.LocalSLMDegraded = true
			stats.Warnings = append(stats.Warnings, "local SLM extractor not configured; fell back to deterministic mode")
		} else {
			slmSpans, slmErr := s.localExtractor.ExtractSpans(ctx, working)
			if slmErr != nil {
				if s.cfg.IsFailClosed() {
					if errors.Is(slmErr, ErrLocalExtractorUnavailable) {
						return "", stats, slmErr
					}
					return "", stats, fmt.Errorf("%w: %v", ErrLocalExtractorUnavailable, slmErr)
				}
				stats.LocalSLMDegraded = true
				stats.Warnings = append(stats.Warnings, "local SLM extractor unavailable; fell back to deterministic mode")
			} else {
				spans = append(spans, slmSpans...)
			}
		}
	}

	if len(spans) == 0 {
		return working, stats, nil
	}

	protected := coreFindProtectedRanges(working)
	filtered := make([]Span, 0, len(spans))
	for _, sp := range spans {
		if sp.Start < 0 || sp.End <= sp.Start || sp.End > len(working) {
			continue
		}
		if coreOverlapsRange(sp.Start, sp.End, protected) {
			continue
		}
		if !s.cfg.AllowsCategory(sp.Type) {
			continue
		}
		// Ensure sp.Text matches the exact slice in working.
		sp.Text = working[sp.Start:sp.End]
		sp.Type = SanitizeCategory(sp.Type)
		filtered = append(filtered, sp)
	}

	resolved := ResolveSpans(filtered)
	if len(resolved) == 0 {
		return working, stats, nil
	}

	var out strings.Builder
	out.Grow(len(working))
	last := 0
	for _, sp := range resolved {
		out.WriteString(working[last:sp.Start])
		tok := s.vault.Tokenize(sp.Type, sp.Text)
		out.WriteString(tok)
		stats.SpansApplied++
		if stats.CategoryCounts == nil {
			stats.CategoryCounts = make(map[string]int)
		}
		stats.CategoryCounts[sp.Type]++
		last = sp.End
	}
	out.WriteString(working[last:])
	return out.String(), stats, nil
}

// Deanonymize restores all session placeholders in text back to their original values.
func (s *Shield) Deanonymize(text string) (string, RestoreStats) {
	if !s.cfg.Mode.Enabled() || s.vault == nil {
		return text, RestoreStats{}
	}
	return s.vault.Restore(text)
}

// DeanonymizeJSON restores session placeholders inside JSON string leaves and
// object keys while preserving valid JSON escaping.
func (s *Shield) DeanonymizeJSON(raw string) (string, RestoreStats, error) {
	if !s.cfg.Mode.Enabled() || s.vault == nil {
		return raw, RestoreStats{}, nil
	}
	return s.vault.RestoreJSON(raw)
}

// DetectDrift detects partial or case-drifted placeholders referencing this
// session's salt in text.
func (s *Shield) DetectDrift(text string) []string {
	if !s.cfg.Mode.Enabled() || s.vault == nil {
		return nil
	}
	return s.vault.DetectDrift(text)
}

// NewStreamRestorer returns a new StreamRestorer bound to this shield's vault.
func (s *Shield) NewStreamRestorer() *StreamRestorer {
	if !s.cfg.Mode.Enabled() || s.vault == nil {
		return NewStreamRestorer(nil)
	}
	return NewStreamRestorer(s.vault)
}

// AuditSummary returns category-only counts from the session vault (never raw strings).
func (s *Shield) AuditSummary() ShieldSummary {
	if s.vault == nil {
		return ShieldSummary{CategoryCounts: map[string]int{}}
	}
	return s.vault.Summary()
}

// Close closes and zeroizes the underlying session vault.
func (s *Shield) Close() error {
	if s.vault == nil {
		return nil
	}
	return s.vault.Close()
}

// Mask adapts Shield.Anonymize for the loopback vendor proxy interface.
func (s *Shield) Mask(ctx context.Context, text string) (string, error) {
	masked, _, err := s.Anonymize(ctx, text)
	return masked, err
}

// Restore adapts Shield.Deanonymize for the loopback vendor proxy interface.
func (s *Shield) Restore(text string) string {
	restored, _ := s.Deanonymize(text)
	return restored
}

// RestoreJSON adapts Shield.DeanonymizeJSON for the loopback vendor proxy interface.
func (s *Shield) RestoreJSON(raw string) (string, error) {
	restored, _, err := s.DeanonymizeJSON(raw)
	return restored, err
}

// NewStreamBuffer adapts Shield.NewStreamRestorer for ProxyMasker.
func (s *Shield) NewStreamBuffer() ProxyStreamBuffer {
	return s.NewStreamRestorer()
}
