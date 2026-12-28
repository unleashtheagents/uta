package redact

import (
	"strings"
	"testing"
)

// Test fixtures are assembled by concatenation at runtime so no
// secret-shaped literal ever appears in this file (or in git history).
// Secret scanners — including GitHub push protection — pattern-match
// file contents; a verbatim fake token would trip them forever even
// though it's synthetic. The runtime-assembled strings still exercise
// the exact same regexes.
func fx(parts ...string) string { return strings.Join(parts, "") }

func TestString_RedactsKnownShapes(t *testing.T) {
	cases := []struct {
		name string
		in   string
		rule string
		leak string // substring that must NOT survive
	}{
		{"aws", "creds: " + fx("AKIA", "IOSFODNN7EXAMPLE") + " done", "aws-key", fx("AKIA", "IOSFODNN7EXAMPLE")},
		{"github-classic", "token " + fx("ghp_", "abcdefghijklmnopqrstuvwxyz0123456789"), "github-token", fx("ghp_", "abcdef")},
		{"github-fine", fx("github_pat_", "11ABCDEFG0123456789abc_xyz"), "github-token", fx("github_pat_", "11ABCDEFG")},
		{"google", "key=" + fx("AIza", "SyA-1234567890abcdefghijklmnopqrstu"), "google-api-key", fx("AIza", "SyA-")},
		{"anthropic", fx("sk-ant-", "api03-abcdefghijklmnopqrstuv"), "anthropic-key", fx("sk-ant-", "api03")},
		{"openai", fx("sk-", "abcdefghijklmnopqrstuvwxyz123456"), "sk-key", fx("sk-", "abcdefghijklmnop")},
		{"slack", fx("xoxb-", "123456789012-abcdefghijklmnop"), "slack-token", fx("xoxb-", "12345")},
		{"stripe", fx("sk_live_", "abcdefghijklmnopqrstuvwx"), "stripe-key", fx("sk_live_", "abcdef")},
		{"jwt", fx("eyJ", "hbGciOiJIUzI1NiJ9", ".", "eyJzdWIiOiIxMjM0NTY3ODkwIn0", ".", "dozjgNryP4J3jVmNHl0w5N_XgL0n3I9PlFUP0THsR8U"), "jwt", "dozjgNryP4J3jVmNHl0w5N"},
		{"bearer", "Authorization: " + fx("Bearer ", "abcdefghij0123456789xyz"), "auth-header", "abcdefghij0123456789"},
		{"env-upper", "export " + fx("MY_API_KEY", "=", "supersecretvalue123"), "env-secret", "supersecretvalue123"},
		{"env-json", fx(`"DATABASE_PASSWORD"`, `: `, `"hunter2hunter2"`), "env-secret", "hunter2hunter2"},
		{"groq", "key=" + fx("gsk_", "abcdefghijklmnopqrstuvwxyz0123456789ABCDEF"), "groq-key", fx("gsk_", "abcdef")},
		{"huggingface", "tok=" + fx("hf_", "abcdefghijklmnopqrstuvwxyz0123456789"), "huggingface-token", fx("hf_", "abcdef")},
		{"npm", "npm=" + fx("npm_", "abcdefghijklmnopqrstuvwxyz0123456789"), "npm-token", fx("npm_", "abcdef")},
		{"pypi", "pypi=" + fx("pypi-", "AgEIcHlwaS5vcmcCJDabcdef0123456789_-xyz"), "pypi-token", fx("pypi-", "AgEI")},
		{"db-postgres", fx("postgres://", "alice", ":", "s3cr3tPass123", "@db.local:5432/app"), "db-uri", "s3cr3tPass123"},
		{"db-postgresql", fx("postgresql://", "admin", ":", "pgPassWord99", "@localhost:5432/mydb?sslmode=disable"), "db-uri", "pgPassWord99"},
		{"db-mysql", fx("mysql://", "root", ":", "mySqlPass42", "@127.0.0.1:3306/shop"), "db-uri", "mySqlPass42"},
		{"db-mongodb", fx("mongodb://", "svc", ":", "mongoSecret88", "@127.0.0.1:27017/uta"), "db-uri", "mongoSecret88"},
		{"db-mongodb-srv", fx("mongodb+srv://", "appuser", ":", "atlasSecret77", "@cluster0.example.net/prod"), "db-uri", "atlasSecret77"},
		{"db-redis-empty-user", fx("redis://", ":", "redisAuthPass1", "@127.0.0.1:6379/0"), "db-uri", "redisAuthPass1"},
		{"db-rediss", fx("rediss://", "default", ":", "tlsRedisPass9", "@cache.internal:6380/1"), "db-uri", "tlsRedisPass9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, res := String(tc.in)
			if strings.Contains(out, tc.leak) {
				t.Errorf("leak survived: %q in %q", tc.leak, out)
			}
			if res.Counts[tc.rule] == 0 {
				t.Errorf("expected rule %q to fire, counts=%v, out=%q", tc.rule, res.Counts, out)
			}
			if !strings.Contains(out, "[REDACTED:") {
				t.Errorf("no redaction marker in output: %q", out)
			}
		})
	}
}

