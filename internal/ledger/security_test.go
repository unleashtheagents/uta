package ledger

import "testing"

func TestVerify_RejectsZeroPosInjection(t *testing.T) {
	sess, events := chain(3)
	rogue := Event{
		EventData: EventData{
			SessionID: sess.Seal.SessionID,
			Pos:       0,
			Seq:       0,
			TsNano:    1,
			Kind:      "rogue_injected",
			Payload:   []byte(`{"evil":true}`),
		},
		PrevHash: Genesis(sess.Seal),
	}
	rogue.Hash = EventHash(rogue.PrevHash, rogue.EventData)
	tampered := append([]Event{rogue}, events...)

	rep := Verify(sess, tampered, Options{ExpectHead: sess.Head})
	if rep.Status != StatusBroken {
		t.Fatalf("Pos=0 injected event must fail verification, got %+v", rep)
	}
}

func TestVerify_ExpectHeadRefusesRedactedContentBypass(t *testing.T) {
	sess, events := chain(4)
	anchored := sess.Head

	// Attacker rewrites event payload while leaving chain hashes intact and
	// flips ledger_origin='import-redacted' (ContentUnknown) or Redacted=true.
	events[1].Payload = []byte(`{"line":"forged payload"}`)
	events[1].Redacted = true

	rep := Verify(sess, events, Options{ExpectHead: anchored})
	if rep.Status != StatusBroken {
		t.Fatalf("ExpectHead must reject unchecked redacted events by default, got %+v", rep)
	}
	repOrigin := Verify(sess, events, Options{ExpectHead: anchored, ContentUnknown: true})
	if repOrigin.Status != StatusBroken {
		t.Fatalf("ExpectHead must reject ContentUnknown unchecked events by default, got %+v", repOrigin)
	}
	// Explicit opt-in still allows verifying chain structure of a redacted export.
	repAllowed := Verify(sess, events, Options{ExpectHead: anchored, AllowRedacted: true})
	if repAllowed.Status != StatusVerified || repAllowed.Unchecked != 1 {
		t.Fatalf("AllowRedacted=true should permit redacted attestation, got %+v", repAllowed)
	}
}
