package cli

import (
	"strings"
	"testing"
)

func TestWrapText(t *testing.T) {
	if got := wrapText("short line", 80); got != "short line" {
		t.Fatalf("no-op wrap changed text: %q", got)
	}
	long := strings.Repeat("word ", 30) + "end"
	for _, ln := range strings.Split(wrapText(long, 40), "\n") {
		if n := len([]rune(ln)); n > 40 {
			t.Fatalf("line over width: %d %q", n, ln)
		}
	}
	// Words survive wrapping in order.
	if strings.ReplaceAll(wrapText(long, 40), "\n", " ") != long {
		t.Fatal("wrap lost or reordered words")
	}
	// A monster token is hard-broken, not overflowed.
	tok := strings.Repeat("x", 95)
	for _, ln := range strings.Split(wrapText("a "+tok+" b", 40), "\n") {
		if len(ln) > 40 {
			t.Fatalf("hard break missing: %q", ln)
		}
	}
	// Existing newlines preserved.
	if got := wrapText("a\nb", 40); got != "a\nb" {
		t.Fatalf("newlines mangled: %q", got)
	}
	if got := wrapText("anything", 0); got != "anything" {
		t.Fatalf("width 0 must be a no-op, got %q", got)
	}
}

func TestWrapText_PreservesFencedCodeAndIndentation(t *testing.T) {
	src := strings.Join([]string{
		"Intro prose that is moderately long and should wrap cleanly at column thirty.",
		"```go",
		"func example() error {",
		"    if err := someVeryLongFunctionCallThatExceedsThirtyColumns(1, 2, 3); err != nil {",
		"        return err",
		"    }",
		"    return nil",
		"}",
		"```",
		"| Col A | Col B | Very Wide Column Value Exceeding Thirty Columns |",
		"  - nested bullet item that wraps cleanly while keeping two leading spaces",
	}, "\n")

	got := wrapText(src, 32)
	if !strings.Contains(got, "    if err := someVeryLongFunctionCallThatExceedsThirtyColumns(1, 2, 3); err != nil {\n        return err\n    }") {
		t.Fatalf("fenced code block indentation or long line was corrupted:\n%s", got)
	}
	if !strings.Contains(got, "| Col A | Col B | Very Wide Column Value Exceeding Thirty Columns |") {
		t.Fatalf("markdown table row was corrupted:\n%s", got)
	}
	if !strings.Contains(got, "\n  - nested bullet") {
		t.Fatalf("leading list indentation stripped:\n%s", got)
	}
}

func TestStyleMarkdownANSI_HeadingsFencesAndInlineCode(t *testing.T) {
	src := strings.Join([]string{
		"# Wave 1 Summary",
		"Run `uta demo` or ``uta `plan` studio`` to inspect.",
		"Issue #42 and unmatched `backtick stay safe.",
		"```go",
		"# shell-like comment inside fence is code, not a heading",
		"fmt.Println(`raw literal`)",
		"```",
		"## Next Steps",
	}, "\n")

	styled := styleMarkdownANSI(src)
	lines := strings.Split(styled, "\n")
	if len(lines) != 8 {
		t.Fatalf("expected 8 lines, got %d:\n%q", len(lines), styled)
	}

	// ATX headings get bold+cyan styling.
	if want := ansiBold + ansiCyan + "# Wave 1 Summary" + ansiReset; lines[0] != want {
		t.Errorf("heading 1 = %q, want %q", lines[0], want)
	}
	if want := ansiBold + ansiCyan + "## Next Steps" + ansiReset; lines[7] != want {
		t.Errorf("heading 2 = %q, want %q", lines[7], want)
	}

	// Inline backtick spans (single and double) get cyan styling.
	for _, span := range []string{
		ansiCyan + "`uta demo`" + ansiReset,
		ansiCyan + "``uta `plan` studio``" + ansiReset,
	} {
		if !strings.Contains(lines[1], span) {
			t.Errorf("inline code line = %q, missing styled span %q", lines[1], span)
		}
	}

	// Non-ATX "#42" and unmatched backtick must remain plain text with zero ANSI escapes.
	if strings.Contains(lines[2], "\x1b[") {
		t.Errorf("unmatched backtick / #42 line should not leak ANSI codes, got %q", lines[2])
	}

	// Fenced code delimiters are dim; code body is cyan (not parsed as heading).
	if want := ansiDim + "```go" + ansiReset; lines[3] != want {
		t.Errorf("opening fence = %q, want %q", lines[3], want)
	}
	if want := ansiCyan + "# shell-like comment inside fence is code, not a heading" + ansiReset; lines[4] != want {
		t.Errorf("fenced comment line = %q, want %q", lines[4], want)
	}
	if want := ansiCyan + "fmt.Println(`raw literal`)" + ansiReset; lines[5] != want {
		t.Errorf("fenced code line = %q, want %q", lines[5], want)
	}
	if want := ansiDim + "```" + ansiReset; lines[6] != want {
		t.Errorf("closing fence = %q, want %q", lines[6], want)
	}

	// Stripping ANSI escapes must yield the exact input (preserving wrapped column widths).
	plain := stripANSIForTest(styled)
	if plain != src {
		t.Errorf("stripping ANSI altered visible text:\ngot:  %q\nwant: %q", plain, src)
	}
}

func TestPrintWrapped_PlainOnNonTTYAndRespectsNoColor(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	var buf strings.Builder
	printWrapped(&buf, "# Heading\nUse `uta run --plan`.")
	if strings.Contains(buf.String(), "\x1b[") {
		t.Fatalf("printWrapped on non-TTY writer leaked ANSI escapes: %q", buf.String())
	}
	if shouldStyleMarkdownTTY(&buf) {
		t.Errorf("shouldStyleMarkdownTTY(&strings.Builder) = true, want false")
	}
}

func stripANSIForTest(s string) string {
	for _, seq := range []string{ansiReset, ansiBold, ansiDim, ansiCyan, ansiGreen, ansiYellow, ansiRed} {
		s = strings.ReplaceAll(s, seq, "")
	}
	return s
}
