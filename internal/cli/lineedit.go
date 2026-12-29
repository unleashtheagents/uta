package cli

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"golang.org/x/term"
)

// errInterrupted is returned by ReadLine when the user presses Ctrl-C at
// the prompt: the shell clears the line and re-prompts instead of dying.
var errInterrupted = errors.New("interrupted")

// LineCompleter inspects the current buffer and rune cursor position and
// returns candidate replacements for the token ending at cursor, along with
// the rune start offset of that token.
type LineCompleter func(buf []rune, cur int) (tokStart int, candidates []string)

// lineReader is the shell's input seam. The interactive implementation is
// a raw-mode line editor with history, tab completion, and bracketed paste;
// the fallback wraps a bufio.Scanner so pipes, scripts, and tests keep
// byte-identical behavior.
type lineReader interface {
	// ReadLine displays prompt and returns one line without the trailing
	// newline. io.EOF ends the shell; errInterrupted re-prompts.
	ReadLine(prompt string) (string, error)
	// Remember records an executed line into history (interactive only).
	Remember(line string)
	// Close flushes history to disk (interactive only).
	Close()
}

// newLineReader picks the right implementation: the editor when stdin is a
// real terminal, the scanner otherwise. historyPath may be empty (no
// persistence).
func newLineReader(in io.Reader, out io.Writer, historyPath string) lineReader {
	if f, ok := in.(*os.File); ok && isatty.IsTerminal(f.Fd()) {
		if fOut, ok := out.(*os.File); ok && isatty.IsTerminal(fOut.Fd()) {
			return newTermLineReader(f, fOut, historyPath)
		}
	}
	return &scannerLineReader{out: out, sc: newShellScanner(in)}
}

func newShellScanner(in io.Reader) *bufio.Scanner {
	sc := bufio.NewScanner(in)
	sc.Buffer(make([]byte, 0, 64*1024), 1<<20)
	return sc
}

type scannerLineReader struct {
	out io.Writer
	sc  *bufio.Scanner
}

func (s *scannerLineReader) ReadLine(prompt string) (string, error) {
	fmt.Fprint(s.out, prompt)
	if !s.sc.Scan() {
		fmt.Fprintln(s.out)
		if err := s.sc.Err(); err != nil {
			return "", err
		}
		return "", io.EOF
	}
	return s.sc.Text(), nil
}

func (s *scannerLineReader) Remember(string) {}
func (s *scannerLineReader) Close()          {}

// termLineReader is the interactive path: per ReadLine it puts the
// terminal into raw mode, enables bracketed paste, runs the editor, and
// restores cooked mode before returning — so everything the turn prints
// afterwards behaves normally.
type termLineReader struct {
	in          *os.File
	out         *os.File
	history     []string
	historyPath string
	completer   LineCompleter
}

// maxHistory bounds both the in-memory ring and the persisted file.
const maxHistory = 1000

func newTermLineReader(in, out *os.File, historyPath string) *termLineReader {
	r := &termLineReader{in: in, out: out, historyPath: historyPath}
	if historyPath != "" {
		if data, err := os.ReadFile(historyPath); err == nil {
			for _, ln := range strings.Split(string(data), "\n") {
				if ln = strings.TrimRight(ln, "\r"); ln != "" {
					r.history = append(r.history, ln)
				}
			}
			if len(r.history) > maxHistory {
				r.history = r.history[len(r.history)-maxHistory:]
			}
		}
	}
	return r
}

func (r *termLineReader) ReadLine(prompt string) (string, error) {
	old, err := term.MakeRaw(int(r.in.Fd()))
	if err != nil {
		// Terminal refused raw mode — degrade to plain reads.
		fmt.Fprint(r.out, prompt)
		sc := newShellScanner(r.in)
		if !sc.Scan() {
			return "", io.EOF
		}
		return sc.Text(), nil
	}
	// Enable xterm bracketed paste so multi-line code/stack-trace pastes
	// arrive inside ESC[200~ ... ESC[201~ instead of submitting mid-paste.
	fmt.Fprint(r.out, "\x1b[?2004h")
	defer func() {
		fmt.Fprint(r.out, "\x1b[?2004l")
		_ = term.Restore(int(r.in.Fd()), old)
	}()
	width := 0
	if cols, _, werr := term.GetSize(int(r.out.Fd())); werr == nil && cols > 0 {
		width = cols
	}
	return editLineFull(r.in, r.out, prompt, r.history, width, r.completer)
}

