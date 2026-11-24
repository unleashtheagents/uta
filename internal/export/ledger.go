package export

import (
	"github.com/unleashtheagents/uta/internal/ledger"
)

// VerifyLedger checks the hash chain of every session in an export file,
// without a database. Events the export scrubbed are marked as such in the
// file; their content is not compared, their place in the chain is.
func VerifyLedger(exp *Export) []ledger.Report {
	bySession := map[string][]ledger.Event{}
	for _, ev := range exp.Events {
		bySession[ev.SessionID] = append(bySession[ev.SessionID], ledger.Event{
			EventData: ledger.EventData{
				SessionID: ev.SessionID,
				SubtaskID: ev.SubtaskID,
				Pos:       ev.Pos,
				Seq:       ev.Seq,
				TsNano:    ev.Ts.UnixNano(),
				Kind:      ev.Kind,
				Payload:   ev.Payload,
			},
			PrevHash: ev.PrevHash,
			Hash:     ev.Hash,
			// The mark only counts in a file that says it was redacted;
			// otherwise it could be added to cover an edit.
			Redacted: ev.Redacted && exp.Header.Redacted,
		})
	}
	reports := make([]ledger.Report, 0, len(exp.Sessions))
	for _, sess := range exp.Sessions {
		ls := ledger.Session{Seal: ledger.Seal{
			SessionID:     sess.ID,
			CreatedAtNano: sess.CreatedAt.UnixNano(),
		}}
		if sess.Ledger != nil {
			ls.Seal.PrincipalID = sess.Ledger.PrincipalID
			ls.Seal.PrincipalSource = sess.Ledger.PrincipalSource
			ls.Seal.Surface = sess.Ledger.Surface
			ls.Seal.Base = sess.Ledger.Base
			ls.Head = sess.Ledger.Head
			ls.Count = sess.Ledger.Count
		}
		reports = append(reports, ledger.Verify(ls, bySession[sess.ID], ledger.Options{}))
	}
	return reports
}
