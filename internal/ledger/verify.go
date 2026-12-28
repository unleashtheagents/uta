package ledger

import (
	"fmt"
	"sort"
)

// Event is one stored event as the verifier sees it.
type Event struct {
	EventData
	// PrevHash and Hash are what was stored with the event. Both are empty
	// for an event recorded before the ledger existed.
	PrevHash string
	Hash     string
	// Redacted marks an event whose payload was scrubbed when it was
	// exported. Its content cannot be checked; its place in the chain can.
	Redacted bool
}

// Session is the stored state of one session's chain.
type Session struct {
	Seal Seal
	// Head is the hash of the last chained event (the genesis hash while
	// there is none), and Count the number of chained events.
	Head  string
	Count int64
}

// Options adjusts a verification.
type Options struct {
	// ContentUnknown says the payloads may have been scrubbed without a
	// per-event mark (a session imported from a redacted export). A content
	// mismatch is then counted, not reported as a problem.
	ContentUnknown bool
	// ExpectHead, when set, is a head hash recorded somewhere else. The
	// chain must end in exactly this hash.
	ExpectHead string
	// AllowRedacted permits a session with unchecked/redacted events to pass
	// an ExpectHead check. Without it, ExpectHead requires full content
	// attestation so setting ledger_origin='import-redacted' or redacted=true
	// cannot launder forged payloads past an externally pinned head.
	AllowRedacted bool
}

// Status is the outcome of a verification.
type Status string

const (
	// StatusVerified: every chained event is intact and in place.
	StatusVerified Status = "verified"
	// StatusUnchained: the session was recorded before the ledger existed.
	// Nothing can be said about it.
	StatusUnchained Status = "unchained"
	// StatusBroken: at least one problem was found.
	StatusBroken Status = "broken"
)

// Problem codes.
const (
	ProblemContent   = "content"   // an event's content does not match its hash
	ProblemLink      = "link"      // an event does not follow the one before it
	ProblemMissing   = "missing"   // positions are absent from the chain
	ProblemDuplicate = "duplicate" // two events claim the same position
	ProblemSeal      = "seal"      // the chain does not start from this session's seal
	ProblemHead      = "head"      // the chain does not end where the session says
	ProblemUnhashed  = "unhashed"  // events without a hash that the seal does not account for
	ProblemExpect    = "expect"    // the head differs from the one given with --expect
)

// Problem is one finding.
type Problem struct {
	Code string `json:"code"`
	// Pos and Seq locate the event the problem was found at; zero when the
	// problem is about the session as a whole.
	Pos    int64  `json:"pos,omitempty"`
	Seq    int64  `json:"seq,omitempty"`
	Kind   string `json:"kind,omitempty"`
	Detail string `json:"detail"`
}

// Report is the result of verifying one session.
type Report struct {
	SessionID string `json:"session_id"`
	Status    Status `json:"status"`
	// Events is every event seen; Chained those with a hash; Unchained those
	// recorded before the ledger existed.
	Events    int `json:"events"`
	Chained   int `json:"chained"`
	Unchained int `json:"unchained"`
	// Unchecked counts chained events whose content could not be compared
	// with its hash because the payload was redacted.
	Unchecked int `json:"unchecked"`
	// Head is the hash the chain ends in.
	Head     string    `json:"head"`
	Problems []Problem `json:"problems,omitempty"`
}

