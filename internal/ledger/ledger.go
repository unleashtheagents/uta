// Package ledger makes a session's trajectory tamper-evident. Every event
// carries the SHA-256 hash of the event before it, and the first event is
// chained to a seal over the session's identity: who started it, from which
// surface, and when. Editing, removing, inserting or reordering an event
// breaks the chain at a position Verify can name.
//
// The package is pure: it knows nothing about SQLite or files. The store
// calls it when it writes an event, and the CLI hands it rows to check.
//
// What a hash chain does not do: it does not stop someone who can write to
// the database from recomputing every hash. It turns "silently edited" into
// "edited, unless the whole chain was rebuilt", and a head hash kept
// somewhere else (a telemetry backend, a ticket, a commit) closes that gap.
package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"io"
)

// Version names the hash construction. It is mixed into every hash, so a
// future construction can never be confused with this one.
const Version = "uta-ledger-v1"

// Seal is what a session's chain starts from.
type Seal struct {
	SessionID     string
	CreatedAtNano int64
	// PrincipalID is who started the session, as declared (see
	// internal/principal); PrincipalSource says where that came from.
	PrincipalID     string
	PrincipalSource string
	// Surface is how the session was started: cli, shell, mcp, web, ci.
	Surface string
	// Base is the number of events the session already had when chaining
	// began. Zero for every session created by a ledger-aware uta; non-zero
	// only for a session that was recorded partly before the ledger existed.
	Base int64
}

// EventData is the part of an event the chain protects.
type EventData struct {
	SessionID string
	SubtaskID string
	// Pos is the event's position in the chain, starting at 1.
	Pos     int64
	Seq     int64
	TsNano  int64
	Kind    string
	Payload []byte
}

// Genesis returns the hash the first event of a session is chained to.
func Genesis(s Seal) string {
	h := newHasher("genesis")
	h.str(s.SessionID)
	h.num(s.CreatedAtNano)
	h.str(s.PrincipalID)
	h.str(s.PrincipalSource)
	h.str(s.Surface)
	h.num(s.Base)
	return h.sum()
}

// EventHash returns the hash of one event given the hash before it.
func EventHash(prev string, e EventData) string {
	h := newHasher("event")
	h.str(prev)
	h.str(e.SessionID)
	h.str(e.SubtaskID)
	h.num(e.Pos)
	h.num(e.Seq)
	h.num(e.TsNano)
	h.str(e.Kind)
	h.bytes(CanonicalJSON(e.Payload))
	return h.sum()
}

// CanonicalJSON returns a form of a JSON document that does not depend on
// whitespace, key order or the choice of string escapes, so a payload hashes
// the same before and after a round trip through an export file. Number
// literals are kept exactly as written. Input that is not one JSON value is
// returned with a marker in front, so it can never collide with a document.
func CanonicalJSON(raw []byte) []byte {
	if len(bytes.TrimSpace(raw)) == 0 {
		return []byte("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return append([]byte("raw:"), raw...)
	}
	// Anything after the first value means this is not one document.
	if _, err := dec.Token(); err != io.EOF {
		return append([]byte("raw:"), raw...)
	}
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return append([]byte("raw:"), raw...)
	}
	return bytes.TrimRight(out.Bytes(), "\n")
}

// hasher writes length-prefixed fields, so no two different field lists can
// produce the same byte stream.
type hasher struct {
	buf bytes.Buffer
}

func newHasher(domain string) *hasher {
	h := &hasher{}
	h.str(Version + "/" + domain)
	return h
}

func (h *hasher) bytes(b []byte) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(len(b)))
	h.buf.Write(n[:])
	h.buf.Write(b)
}

func (h *hasher) str(s string) { h.bytes([]byte(s)) }

func (h *hasher) num(v int64) {
	var n [8]byte
	binary.BigEndian.PutUint64(n[:], uint64(v))
	h.buf.Write(n[:])
}

func (h *hasher) sum() string {
	sum := sha256.Sum256(h.buf.Bytes())
	return hex.EncodeToString(sum[:])
}
