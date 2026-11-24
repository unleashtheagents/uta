package verifyguard

import (
	"fmt"
	"regexp"
	"strings"
)

// compileGlob turns a path pattern into a regular expression over
// slash-separated paths relative to the project root.
//
//   - any run of characters within one path segment
//     ?        one character within a segment
//     **       any run of characters, across segments
//     **/      zero or more leading directories
//     {a,b}    either alternative (not nested)
//
// A pattern with no slash still only matches at the root; write **/name to
// match in every directory.
func compileGlob(pattern string) (*regexp.Regexp, error) {
	if strings.TrimSpace(pattern) == "" {
		return nil, fmt.Errorf("empty pattern")
	}
	var b strings.Builder
	b.WriteString("^")
	inBraces := false
	for i := 0; i < len(pattern); i++ {
		c := pattern[i]
		switch c {
		case '*':
			if i+1 < len(pattern) && pattern[i+1] == '*' {
				i++
				if i+1 < len(pattern) && pattern[i+1] == '/' {
					i++
					b.WriteString("(?:.*/)?")
				} else {
					b.WriteString(".*")
				}
			} else {
				b.WriteString("[^/]*")
			}
		case '?':
			b.WriteString("[^/]")
		case '{':
			if inBraces {
				return nil, fmt.Errorf("pattern %q: nested braces are not supported", pattern)
			}
			inBraces = true
			b.WriteString("(?:")
		case '}':
			if !inBraces {
				return nil, fmt.Errorf("pattern %q: } without {", pattern)
			}
			inBraces = false
			b.WriteString(")")
		case ',':
			if inBraces {
				b.WriteString("|")
			} else {
				b.WriteString(",")
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	if inBraces {
		return nil, fmt.Errorf("pattern %q: { without }", pattern)
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}
