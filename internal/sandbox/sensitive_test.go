package sandbox

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSecretName(t *testing.T) {
	list := []string{".env", ".env.*", "!.env.example", "*.pem", "id_rsa"}
	for name, want := range map[string]bool{
		".env":            true,
		".env.production": true,
		".ENV":            true, // the same file on a disk that does not tell A from a
		".env.example":    false,
		"server.pem":      true,
		"id_rsa":          true,
		"id_rsa.pub":      false,
		"environment.go":  false,
		"env":             false,
	} {
		if got := secretName(list, name); got != want {
			t.Errorf("secretName(%q) = %v, want %v", name, got, want)
		}
	}
	// An exception counts wherever it stands, so a later file can take a
	// name off a list it did not write.
	if secretName([]string{"!*.pem", "*.pem"}, "a.pem") || secretName([]string{"*.pem", "!*.pem"}, "a.pem") {
		t.Error("an exception depends on its place in the list")
	}
	if secretName(nil, ".env") {
		t.Error("an empty list names a file")
	}
}

func TestSecretFilesSetting(t *testing.T) {
	builtIn := DefaultRules().SecretFiles
	for name, want := range map[string]bool{
		".env": true, ".env.production": true, ".envrc": true, "prod.env": true, "id_ed25519": true, "server.key": true,
		".env.example": false, ".envrc.example": false, "id_ed25519.pub": false, "environment.ts": false, "README.md": false,
	} {
		if got := secretName(builtIn, name); got != want {
			t.Errorf("the built-in list: %q is a secret = %v, want %v", name, got, want)
		}
	}
	r := mustRules(t, "secret_files: ['*.token', '!*.pem']\n")
	if !secretName(r.SecretFiles, "deploy.token") || secretName(r.SecretFiles, "server.pem") || !secretName(r.SecretFiles, ".env") {
		t.Errorf("a file adds names and exceptions to the built-in list: %v", r.SecretFiles)
	}
	if r := mustRules(t, "extends: none\n"); len(r.SecretFiles) != 0 {
		t.Errorf("extends: none keeps %v", r.SecretFiles)
	}
	for name, src := range map[string]string{
		"a path":       "secret_files: ['config/.env']\n",
		"empty":        "secret_files: ['']\n",
		"only a bang":  "secret_files: ['!']\n",
		"bad pattern":  "secret_files: ['[']\n",
		"a path, bang": "secret_files: ['!a/b']\n",
	} {
		if _, err := FromYAML([]byte(src)); err == nil {
			t.Errorf("%s: no error for %q", name, src)
		}
	}
}

// secretRules hide one directory of the project and accept another.
const secretRules = "deny_read: [hidden]\nread: [accepted]\n"

