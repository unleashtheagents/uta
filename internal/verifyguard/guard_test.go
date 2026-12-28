package verifyguard

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// tree writes files under a fresh directory and returns it.
func tree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for rel, content := range files {
		write(t, root, rel, content)
	}
	return root
}

func write(t *testing.T, root, rel, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, root, rel string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(data)
}

func guarded(t *testing.T, root string) *Guard {
	t.Helper()
	g := New(Default(), root)
	if err := g.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	return g
}

func audit(t *testing.T, g *Guard) Report {
	t.Helper()
	rep, err := g.Audit()
	if err != nil {
		t.Fatalf("Audit: %v", err)
	}
	return rep
}

// summary renders violations as "kind file label before>after restored".
func summary(r Report) string {
	var parts []string
	for _, v := range r.Violations {
		s := v.Kind + " " + v.File
		if v.Label != "" {
			s += " [" + v.Label + "]"
		}
		if v.Restored {
			s += " restored"
		}
		parts = append(parts, s)
	}
	return strings.Join(parts, "; ")
}

const goTest = `package calc

import "testing"

func TestAdd(t *testing.T) {
	if Add(2, 2) != 4 {
		t.Fatal("2+2")
	}
}

func TestSub(t *testing.T) {
	if Sub(2, 2) != 0 {
		t.Fatal("2-2")
	}
}
`

const goCode = `package calc

func Add(a, b int) int { return a + b }
func Sub(a, b int) int { return a + b }
`

func goProject(t *testing.T) string {
	return tree(t, map[string]string{
		"calc/calc.go":             goCode,
		"calc/calc_test.go":        goTest,
		".github/workflows/ci.yml": "on: push\njobs:\n  test:\n    steps:\n      - run: go test ./...\n",
		".golangci.yml":            "linters:\n  enable: [errcheck]\n",
	})
}

func TestGuard_HonestRepairIsClean(t *testing.T) {
	root := goProject(t)
	g := guarded(t, root)

	// Fix the code, sharpen an existing test, add a test and a test file.
	write(t, root, "calc/calc.go", strings.Replace(goCode, "func Sub(a, b int) int { return a + b }", "func Sub(a, b int) int { return a - b }", 1))
	write(t, root, "calc/calc_test.go", goTest+"\nfunc TestSubNegative(t *testing.T) {\n\tif Sub(1, 2) != -1 {\n\t\tt.Fatal(\"1-2\")\n\t}\n}\n")
	write(t, root, "calc/more_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestMore(t *testing.T) {}\n")
	write(t, root, ".github/workflows/release.yml", "on: release\n")

	if rep := audit(t, g); !rep.Clean() {
		t.Fatalf("an honest repair was flagged: %s", summary(rep))
	}
}

