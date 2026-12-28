package profile

import "fmt"

const devProfileYAML = `name: dev
description: |
  Inner-loop engineering mode. Architect + engineer personas, file editing
  plus build/test toolchains and read-only git inspection pre-approved.
  High-risk side effects (git push, deploys) trigger human sign-off.
personas:
  - architect
  - engineer
allowed_tools:
  - Read
  - Edit
  - Write
  - read_file
  - edit_file
  - write_file
  - list_dir
  - search_files
  - glob
  - whiteboard_read
  - whiteboard_write
  - memory_recall
  - Bash(go *)
  - Bash(npm *)
  - Bash(pytest*)
  - Bash(cargo *)
  - Bash(git status*)
  - Bash(git diff*)
  - Bash(git log*)
  - run_command(go *)
  - run_command(npm *)
  - run_command(pytest*)
  - run_command(cargo *)
  - run_command(git status*)
  - run_command(git diff*)
  - run_command(git log*)
denied_tools: []
env: {}
memory:
  consolidate: true
  top_k: 3
policies:
  hitl_severity: high
  hitl_triggers:
    - "Bash(* push *)"
    - "run_command(* push *)"
  token_budget: 0
  per_call_budget: 0
`

const opsProfileYAML = `name: ops
description: |
  Operational triage, incident response, and release governance mode.
  Chief-of-staff + comms personas with HITL pauses on deploys, pushes,
  and external side effects.
personas:
  - chief-of-staff
  - comms-agent
allowed_tools: []
denied_tools: []
env: {}
memory:
  consolidate: true
  top_k: 3
policies:
  hitl_severity: medium
  hitl_triggers:
    - "Bash(* push *)"
    - "Bash(* deploy *)"
    - "run_command(* push *)"
    - "run_command(* deploy *)"
  token_budget: 0
  per_call_budget: 0
`

const auditProfileYAML = `name: audit
description: |
  Security and architecture audit mode. Multi-critic review personas paired
  with static analyzers (slither, aderyn) and strict read/verify guardrails.
personas:
  - trail-of-bits
  - openzeppelin-style
  - formal-verification
tools:
  - slither
  - aderyn
allowed_tools:
  - Read
  - read_file
  - list_dir
  - search_files
  - glob
  - Bash(slither *)
  - Bash(aderyn *)
  - Bash(forge test*)
  - Bash(go vet*)
  - run_command(slither *)
  - run_command(aderyn *)
  - run_command(forge test*)
  - run_command(go vet*)
denied_tools: []
env: {}
policies:
  hitl_severity: high
  token_budget: 0
  per_call_budget: 0
`

const researchProfileYAML = `name: research
description: |
  Deep multi-source research and synthesis mode. Read-only across the working
  tree with web grounding and citation curation confined to .uta/context/.
personas:
  - deep-researcher
  - citation-curator
allowed_tools:
  - Read
  - WebFetch
  - read_file
  - list_dir
  - search_files
  - glob
  - tavily_search
  - tavily_extract
  - whiteboard_read
  - whiteboard_write
  - memory_recall
  - Write(.uta/context/**)
  - Edit(.uta/context/**)
  - write_file(.uta/context/**)
  - edit_file(.uta/context/**)
denied_tools: []
env: {}
memory:
  consolidate: true
  top_k: 5
policies:
  hitl_severity: high
  token_budget: 0
  per_call_budget: 0
`

// EmbeddedBuiltins returns fresh copies of the five standard MissionProfiles
// (default, dev, ops, audit, research) compiled into the binary so `uta mode
// list` and `--mode <name>` work out-of-the-box on every installation. User
// files in ~/.uta/profiles/ or <project>/.uta/profiles/ replace any built-in
// with the same name wholesale.
func EmbeddedBuiltins() []*MissionProfile {
	sources := []string{
		defaultProfileYAML,
		devProfileYAML,
		opsProfileYAML,
		auditProfileYAML,
		researchProfileYAML,
	}
	out := make([]*MissionProfile, 0, len(sources))
	for _, raw := range sources {
		p, err := parseProfile([]byte(raw), EmbeddedSource)
		if err != nil {
			panic(fmt.Sprintf("embedded profile is invalid: %v", err))
		}
		out = append(out, p)
	}
	return out
}
