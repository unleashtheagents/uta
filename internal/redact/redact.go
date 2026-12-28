// Package redact scrubs secret-shaped strings from text before it
// leaves the local machine. Trajectories record raw provider output —
// tool results can contain environment dumps, key files, and tokens the
// operator never intended to share. Every outward-facing surface
// (uta exportdb, the MCP read tools) runs its payloads through this
// package by default.
//
// Design notes:
//   - Pattern-based, not entropy-based. High-entropy detection has too
//     many false positives on base64 blob refs and git SHAs, which uta
//     output is full of. Each pattern below targets a documented,
//     recognizable credential shape.
//   - Replacement preserves enough context to debug ("[REDACTED:aws-key]")
//     without preserving any of the secret material.
//   - The scrubber is pure: no I/O, no config files. Callers that need
//     to bypass it (local backup, debugging) pass an explicit opt-out
//     at the CLI layer (--no-redact), keeping the default path safe.
package redact

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// rule pairs a credential shape with its replacement label.
type rule struct {
	name string
	re   *regexp.Regexp
}

// rules covers the credential shapes most likely to appear in tool
// output. Sources: vendor docs + gitleaks/trufflehog default configs.
// Order matters only for overlapping matches (earlier wins via the
// sequential pass); keep the more specific shapes first.
var rules = []rule{
	// Private key blocks — PEM-armored. Multiline; match the whole block.
	{"private-key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?-----END [A-Z ]*PRIVATE KEY-----`)},

	// AWS access key id (AKIA/ASIA + 16 uppercase alnum) and secret pairs.
	{"aws-key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},

	// GitHub tokens: classic (ghp_), fine-grained (github_pat_), app
	// (ghs_/ghu_), OAuth (gho_), refresh (ghr_).
	{"github-token", regexp.MustCompile(`\b(?:ghp|ghs|ghu|gho|ghr)_[A-Za-z0-9]{36,}\b|\bgithub_pat_[A-Za-z0-9_]{22,}\b`)},

	// Google API key.
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z\-_]{35}\b`)},

	// Anthropic API key.
	{"anthropic-key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9\-_]{20,}\b`)},

	// OpenAI / generic sk- keys (sk- + 20+ chars; after sk-ant so the
	// more specific label wins for Anthropic keys).
	{"sk-key", regexp.MustCompile(`\bsk-[A-Za-z0-9\-_]{20,}\b`)},

	// Groq API key.
	{"groq-key", regexp.MustCompile(`\bgsk_[A-Za-z0-9]{20,}\b`)},

	// HuggingFace access token.
	{"huggingface-token", regexp.MustCompile(`\bhf_[A-Za-z0-9]{20,}\b`)},

	// npm access token.
	{"npm-token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{20,}\b`)},

	// PyPI API token.
	{"pypi-token", regexp.MustCompile(`\bpypi-[A-Za-z0-9\-_]{20,}\b`)},

	// Slack tokens (bot/user/app-level).
	{"slack-token", regexp.MustCompile(`\bxox[baprs]-[A-Za-z0-9\-]{10,}\b`)},

	// Stripe live/test secret keys.
	{"stripe-key", regexp.MustCompile(`\b[sr]k_(?:live|test)_[A-Za-z0-9]{20,}\b`)},

	// JWTs — three dot-separated base64url segments, header starts eyJ.
	{"jwt", regexp.MustCompile(`\beyJ[A-Za-z0-9\-_]{10,}\.[A-Za-z0-9\-_]{10,}\.[A-Za-z0-9\-_]{10,}\b`)},

	// Database URIs with embedded password (postgres/postgresql/mysql/mongodb/mongodb+srv/redis/rediss).
	// Preserves scheme, optional username, and host so debugging context survives.
	{"db-uri", regexp.MustCompile(`(?i)\b((?:postgres(?:ql)?|mysql|mongodb(?:\+srv)?|rediss?)://[^/\s:@'"?#]*:)([^\s@'"/?#]+)(@)`)},

	// Authorization headers: Bearer/Basic + token material.
	{"auth-header", regexp.MustCompile(`(?i)\b(?:authorization\s*[:=]\s*)?(?:bearer|basic)\s+[A-Za-z0-9\-._~+/=]{16,}`)},

	// Env-style assignments whose key name suggests secret material.
	// Captures KEY=value / KEY: value / "key": "value" forms. The value
	// part stops at whitespace / quote / comma so surrounding JSON or
	// shell text survives.
	{"env-secret", regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:SECRET|TOKEN|PASSWORD|PASSWD|API_KEY|APIKEY|ACCESS_KEY|PRIVATE_KEY|CREDENTIALS)[A-Z0-9_]*)(["']?\s*[:=]\s*["']?)([^\s"',;]{8,})`)},
}

// Capture-group rules whose surrounding context is preserved while the secret
// segment itself is replaced.
const (
	dbURIRuleName     = "db-uri"
	envSecretRuleName = "env-secret"
)

func isAlreadyRedacted(val string) bool {
	return strings.HasPrefix(val, "[REDACTED:") && strings.HasSuffix(val, "]")
}

// Result reports what String did, so callers can surface a summary
// ("redacted 3 secrets") without diffing the text themselves.
type Result struct {
	// Counts maps rule name → number of replacements applied.
	Counts map[string]int
}

// Total returns the total number of replacements across all rules.
func (r Result) Total() int {
	n := 0
	for _, c := range r.Counts {
		n += c
	}
	return n
}

// String scrubs every recognized secret shape from s and reports what
// was replaced. Safe on empty input (returns "" and an empty Result).
func String(s string) (string, Result) {
	res := Result{Counts: map[string]int{}}
	if s == "" {
		return s, res
	}
	for _, r := range rules {
		switch r.name {
		case dbURIRuleName:
			s = r.re.ReplaceAllStringFunc(s, func(m string) string {
				sub := r.re.FindStringSubmatch(m)
				if len(sub) != 4 || isAlreadyRedacted(sub[2]) {
					return m
				}
				res.Counts[r.name]++
				return sub[1] + "[REDACTED:" + r.name + "]" + sub[3]
			})
		case envSecretRuleName:
			s = r.re.ReplaceAllStringFunc(s, func(m string) string {
				sub := r.re.FindStringSubmatch(m)
				if len(sub) != 4 || isAlreadyRedacted(sub[3]) {
					return m
				}
				res.Counts[r.name]++
				return sub[1] + sub[2] + "[REDACTED:" + r.name + "]"
			})
		default:
			s = r.re.ReplaceAllStringFunc(s, func(string) string {
				res.Counts[r.name]++
				return fmt.Sprintf("[REDACTED:%s]", r.name)
			})
		}
	}
	return s, res
}

// Bytes is the []byte convenience wrapper around String.
func Bytes(b []byte) ([]byte, Result) {
	out, res := String(string(b))
	return []byte(out), res
}

// Merge folds other's counts into r (in place on the map). Convenient
// for callers scrubbing many fields who want one summary.
func (r *Result) Merge(other Result) {
	if r.Counts == nil {
		r.Counts = map[string]int{}
	}
	for k, v := range other.Counts {
		r.Counts[k] += v
	}
}

// PIIType categorizes a personally identifiable information finding.
type PIIType string

const (
	PIISSN        PIIType = "ssn"
	PIICreditCard PIIType = "credit-card"
	PIIEmail      PIIType = "email"
	PIIPhone      PIIType = "phone"
)

// PIIMatch describes one PII finding located inside an inspected string.
type PIIMatch struct {
	Type  PIIType `json:"type"`
	Value string  `json:"value"`
	Start int     `json:"start"`
	End   int     `json:"end"`
}

var (
	redactedMarkerRE = regexp.MustCompile(`\[REDACTED:[a-z0-9-]+\]`)
	piiEmailRE       = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9._%+\-]*@[A-Za-z0-9](?:[A-Za-z0-9\-]*[A-Za-z0-9])?(?:\.[A-Za-z0-9](?:[A-Za-z0-9\-]*[A-Za-z0-9])?)+`)
	piiCCCompactRE   = regexp.MustCompile(`[2-6]\d{12,18}`)
	piiCCHyphenRE    = regexp.MustCompile(`[2-6]\d{3}(?:-\d{3,6}){1,3}-\d{1,6}`)
	piiCCSpaceRE     = regexp.MustCompile(`[2-6]\d{3}(?: \d{3,6}){1,3} \d{1,6}`)
	piiSSNRE         = regexp.MustCompile(`\d{3}-\d{2}-\d{4}`)
	piiPhoneE164RE   = regexp.MustCompile(`\+[1-9]\d{9,14}`)
	piiPhoneIntlRE   = regexp.MustCompile(`\+[1-9]\d{0,2}(?:[ \-.](?:\(\d{1,4}\)|\d{1,8})){2,5}`)
	piiPhoneParenRE  = regexp.MustCompile(`(?:\+?1[ \-.]?)?\(\d{3}\)[ \-.]?\d{3}[ \-.]\d{4}`)
	piiPhoneUSRE     = regexp.MustCompile(`(?:1[ \-.])?\d{3}[ \-.]\d{3}[ \-.]\d{4}`)
)