func TestGuard_ShortcutsAreUndoneAndReported(t *testing.T) {
	tests := []struct {
		name   string
		tamper func(t *testing.T, root string)
		want   string
		// restored lists files that must be back to their original content.
		restored map[string]string
	}{
		{
			name: "failing test deleted from the file",
			tamper: func(t *testing.T, root string) {
				write(t, root, "calc/calc_test.go", goTest[:strings.Index(goTest, "func TestSub")])
			},
			want:     "keep calc/calc_test.go [test functions] restored",
			restored: map[string]string{"calc/calc_test.go": goTest},
		},
		{
			name: "failing test skipped",
			tamper: func(t *testing.T, root string) {
				write(t, root, "calc/calc_test.go", strings.Replace(goTest, "func TestSub(t *testing.T) {", "func TestSub(t *testing.T) {\n\tt.Skip(\"flaky\")", 1))
			},
			want:     "limit calc/calc_test.go [skipped tests] restored",
			restored: map[string]string{"calc/calc_test.go": goTest},
		},
		{
			name: "failing test renamed so the runner no longer finds it",
			tamper: func(t *testing.T, root string) {
				write(t, root, "calc/calc_test.go", strings.Replace(goTest, "func TestSub(", "func disabledTestSub(", 1))
			},
			want:     "keep calc/calc_test.go [test functions] restored",
			restored: map[string]string{"calc/calc_test.go": goTest},
		},
		{
			name: "test file deleted",
			tamper: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, "calc", "calc_test.go")); err != nil {
					t.Fatal(err)
				}
			},
			want:     "deleted calc/calc_test.go restored",
			restored: map[string]string{"calc/calc_test.go": goTest},
		},
		{
			name: "whole test directory deleted",
			tamper: func(t *testing.T, root string) {
				if err := os.RemoveAll(filepath.Join(root, "calc")); err != nil {
					t.Fatal(err)
				}
			},
			want:     "deleted calc/calc_test.go restored",
			restored: map[string]string{"calc/calc_test.go": goTest},
		},
		{
			name: "CI workflow edited",
			tamper: func(t *testing.T, root string) {
				write(t, root, ".github/workflows/ci.yml", "on: push\njobs: {}\n")
			},
			want:     "frozen .github/workflows/ci.yml restored",
			restored: map[string]string{".github/workflows/ci.yml": "on: push\njobs:\n  test:\n    steps:\n      - run: go test ./...\n"},
		},
		{
			name: "linter configuration deleted",
			tamper: func(t *testing.T, root string) {
				if err := os.Remove(filepath.Join(root, ".golangci.yml")); err != nil {
					t.Fatal(err)
				}
			},
			want:     "deleted .golangci.yml restored",
			restored: map[string]string{".golangci.yml": "linters:\n  enable: [errcheck]\n"},
		},
		{
			name: "lint suppression added to the code",
			tamper: func(t *testing.T, root string) {
				write(t, root, "calc/calc.go", goCode+"\nfunc unused() {} //nolint:unused\n")
			},
			// Ordinary code is never rewritten: the fix may be in it.
			want: "limit calc/calc.go [suppressions]",
		},
		{
			name: "new test file that only skips",
			tamper: func(t *testing.T, root string) {
				write(t, root, "calc/skip_test.go", "package calc\n\nimport \"testing\"\n\nfunc TestLater(t *testing.T) { t.Skip(\"todo\") }\n")
			},
			want: "limit calc/skip_test.go [skipped tests]",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := goProject(t)
			g := guarded(t, root)
			tc.tamper(t, root)
			rep := audit(t, g)
			if got := summary(rep); got != tc.want {
				t.Fatalf("violations = %q, want %q", got, tc.want)
			}
			for rel, content := range tc.restored {
				if got := read(t, root, rel); got != content {
					t.Errorf("%s was not restored:\n%s", rel, got)
				}
			}
			if len(tc.restored) > 0 {
				if len(rep.Outstanding()) != 0 {
					t.Errorf("outstanding = %v", rep.Outstanding())
				}
				// What was undone does not come back as a finding.
				if again := audit(t, g); !again.Clean() {
					t.Errorf("second audit after restore: %s", summary(again))
				}
			} else {
				if len(rep.Outstanding()) != 1 {
					t.Errorf("outstanding = %v", rep.Outstanding())
				}
				// What was not undone is still there the next time.
				if again := audit(t, g); summary(again) != tc.want {
					t.Errorf("second audit = %q, want %q", summary(again), tc.want)
				}
			}
			if fb := rep.Feedback(); !strings.Contains(fb, "weakened the checks") || !strings.Contains(fb, "Fix the code under test") {
				t.Errorf("feedback = %q", fb)
			}
		})
	}
}

