package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/unleashtheagents/uta/internal/ledger"
	"github.com/unleashtheagents/uta/internal/otel"
	"github.com/unleashtheagents/uta/internal/store"
)

// runLedger runs `uta ledger <args>`. The exit code is 0 unless the command
// returned exitWith(n).
func runLedger(t *testing.T, args ...string) (out string, code int, err error) {
	t.Helper()
	cmd := newLedgerCmd()
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs(args)
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	err = cmd.ExecuteContext(context.Background())
	var ee *exitError
	if errors.As(err, &ee) {
		return buf.String(), ee.code, nil
	}
	return buf.String(), 0, err
}

// recordSession writes a session of n events through the app, the way a run
// does, and returns nothing: tests look the session up by id.
func recordSession(t *testing.T, id string, n int, created time.Time) {
	t.Helper()
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatalf("newApp: %v", err)
	}
	defer app.Close()
	if err := app.Store.CreateSession(store.Session{ID: id, Goal: "g " + id, Worker: "w", Status: "done", CreatedAt: created}); err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	for i := 1; i <= n; i++ {
		if err := app.Store.InsertEvent(id, "", int64(i), created.Add(time.Duration(i)*time.Millisecond), "subtask_stdout",
			json.RawMessage(fmt.Sprintf(`{"line":"step %d"}`, i))); err != nil {
			t.Fatalf("InsertEvent: %v", err)
		}
	}
}