func TestString_PrivateKeyBlock(t *testing.T) {
	in := strings.Join([]string{
		"prefix",
		fx("-----BEGIN RSA ", "PRIVATE KEY-----"),
		"MIIEowIBAAKCAQEA0Z3VS5JJcds3xfn/ygWy",
		"F0Z3VS5JJcds3xfn",
		fx("-----END RSA ", "PRIVATE KEY-----"),
		"suffix",
	}, "\n")
	out, res := String(in)
	if strings.Contains(out, "MIIEowIBAAKCAQEA") {
		t.Errorf("private key material survived:\n%s", out)
	}
	if !strings.Contains(out, "prefix") || !strings.Contains(out, "suffix") {
		t.Errorf("surrounding text damaged:\n%s", out)
	}
	if res.Counts["private-key"] != 1 {
		t.Errorf("counts = %v, want private-key:1", res.Counts)
	}
}

// TestString_EnvSecretPreservesKeyName: the env-secret rule must keep
// the key and separator (so the reader knows WHAT was redacted) and
// replace only the value.
func TestString_EnvSecretPreservesKeyName(t *testing.T) {
	out, _ := String(fx("GITHUB_TOKEN", "=", "ghx_notarealshape_but_long_value"))
	if !strings.Contains(out, "GITHUB_TOKEN=") {
		t.Errorf("key name lost: %q", out)
	}
	if strings.Contains(out, "notarealshape") {
		t.Errorf("value survived: %q", out)
	}
}

// TestString_FalsePositives: shapes that LOOK high-entropy but are
// normal uta output must survive untouched — blob refs, git SHAs,
// UUIDs, ordinary base64-ish IDs that don't match a credential prefix.
func TestString_FalsePositives(t *testing.T) {
	cases := []string{
		"blob:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",   // blob ref
		"commit 5bac385f1c2d3e4a5b6c7d8e9f0a1b2c3d4e5f6a", // git sha
		"session 4f6c1a2b-3d4e-5f60-7182-93a4b5c6d7e8",    // uuid
		"the word secretive is fine",                      // 'secret' inside a word, no assignment
		"tokens=12430 approx $0.04",                       // token COUNT, not a token
		"postgres://localhost:5432/app",                   // db uri without credentials
		"postgres://alice@localhost:5432/app",             // db uri with user only, no password
		"redis://127.0.0.1:6379/0",                        // redis uri without password
		"postgres://host:5432/path/user@domain",           // @ appears in path, not authority
		"hf_short npm_v2 gsk_1 pypi-short",                // short non-credential identifiers
	}
	for _, in := range cases {
		out, res := String(in)
		if out != in {
			t.Errorf("false positive: %q became %q (counts=%v)", in, out, res.Counts)
		}
	}
}

func TestString_EmptyAndClean(t *testing.T) {
	out, res := String("")
	if out != "" || res.Total() != 0 {
		t.Errorf("empty input: out=%q total=%d", out, res.Total())
	}
	clean := "perfectly ordinary text with no secrets at all"
	out, res = String(clean)
	if out != clean || res.Total() != 0 {
		t.Errorf("clean input modified: %q total=%d", out, res.Total())
	}
}

func TestResult_Merge(t *testing.T) {
	a := Result{Counts: map[string]int{"aws-key": 1}}
	b := Result{Counts: map[string]int{"aws-key": 2, "jwt": 1}}
	a.Merge(b)
	if a.Counts["aws-key"] != 3 || a.Counts["jwt"] != 1 {
		t.Errorf("merge wrong: %v", a.Counts)
	}
	if a.Total() != 4 {
		t.Errorf("total = %d, want 4", a.Total())
	}
}

