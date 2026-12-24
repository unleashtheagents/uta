// Package principal answers "who started this uta process, and how". The
// answer is sealed into every session the process creates (internal/ledger),
// so a run can be traced back to a person or a service.
//
// It is a declaration, not a proof. uta records what the environment says
// and where it read it; nothing here authenticates anyone.
package principal

import (
	"context"
	"os"
	"os/exec"
	"os/user"
	"strings"
	"time"
)

// EnvVar names the variable that declares the principal. Set it to an
// identity to use that identity; set it to the empty string to record none.
const EnvVar = "UTA_PRINCIPAL"

// Sources.
const (
	// SourceEnv: declared through UTA_PRINCIPAL.
	SourceEnv = "env"
	// SourceGit: the e-mail address git is configured with in the working
	// directory.
	SourceGit = "git"
	// SourceOS: the operating-system user and host name.
	SourceOS = "os"
	// SourceWithheld: UTA_PRINCIPAL is set and empty.
	SourceWithheld = "withheld"
)

// Surfaces.
const (
	SurfaceCLI   = "cli"
	SurfaceShell = "shell"
	SurfaceMCP   = "mcp"
	SurfaceACP   = "acp"
	SurfaceWeb   = "web"
	SurfaceCI    = "ci"
)

// Principal is the resolved declaration.
type Principal struct {
	ID      string
	Source  string
	Surface string
}

// Probe is how Resolve looks at the world. Tests replace it.
type Probe struct {
	// LookupEnv is os.LookupEnv.
	LookupEnv func(string) (string, bool)
	// GitEmail returns `git config user.email` for the working directory,
	// or "".
	GitEmail func() string
	// OSUser returns "user@host", or "".
	OSUser func() string
}

// Resolve returns the principal for this process. The first source that
// answers wins: UTA_PRINCIPAL, then git's configured e-mail address, then the
// operating-system user. The surface is "ci" when the CI variable is set and
// "cli" otherwise; commands with a surface of their own override it.
func Resolve(p Probe) Principal {
	out := Principal{Surface: SurfaceCLI}
	if v, ok := p.LookupEnv("CI"); ok && v != "" && !strings.EqualFold(v, "false") && v != "0" {
		out.Surface = SurfaceCI
	}
	if v, ok := p.LookupEnv(EnvVar); ok {
		v = strings.TrimSpace(v)
		if v == "" {
			out.Source = SourceWithheld
			return out
		}
		out.ID, out.Source = v, SourceEnv
		return out
	}
	if p.GitEmail != nil {
		if v := strings.TrimSpace(p.GitEmail()); v != "" {
			out.ID, out.Source = v, SourceGit
			return out
		}
	}
	if p.OSUser != nil {
		if v := strings.TrimSpace(p.OSUser()); v != "" {
			out.ID, out.Source = v, SourceOS
			return out
		}
	}
	return out
}

// Default resolves against the real environment, with git asked in dir.
func Default(dir string) Principal {
	return Resolve(Probe{
		LookupEnv: os.LookupEnv,
		GitEmail:  func() string { return gitEmail(dir) },
		OSUser:    osUser,
	})
}

// gitEmail asks git for the address configured for dir (repository setting
// first, then the user's global one). A missing git or a directory outside
// any repository is not an error: the global setting still answers, and
// without one the result is "".
func gitEmail(dir string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "config", "--get", "user.email")
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func osUser() string {
	name := ""
	if u, err := user.Current(); err == nil {
		name = u.Username
	}
	if name == "" {
		name = os.Getenv("USER")
	}
	if name == "" {
		return ""
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		return name + "@" + host
	}
	return name
}