// secretProject is a working directory with files that look like secrets,
// some of which a rule decides about.
func secretProject(t *testing.T, rules string) (sb *Sandbox, work string, warnings *[]string) {
	t.Helper()
	work = tree(t,
		"main.go", ".env", ".env.example", "deploy/prod.pem", "deploy/notes.txt",
		"hidden/api.key", "accepted/test.pem", "deep/a/b/c/id_rsa", ".uta/sandbox.yaml")
	if err := os.WriteFile(filepath.Join(work, ".uta", "sandbox.yaml"), []byte(rules), 0o644); err != nil {
		t.Fatal(err)
	}
	// An empty file holds no secret.
	if err := os.WriteFile(filepath.Join(work, ".env.local"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	// A link is not followed: what it leads to has rules of its own.
	outside := tree(t, "real.pem")
	_ = os.Symlink(filepath.Join(outside, "real.pem"), filepath.Join(work, "linked.pem"))
	_ = os.Symlink(outside, filepath.Join(work, "linked-dir"))

	var got []string
	sb = New(Options{UTAHome: tree(t, "x"), Warn: func(m string) { got = append(got, m) }})
	t.Cleanup(sb.Close)
	return sb, work, &got
}

func TestSecretFilesAreFound(t *testing.T) {
	sb, work, _ := secretProject(t, secretRules)
	st, err := sb.Status(work, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".env", "deep/a/b/c/id_rsa", "deploy/prod.pem"}
	if !reflect.DeepEqual(st.Secrets.Files, want) || st.Secrets.Partial {
		t.Errorf("found %v (partial=%v), want %v", st.Secrets.Files, st.Secrets.Partial, want)
	}
}

func TestSecretFilesFollowTheRules(t *testing.T) {
	for name, c := range map[string]struct {
		rules   string
		trusted bool
		want    []string
	}{
		"a name taken off the list":  {secretRules + "secret_files: ['!*.pem']\n", true, []string{".env", "deep/a/b/c/id_rsa"}},
		"a name added":               {secretRules + "secret_files: ['notes.txt']\n", false, []string{".env", "deep/a/b/c/id_rsa", "deploy/notes.txt", "deploy/prod.pem"}},
		"a file hidden":              {"deny_read: [hidden, '.env']\nread: [accepted]\n", false, []string{"deep/a/b/c/id_rsa", "deploy/prod.pem"}},
		"a file accepted":            {"deny_read: [hidden]\nread: [accepted, '.env', deploy]\n", false, []string{"deep/a/b/c/id_rsa"}},
		"a directory hidden":         {"deny_read: [hidden, deep, deploy]\nread: [accepted]\n", false, []string{".env"}},
		"no rules of its own":        {"", false, []string{".env", "accepted/test.pem", "deep/a/b/c/id_rsa", "deploy/prod.pem", "hidden/api.key"}},
		"the sandbox's own list off": {"extends: none\n", true, nil},
		"untrusted cannot disable":   {"extends: none\nsecret_files: ['!*.pem']\n", false, []string{".env", "accepted/test.pem", "deep/a/b/c/id_rsa", "deploy/prod.pem", "hidden/api.key"}},
	} {
		t.Run(name, func(t *testing.T) {
			if c.trusted {
				t.Setenv(TrustRepoEnv, "1")
			} else {
				t.Setenv(TrustRepoEnv, "")
			}
			sb, work, _ := secretProject(t, c.rules)
			st, err := sb.Status(work, nil)
			if err != nil {
				t.Fatal(name, err)
			}
			if !reflect.DeepEqual(st.Secrets.Files, c.want) {
				t.Errorf("%s: found %v, want %v", name, st.Secrets.Files, c.want)
			}
		})
	}
}

// The search is bounded, takes the nearest files first, and says when it
// stopped early.
func TestSecretSearchIsBounded(t *testing.T) {
	work := tree(t, ".env", "z/deep/er/.env")
	for i := range 30 {
		if err := os.WriteFile(filepath.Join(work, fmt.Sprintf("file-%02d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldEntries, oldFound := secretScanEntries, secretScanFound
	t.Cleanup(func() { secretScanEntries, secretScanFound = oldEntries, oldFound })
	pol := mustRules(t).resolve(Scope{Workdir: work}, nil)

	secretScanEntries = 32 // the top of the tree, and no further
	got := pol.secretFiles([]string{".env"})
	if !reflect.DeepEqual(got.Files, []string{".env"}) || !got.Partial {
		t.Errorf("with a small budget: %+v, want the nearest file and partial", got)
	}
	secretScanEntries = oldEntries
	got = pol.secretFiles([]string{".env"})
	if !reflect.DeepEqual(got.Files, []string{".env", "z/deep/er/.env"}) || got.Partial {
		t.Errorf("with the full budget: %+v", got)
	}
	secretScanFound = 1
	if got = pol.secretFiles([]string{".env"}); len(got.Files) != 1 || !got.Partial {
		t.Errorf("with one result allowed: %+v", got)
	}
}

func TestSecretFilesAreSaidOncePerRun(t *testing.T) {
	sb, work, warnings := secretProject(t, secretRules)
	fakeBackend(t, backend{err: fmt.Errorf("nothing to confine with")})
	copyOfWork := tree(t, ".env")
	for range 3 {
		sb.Describe(work, nil)
		// A subtask works in a copy; it belongs to the same project.
		sb.Describe(copyOfWork, []string{MainWorkdirEnv + "=" + work})
	}
	var said []string
	for _, w := range *warnings {
		if strings.Contains(w, "look like secrets") {
			said = append(said, w)
		}
	}
	if len(said) != 1 {
		t.Fatalf("said %d times, want once: %q", len(said), said)
	}
	for _, want := range []string{"3 files here look like secrets", ".env", "deploy/prod.pem", "deny_read", filepath.Join(".uta", FileName)} {
		if !strings.Contains(said[0], want) {
			t.Errorf("the warning lacks %q: %s", want, said[0])
		}
	}
	if strings.Contains(said[0], "hidden/api.key") || strings.Contains(said[0], "accepted/test.pem") {
		t.Errorf("the warning names a file a rule decides about: %s", said[0])
	}
}

func TestSecretFilesWarningCounts(t *testing.T) {
	for name, c := range map[string]struct {
		files []string
		want  string
		none  bool
	}{
		"one":      {[]string{".env"}, "1 file here looks like a secret and a model can read it: .env.", false},
		"many":     {[]string{"a.pem", "b.pem", "c.pem", "d.pem", "e.pem"}, "5 files here look like secrets and a model can read them: a.pem, b.pem, c.pem and 2 more.", false},
		"none":     {[]string{"main.go"}, "", true},
		"examples": {[]string{".env.example"}, "", true},
	} {
		work := tree(t, c.files...)
		var got []string
		sb := New(Options{UTAHome: tree(t, "x"), Warn: func(m string) { got = append(got, m) }})
		fakeBackend(t, backend{err: fmt.Errorf("nothing to confine with")})
		sb.Describe(work, nil)
		sb.Close()
		joined := strings.Join(got, "\n")
		if c.none && strings.Contains(joined, "secret") {
			t.Errorf("%s: an unexpected warning: %s", name, joined)
		}
		if !c.none && !strings.Contains(joined, c.want) {
			t.Errorf("%s: want %q in %q", name, c.want, joined)
		}
	}
}

// With the sandbox off the rules are not enforced, so there is nothing to
// decide and nothing is said.
func TestSecretFilesWithTheSandboxOff(t *testing.T) {
	work := tree(t, ".env")
	var got []string
	sb := New(Options{Mode: ModeOff, UTAHome: tree(t, "x"), Warn: func(m string) { got = append(got, m) }})
	defer sb.Close()
	sb.Describe(work, nil)
	st, err := sb.Status(work, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 || len(st.Secrets.Files) != 0 {
		t.Errorf("warnings=%q files=%v", got, st.Secrets.Files)
	}
}