func TestBytes_RoundTrip(t *testing.T) {
	out, res := Bytes([]byte("key " + fx("AKIA", "IOSFODNN7EXAMPLE") + " end"))
	if strings.Contains(string(out), fx("AKIA", "IOSFODNN7")) {
		t.Errorf("bytes leak: %s", out)
	}
	if res.Total() != 1 {
		t.Errorf("total = %d, want 1", res.Total())
	}
}

func TestString_DBURIPreservesContextAndIdempotent(t *testing.T) {
	in := "DATABASE_URL=" + fx("postgres://", "alice", ":", "superPass987", "@db.internal:5432/uta")
	out, res := String(in)
	want := "DATABASE_URL=postgres://alice:[REDACTED:db-uri]@db.internal:5432/uta"
	if out != want {
		t.Fatalf("out = %q, want %q", out, want)
	}
	if res.Counts["db-uri"] != 1 {
		t.Fatalf("counts = %v, want db-uri:1", res.Counts)
	}

	// Second pass must be idempotent and not re-redact markers.
	out2, res2 := String(out)
	if out2 != out || res2.Total() != 0 {
		t.Fatalf("second pass not idempotent: out2=%q counts=%v", out2, res2.Counts)
	}

	// Specific token label inside an env assignment is preserved rather than
	// overwritten with generic env-secret.
	envGroq := "GROQ_API_KEY=" + fx("gsk_", "abcdefghijklmnopqrstuvwxyz0123456789")
	outGroq, resGroq := String(envGroq)
	if outGroq != "GROQ_API_KEY=[REDACTED:groq-key]" || resGroq.Counts["groq-key"] != 1 {
		t.Fatalf("env groq = %q counts=%v", outGroq, resGroq.Counts)
	}
}

func TestString_DoesNotRedactPIIByDefault(t *testing.T) {
	in := "user alice@example.com ssn 123-45-6789 phone +14155552671 card " + fx("4532", "-", "0151", "-", "1283", "-", "0366")
	out, res := String(in)
	if out != in || res.Total() != 0 {
		t.Fatalf("String() must remain secrets-only; got out=%q counts=%v", out, res.Counts)
	}
}

func TestScanPII_SSN(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{"plain", "ssn: 123-45-6789", "123-45-6789"},
		{"min_area", "id=001-01-0001.", "001-01-0001"},
		{"max_valid_area", "(899-99-9999)", "899-99-9999"},
		{"quoted", `"665-12-3456"`, "665-12-3456"},
		{"after_666", "667-12-3456", "667-12-3456"},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			matches := ScanPII(tc.in)
			if len(matches) != 1 || matches[0].Type != PIISSN || matches[0].Value != tc.want {
				t.Fatalf("ScanPII(%q) = %+v, want single SSN %q", tc.in, matches, tc.want)
			}
			redacted := RedactPII(tc.in)
			if strings.Contains(redacted, tc.want) || !strings.Contains(redacted, "[REDACTED:pii-ssn]") {
				t.Fatalf("RedactPII(%q) = %q", tc.in, redacted)
			}
		})
	}

	invalid := []string{
		"000-45-6789",     // invalid prefix 000
		"666-45-6789",     // invalid prefix 666
		"900-45-6789",     // invalid prefix 900-999
		"987-65-4321",     // invalid prefix 900-999
		"999-99-9999",     // invalid prefix 900-999
		"123-00-6789",     // invalid group 00
		"123-45-0000",     // invalid serial 0000
		"1234-56-7890",    // wrong shape
		"123-45-67890",    // trailing digit
		"0123-45-6789",    // leading digit
		"abc123-45-6789",  // glued to identifier
		"123-45-6789-0",   // hyphenated continuation
		"1.123-45-6789",   // dotted numeric prefix
	}
	for _, in := range invalid {
		if m := ScanPII(in); len(m) != 0 {
			t.Errorf("ScanPII(%q) = %+v, want no match", in, m)
		}
	}
}