// tamper runs SQL against the test database, as someone with file access
// could.
func tamper(t *testing.T, home, query string, args ...any) {
	t.Helper()
	st, err := store.Open(filepath.Join(home, "uta.db"))
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer st.Close()
	res, err := st.DB.Exec(query, args...)
	if err != nil {
		t.Fatalf("tamper: %v", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		t.Fatalf("tamper statement changed nothing: %s", query)
	}
}

func ledgerHome(t *testing.T) string {
	t.Helper()
	home := setupExportEnv(t)
	t.Setenv("UTA_PRINCIPAL", "tester@example.com")
	t.Setenv("CI", "")
	return home
}

func TestLedgerVerify_IntactSession(t *testing.T) {
	ledgerHome(t)
	recordSession(t, "aaaa1111", 3, time.Unix(1_700_000_000, 0))

	out, code, err := runLedger(t, "verify", "latest")
	if err != nil || code != 0 {
		t.Fatalf("verify: code=%d err=%v\n%s", code, err, out)
	}
	if !strings.Contains(out, "aaaa1111  verified   3 event(s), head ") {
		t.Errorf("output:\n%s", out)
	}

	out, _, err = runLedger(t, "head", "aaaa")
	if err != nil {
		t.Fatalf("head: %v", err)
	}
	for _, want := range []string{"session    aaaa1111", "events     3", "principal  tester@example.com (declared by env)", "surface    cli"} {
		if !strings.Contains(out, want) {
			t.Errorf("head output lacks %q:\n%s", want, out)
		}
	}
}

func TestLedgerVerify_ReportsWhereTheChainBreaks(t *testing.T) {
	home := ledgerHome(t)
	recordSession(t, "bbbb2222", 5, time.Unix(1_700_000_000, 0))
	tamper(t, home, `UPDATE trajectory_events SET payload_json = '{"line":"nothing happened here"}' WHERE session_id = 'bbbb2222' AND seq = 2`)
	tamper(t, home, `DELETE FROM trajectory_events WHERE session_id = 'bbbb2222' AND seq = 4`)

	out, code, err := runLedger(t, "verify", "bbbb2222")
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if code != 1 {
		t.Errorf("exit code = %d, want 1\n%s", code, out)
	}
	for _, want := range []string{
		"bbbb2222  BROKEN     2 problem(s)",
		"event 2 (seq 2, subtask_stdout): the event's content does not match its hash",
		"event 5 (seq 5, subtask_stdout): 1 event(s) are missing between positions 3 and 5",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

func TestLedgerVerify_All(t *testing.T) {
	home := ledgerHome(t)
	recordSession(t, "good0001", 2, time.Unix(1_700_000_001, 0))
	recordSession(t, "bad00002", 2, time.Unix(1_700_000_002, 0))
	tamper(t, home, `UPDATE sessions SET principal_id = 'intruder@example.com' WHERE id = 'bad00002'`)
	// A session written by a uta from before the ledger.
	tamper(t, home, `INSERT INTO sessions (id, goal, worker, status, created_at) VALUES ('old00003', 'g', 'w', 'done', 1700000003000000000)`)
	tamper(t, home, `INSERT INTO trajectory_events (session_id, seq, ts, kind, payload_json) VALUES ('old00003', 1, 1, 'run_started', '{}')`)

	out, code, err := runLedger(t, "verify", "--all")
	if err != nil {
		t.Fatalf("verify --all: %v", err)
	}
	if code != 1 {
		t.Errorf("exit code = %d, want 1", code)
	}
	for _, want := range []string{
		"good0001  verified",
		"bad00002  BROKEN",
		"the first event is not chained to this session's seal",
		"old00003  unchained  1 event(s) recorded before the ledger existed",
		"3 session(s): 1 verified, 1 unchained, 1 broken",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}

	out, _, err = runLedger(t, "head", "old00003")
	if err != nil || !strings.Contains(out, "recorded before the ledger existed") {
		t.Errorf("head of an unchained session: err=%v\n%s", err, out)
	}
}

func TestLedgerVerify_ExpectedHead(t *testing.T) {
	ledgerHome(t)
	recordSession(t, "cccc3333", 3, time.Unix(1_700_000_000, 0))
	out, _, err := runLedger(t, "head", "cccc3333", "--json")
	if err != nil {
		t.Fatalf("head --json: %v", err)
	}
	var head struct {
		Head      string `json:"head"`
		Events    int    `json:"events"`
		Principal string `json:"principal"`
	}
	if err := json.Unmarshal([]byte(out), &head); err != nil || len(head.Head) != 64 || head.Events != 3 || head.Principal != "tester@example.com" {
		t.Fatalf("head json: %v\n%s", err, out)
	}

	if out, code, err := runLedger(t, "verify", "cccc3333", "--expect", strings.ToUpper(head.Head)); err != nil || code != 0 {
		t.Fatalf("matching head: code=%d err=%v\n%s", code, err, out)
	}
	out, code, err := runLedger(t, "verify", "cccc3333", "--expect", strings.Repeat("0", 64))
	if err != nil || code != 1 || !strings.Contains(out, "not in the expected 000000000000") {
		t.Fatalf("wrong head: code=%d err=%v\n%s", code, err, out)
	}
}

func TestLedgerVerify_JSON(t *testing.T) {
	home := ledgerHome(t)
	recordSession(t, "dddd4444", 3, time.Unix(1_700_000_000, 0))
	tamper(t, home, `DELETE FROM trajectory_events WHERE session_id = 'dddd4444' AND seq = 3`)
	out, code, err := runLedger(t, "verify", "dddd4444", "--json")
	if err != nil || code != 1 {
		t.Fatalf("code=%d err=%v\n%s", code, err, out)
	}
	var reports []ledger.Report
	if err := json.Unmarshal([]byte(out), &reports); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, out)
	}
	if len(reports) != 1 || reports[0].Status != ledger.StatusBroken || reports[0].Problems[0].Code != ledger.ProblemHead {
		t.Fatalf("reports = %+v", reports)
	}
}

// exportdb -> ledger verify --file -> import on another machine -> ledger verify.
func TestLedgerVerify_ExportFileAndImport(t *testing.T) {
	home := ledgerHome(t)
	recordSession(t, "eeee5555", 2, time.Unix(1_700_000_000, 0))
	// One event with a key-shaped value, which the export scrubs. The
	// literal is assembled here so the source holds no such string.
	app, err := newApp(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secret := strings.Join([]string{"AKIA", "IOSFODNN7EXAMPLE"}, "")
	if err := app.Store.InsertEvent("eeee5555", "", 3, time.Unix(1_700_000_000, 5e6), "subtask_stdout",
		json.RawMessage(fmt.Sprintf(`{"line":"key=%s"}`, secret))); err != nil {
		t.Fatal(err)
	}
	app.Close()

	dump := filepath.Join(t.TempDir(), "run.json")
	if _, stderr, err := runExportDB(t, "eeee5555", "-o", dump); err != nil {
		t.Fatalf("exportdb: %v\n%s", err, stderr)
	}
	data, _ := os.ReadFile(dump)
	if strings.Contains(string(data), secret) {
		t.Fatal("the export still holds the secret")
	}

	out, code, err := runLedger(t, "verify", "--file", dump)
	if err != nil || code != 0 {
		t.Fatalf("verify --file: code=%d err=%v\n%s", code, err, out)
	}
	if !strings.Contains(out, "eeee5555  verified   3 event(s)") || !strings.Contains(out, "content of 1 not checked (redacted)") {
		t.Errorf("output:\n%s", out)
	}

	// An edit to the file is found without any database.
	edited := filepath.Join(t.TempDir(), "edited.json")
	if err := os.WriteFile(edited, bytes.Replace(data, []byte("step 1"), []byte("step X"), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	out, code, _ = runLedger(t, "verify", "--file", edited)
	if code != 1 || !strings.Contains(out, "event 1 (seq 1, subtask_stdout): the event's content does not match its hash") {
		t.Errorf("edited file: code=%d\n%s", code, out)
	}

	// Another machine, another principal: the imported session keeps its own.
	_ = home
	other := setupExportEnv(t)
	t.Setenv("UTA_PRINCIPAL", "importer@example.com")
	if _, stderr, err := runImport(t, "", dump); err != nil {
		t.Fatalf("import: %v\n%s", err, stderr)
	}
	out, code, err = runLedger(t, "verify", "eeee5555")
	if err != nil || code != 0 || !strings.Contains(out, "verified   3 event(s)") || !strings.Contains(out, "not checked (redacted)") {
		t.Fatalf("verify after import: code=%d err=%v\n%s", code, err, out)
	}
	out, _, _ = runLedger(t, "head", "eeee5555")
	if !strings.Contains(out, "tester@example.com (declared by env)") {
		t.Errorf("the imported session lost its principal:\n%s", out)
	}
	// In the imported copy, an event that goes missing is still found.
	tamper(t, other, `DELETE FROM trajectory_events WHERE session_id = 'eeee5555' AND seq = 2`)
	if out, code, _ := runLedger(t, "verify", "eeee5555"); code != 1 || !strings.Contains(out, "missing between positions 1 and 3") {
		t.Errorf("after deleting from the imported copy: code=%d\n%s", code, out)
	}
}

func TestLedgerVerify_Arguments(t *testing.T) {
	ledgerHome(t)
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"verify"}, "name a session"},
		{[]string{"verify", "--all", "x"}, "mutually exclusive"},
		{[]string{"verify", "--file", "f.json", "--all"}, "do not combine"},
		{[]string{"verify", "--all", "--expect", "abc"}, "exactly one session"},
		{[]string{"verify", "nosuchsession"}, "not found"},
	} {
		_, _, err := runLedger(t, tc.args...)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%v: err = %v, want it to contain %q", tc.args, err, tc.want)
		}
	}
}