func (r *termLineReader) Remember(line string) {
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	// Collapse multi-line pasted entries to single-line history records so
	// the line-oriented shell_history file stays cleanly reloadable.
	line = strings.ReplaceAll(line, "\n", " ")
	if n := len(r.history); n > 0 && r.history[n-1] == line {
		return // collapse consecutive duplicates
	}
	r.history = append(r.history, line)
	if len(r.history) > maxHistory {
		r.history = r.history[len(r.history)-maxHistory:]
	}
}

func (r *termLineReader) Close() {
	if r.historyPath == "" || len(r.history) == 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(r.historyPath), 0o755); err != nil {
		return
	}
	_ = os.WriteFile(r.historyPath, []byte(strings.Join(r.history, "\n")+"\n"), 0o600)
}

// editLine is the pure editor: it reads key bytes from r, renders onto w
// (which must be in raw mode when w is a real terminal), and returns the
// finished line. It is deliberately io-only — tests drive it with byte
// slices and assert results without a TTY.
func editLine(r io.Reader, w io.Writer, prompt string, history []string) (string, error) {
	return editLineFull(r, w, prompt, history, 0, nil)
}

// editLineWidth is editLine with a known terminal width, so a line longer
// than the terminal is redrawn in place across its wrapped rows instead of
// leaving one stale row per keystroke behind. width <= 0 disables wrap
// handling (tests, unknown terminals).
func editLineWidth(r io.Reader, w io.Writer, prompt string, history []string, width int) (string, error) {
	return editLineFull(r, w, prompt, history, width, nil)
}