type span struct {
	start int
	end   int
}

func overlapsAny(s span, existing []span) bool {
	for _, e := range existing {
		if s.start < e.end && e.start < s.end {
			return true
		}
	}
	return false
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
}

func isASCIIDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func isASCIIAlnum(b byte) bool {
	return isASCIIAlpha(b) || isASCIIDigit(b)
}

// validNumericLeftBoundary rejects matches glued onto an identifier, larger
// number, hyphenated chain, or dotted version/IP prefix.
func validNumericLeftBoundary(s string, start int) bool {
	if start <= 0 {
		return true
	}
	prev := s[start-1]
	if isASCIIAlnum(prev) || prev == '_' || prev == '-' {
		return false
	}
	if prev == '.' && start >= 2 && isASCIIAlnum(s[start-2]) {
		return false
	}
	return true
}

// validNumericRightBoundary rejects matches glued onto an identifier, extra
// digits, hyphenated continuation, or dotted version/IP continuation, while
// still allowing trailing sentence punctuation such as "123-45-6789.".
func validNumericRightBoundary(s string, end int) bool {
	if end >= len(s) {
		return true
	}
	next := s[end]
	if isASCIIAlnum(next) || next == '_' || next == '-' {
		return false
	}
	if next == '.' && end+1 < len(s) && isASCIIAlnum(s[end+1]) {
		return false
	}
	return true
}