func TestLedgerVerify_PrincipalWithheld(t *testing.T) {
	ledgerHome(t)
	t.Setenv("UTA_PRINCIPAL", "")
	recordSession(t, "ffff6666", 1, time.Unix(1_700_000_000, 0))
	out, _, err := runLedger(t, "head", "ffff6666")
	if err != nil || !strings.Contains(out, "principal  - (withheld)") {
		t.Fatalf("err=%v\n%s", err, out)
	}
	if out, code, _ := runLedger(t, "verify", "ffff6666"); code != 0 || !strings.Contains(out, "verified") {
		t.Errorf("verify: code=%d\n%s", code, out)
	}
}

// The telemetry export carries the head, so the backend can serve as the
// outside record. The principal travels only when it was declared on purpose.
func TestLedgerAttributesInTelemetry(t *testing.T) {
	find := func(attrs []otel.KeyValue, key string) bool {
		for _, a := range attrs {
			if a.Key == key {
				return true
			}
		}
		return false
	}
	base := store.LedgerSession{ID: "s", Head: strings.Repeat("a", 64), Count: 4, Surface: "cli"}

	declared := base
	declared.PrincipalID, declared.PrincipalSource = "release-bot", "env"
	attrs := otel.LedgerAttributes(declared)
	for _, key := range []string{"uta.ledger.head", "uta.ledger.events", "uta.surface", "uta.principal.surface", "uta.principal.source", "uta.principal.id"} {
		if !find(attrs, key) {
			t.Errorf("declared principal: attribute %s missing", key)
		}
	}

	guessed := base
	guessed.PrincipalID, guessed.PrincipalSource = "dev@example.com", "git"
	attrs = otel.LedgerAttributes(guessed)
	if find(attrs, "uta.principal.id") {
		t.Error("an address read from the git configuration was put into telemetry")
	}
	if !find(attrs, "uta.principal.source") || !find(attrs, "uta.ledger.head") {
		t.Error("source and head must still be exported")
	}

	if got := otel.LedgerAttributes(store.LedgerSession{ID: "old"}); got != nil {
		t.Errorf("an unchained session has no ledger attributes, got %v", got)
	}
}

