package privacy

import (
	"strings"
	"sync"
)

// coreMaxPlaceholderLen caps the maximum byte length held back by StreamRestorer
// while waiting for an incomplete __UTA_<SALT>_<CATEGORY>_<N>__ token to close.
const coreMaxPlaceholderLen = 64

// StreamRestorer restores salted session placeholders incrementally across
// arbitrary SSE/streaming text delta boundaries.
//
// Complete placeholders are restored and emitted immediately. Only a trailing
// suffix that could legitimately be a prefix of "__UTA_<SALT>_..." (strictly
// bounded by coreMaxPlaceholderLen - 1 bytes) is held back until the next Push
// or Flush call, delivering zero-latency streaming for normal text.
type StreamRestorer struct {
	mu      sync.Mutex
	vault   *SessionVault
	pending string
	stats   RestoreStats
}

// NewStreamRestorer creates a streaming restorer backed by v.
// Passing a nil vault creates a zero-overhead pass-through restorer.
func NewStreamRestorer(v *SessionVault) *StreamRestorer {
	return &StreamRestorer{vault: v}
}

// Push feeds the next streamed text delta, restores any completed placeholders,
// holds back only a trailing prefix that may become a placeholder on subsequent
// deltas, and returns the text ready to emit immediately.
func (s *StreamRestorer) Push(delta string) string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.vault == nil {
		return delta
	}

	buf := s.pending + delta
	s.pending = ""
	if buf == "" {
		return ""
	}

	s.vault.mu.RLock()
	if s.vault.closed {
		s.vault.mu.RUnlock()
		return buf
	}
	prefix := s.vault.prefix
	tokenRE := s.vault.tokenRE

	var out strings.Builder
	out.Grow(len(buf))

	cursor := 0
	if strings.Contains(buf, prefix) {
		locs := tokenRE.FindAllStringIndex(buf, -1)
		for _, loc := range locs {
			start, end := loc[0], loc[1]
			out.WriteString(buf[cursor:start])
			tok := buf[start:end]
			if rawBytes, ok := s.vault.tokenToVal[tok]; ok {
				out.Write(rawBytes)
				s.stats.RestoredCount++
				cat := s.vault.tokenToCat[tok]
				if s.stats.CategoryCounts == nil {
					s.stats.CategoryCounts = make(map[string]int)
				}
				s.stats.CategoryCounts[cat]++
			} else {
				out.WriteString(tok)
				s.stats.UnknownTokens = append(s.stats.UnknownTokens, tok)
			}
			cursor = end
		}
	}
	s.vault.mu.RUnlock()

	// Inspect ONLY the remaining raw (unrestored) tail for a possible incomplete
	// placeholder prefix. Keeping this separated from already-restored values
	// ensures trailing underscores in restored values are never misclassified.
	tail := buf[cursor:]
	if tail == "" {
		return out.String()
	}

	searchStart := 0
	if len(tail) >= coreMaxPlaceholderLen {
		searchStart = len(tail) - (coreMaxPlaceholderLen - 1)
	}
	holdIdx := len(tail)
	for i := searchStart; i < len(tail); i++ {
		if tail[i] == '_' && coreIsPlaceholderPrefix(tail[i:], prefix) {
			holdIdx = i
			break
		}
	}

	out.WriteString(tail[:holdIdx])
	s.pending = tail[holdIdx:]
	return out.String()
}

// Flush restores and emits any remaining held-back bytes at stream EOF ([DONE]).
func (s *StreamRestorer) Flush() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.pending == "" {
		return ""
	}
	rem := s.pending
	s.pending = ""

	if s.vault == nil {
		return rem
	}
	restored, st := s.vault.Restore(rem)
	s.stats.coreMerge(st)
	return restored
}

// Stats returns a snapshot of cumulative placeholder restoration counts observed
// across Push and Flush calls on this stream.
func (s *StreamRestorer) Stats() RestoreStats {
	s.mu.Lock()
	defer s.mu.Unlock()

	cp := RestoreStats{
		RestoredCount: s.stats.RestoredCount,
		FallbackPlain: s.stats.FallbackPlain,
	}
	if len(s.stats.UnknownTokens) > 0 {
		cp.UnknownTokens = append([]string(nil), s.stats.UnknownTokens...)
	}
	if len(s.stats.CategoryCounts) > 0 {
		cp.CategoryCounts = make(map[string]int, len(s.stats.CategoryCounts))
		for k, n := range s.stats.CategoryCounts {
			cp.CategoryCounts[k] = n
		}
	}
	return cp
}

// coreIsPlaceholderPrefix reports whether candidate (which must have length in
// [1, coreMaxPlaceholderLen-1]) can be extended by future bytes into a valid
// session placeholder of the form __UTA_<SALT>_<CATEGORY>_<N>__.
func coreIsPlaceholderPrefix(candidate, fullPrefix string) bool {
	if len(candidate) == 0 || len(candidate) >= coreMaxPlaceholderLen {
		return false
	}
	if len(candidate) <= len(fullPrefix) {
		return candidate == fullPrefix[:len(candidate)]
	}
	if !strings.HasPrefix(candidate, fullPrefix) {
		return false
	}
	rest := candidate[len(fullPrefix):]
	// Category cannot begin with '_' and cannot contain "__" before closing.
	if rest[0] == '_' || strings.Contains(rest, "__") {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if !((c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}