// displayRunes renders internal pasted newlines as '↵' (1 column) so row-wrap
// math stays exact while buf preserves real '\n' characters for the caller.
func displayRunes(buf []rune) string {
	var sb strings.Builder
	sb.Grow(len(buf))
	for _, r := range buf {
		if r == '\n' {
			sb.WriteRune('↵')
		} else {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

func editLineFull(r io.Reader, w io.Writer, prompt string, history []string, width int, completer LineCompleter) (string, error) {
	br := bufio.NewReader(r)
	var buf []rune
	cur := 0
	histIdx := len(history) // one past the end = "the line being typed"
	var pending []rune      // the in-progress line, saved while browsing history
	promptLen := len([]rune(prompt))
	curRow := 0 // row (within the wrapped line) the cursor was left on by the last redraw

	redraw := func() {
		shown := displayRunes(buf)
		if width <= 0 {
			fmt.Fprintf(w, "\r%s%s\x1b[K", prompt, shown)
			if back := len(buf) - cur; back > 0 {
				fmt.Fprintf(w, "\x1b[%dD", back)
			}
			return
		}
		if curRow > 0 {
			fmt.Fprintf(w, "\x1b[%dA", curRow)
		}
		fmt.Fprintf(w, "\r\x1b[J%s%s", prompt, shown)
		end := promptLen + len(buf)
		endRow := end / width
		if end > 0 && end%width == 0 {
			fmt.Fprint(w, "\r\n")
		}
		pos := promptLen + cur
		targetRow, targetCol := pos/width, pos%width
		if up := endRow - targetRow; up > 0 {
			fmt.Fprintf(w, "\x1b[%dA", up)
		}
		fmt.Fprint(w, "\r")
		if targetCol > 0 {
			fmt.Fprintf(w, "\x1b[%dC", targetCol)
		}
		curRow = targetRow
	}
	finishLine := func() {
		if width <= 0 {
			return
		}
		endRow := (promptLen + len(buf)) / width
		if down := endRow - curRow; down > 0 {
			fmt.Fprintf(w, "\x1b[%dB", down)
		}
		curRow = 0
	}
	setLine := func(s string) {
		buf = []rune(s)
		cur = len(buf)
		redraw()
	}

	redraw()
	for {
		c, err := br.ReadByte()
		if err != nil {
			fmt.Fprint(w, "\r\n")
			if len(buf) > 0 {
				return string(buf), nil
			}
			return "", io.EOF
		}
		switch c {
		case '\r', '\n':
			finishLine()
			fmt.Fprint(w, "\r\n")
			return string(buf), nil
		case 0x09: // Tab completion
			if completer == nil {
				continue
			}
			tokStart, matches := completer(buf, cur)
			if len(matches) == 0 || tokStart < 0 || tokStart > cur {
				continue
			}
			if len(matches) == 1 {
				rep := matches[0]
				if !strings.HasSuffix(rep, "/") {
					rep += " "
				}
				repRunes := []rune(rep)
				tail := append([]rune{}, buf[cur:]...)
				buf = append(append(buf[:tokStart], repRunes...), tail...)
				cur = tokStart + len(repRunes)
				redraw()
				continue
			}
			lcp := longestCommonPrefix(matches)
			curTok := string(buf[tokStart:cur])
			if len([]rune(lcp)) > len([]rune(curTok)) {
				repRunes := []rune(lcp)
				tail := append([]rune{}, buf[cur:]...)
				buf = append(append(buf[:tokStart], repRunes...), tail...)
				cur = tokStart + len(repRunes)
				redraw()
				continue
			}
			finishLine()
			fmt.Fprintf(w, "\r\n  %s\r\n", strings.Join(matches, "  "))
			curRow = 0
			redraw()
		case 0x03: // Ctrl-C
			finishLine()
			fmt.Fprint(w, "^C\r\n")
			return "", errInterrupted
		case 0x04: // Ctrl-D
			if len(buf) == 0 {
				fmt.Fprint(w, "\r\n")
				return "", io.EOF
			}
			if cur < len(buf) { // delete-forward on non-empty line
				buf = append(buf[:cur], buf[cur+1:]...)
				redraw()
			}
		case 0x7f, 0x08: // Backspace
			if cur > 0 {
				buf = append(buf[:cur-1], buf[cur:]...)
				cur--
				redraw()
			}
		case 0x01: // Ctrl-A
			cur = 0
			redraw()
		case 0x05: // Ctrl-E
			cur = len(buf)
			redraw()
		case 0x02: // Ctrl-B
			if cur > 0 {
				cur--
				redraw()
			}
		case 0x06: // Ctrl-F
			if cur < len(buf) {
				cur++
				redraw()
			}
		case 0x0b: // Ctrl-K — kill to end
			buf = buf[:cur]
			redraw()
		case 0x15: // Ctrl-U — kill to start
			buf = append([]rune{}, buf[cur:]...)
			cur = 0
			redraw()
		case 0x17: // Ctrl-W — delete word before cursor
			i := cur
			for i > 0 && buf[i-1] == ' ' {
				i--
			}
			for i > 0 && buf[i-1] != ' ' {
				i--
			}
			buf = append(buf[:i], buf[cur:]...)
			cur = i
			redraw()
		case 0x0c: // Ctrl-L — clear screen, keep line
			fmt.Fprint(w, "\x1b[H\x1b[2J")
			curRow = 0
			redraw()
		case 0x10: // Ctrl-P — history up
			if histIdx > 0 {
				if histIdx == len(history) {
					pending = append([]rune{}, buf...)
				}
				histIdx--
				setLine(history[histIdx])
			}
		case 0x0e: // Ctrl-N — history down
			if histIdx < len(history) {
				histIdx++
				if histIdx == len(history) {
					setLine(string(pending))
				} else {
					setLine(history[histIdx])
				}
			}
		case 0x1b: // ESC sequences
			b1, err := br.ReadByte()
			if err != nil {
				continue
			}
			if b1 != '[' && b1 != 'O' {
				continue // bare ESC or unknown — ignore
			}
			b2, err := br.ReadByte()
			if err != nil {
				continue
			}
			switch b2 {
			case 'A': // up
				if histIdx > 0 {
					if histIdx == len(history) {
						pending = append([]rune{}, buf...)
					}
					histIdx--
					setLine(history[histIdx])
				}
			case 'B': // down
				if histIdx < len(history) {
					histIdx++
					if histIdx == len(history) {
						setLine(string(pending))
					} else {
						setLine(history[histIdx])
					}
				}
			case 'C': // right
				if cur < len(buf) {
					cur++
					redraw()
				}
			case 'D': // left
				if cur > 0 {
					cur--
					redraw()
				}
			case 'H': // Home
				cur = 0
				redraw()
			case 'F': // End
				cur = len(buf)
				redraw()
			case '2': // vt-style 2~ (Insert) or 200~ (Bracketed Paste start)
				seq := []byte{'2'}
				for len(seq) < 8 {
					nb, rerr := br.ReadByte()
					if rerr != nil {
						break
					}
					seq = append(seq, nb)
					if nb == '~' {
						break
					}
				}
				if string(seq) == "200~" {
					pasted := readBracketedPaste(br)
					if len(pasted) > 0 {
						tail := append([]rune{}, buf[cur:]...)
						buf = append(append(buf[:cur], pasted...), tail...)
						cur += len(pasted)
						redraw()
					}
				}
			case '1', '4', '3', '7', '8': // vt-style: 1~ Home, 4~/8~ End, 3~ Delete, 7~ Home
				tilde, err := br.ReadByte()
				if err != nil || tilde != '~' {
					continue
				}
				switch b2 {
				case '1', '7':
					cur = 0
				case '4', '8':
					cur = len(buf)
				case '3':
					if cur < len(buf) {
						buf = append(buf[:cur], buf[cur+1:]...)
					}
				}
				redraw()
			}
		default:
			if c < 0x20 {
				continue // unhandled control byte
			}
			r0, size := decodeUTF8Head(c)
			bs := make([]byte, 1, size)
			bs[0] = c
			for len(bs) < size {
				nb, err := br.ReadByte()
				if err != nil {
					break
				}
				bs = append(bs, nb)
			}
			ru := r0
			if size > 1 {
				ru, _ = utf8.DecodeRune(bs)
			}
			if ru == utf8.RuneError && size > 1 {
				continue
			}
			buf = append(buf[:cur], append([]rune{ru}, buf[cur:]...)...)
			cur++
			redraw()
		}
	}
}

// readBracketedPaste drains bytes until ESC [ 2 0 1 ~ (or EOF), normalizing
// CRLF / CR line endings to '\n' without prematurely submitting the prompt.
func readBracketedPaste(br *bufio.Reader) []rune {
	const endMarker = "\x1b[201~"
	var raw []byte
	for {
		b, err := br.ReadByte()
		if err != nil {
			break
		}
		raw = append(raw, b)
		if len(raw) >= len(endMarker) && string(raw[len(raw)-len(endMarker):]) == endMarker {
			raw = raw[:len(raw)-len(endMarker)]
			break
		}
	}
	s := strings.ReplaceAll(string(raw), "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = strings.TrimRight(s, "\n")
	var out []rune
	for _, r := range s {
		if r == '\n' || r == '\t' || r >= 0x20 {
			if r == '\t' {
				out = append(out, ' ', ' ')
			} else {
				out = append(out, r)
			}
		}
	}
	return out
}

func longestCommonPrefix(items []string) string {
	if len(items) == 0 {
		return ""
	}
	prefix := []rune(items[0])
	for _, s := range items[1:] {
		rs := []rune(s)
		n := len(prefix)
		if len(rs) < n {
			n = len(rs)
		}
		i := 0
		for i < n && prefix[i] == rs[i] {
			i++
		}
		prefix = prefix[:i]
	}
	return string(prefix)
}

var shellSlashCommands = []string{
	"/agents", "/cd", "/clear", "/compact", "/cost", "/diff", "/direct",
	"/exit", "/fanout", "/grill", "/help", "/image", "/mission", "/mode", "/model",
	"/nebius", "/new", "/orchestrate", "/permissions", "/perms", "/plan",
	"/providers", "/quit", "/resume", "/rewind", "/rules", "/see",
	"/sessions", "/skills", "/status", "/steer", "/studio", "/tools",
	"/undo", "/use", "/worker",
}

// buildShellCompleter creates a LineCompleter for uta shell supporting:
//   - /command completion at start of line
//   - /worker <agent> and /mode <profile> argument completion
//   - @<agent> and @<workspace-file> completion anywhere on the line
func buildShellCompleter(workdirFn func() string, agentsFn func() []string, modesFn func() []string) LineCompleter {
	return func(buf []rune, cur int) (int, []string) {
		if cur < 0 || cur > len(buf) {
			return 0, nil
		}
		tokStart := cur
		for tokStart > 0 && buf[tokStart-1] != ' ' {
			tokStart--
		}
		token := string(buf[tokStart:cur])
		before := strings.TrimSpace(string(buf[:tokStart]))

		// 1. Leading slash command completion.
		if tokStart == 0 && strings.HasPrefix(token, "/") {
			var matches []string
			for _, cmd := range shellSlashCommands {
				if strings.HasPrefix(cmd, token) {
					matches = append(matches, cmd)
				}
			}
			return tokStart, matches
		}

		// 2. Argument completion for /worker and /mode.
		if before == "/worker" && agentsFn != nil {
			var matches []string
			for _, a := range agentsFn() {
				if strings.HasPrefix(a, token) {
					matches = append(matches, a)
				}
			}
			sort.Strings(matches)
			return tokStart, matches
		}
		if before == "/mode" && modesFn != nil {
			var matches []string
			for _, m := range append([]string{"none"}, modesFn()...) {
				if strings.HasPrefix(m, token) {
					matches = append(matches, m)
				}
			}
			sort.Strings(matches)
			return tokStart, matches
		}

		// 3. @agent and @filepath completion.
		if strings.HasPrefix(token, "@") {
			sub := token[1:]
			seen := map[string]bool{}
			var matches []string
			if tokStart == 0 && !strings.Contains(sub, "/") && agentsFn != nil {
				for _, a := range agentsFn() {
					if strings.HasPrefix(a, sub) {
						cand := "@" + a
						seen[cand] = true
						matches = append(matches, cand)
					}
				}
			}
			baseDir := ""
			if workdirFn != nil {
				baseDir = workdirFn()
			}
			if baseDir == "" {
				baseDir, _ = os.Getwd()
			}
			for _, fc := range completeWorkspacePath(baseDir, sub) {
				cand := "@" + fc
				if !seen[cand] {
					seen[cand] = true
					matches = append(matches, cand)
				}
			}
			sort.Strings(matches)
			return tokStart, matches
		}
		return tokStart, nil
	}
}

func completeWorkspacePath(baseDir, partial string) []string {
	dirPart := ""
	prefix := partial
	if idx := strings.LastIndex(partial, "/"); idx >= 0 {
		dirPart = partial[:idx+1]
		prefix = partial[idx+1:]
	}
	searchDir := filepath.Join(baseDir, filepath.FromSlash(dirPart))
	entries, err := os.ReadDir(searchDir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") && !strings.HasPrefix(prefix, ".") {
			continue
		}
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		cand := dirPart + name
		if e.IsDir() {
			cand += "/"
		}
		out = append(out, cand)
		if len(out) >= 32 {
			break
		}
	}
	return out
}

// decodeUTF8Head returns the rune for a single-byte encoding, or the total
// sequence length when b starts a multi-byte one.
func decodeUTF8Head(b byte) (rune, int) {
	switch {
	case b < 0x80:
		return rune(b), 1
	case b&0xE0 == 0xC0:
		return 0, 2
	case b&0xF0 == 0xE0:
		return 0, 3
	case b&0xF8 == 0xF0:
		return 0, 4
	default:
		return utf8.RuneError, 1
	}
}