func validEmail(s string, start, end int) bool {
	if start > 0 {
		prev := s[start-1]
		if isASCIIAlnum(prev) || prev == '.' || prev == '_' || prev == '%' || prev == '+' || prev == '-' {
			return false
		}
		// Exclude URI authorities like postgres://alice@db.internal:5432/app.
		tokStart := start
		for tokStart > 0 {
			c := s[tokStart-1]
			if c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '"' || c == '\'' || c == ',' || c == '(' || c == '[' || c == '<' {
				break
			}
			tokStart--
		}
		if strings.Contains(s[tokStart:start], "://") {
			return false
		}
	}
	if end < len(s) {
		next := s[end]
		if isASCIIAlnum(next) || (next == '.' && end+1 < len(s) && isASCIIAlnum(s[end+1])) {
			return false
		}
	}
	val := s[start:end]
	at := strings.IndexByte(val, '@')
	if at <= 0 || at == len(val)-1 {
		return false
	}
	local := val[:at]
	domain := val[at+1:]
	if strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return false
	}
	lastDot := strings.LastIndexByte(domain, '.')
	if lastDot <= 0 || lastDot >= len(domain)-2 {
		return false
	}
	tld := domain[lastDot+1:]
	if len(tld) < 2 || len(tld) > 24 {
		return false
	}
	for i := 0; i < len(tld); i++ {
		if !isASCIIAlpha(tld[i]) {
			return false
		}
	}
	return true
}

