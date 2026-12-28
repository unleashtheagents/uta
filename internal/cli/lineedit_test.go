package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// edit runs the editor over a scripted byte sequence and returns the line.
func edit(t *testing.T, keys string, history ...string) (string, error) {
	t.Helper()
	var render strings.Builder
	return editLine(strings.NewReader(keys), &render, "uta> ", history)
}

func TestEditLine_PlainTyping(t *testing.T) {
	line, err := edit(t, "hello world\r")
	if err != nil || line != "hello world" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_BackspaceEdits(t *testing.T) {
	line, err := edit(t, "helpp\x7fo\r") // helpp<BS>o → helpo? no: helpp -> help -> helpo
	if err != nil || line != "helpo" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_ArrowInsertInMiddle(t *testing.T) {
	// type "helo", ←, insert "l" → "hello"
	line, err := edit(t, "helo\x1b[Dl\r")
	if err != nil || line != "hello" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_HomeEndDelete(t *testing.T) {
	// "xabc", Home, Delete → "abc"
	line, err := edit(t, "xabc\x1b[H\x1b[3~\r")
	if err != nil || line != "abc" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	// Ctrl-A / Ctrl-E round trip
	line, err = edit(t, "bc\x01a\x05d\r")
	if err != nil || line != "abcd" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_Kills(t *testing.T) {
	// Ctrl-U kills to start
	line, err := edit(t, "discard this\x15keep\r")
	if err != nil || line != "keep" {
		t.Fatalf("Ctrl-U: line=%q err=%v", line, err)
	}
	// Ctrl-K kills to end: "keepdrop", Ctrl-A, →×4, Ctrl-K
	line, err = edit(t, "keepdrop\x01\x1b[C\x1b[C\x1b[C\x1b[C\x0b\r")
	if err != nil || line != "keep" {
		t.Fatalf("Ctrl-K: line=%q err=%v", line, err)
	}
	// Ctrl-W deletes the word before the cursor
	line, err = edit(t, "keep drop\x17\r")
	if err != nil || line != "keep " {
		t.Fatalf("Ctrl-W: line=%q err=%v", line, err)
	}
}

func TestEditLine_HistoryUpDown(t *testing.T) {
	hist := []string{"first goal", "second goal"}
	// ↑ → most recent entry
	line, err := edit(t, "\x1b[A\r", hist...)
	if err != nil || line != "second goal" {
		t.Fatalf("up1: line=%q err=%v", line, err)
	}
	// ↑↑ → older entry
	line, err = edit(t, "\x1b[A\x1b[A\r", hist...)
	if err != nil || line != "first goal" {
		t.Fatalf("up2: line=%q err=%v", line, err)
	}
	// typed text survives an up/down round trip
	line, err = edit(t, "draft\x1b[A\x1b[B\r", hist...)
	if err != nil || line != "draft" {
		t.Fatalf("roundtrip: line=%q err=%v", line, err)
	}
	// Ctrl-P behaves like ↑
	line, err = edit(t, "\x10\r", hist...)
	if err != nil || line != "second goal" {
		t.Fatalf("ctrl-p: line=%q err=%v", line, err)
	}
}

func TestEditLine_CtrlCInterrupts(t *testing.T) {
	_, err := edit(t, "half a line\x03")
	if !errors.Is(err, errInterrupted) {
		t.Fatalf("err=%v, want errInterrupted", err)
	}
}

func TestEditLine_CtrlDSemantics(t *testing.T) {
	// empty line → EOF
	_, err := edit(t, "\x04")
	if !errors.Is(err, io.EOF) {
		t.Fatalf("err=%v, want io.EOF", err)
	}
	// non-empty line → delete forward, not EOF: "ab", Home, Ctrl-D → "b"
	line, err := edit(t, "ab\x01\x04\r")
	if err != nil || line != "b" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_UTF8Runes(t *testing.T) {
	line, err := edit(t, "héllo → 世界\r")
	if err != nil || line != "héllo → 世界" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	// backspace removes one rune, not one byte
	line, err = edit(t, "世界\x7f\r")
	if err != nil || line != "世" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestEditLine_EOFMidLineReturnsLine(t *testing.T) {
	line, err := edit(t, "partial")
	if err != nil || line != "partial" {
		t.Fatalf("line=%q err=%v", line, err)
	}
}

func TestTermLineReader_HistoryPersistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "shell_history")
	r := &termLineReader{historyPath: path}
	r.Remember("first")
	r.Remember("second")
	r.Remember("second") // consecutive duplicate collapses
	r.Remember("  ")     // blank ignored
	r.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("history file: %v", err)
	}
	if string(data) != "first\nsecond\n" {
		t.Errorf("history = %q", string(data))
	}

	r2 := newTermLineReader(nil, nil, path)
	if len(r2.history) != 2 || r2.history[1] != "second" {
		t.Errorf("reloaded history = %v", r2.history)
	}
}

func TestNewLineReader_NonTTYFallsBackToScanner(t *testing.T) {
	var out strings.Builder
	rl := newLineReader(strings.NewReader("hello\n"), &out, "")
	if _, ok := rl.(*scannerLineReader); !ok {
		t.Fatalf("reader = %T, want scanner fallback", rl)
	}
	line, err := rl.ReadLine("uta> ")
	if err != nil || line != "hello" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	if !strings.Contains(out.String(), "uta> ") {
		t.Errorf("prompt not written: %q", out.String())
	}
}

// A line longer than the terminal must be redrawn in place: every redraw
// first climbs back to the first row of the wrapped line and clears below,
// and Enter moves below the last row before the newline.
func TestEditLineWidth_WrappedRedraw(t *testing.T) {
	var out strings.Builder
	in := strings.NewReader("abcdefghij\r") // prompt "> " (2) + 10 chars = 12 columns on an 8-wide terminal
	line, err := editLineWidth(in, &out, "> ", nil, 8)
	if err != nil || line != "abcdefghij" {
		t.Fatalf("line=%q err=%v", line, err)
	}
	got := out.String()
	// Once the text wraps onto row 1, redraws must start with "move up 1 row".
	if !strings.Contains(got, "\x1b[1A\r\x1b[J> abcdefghi") {
		t.Fatalf("expected an in-place redraw from the first row, got %q", got)
	}
	// The 7th character lands exactly at column 8: the forced wrap keeps row arithmetic exact.
	if !strings.Contains(got, "> abcdef\r\n") {
		t.Fatalf("expected a forced wrap at the column boundary, got %q", got)
	}
	// Never clear with the single-row sequence when width is known.
	if strings.Contains(got, "\x1b[K") {
		t.Fatalf("width-aware redraw must not use the single-row clear, got %q", got)
	}
	if !strings.HasSuffix(got, "\r\n") {
		t.Fatalf("Enter should end with a newline, got %q", got)
	}
}

func TestEditLineFull_BracketedPastePreservesMultilineWithoutSubmitting(t *testing.T) {
	var out strings.Builder
	// Paste a 3-line Go error inside ESC[200~ ... ESC[201~, then type " please" and press Enter.
	keys := "fix:\x1b[200~line1\r\nline2\nline3\r\n\x1b[201~ please\r"
	line, err := editLineFull(strings.NewReader(keys), &out, "uta> ", nil, 0, nil)
	if err != nil {
		t.Fatalf("editLineFull: %v", err)
	}
	want := "fix:line1\nline2\nline3 please"
	if line != want {
		t.Fatalf("line = %q, want %q", line, want)
	}
	if !strings.Contains(out.String(), "line1↵line2↵line3") {
		t.Errorf("expected visual ↵ marker during redraw, got %q", out.String())
	}
}

func TestEditLineFull_TabCompletionSlashAgentAndFile(t *testing.T) {
	tmp := t.TempDir()
	if err := os.WriteFile(filepath.Join(tmp, "README.md"), []byte("# hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(tmp, "internal"), 0o755); err != nil {
		t.Fatal(err)
	}
	comp := buildShellCompleter(
		func() string { return tmp },
		func() []string { return []string{"claude", "codex", "gemini"} },
		func() []string { return []string{"default", "dev", "audit"} },
	)

	// 1) /st<Tab> -> "/status" or LCP "/st" -> "/stat<Tab>" -> "/status "
	var out strings.Builder
	line, err := editLineFull(strings.NewReader("/stat\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "/status " {
		t.Fatalf("slash completion: line=%q err=%v", line, err)
	}

	// 2) @ge<Tab>check -> "@gemini check"
	out.Reset()
	line, err = editLineFull(strings.NewReader("@ge\tcheck\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "@gemini check" {
		t.Fatalf("@agent completion: line=%q err=%v", line, err)
	}

	// 3) explain @REA<Tab> -> "explain @README.md "
	out.Reset()
	line, err = editLineFull(strings.NewReader("explain @REA\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "explain @README.md " {
		t.Fatalf("@file completion: line=%q err=%v", line, err)
	}

	// 4) directory completion keeps trailing slash without space: "@int<Tab>" -> "@internal/"
	out.Reset()
	line, err = editLineFull(strings.NewReader("@int\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "@internal/" {
		t.Fatalf("@dir completion: line=%q err=%v", line, err)
	}
}

func TestLineEdit_TabCompletionSteerAndPerms(t *testing.T) {
	comp := buildShellCompleter(
		func() string { return t.TempDir() },
		func() []string { return []string{"claude", "codex"} },
		func() []string { return []string{"dev", "audit"} },
	)

	// /ste<Tab> -> "/steer "
	var out strings.Builder
	line, err := editLineFull(strings.NewReader("/ste\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "/steer " {
		t.Fatalf("/steer completion: line=%q err=%v", line, err)
	}

	// /perms<Tab> -> "/perms "
	out.Reset()
	line, err = editLineFull(strings.NewReader("/perms\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "/perms " {
		t.Fatalf("/perms completion: line=%q err=%v", line, err)
	}

	// /permi<Tab> -> "/permissions "
	out.Reset()
	line, err = editLineFull(strings.NewReader("/permi\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "/permissions " {
		t.Fatalf("/permissions completion: line=%q err=%v", line, err)
	}

	// /perm<Tab> is ambiguous between /permissions and /perms: lists both candidates.
	out.Reset()
	line, err = editLineFull(strings.NewReader("/perm\t\r"), &out, "uta> ", nil, 0, comp)
	if err != nil || line != "/perm" {
		t.Fatalf("/perm ambiguous completion: line=%q err=%v", line, err)
	}
	if !strings.Contains(out.String(), "/permissions") || !strings.Contains(out.String(), "/perms") {
		t.Errorf("expected both /permissions and /perms listed, got %q", out.String())
	}

	// Verify shellSlashCommands is sorted and deduplicated.
	for i := 1; i < len(shellSlashCommands); i++ {
		if shellSlashCommands[i-1] >= shellSlashCommands[i] {
			t.Errorf("shellSlashCommands not strictly sorted at index %d: %q >= %q",
				i, shellSlashCommands[i-1], shellSlashCommands[i])
		}
	}
}