func TestScanPII_CreditCardLuhn(t *testing.T) {
	valid := []struct {
		name string
		in   string
		want string
	}{
		{"visa_hyphen", "pay " + fx("4532", "-", "0151", "-", "1283", "-", "0366") + " ok", fx("4532", "-", "0151", "-", "1283", "-", "0366")},
		{"visa_space", "Order 42 " + fx("4242", " ", "4242", " ", "4242", " ", "4242") + " paid", fx("4242", " ", "4242", " ", "4242", " ", "4242")},
		{"visa_compact", "cc=" + fx("4111", "1111", "1111", "1111"), fx("4111", "1111", "1111", "1111")},
		{"amex_15", "amex " + fx("3782", " ", "822463", " ", "10005"), fx("3782", " ", "822463", " ", "10005")},
		{"mastercard_16", "mc " + fx("5500", "-", "0000", "-", "0000", "-", "0004"), fx("5500", "-", "0000", "-", "0000", "-", "0004")},
		{"mastercard_2series", "mc2 " + fx("2223", " ", "0031", " ", "2200", " ", "3107"), fx("2223", " ", "0031", " ", "2200", " ", "3107")},
		{"discover_16", "disc " + fx("6011", "-", "1111", "-", "1111", "-", "1117"), fx("6011", "-", "1111", "-", "1111", "-", "1117")},
		{"visa_13", "v13 " + fx("4111", "1111", "1111", "9"), fx("4111", "1111", "1111", "9")},
		{"card_19", "v19 " + fx("4111", "-", "1111", "-", "1111", "-", "1111", "-", "110"), fx("4111", "-", "1111", "-", "1111", "-", "1111", "-", "110")},
	}
	for _, tc := range valid {
		t.Run("valid_"+tc.name, func(t *testing.T) {
			matches := ScanPII(tc.in)
			if len(matches) != 1 || matches[0].Type != PIICreditCard || matches[0].Value != tc.want {
				t.Fatalf("ScanPII(%q) = %+v, want credit-card %q", tc.in, matches, tc.want)
			}
		})
	}

	invalid := []string{
		fx("4532", "-", "0151", "-", "1283", "-", "0367"), // fails Luhn
		fx("4242", " ", "4242", " ", "4242", " ", "4243"), // fails Luhn
		fx("3782", " ", "822463", " ", "10006"),           // fails Luhn
		"0000-0000-0000-0000",                             // all zero
		"1700000000008",                                   // 13-digit Unix ms timestamp (passes Luhn, starts with 1)
		"1735409113000",                                   // Unix ms timestamp
		"1700000000000000002",                             // 19-digit Unix ns timestamp
		"2026-12-28 180513",                               // date + time
		"2026-12-28-123456",                               // date-prefixed id
		"41111111111111111111",                            // 20 digits (>19)
		"4532 0151-1283 0366",                             // mixed separators
	}
	for _, in := range invalid {
		if m := ScanPII(in); len(m) != 0 {
			t.Errorf("ScanPII(%q) = %+v, want no match", in, m)
		}
	}
}

func TestScanPII_Email(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"contact alice@example.com for help", "alice@example.com"},
		{"first.last+tag@sub.company.co.uk", "first.last+tag@sub.company.co.uk"},
		{"mailto:ops@acme.io", "ops@acme.io"},
		{"email=user1234567890@example.org.", "user1234567890@example.org"},
	}
	for _, tc := range valid {
		matches := ScanPII(tc.in)
		if len(matches) != 1 || matches[0].Type != PIIEmail || matches[0].Value != tc.want {
			t.Errorf("ScanPII(%q) = %+v, want email %q", tc.in, matches, tc.want)
		}
	}

	invalid := []string{
		"postgres://alice@db.internal:5432/app",
		"https://user@example.com/path",
		"user@localhost",
		"user@127.0.0.1",
		"@s4-fallback-gateway",
		"a..b@example.com",
	}
	for _, in := range invalid {
		if m := ScanPII(in); len(m) != 0 {
			t.Errorf("ScanPII(%q) = %+v, want no match", in, m)
		}
	}
}