// Verify checks one session's events against its chain.
func Verify(sess Session, events []Event, opts Options) Report {
	rep := Report{SessionID: sess.Seal.SessionID, Events: len(events)}
	add := func(p Problem) { rep.Problems = append(rep.Problems, p) }

	var chained []Event
	for _, e := range events {
		if e.Hash == "" {
			rep.Unchained++
			continue
		}
		chained = append(chained, e)
	}
	rep.Chained = len(chained)
	sort.SliceStable(chained, func(i, j int) bool { return chained[i].Pos < chained[j].Pos })

	genesis := Genesis(sess.Seal)
	rep.Head = genesis

	// A session that never joined the ledger: no head, no chained events.
	if sess.Head == "" && sess.Count == 0 && len(chained) == 0 {
		rep.Head = ""
		rep.Status = StatusUnchained
		if opts.ExpectHead != "" {
			add(Problem{Code: ProblemExpect, Detail: "a head hash was expected, but this session is not chained"})
			rep.Status = StatusBroken
		}
		return rep
	}

	if int64(rep.Unchained) != sess.Seal.Base {
		switch {
		case int64(rep.Unchained) > sess.Seal.Base:
			add(Problem{Code: ProblemUnhashed, Detail: fmt.Sprintf(
				"%d event(s) carry no hash but the session accounts for %d: events were added outside the chain",
				rep.Unchained, sess.Seal.Base)})
		default:
			add(Problem{Code: ProblemUnhashed, Detail: fmt.Sprintf(
				"the session accounts for %d event(s) from before the chain, %d are present: events were removed",
				sess.Seal.Base, rep.Unchained)})
		}
	}

	// lastPos and lastHashes describe the position reached so far. More than
	// one hash is possible only when two events claim the same position; the
	// event after them is then accepted if it follows either one, so a single
	// inserted event is reported once and not again at every later event.
	var lastPos int64
	var lastHashes []string
	follows := func(prevHash string) bool {
		for _, h := range lastHashes {
			if h == prevHash {
				return true
			}
		}
		return false
	}
	for i := range chained {
		e := &chained[i]
		want := EventHash(e.PrevHash, e.EventData)
		if want != e.Hash {
			switch {
			case e.Redacted || opts.ContentUnknown:
				rep.Unchecked++
			default:
				add(Problem{Code: ProblemContent, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
					Detail: "the event's content does not match its hash: it was changed after it was recorded"})
			}
		}
		switch {
		case e.Pos <= 0:
			add(Problem{Code: ProblemLink, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
				Detail: fmt.Sprintf("event claims invalid chain position %d (positions must start at 1)", e.Pos)})
			continue
		case lastPos == 0:
			switch {
			case e.Pos > 1:
				add(Problem{Code: ProblemMissing, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
					Detail: fmt.Sprintf("the first %d event(s) of the chain are missing", e.Pos-1)})
			case e.PrevHash != genesis:
				add(Problem{Code: ProblemSeal, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
					Detail: "the first event is not chained to this session's seal: the recorded principal, surface or start time was changed, or the event belongs to another session"})
			}
		case e.Pos == lastPos:
			add(Problem{Code: ProblemDuplicate, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
				Detail: fmt.Sprintf("two events claim position %d: one of them was inserted", e.Pos)})
			lastHashes = append(lastHashes, e.Hash)
			continue
		case e.Pos != lastPos+1:
			add(Problem{Code: ProblemMissing, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
				Detail: fmt.Sprintf("%d event(s) are missing between positions %d and %d", e.Pos-lastPos-1, lastPos, e.Pos)})
		case !follows(e.PrevHash):
			add(Problem{Code: ProblemLink, Pos: e.Pos, Seq: e.Seq, Kind: e.Kind,
				Detail: "the event does not follow the one before it: an event was replaced or the order was changed"})
		}
		lastPos = e.Pos
		lastHashes = append(lastHashes[:0], e.Hash)
	}

	last := lastPos
	if len(lastHashes) > 0 {
		rep.Head = lastHashes[0]
		for _, h := range lastHashes {
			if h == sess.Head {
				rep.Head = h
			}
		}
	}
	switch {
	case sess.Count > last:
		add(Problem{Code: ProblemHead, Detail: fmt.Sprintf(
			"the session records %d chained event(s), the last one present is at position %d: %d event(s) are missing from the end",
			sess.Count, last, sess.Count-last)})
	case sess.Count < last:
		add(Problem{Code: ProblemHead, Detail: fmt.Sprintf(
			"the session records %d chained event(s) but %d are present", sess.Count, last)})
	case sess.Head != rep.Head:
		add(Problem{Code: ProblemHead, Detail: "the chain does not end in the head hash stored with the session"})
	}
	if opts.ExpectHead != "" && opts.ExpectHead != rep.Head {
		add(Problem{Code: ProblemExpect, Detail: fmt.Sprintf(
			"the chain ends in %s, not in the expected %s", short(rep.Head), short(opts.ExpectHead))})
	}
	if opts.ExpectHead != "" && rep.Unchecked > 0 && !opts.AllowRedacted {
		add(Problem{Code: ProblemContent, Detail: fmt.Sprintf(
			"%d chained event(s) have unchecked/redacted content and cannot be attested against --expect", rep.Unchecked)})
	}

	rep.Status = StatusVerified
	if len(rep.Problems) > 0 {
		rep.Status = StatusBroken
	}
	return rep
}

func short(h string) string {
	if len(h) > 12 {
		return h[:12]
	}
	return h
}