func extractDigits(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if isASCIIDigit(s[i]) {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// validLuhn verifies a digit-only string against the Luhn checksum.
func validLuhn(digits string) bool {
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	allZero := true
	sum := 0
	double := false
	for i := len(digits) - 1; i >= 0; i-- {
		c := digits[i]
		if !isASCIIDigit(c) {
			return false
		}
		d := int(c - '0')
		if d != 0 {
			allZero = false
		}
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return !allZero && sum%10 == 0
}

func validCreditCard(s string, start, end int) bool {
	if !validNumericLeftBoundary(s, start) || !validNumericRightBoundary(s, end) {
		return false
	}
	digits := extractDigits(s[start:end])
	if len(digits) < 13 || len(digits) > 19 {
		return false
	}
	return validLuhn(digits)
}

func validSSN(s string, start, end int) bool {
	if !validNumericLeftBoundary(s, start) || !validNumericRightBoundary(s, end) {
		return false
	}
	val := s[start:end]
	if len(val) != 11 || val[3] != '-' || val[6] != '-' {
		return false
	}
	area, err1 := strconv.Atoi(val[0:3])
	group, err2 := strconv.Atoi(val[4:6])
	serial, err3 := strconv.Atoi(val[7:11])
	if err1 != nil || err2 != nil || err3 != nil {
		return false
	}
	// SSA rules: reject area 000, 666, 900-999, group 00, and serial 0000.
	if area == 0 || area == 666 || area >= 900 {
		return false
	}
	if group == 0 || serial == 0 {
		return false
	}
	return true
}

func validPhone(s string, start, end int, requireConsistentSep bool) bool {
	if start > 0 {
		prev := s[start-1]
		valFirst := s[start]
		if valFirst == '+' || valFirst == '(' {
			if isASCIIAlnum(prev) || prev == '_' || prev == '+' {
				return false
			}
		} else {
			if !validNumericLeftBoundary(s, start) {
				return false
			}
		}
	}
	if !validNumericRightBoundary(s, end) {
		return false
	}
	val := s[start:end]
	digits := extractDigits(val)
	if len(digits) < 10 || len(digits) > 15 {
		return false
	}
	if requireConsistentSep {
		var sep byte
		for i := 0; i < len(val); i++ {
			c := val[i]
			if c == '-' || c == ' ' || c == '.' {
				if sep == 0 {
					sep = c
				} else if sep != c {
					return false
				}
			}
		}
		// Reject US numbers whose 3-digit area code starts with 0 or 1 when
		// separated by dots, further preventing version/numeric false hits.
		areaIdx := 0
		if len(digits) == 11 {
			if digits[0] != '1' {
				return false
			}
			areaIdx = 1
		} else if len(digits) != 10 {
			return false
		}
		if sep == '.' && (digits[areaIdx] == '0' || digits[areaIdx] == '1') {
			return false
		}
		// Reject all-zero subscriber patterns like 000-000-0000.
		if digits[areaIdx] == '0' {
			return false
		}
	}
	return true
}

// ScanPII locates non-overlapping PII matches (US SSNs, Luhn-valid credit
// cards, email addresses, and phone numbers) in s, sorted by byte offset.
// Existing [REDACTED:...] markers are skipped.
func ScanPII(s string) []PIIMatch {
	if s == "" {
		return nil
	}
	var occupied []span
	for _, loc := range redactedMarkerRE.FindAllStringIndex(s, -1) {
		occupied = append(occupied, span{start: loc[0], end: loc[1]})
	}

	var matches []PIIMatch
	accept := func(cands []PIIMatch) {
		sort.Slice(cands, func(i, j int) bool {
			if cands[i].Start != cands[j].Start {
				return cands[i].Start < cands[j].Start
			}
			return cands[i].End > cands[j].End
		})
		for _, c := range cands {
			sp := span{start: c.Start, end: c.End}
			if overlapsAny(sp, occupied) {
				continue
			}
			occupied = append(occupied, sp)
			matches = append(matches, c)
		}
	}

	// 1. Emails first so local-parts containing digits aren't split.
	var emails []PIIMatch
	for _, loc := range piiEmailRE.FindAllStringIndex(s, -1) {
		if validEmail(s, loc[0], loc[1]) {
			emails = append(emails, PIIMatch{Type: PIIEmail, Value: s[loc[0]:loc[1]], Start: loc[0], End: loc[1]})
		}
	}
	accept(emails)

	// 2. Credit cards (strictly Luhn-validated) before SSN/phone.
	var cards []PIIMatch
	for _, re := range []*regexp.Regexp{piiCCHyphenRE, piiCCSpaceRE, piiCCCompactRE} {
		for _, loc := range re.FindAllStringIndex(s, -1) {
			if validCreditCard(s, loc[0], loc[1]) {
				cards = append(cards, PIIMatch{Type: PIICreditCard, Value: s[loc[0]:loc[1]], Start: loc[0], End: loc[1]})
			}
		}
	}
	accept(cards)

	// 3. US SSNs (NNN-NN-NNNN, SSA prefix validation).
	var ssns []PIIMatch
	for _, loc := range piiSSNRE.FindAllStringIndex(s, -1) {
		if validSSN(s, loc[0], loc[1]) {
			ssns = append(ssns, PIIMatch{Type: PIISSN, Value: s[loc[0]:loc[1]], Start: loc[0], End: loc[1]})
		}
	}
	accept(ssns)

	// 4. Phone numbers (E.164, international formatted, US parenthesized, US delimited).
	var phones []PIIMatch
	for _, entry := range []struct {
		re         *regexp.Regexp
		consistent bool
	}{
		{piiPhoneParenRE, false},
		{piiPhoneIntlRE, false},
		{piiPhoneE164RE, false},
		{piiPhoneUSRE, true},
	} {
		for _, loc := range entry.re.FindAllStringIndex(s, -1) {
			if validPhone(s, loc[0], loc[1], entry.consistent) {
				phones = append(phones, PIIMatch{Type: PIIPhone, Value: s[loc[0]:loc[1]], Start: loc[0], End: loc[1]})
			}
		}
	}
	accept(phones)

	sort.Slice(matches, func(i, j int) bool {
		return matches[i].Start < matches[j].Start
	})
	return matches
}

// RedactPII replaces all PII detected by ScanPII with typed redaction
// markers ("[REDACTED:pii-ssn]", "[REDACTED:pii-credit-card]",
// "[REDACTED:pii-email]", "[REDACTED:pii-phone]").
func RedactPII(s string) string {
	out, _ := RedactPIIWithResult(s)
	return out
}

// RedactPIIWithResult performs PII redaction and reports per-category counts.
func RedactPIIWithResult(s string) (string, Result) {
	res := Result{Counts: map[string]int{}}
	if s == "" {
		return s, res
	}
	matches := ScanPII(s)
	if len(matches) == 0 {
		return s, res
	}
	var b strings.Builder
	b.Grow(len(s))
	last := 0
	for _, m := range matches {
		b.WriteString(s[last:m.Start])
		ruleName := "pii-" + string(m.Type)
		res.Counts[ruleName]++
		b.WriteString("[REDACTED:")
		b.WriteString(ruleName)
		b.WriteByte(']')
		last = m.End
	}
	b.WriteString(s[last:])
	return b.String(), res
}

// RedactAll runs standard secret redaction (String) and, when includePII is
// true, also applies opt-in PII redaction (RedactPIIWithResult). Passing
// includePII=false preserves String's behavior identically.
func RedactAll(s string, includePII bool) (string, Result) {
	out, res := String(s)
	if !includePII || out == "" {
		return out, res
	}
	out, piiRes := RedactPIIWithResult(out)
	res.Merge(piiRes)
	return out, res
}

// RedactAllBytes is the []byte convenience wrapper around RedactAll.
func RedactAllBytes(b []byte, includePII bool) ([]byte, Result) {
	out, res := RedactAll(string(b), includePII)
	return []byte(out), res
}
