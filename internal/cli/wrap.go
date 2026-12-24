package cli

import (
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// termWidth returns the column width of w when it is a terminal, 0 when it
// is not (no wrapping). Output wrapped to this width never soft-wraps in
// the terminal, which keeps decorated lines (gutters, indents) aligned and
// keeps screen-scraping tools (recorders, CI logs) coherent.
func termWidth(w io.Writer) int {
	f, ok := w.(*os.File)
	if !ok {
		return 0
	}
	cols, _, err := term.GetSize(int(f.Fd()))
	if err != nil || cols <= 0 {
		return 0
	}
	return cols
}

// wrapText word-wraps s to width columns (per line, preserving existing
// newlines) while protecting Markdown fenced code blocks, indented code
// blocks, Markdown tables, and list/nested indentation. width <= 0 returns
// s unchanged. Words longer than width outside code blocks are hard-broken
// rather than overflowed.
func wrapText(s string, width int) string {
	if width <= 0 {
		return s
	}
	var out strings.Builder
	var inFence bool
	var fenceChar byte
	var fenceLen int

	for i, line := range strings.Split(s, "\n") {
		if i > 0 {
			out.WriteByte('\n')
		}
		if ch, n, ok := parseFenceMarker(line); ok {
			if !inFence {
				inFence = true
				fenceChar = ch
				fenceLen = n
				out.WriteString(line)
				continue
			}
			if ch == fenceChar && n >= fenceLen && isClosingFence(line, ch) {
				inFence = false
				fenceChar = 0
				fenceLen = 0
				out.WriteString(line)
				continue
			}
		}
		if inFence {
			out.WriteString(line)
			continue
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			out.WriteString(line)
			continue
		}
		// Preserve Markdown table rows intact so columns stay aligned.
		if strings.HasPrefix(trimmed, "|") {
			out.WriteString(line)
			continue
		}
		// Preserve 4-space or tab-indented Markdown code blocks intact unless
		// the line is a nested bullet/numbered list item.
		indent, body := splitLeadingIndent(line)
		if (strings.HasPrefix(indent, "    ") || strings.HasPrefix(indent, "\t")) && !isMarkdownListItem(body) {
			out.WriteString(line)
			continue
		}

		indentRunes := len([]rune(indent))
		if indentRunes > 0 && indentRunes >= width {
			indent = ""
			indentRunes = 0
			body = line
		}

		col := 0
		if indentRunes > 0 {
			out.WriteString(indent)
			col = indentRunes
		}
		firstWord := true
		for _, word := range strings.Split(body, " ") {
			wlen := len([]rune(word))
			switch {
			case firstWord:
				firstWord = false
				for col+wlen > width {
					avail := width - col
					if avail <= 0 {
						out.WriteByte('\n')
						col = 0
						avail = width
					}
					r := []rune(word)
					out.WriteString(string(r[:avail]))
					out.WriteByte('\n')
					if indentRunes > 0 && indentRunes < width/2 {
						out.WriteString(indent)
						col = indentRunes
					} else {
						col = 0
					}
					word = string(r[avail:])
					wlen = len([]rune(word))
				}
				out.WriteString(word)
				col += wlen
			case col+1+wlen <= width:
				out.WriteByte(' ')
				out.WriteString(word)
				col += 1 + wlen
			default:
				out.WriteByte('\n')
				col = 0
				if indentRunes > 0 && indentRunes < width/2 {
					out.WriteString(indent)
					col = indentRunes
				}
				for col+wlen > width {
					avail := width - col
					if avail <= 0 {
						avail = width
					}
					r := []rune(word)
					out.WriteString(string(r[:avail]))
					out.WriteByte('\n')
					if indentRunes > 0 && indentRunes < width/2 {
						out.WriteString(indent)
						col = indentRunes
					} else {
						col = 0
					}
					word = string(r[avail:])
					wlen = len([]rune(word))
				}
				out.WriteString(word)
				col += wlen
			}
		}
	}
	return out.String()
}

func parseFenceMarker(line string) (byte, int, bool) {
	spaces := 0
	for spaces < len(line) && line[spaces] == ' ' {
		spaces++
	}
	if spaces > 3 || spaces >= len(line) {
		return 0, 0, false
	}
	ch := line[spaces]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for spaces+n < len(line) && line[spaces+n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(line string, ch byte) bool {
	s := strings.TrimSpace(line)
	for i := 0; i < len(s); i++ {
		if s[i] != ch {
			return false
		}
	}
	return len(s) >= 3
}

func splitLeadingIndent(line string) (indent, rest string) {
	i := 0
	for i < len(line) && (line[i] == ' ' || line[i] == '\t') {
		i++
	}
	return line[:i], line[i:]
}

func isMarkdownListItem(s string) bool {
	if strings.HasPrefix(s, "- ") || strings.HasPrefix(s, "* ") || strings.HasPrefix(s, "+ ") {
		return true
	}
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	return i > 0 && i+1 < len(s) && (s[i] == '.' || s[i] == ')') && s[i+1] == ' '
}

// printWrapped writes s to w, word-wrapped to the terminal width when w is
// a terminal, followed by a newline.
func printWrapped(w io.Writer, s string) {
	width := termWidth(w)
	if width > 8 {
		s = wrapText(s, width-1)
	}
	io.WriteString(w, s)
	io.WriteString(w, "\n")
}
