package builtin

import (
	"context"
	"fmt"

	"github.com/unleashtheagents/uta/internal/provider"
	"github.com/unleashtheagents/uta/internal/sandbox"
)

// cliCommand returns the command that runs the CLI of the provider called
// name: bin with args, in the working directory of opts, with own and then
// the environment of opts added to the environment of this process.
//
// A provider that is a CLI of its own runs its own tools, so what its model
// does, the CLI does. The command therefore comes from the sandbox: where
// the rules have a section for the provider, the whole CLI is confined (see
// docs/sandbox.md); where they have none, or the sandbox is off, it is the
// command uta ran before the sandbox existed.
func cliCommand(ctx context.Context, name, bin string, args []string, opts provider.RunOptions, own ...string) (*sandbox.Command, error) {
	env := append(append([]string(nil), own...), opts.Env...)
	c, err := sandbox.Current().Provider(ctx, name, opts.Workdir, env, append([]string{bin}, args...)...)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return c, nil
}
