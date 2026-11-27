// Package sandboxtest is for tests that run commands in the real sandbox of
// the system they run on.
package sandboxtest

import (
	"os"
	"testing"
)

// RequireEnv names the variable that decides what a test does on a system
// without a working sandbox. Normally it is skipped: a developer's container
// has none, and that is not a failure of the code. With the value "require"
// it fails instead, which is what a CI job wants that exists to prove the
// sandbox works on a system: there a skip would report success for a
// sandbox that was never run.
const RequireEnv = "UTA_SANDBOX_TEST"

// Missing ends a test that needs a working sandbox on a system that has
// none. reason says why there is none.
func Missing(t testing.TB, reason string) {
	t.Helper()
	if os.Getenv(RequireEnv) == "require" {
		t.Fatalf("%s=require, and this system has no working sandbox: %s", RequireEnv, reason)
	}
	t.Skip("no working sandbox on this system:", reason)
}
