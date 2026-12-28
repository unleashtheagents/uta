package sandbox

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTrustRepoRoundTrip(t *testing.T) {
	t.Setenv(TrustRepoEnv, "")
	utaHome := t.TempDir()
	repo := t.TempDir()

	if IsRepoTrusted(repo, utaHome) {
		t.Fatal("fresh repo must be untrusted by default")
	}
	if err := TrustRepo(repo, utaHome); err != nil {
		t.Fatalf("TrustRepo: %v", err)
	}
	if !IsRepoTrusted(repo, utaHome) {
		t.Fatal("repo must be trusted after TrustRepo")
	}
	// Idempotent re-trust and canonical symlink path matching.
	if err := TrustRepo(canon(repo), utaHome); err != nil {
		t.Fatalf("second TrustRepo: %v", err)
	}
	if !IsRepoTrusted(canon(repo), utaHome) {
		t.Fatal("canonical path must match trusted repo")
	}
	// A sibling directory must remain untrusted.
	other := t.TempDir()
	if IsRepoTrusted(other, utaHome) {
		t.Fatal("untrusted sibling repo matched")
	}
	if err := UntrustRepo(repo, utaHome); err != nil {
		t.Fatalf("UntrustRepo: %v", err)
	}
	if IsRepoTrusted(repo, utaHome) {
		t.Fatal("repo must be untrusted after UntrustRepo")
	}
}

func TestTrustRepoEnvOverride(t *testing.T) {
	utaHome := t.TempDir()
	repo := t.TempDir()

	for _, val := range []string{"1", "true", "YES", "on"} {
		t.Setenv(TrustRepoEnv, val)
		if !IsRepoTrusted(repo, utaHome) {
			t.Errorf("%s=%q: expected trusted", TrustRepoEnv, val)
		}
	}

	// Explicit UTA_TRUST_REPO=0 overrides trusted_repos.json.
	t.Setenv(TrustRepoEnv, "")
	if err := TrustRepo(repo, utaHome); err != nil {
		t.Fatal(err)
	}
	for _, val := range []string{"0", "false", "no", "OFF"} {
		t.Setenv(TrustRepoEnv, val)
		if IsRepoTrusted(repo, utaHome) {
			t.Errorf("%s=%q: expected untrusted override", TrustRepoEnv, val)
		}
	}
}

func TestTrustRepoStoreFormatsAndFailClosed(t *testing.T) {
	t.Setenv(TrustRepoEnv, "")
	repo := canon(t.TempDir())

	cases := []struct {
		name string
		body string
		want bool
	}{
		{"array format", `["` + filepath.ToSlash(repo) + `"]`, true},
		{"repos string list", `{"repos":["` + filepath.ToSlash(repo) + `"]}`, true},
		{"repos object list", `{"version":1,"repos":[{"path":"` + filepath.ToSlash(repo) + `"}]}`, true},
		{"map bool format", `{"` + filepath.ToSlash(repo) + `":true}`, true},
		{"map false entry", `{"` + filepath.ToSlash(repo) + `":false}`, false},
		{"empty file", ``, false},
		{"corrupt json fails closed", `{not valid json`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			utaHome := t.TempDir()
			if err := os.WriteFile(TrustedReposFile(utaHome), []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			if got := IsRepoTrusted(repo, utaHome); got != tc.want {
				t.Errorf("IsRepoTrusted = %v, want %v (body=%s)", got, tc.want, tc.body)
			}
		})
	}
}
