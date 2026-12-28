package proto

import (
	"encoding/json"
	"testing"
)

func TestOKResponseAndErrorResponse(t *testing.T) {
	ok := OKResponse(json.RawMessage(`1`), NewSessionResult{SessionID: "sess-1"})
	if ok.JSONRPC != "2.0" || string(ok.ID) != "1" || ok.Error != nil {
		t.Fatalf("unexpected OKResponse: %+v", ok)
	}
	var res NewSessionResult
	if err := json.Unmarshal(ok.Result, &res); err != nil || res.SessionID != "sess-1" {
		t.Fatalf("decoded result = %+v, err=%v", res, err)
	}

	er := ErrorResponse(nil, CodeInvalidParams, "bad params")
	if er.JSONRPC != "2.0" || string(er.ID) != "null" || er.Error == nil {
		t.Fatalf("unexpected ErrorResponse: %+v", er)
	}
	if er.Error.Code != CodeInvalidParams || er.Error.Message != "bad params" {
		t.Fatalf("unexpected RPCError: %+v", er.Error)
	}
}

func TestIDKey(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{``, ""},
		{`null`, ""},
		{` 42 `, "42"},
		{`"req-1"`, "req-1"},
		{`"a\"b"`, `a"b`},
	}
	for _, tc := range cases {
		if got := IDKey(json.RawMessage(tc.raw)); got != tc.want {
			t.Errorf("IDKey(%s) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}
