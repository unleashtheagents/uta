package redact

import (
	"strings"
	"testing"
)

func TestString_AdditionalProviderAndURLSecrets(t *testing.T) {
	cases := []struct {
		name  string
		input string
		label string
	}{
		{"nebius", "key=v1.CmQKHHN0YXRpY2tleS1lMDBhYmNkZWZnaGlqa2xtbg==", "[REDACTED:nebius-key]"},
		{"tavily", "used tvly-dev-1234567890abcdef123456", "[REDACTED:tavily-key]"},
		{"groq", "token gsk_1234567890abcdefghijklmnop", "[REDACTED:groq-key]"},
		{"hf", "hf_1234567890abcdefghijklmnop", "[REDACTED:hf-token]"},
		{"gitlab", "glpat-1234567890abcdefghij", "[REDACTED:gitlab-token]"},
		{"npm", "npm_1234567890abcdefghijklmnop", "[REDACTED:npm-token]"},
		{"pypi", "pypi-AgEIcHlwaS5vcmc1234567890", "[REDACTED:pypi-token]"},
		{"pgp", "-----BEGIN PGP PRIVATE KEY BLOCK-----\nabc123\n-----END PGP PRIVATE KEY BLOCK-----", "[REDACTED:private-key]"},
		{"url_creds", "proxy http://uta:deadbeef123456@127.0.0.1:8080/path", "[REDACTED:url-credentials]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, res := String(tc.input)
			if res.Total() == 0 {
				t.Fatalf("expected redaction for %s, got unchanged %q", tc.name, out)
			}
			if !strings.Contains(out, tc.label) {
				t.Errorf("got %q, want %q", out, tc.label)
			}
		})
	}
}
