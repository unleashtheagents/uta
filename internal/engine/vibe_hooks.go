package engine

import (
	"strings"

	"github.com/unleashtheagents/uta/internal/profile"
)

// vibePromptBlock formats a mode's raw vibe text into a canonical
// "## Current vibe" markdown section ending in a single newline. Returns ""
// when vibe is blank. If vibe already begins with a "## Current vibe"
// header, it is normalized without adding a second heading.
func vibePromptBlock(vibe string) string {
	trimmed := strings.TrimSpace(vibe)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "## Current vibe") {
		return strings.TrimRight(vibe, "\n") + "\n"
	}
	return profile.VibePromptSection(vibe)
}

// appendVibePrompt appends a "## Current vibe" section to prompt when vibe
// is non-empty and prompt does not already carry one. Idempotent so both CLI
// helpers and Supervisor entry points can apply it safely.
func appendVibePrompt(prompt, vibe string) string {
	section := vibePromptBlock(vibe)
	if section == "" || strings.Contains(prompt, "## Current vibe") {
		return prompt
	}
	if strings.TrimSpace(prompt) == "" {
		return section
	}
	return strings.TrimRight(prompt, "\n") + "\n\n" + section
}

// prependPlannerVibeBlock prepends a "## Current vibe" section ahead of the
// planner prompt when vibe is non-empty and not already present.
func prependPlannerVibeBlock(prompt, vibe string) string {
	section := vibePromptBlock(vibe)
	if section == "" || strings.Contains(prompt, "## Current vibe") {
		return prompt
	}
	return section + "\n" + prompt
}