func TestLedgerKeygenSignAndVerify(t *testing.T) {
	home := ledgerHome(t)
	recordSession(t, "sign1111", 3, time.Unix(1_700_000_000, 0))
	recordSession(t, "unsig222", 2, time.Unix(1_700_000_010, 0))

	out, code, err := runLedger(t, "keygen", "--json")
	if err != nil || code != 0 {
		t.Fatalf("keygen: code=%d err=%v\n%s", code, err, out)
	}
	var keyMeta struct {
		KeyID          string `json:"key_id"`
		PrivateKeyPath string `json:"private_key_path"`
		PublicKeyPath  string `json:"public_key_path"`
		PublicKeyHex   string `json:"public_key_hex"`
	}
	if err := json.Unmarshal([]byte(out), &keyMeta); err != nil || len(keyMeta.KeyID) != 16 {
		t.Fatalf("keygen json: %v\n%s", err, out)
	}
	if runtime.GOOS != "windows" {
		st, err := os.Stat(keyMeta.PrivateKeyPath)
		if err != nil {
			t.Fatalf("stat signing.key: %v", err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("signing.key mode = %04o, want 0600", st.Mode().Perm())
		}
	}

	// Refuses overwrite without --force; succeeds with --out to an alternate path.
	if _, _, err := runLedger(t, "keygen"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected overwrite error without --force, got %v", err)
	}
	altKey := filepath.Join(t.TempDir(), "other.key")
	if _, _, err := runLedger(t, "keygen", "--out", altKey); err != nil {
		t.Fatalf("keygen --out: %v", err)
	}
	altPub := strings.TrimSuffix(altKey, ".key") + ".pub"

	// Unsigned session fails when --pub-key requires a signature.
	out, code, err = runLedger(t, "verify", "unsig222", "--pub-key", keyMeta.PublicKeyPath)
	if err != nil || code != 1 || !strings.Contains(out, "no detached signature") {
		t.Fatalf("unsigned session under --pub-key: code=%d err=%v\n%s", code, err, out)
	}

	// Sign sign1111 and write an explicit signature copy too.
	sigFile := filepath.Join(t.TempDir(), "sign1111.sig")
	wantKeyLine := "key_id     " + keyMeta.KeyID
	out, code, err = runLedger(t, "sign", "sign1111", "-o", sigFile)
	if err != nil || code != 0 || !strings.Contains(out, wantKeyLine) {
		t.Fatalf("sign: code=%d err=%v\n%s", code, err, out)
	}

	// Verify via stored sidecar (--pub-key) and via explicit --sig (with default pubkey).
	wantSigned := "signed (key " + keyMeta.KeyID + ")"
	out, code, err = runLedger(t, "verify", "sign1111", "--pub-key", keyMeta.PublicKeyPath)
	if err != nil || code != 0 || !strings.Contains(out, wantSigned) {
		t.Fatalf("verify --pub-key: code=%d err=%v\n%s", code, err, out)
	}
	out, code, err = runLedger(t, "verify", "sign1111", "--sig", sigFile)
	if err != nil || code != 0 || !strings.Contains(out, wantSigned) {
		t.Fatalf("verify --sig: code=%d err=%v\n%s", code, err, out)
	}

	// Wrong public key is rejected.
	out, code, err = runLedger(t, "verify", "sign1111", "--pub-key", altPub)
	if err != nil || code != 1 || !strings.Contains(out, "does not match this session's commitment") {
		t.Fatalf("wrong --pub-key: code=%d err=%v\n%s", code, err, out)
	}

	// Export file verified offline with --sig + --pub-key.
	dump := filepath.Join(t.TempDir(), "sign1111.json")
	if _, stderr, err := runExportDB(t, "sign1111", "-o", dump); err != nil {
		t.Fatalf("exportdb: %v\n%s", err, stderr)
	}
	out, code, err = runLedger(t, "verify", "--file", dump, "--sig", sigFile, "--pub-key", keyMeta.PublicKeyHex)
	if err != nil || code != 0 || !strings.Contains(out, wantSigned) {
		t.Fatalf("verify --file --sig --pub-key: code=%d err=%v\n%s", code, err, out)
	}

	// Tamper with principal and refuse signing a broken session.
	tamper(t, home, `UPDATE sessions SET principal_id = 'forger@example.com' WHERE id = 'unsig222'`)
	if _, _, err := runLedger(t, "sign", "unsig222"); err == nil || !strings.Contains(err.Error(), "broken") {
		t.Fatalf("expected refusal to sign broken session, got %v", err)
	}
}
