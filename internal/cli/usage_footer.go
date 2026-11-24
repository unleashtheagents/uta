package cli

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/unleashtheagents/uta/internal/store"
)

// modelFooterLines summarises what a finished run spent on the model
// endpoints uta drives itself, one line per provider: the Nebius line with
// its tier economics first, then every `kind: openai` provider. Empty when
// the run used none of them.
func modelFooterLines(app *App, sessionID string) []string {
	if app == nil || app.Store == nil || sessionID == "" {
		return nil
	}
	sess, err := app.Store.GetSession(sessionID)
	if err != nil {
		return nil
	}
	events, err := app.Store.ListEvents(sessionID, 0, 0)
	if err != nil {
		return nil
	}
	var lines []string
	if line := nebiusFooterFromReport(buildNebiusCostReport(sess, events)); line != "" {
		lines = append(lines, line)
	}
	return append(lines, endpointFooterLines(events)...)
}

// endpointFooterLines folds the usage events of every provider other than
// nebius into one line each: calls and tokens per model, and dollars when
// the provider's descriptor prices the model.
func endpointFooterLines(events []store.EventRow) []string {
	type modelUse struct {
		calls               int
		tokensIn, tokensOut int64
		usd                 float64
	}
	byProvider := map[string]map[string]*modelUse{}
	for _, ev := range events {
		if ev.Kind != "subtask_stdout" {
			continue
		}
		var u nebiusUsageEvent
		if err := json.Unmarshal(ev.Payload, &u); err != nil || u.Type != "usage" || u.Model == "" {
			continue
		}
		if u.Provider == "" || u.Provider == "nebius" {
			continue
		}
		models := byProvider[u.Provider]
		if models == nil {
			models = map[string]*modelUse{}
			byProvider[u.Provider] = models
		}
		m := models[u.Model]
		if m == nil {
			m = &modelUse{}
			models[u.Model] = m
		}
		m.calls++
		m.tokensIn += u.TokensIn
		m.tokensOut += u.TokensOut
		m.usd += u.USD
	}

	providers := make([]string, 0, len(byProvider))
	for name := range byProvider {
		providers = append(providers, name)
	}
	sort.Strings(providers)
	var lines []string
	for _, name := range providers {
		models := byProvider[name]
		ids := make([]string, 0, len(models))
		for id := range models {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool {
			a, b := models[ids[i]], models[ids[j]]
			if a.tokensIn+a.tokensOut != b.tokensIn+b.tokensOut {
				return a.tokensIn+a.tokensOut > b.tokensIn+b.tokensOut
			}
			return ids[i] < ids[j]
		})
		var parts []string
		var total float64
		for _, id := range ids {
			m := models[id]
			calls := "calls"
			if m.calls == 1 {
				calls = "call"
			}
			part := fmt.Sprintf("%s %d %s %s in / %s out", id, m.calls, calls, compactCount(m.tokensIn), compactCount(m.tokensOut))
			if m.usd > 0 {
				part += fmt.Sprintf(" $%.4f", m.usd)
			}
			total += m.usd
			parts = append(parts, part)
		}
		line := "[uta] " + name + ": " + strings.Join(parts, " · ")
		if len(ids) > 1 && total > 0 {
			line += fmt.Sprintf(" · total $%.4f", total)
		}
		lines = append(lines, line)
	}
	return lines
}

// compactCount renders a token count the way a footer has room for: 950,
// 12.3k, 4.1M.
func compactCount(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1e6)
	case n >= 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1e3)
	default:
		return fmt.Sprintf("%d", n)
	}
}