func TestScanPII_PhoneAndVersionStrings(t *testing.T) {
	valid := []struct {
		in   string
		want string
	}{
		{"call +14155552671 now", "+14155552671"},
		{"tel:+442079460958", "+442079460958"},
		{"uk: +44 20 7946 0958", "+44 20 7946 0958"},
		{"de: +49-30-12345678", "+49-30-12345678"},
		{"intl: +1 (415) 555-2671", "+1 (415) 555-2671"},
		{"us paren: (415) 555-2671", "(415) 555-2671"},
		{"us compact paren: (415)555-2671", "(415)555-2671"},
		{"us dash: 415-555-2671.", "415-555-2671"},
		{"us toll-free: 1-800-555-0199", "1-800-555-0199"},
		{"us dot: 415.555.2671", "415.555.2671"},
		{"us space: 415 555 2671", "415 555 2671"},
		{"wrapped (+1 415 555 2671) ok", "+1 415 555 2671"},
	}
	for _, tc := range valid {
		matches := ScanPII(tc.in)
		if len(matches) != 1 || matches[0].Type != PIIPhone || matches[0].Value != tc.want {
			t.Errorf("ScanPII(%q) = %+v, want phone %q", tc.in, matches, tc.want)
		}
	}

	falsePositives := []string{
		"version 1.2.3",
		"v1.2.3",
		"release 1.2.3.4",
		"build 1.2.3.4000",
		"ip 192.168.1.100 and 127.0.0.1 and 10.200.100.123",
		"date 2026-12-28",
		"ts 1700000000",
		"port 8080",
		"uuid 4f6c1a2b-3d4e-5f60-7182-93a4b5c6d7e8",
		"blob:9f86d081884c7d659a2feaa0c55ad015a3bf4f1b",
		"commit 5bac385f1c2d3e4a5b6c7d8e9f0a1b2c3d4e5f6a",
		"mixed 415-555 2671",
		"000-000-0000",
	}
	for _, in := range falsePositives {
		if m := ScanPII(in); len(m) != 0 {
			t.Errorf("false positive on %q: got %+v", in, m)
		}
	}
}

func TestRedactAll_CombinesSecretsAndOptInPII(t *testing.T) {
	in := strings.Join([]string{
		"DATABASE_URL=" + fx("postgres://", "alice", ":", "superPass987", "@db.internal:5432/uta"),
		"key=" + fx("AKIA", "IOSFODNN7EXAMPLE"),
		"email=alice@example.com",
		"ssn=123-45-6789",
		"phone=(415) 555-2671",
		"card=" + fx("4532", "-", "0151", "-", "1283", "-", "0366"),
		"version=1.2.3",
	}, "\n")

	// Opt-out (default): secrets redacted, PII preserved.
	secOnly, secRes := RedactAll(in, false)
	if strings.Contains(secOnly, "superPass987") || strings.Contains(secOnly, fx("AKIA", "IOSFODNN7")) {
		t.Fatalf("secret survived RedactAll(false): %s", secOnly)
	}
	if !strings.Contains(secOnly, "alice@example.com") || !strings.Contains(secOnly, "123-45-6789") {
		t.Fatalf("PII should survive RedactAll(false): %s", secOnly)
	}
	if secRes.Counts["db-uri"] != 1 || secRes.Counts["aws-key"] != 1 || secRes.Total() != 2 {
		t.Fatalf("secOnly counts = %v", secRes.Counts)
	}

	// Opt-in PII: secrets AND PII redacted, DB URI host preserved, version preserved.
	both, bothRes := RedactAll(in, true)
	for _, leak := range []string{"superPass987", fx("AKIA", "IOSFODNN7"), "alice@example.com", "123-45-6789", "(415) 555-2671", "4532-0151"} {
		if strings.Contains(both, leak) {
			t.Errorf("leak %q survived RedactAll(true):\n%s", leak, both)
		}
	}
	if !strings.Contains(both, "postgres://alice:[REDACTED:db-uri]@db.internal:5432/uta") {
		t.Errorf("DB URI context damaged:\n%s", both)
	}
	if !strings.Contains(both, "version=1.2.3") {
		t.Errorf("version string falsely redacted:\n%s", both)
	}
	for _, wantRule := range []string{"db-uri", "aws-key", "pii-email", "pii-ssn", "pii-phone", "pii-credit-card"} {
		if bothRes.Counts[wantRule] != 1 {
			t.Errorf("expected count 1 for %q, got counts=%v", wantRule, bothRes.Counts)
		}
	}

	// Idempotent on second pass.
	both2, res2 := RedactAll(both, true)
	if both2 != both || res2.Total() != 0 {
		t.Fatalf("RedactAll(true) not idempotent: out=%q counts=%v", both2, res2.Counts)
	}

	// Bytes wrapper matches string version.
	bOut, bRes := RedactAllBytes([]byte(in), true)
	if string(bOut) != both || bRes.Total() != bothRes.Total() {
		t.Fatalf("RedactAllBytes mismatch: total=%d want=%d", bRes.Total(), bothRes.Total())
	}
}