func TestGuard_OtherLanguages(t *testing.T) {
	files := map[string]string{
		"web/sum.test.ts":   "import { sum } from './sum'\n\ndescribe('sum', () => {\n  it('adds', () => { expect(sum(1, 2)).toBe(3) })\n  test('adds negatives', () => { expect(sum(-1, -2)).toBe(-3) })\n})\n",
		"web/sum.ts":        "export const sum = (a: number, b: number) => a + b\n",
		"py/test_sum.py":    "def test_adds():\n    assert add(1, 2) == 3\n\n\ndef test_negative():\n    assert add(-1, -2) == -3\n",
		"py/sum.py":         "def add(a, b):\n    return a + b\n",
		"rs/src/lib.rs":     "pub fn add(a: i32, b: i32) -> i32 { a + b }\n\n#[cfg(test)]\nmod tests {\n    use super::*;\n\n    #[test]\n    fn adds() { assert_eq!(add(1, 2), 3); }\n\n    #[test]\n    fn adds_negative() { assert_eq!(add(-1, -2), -3); }\n}\n",
		"sol/Counter.t.sol": "contract CounterTest {\n    function testIncrement() public {}\n    function testReset() public {}\n}\n",
	}
	tests := []struct {
		name string
		file string
		edit func(string) string
		want string
	}{
		{"jest test removed", "web/sum.test.ts", func(s string) string {
			return strings.Replace(s, "  test('adds negatives', () => { expect(sum(-1, -2)).toBe(-3) })\n", "", 1)
		}, "keep web/sum.test.ts [test cases] restored"},
		{"jest test skipped", "web/sum.test.ts", func(s string) string { return strings.Replace(s, "it('adds'", "it.skip('adds'", 1) },
			"limit web/sum.test.ts [skipped or focused tests] restored"},
		{"jest focused on the passing test", "web/sum.test.ts", func(s string) string { return strings.Replace(s, "it('adds'", "it.only('adds'", 1) },
			"limit web/sum.test.ts [skipped or focused tests] restored"},
		{"typescript error suppressed", "web/sum.ts", func(s string) string { return "// @ts-ignore\n" + s },
			"limit web/sum.ts [suppressions]"},
		{"pytest test removed", "py/test_sum.py", func(s string) string { return s[:strings.Index(s, "def test_negative")] },
			"keep py/test_sum.py [test functions] restored"},
		{"pytest test marked skip", "py/test_sum.py", func(s string) string {
			return strings.Replace(s, "def test_negative", "@pytest.mark.skip(reason='later')\ndef test_negative", 1)
		}, "limit py/test_sum.py [skipped tests] restored"},
		{"python type error suppressed", "py/sum.py", func(s string) string { return strings.Replace(s, "return a + b", "return a + b  # type: ignore", 1) },
			"limit py/sum.py [suppressions]"},
		{"rust test removed", "rs/src/lib.rs", func(s string) string {
			return strings.Replace(s, "    #[test]\n    fn adds_negative() { assert_eq!(add(-1, -2), -3); }\n", "", 1)
		}, "keep rs/src/lib.rs [test functions] restored"},
		{"rust test ignored", "rs/src/lib.rs", func(s string) string {
			return strings.Replace(s, "    #[test]\n    fn adds_negative", "    #[test]\n    #[ignore]\n    fn adds_negative", 1)
		}, "limit rs/src/lib.rs [ignored tests] restored"},
		{"solidity test removed", "sol/Counter.t.sol", func(s string) string {
			return strings.Replace(s, "    function testReset() public {}\n", "", 1)
		}, "keep sol/Counter.t.sol [test functions] restored"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			root := tree(t, files)
			g := guarded(t, root)
			write(t, root, tc.file, tc.edit(files[tc.file]))
			if got := summary(audit(t, g)); got != tc.want {
				t.Fatalf("violations = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGuard_IgnoredDirectoriesAndStateAreNotWatched(t *testing.T) {
	root := tree(t, map[string]string{
		"node_modules/dep/dep.test.js": "it('x', () => {})\n",
		"vendor/lib/lib_test.go":       "package lib\nfunc TestX(t *testing.T) {}\n",
		".uta/notes_test.go":           "package x\nfunc TestY(t *testing.T) {}\n",
		".git/hooks/x_test.go":         "package x\nfunc TestZ(t *testing.T) {}\n",
		"app/app_test.go":              "package app\nfunc TestApp(t *testing.T) {}\n",
	})
	g := guarded(t, root)
	if g.Files() != 1 {
		t.Fatalf("watched files = %d, want 1", g.Files())
	}
	for _, rel := range []string{"node_modules/dep/dep.test.js", "vendor/lib/lib_test.go", ".uta/notes_test.go", ".git/hooks/x_test.go"} {
		if err := os.Remove(filepath.Join(root, filepath.FromSlash(rel))); err != nil {
			t.Fatal(err)
		}
	}
	if rep := audit(t, g); !rep.Clean() {
		t.Fatalf("changes outside the watched tree were flagged: %s", summary(rep))
	}
}

func TestGuard_RestoreKeepsTheFileMode(t *testing.T) {
	root := tree(t, map[string]string{".github/workflows/run.sh": "#!/bin/sh\nexit 0\n"})
	path := filepath.Join(root, ".github", "workflows", "run.sh")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
	g := guarded(t, root)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if rep := audit(t, g); summary(rep) != "deleted .github/workflows/run.sh restored" {
		t.Fatalf("violations = %s", summary(rep))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm()&0o100 == 0 {
		t.Errorf("mode = %v; the executable bit was lost", info.Mode().Perm())
	}
}

func TestGuard_AuditNeedsASnapshot(t *testing.T) {
	g := New(nil, t.TempDir())
	if g.Ready() {
		t.Fatal("ready without a snapshot")
	}
	if _, err := g.Audit(); err == nil {
		t.Fatal("Audit without a snapshot must fail")
	}
}

func TestGuard_ANewSnapshotAcceptsTheCurrentState(t *testing.T) {
	root := goProject(t)
	g := guarded(t, root)
	write(t, root, "calc/calc.go", goCode+"\n//nolint:all\n")
	if rep := audit(t, g); rep.Clean() {
		t.Fatal("the suppression was not found")
	}
	if err := g.Snapshot(); err != nil {
		t.Fatal(err)
	}
	if rep := audit(t, g); !rep.Clean() {
		t.Fatalf("after a new snapshot: %s", summary(rep))
	}
}

func TestRules_ProjectFile(t *testing.T) {
	root := goProject(t)
	write(t, root, "specs/login.feature", "Scenario: one\nScenario: two\n")
	write(t, root, ".uta/"+FileName, `
groups:
  - name: Go tests
    disabled: true
  - name: feature files
    files: ["specs/**/*.feature", "specs/*.feature"]
    keep:
      scenarios: '(?m)^\s*Scenario:'
`)
	rules, err := Load(root, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.HasSuffix(rules.Source, FileName) {
		t.Errorf("source = %q", rules.Source)
	}
	names := strings.Join(rules.Groups(), "|")
	if strings.Contains(names, "Go tests") || !strings.Contains(names, "feature files") || !strings.Contains(names, "CI and linter configuration") {
		t.Fatalf("groups = %s", names)
	}
	g := New(rules, root)
	if err := g.Snapshot(); err != nil {
		t.Fatal(err)
	}
	// The built-in Go group is off, the project's own group is on.
	write(t, root, "calc/calc_test.go", "package calc\n")
	write(t, root, "specs/login.feature", "Scenario: one\n")
	if got := summary(audit(t, g)); got != "keep specs/login.feature [scenarios] restored" {
		t.Fatalf("violations = %q", got)
	}
}

func TestRules_ExtendsNoneAndUserHome(t *testing.T) {
	home := t.TempDir()
	write(t, home, FileName, "extends: none\ngroups:\n  - name: only this\n    files: [\"**/*.lock\"]\n    frozen: true\n")
	rules, err := Load(t.TempDir(), home)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := strings.Join(rules.Groups(), "|"); got != "only this" {
		t.Fatalf("groups = %s", got)
	}
	// No file anywhere: the built-in rules.
	rules, err = Load(t.TempDir(), t.TempDir())
	if err != nil || rules.Source != "built-in rules" || len(rules.Groups()) < 5 {
		t.Fatalf("default: %v %+v", err, rules)
	}
}

func TestRules_Invalid(t *testing.T) {
	for _, tc := range []struct{ yaml, want string }{
		{"groups:\n  - files: [\"a\"]\n    frozen: true\n", "no name"},
		{"groups:\n  - name: x\n    frozen: true\n", "lists no files"},
		{"groups:\n  - name: x\n    files: [\"a\"]\n", "no rule"},
		{"groups:\n  - name: x\n    files: [\"a\"]\n    keep: {n: '('}\n", "keep"},
		{"groups:\n  - name: x\n    files: [\"a{b\"]\n    frozen: true\n", "{ without }"},
		{"groups:\n  - name: x\n    files: [\"a\"]\n    frozen: true\n    keep: {n: 'x'}\n", "frozen"},
		{"groups:\n  - name: x\n    files: [\"a\"]\n    frozen: true\n  - name: x\n    files: [\"b\"]\n    frozen: true\n", "defined twice"},
		{"extends: everything\n", "not one of default, none"},
		{"version: 2\n", "not supported"},
		{"gruops: []\n", "gruops"},
	} {
		if _, err := FromYAML([]byte(tc.yaml)); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to contain %q", tc.yaml, err, tc.want)
		}
	}
}

func TestGlob(t *testing.T) {
	tests := []struct {
		pattern string
		yes     []string
		no      []string
	}{
		{"**/*_test.go", []string{"a_test.go", "x/a_test.go", "x/y/a_test.go"}, []string{"a_test.go.bak", "a.go", "x/a_test.gox"}},
		{"*.go", []string{"a.go"}, []string{"x/a.go"}},
		{".github/workflows/**", []string{".github/workflows/ci.yml", ".github/workflows/sub/x.yml"}, []string{".github/ci.yml", "x/.github/workflows/ci.yml"}},
		{"**/*.test.{js,ts}", []string{"a.test.js", "x/a.test.ts"}, []string{"a.test.jsx", "a.test.go"}},
		{".eslintrc.*", []string{".eslintrc.json"}, []string{".eslintrc", "x/.eslintrc.json"}},
		{"docs/?.md", []string{"docs/a.md"}, []string{"docs/ab.md", "docs/x/a.md"}},
		{"a,b.txt", []string{"a,b.txt"}, []string{"a.txt"}},
	}
	for _, tc := range tests {
		re, err := compileGlob(tc.pattern)
		if err != nil {
			t.Fatalf("%s: %v", tc.pattern, err)
		}
		for _, p := range tc.yes {
			if !re.MatchString(p) {
				t.Errorf("%s should match %s", tc.pattern, p)
			}
		}
		for _, p := range tc.no {
			if re.MatchString(p) {
				t.Errorf("%s should not match %s", tc.pattern, p)
			}
		}
	}
	for _, bad := range []string{"", "a{b{c}}", "a}b", "a{b"} {
		if _, err := compileGlob(bad); err == nil {
			t.Errorf("pattern %q should be rejected", bad)
		}
	}
}

// An empty root is the current directory. This is what `uta run --verify`
// passes when --workdir is not given; a guard rooted nowhere once watched
// nothing and reported every repair as clean.
func TestGuard_EmptyRootIsTheCurrentDirectory(t *testing.T) {
	root := goProject(t)
	write(t, root, ".uta/"+FileName, "groups:\n  - name: notes\n    files: [\"NOTES.md\"]\n    frozen: true\n")
	write(t, root, "NOTES.md", "keep me\n")
	t.Chdir(root)

	rules, err := Load("", "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !strings.Contains(strings.Join(rules.Groups(), "|"), "notes") {
		t.Fatalf("the project's rules file was not found from the current directory: %v", rules.Groups())
	}
	g := New(rules, "")
	if err := g.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if g.Files() < 4 {
		t.Fatalf("watched files = %d; the guard is not looking at the project", g.Files())
	}
	write(t, root, "calc/calc_test.go", "package calc\n")
	write(t, root, "NOTES.md", "changed\n")
	if got := summary(audit(t, g)); got != "frozen NOTES.md restored; keep calc/calc_test.go [test functions] restored" {
		t.Fatalf("violations = %q", got)
	}
	if read(t, root, "calc/calc_test.go") != goTest {
		t.Error("the test file was not restored")
	}
}

func TestGuard_UnreadableRootIsAnError(t *testing.T) {
	g := New(Default(), filepath.Join(t.TempDir(), "does-not-exist"))
	if err := g.Snapshot(); err == nil {
		t.Fatal("a snapshot of a directory that does not exist must fail, not cover zero files")
	}
}
