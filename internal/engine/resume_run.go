// resume_run.go — re-enter a crashed or cancelled run.
//
// A multi-subtask run that dies 4 subtasks into 6 has already paid for
// those 4 results; they're persisted (subtask rows + prompt/result blobs +
// DAG spec metadata). BuildResumeRunRequest recovers that state into a
// RunRequest that re-executes ONLY the unfinished subtasks while preserving
// remaining DAG dependencies, upstream dependency context, verification
// gates, and untruncated completed outcomes for synthesis.
package engine

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/unleashtheagents/uta/internal/store"
)

// ResumeRunInfo summarizes what BuildResumeRunRequest recovered, so the
// CLI can print "skipping 4 completed, re-running 2" before dispatch.
type ResumeRunInfo struct {
	PriorSessionID string
	PriorStatus    string
	Completed      int // outcomes recovered, will not re-run
	Rerun          int // subtasks that will execute again
}

type persistedSubtaskMeta struct {
	ResultRef    string   `json:"result_ref"`
	Needs        []string `json:"needs"`
	FilesTouched []string `json:"files_touched"`
	Gate         *Gate    `json:"gate"`
	Isolation    string   `json:"isolation"`
	TimeoutNS    int64    `json:"timeout_ns"`
}

func parsePersistedSubtaskMeta(raw string) persistedSubtaskMeta {
	var m persistedSubtaskMeta
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &m)
	}
	return m
}

// BuildResumeRunRequest reads the prior session's plan back out of the
// store and splits it: completed subtasks become PriorOutcomes (reading full
// untruncated result_ref blobs when available), and unfinished subtasks
// become PreSetSubtasks with intact DAG dependencies and verification gates.
func BuildResumeRunRequest(st *store.Store, blobs *store.Blobs, sessionID string) (RunRequest, ResumeRunInfo, error) {
	var info ResumeRunInfo
	sess, err := st.GetSession(sessionID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return RunRequest{}, info, fmt.Errorf("session not found: %s", sessionID)
		}
		return RunRequest{}, info, err
	}
	if sess.Status == "completed" {
		return RunRequest{}, info, fmt.Errorf(
			"session %s already completed — use `uta resume %s -g \"...\"` for a follow-up turn",
			sessionID, sessionID)
	}
	subs, err := st.SubtaskListBySession(sessionID, 0, 0)
	if err != nil {
		return RunRequest{}, info, fmt.Errorf("read subtasks: %w", err)
	}
	if len(subs) == 0 {
		return RunRequest{}, info, fmt.Errorf(
			"session %s has no recorded subtasks (it died before planning finished) — re-run the goal with `uta run`",
			sessionID)
	}

	info.PriorSessionID = sessionID
	info.PriorStatus = sess.Status

	completedIDs := map[string]bool{}
	wasDAG := false
	metas := make([]persistedSubtaskMeta, len(subs))
	for i, sub := range subs {
		metas[i] = parsePersistedSubtaskMeta(sub.MetaJSON)
		if len(metas[i].Needs) > 0 || metas[i].Gate != nil {
			wasDAG = true
		}
		specID := sub.SpecID
		if specID == "" {
			specID = sub.ID
		}
		switch sub.Status {
		case "completed", "ok", "done":
			completedIDs[specID] = true
		}
	}

	var prior []SubtaskOutcome
	var rerun []SubtaskSpec
	rerunSet := map[string]bool{}

	for i, sub := range subs {
		specID := sub.SpecID
		if specID == "" {
			specID = sub.ID
		}
		m := metas[i]
		switch sub.Status {
		case "completed", "ok", "done":
			resText := sub.ResultText
			if m.ResultRef != "" && blobs != nil {
				if full, berr := readPromptBlob(blobs, m.ResultRef); berr == nil && full != "" {
					resText = full
				}
			}
			prior = append(prior, SubtaskOutcome{
				ID:     specID,
				Title:  sub.Title,
				Worker: sub.Worker,
				Result: resText,
			})
			info.Completed++
		default:
			prompt, perr := readPromptBlob(blobs, sub.PromptRef)
			if perr != nil {
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: prompt blob missing for unfinished subtask %q (%s, ref=%q): %w",
					sessionID, specID, sub.Title, sub.PromptRef, perr)
			}
			if strings.TrimSpace(prompt) == "" {
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: prompt blob is empty for unfinished subtask %q (%s, ref=%q)",
					sessionID, specID, sub.Title, sub.PromptRef)
			}
			spec := SubtaskSpec{
				ID:           specID,
				Title:        sub.Title,
				Prompt:       prompt,
				Worker:       sub.Worker,
				FilesTouched: m.FilesTouched,
				Gate:         m.Gate,
				Isolation:    m.Isolation,
				Needs:        m.Needs,
			}
			if m.TimeoutNS > 0 {
				spec.Timeout = time.Duration(m.TimeoutNS)
			}
			rerunSet[specID] = true
			rerun = append(rerun, spec)
			info.Rerun++
		}
	}
	if info.Rerun == 0 {
		return RunRequest{}, info, fmt.Errorf(
			"session %s has no unfinished subtasks to re-run (%d completed) — synthesis may have been the failure; use `uta resume` instead",
			sessionID, info.Completed)
	}

	// Partition each re-run subtask's dependencies: completed dependencies go
	// into PriorNeeds (so runDAG injects their PriorOutcomes upstream summary
	// without failing validateDAG), while still-unrun dependencies remain in Needs.
	for i := range rerun {
		if len(rerun[i].Needs) == 0 {
			continue
		}
		var activeNeeds, priorNeeds []string
		for _, dep := range rerun[i].Needs {
			switch {
			case rerunSet[dep]:
				activeNeeds = append(activeNeeds, dep)
			case completedIDs[dep]:
				priorNeeds = append(priorNeeds, dep)
			default:
				return RunRequest{}, info, fmt.Errorf(
					"cannot resume session %s: unfinished subtask %q depends on missing upstream subtask %q",
					sessionID, rerun[i].ID, dep)
			}
		}
		rerun[i].Needs = activeNeeds
		rerun[i].PriorNeeds = priorNeeds
	}

	strategy := ""
	if wasDAG {
		strategy = "dag"
	}

	req := RunRequest{
		Goal:               sess.Goal,
		WorkerName:         sess.Worker,
		PlannerName:        sess.Planner,
		ModeName:           sess.ModeName,
		Strategy:           strategy,
		PreSetSubtasks:     rerun,
		PriorOutcomes:      prior,
		ResumedFromSession: sessionID,
	}
	return req, info, nil
}

// readPromptBlob loads a blob's text by ref. Empty ref or nil blob store is
// returned as an error so callers fail closed on missing prompt blobs.
func readPromptBlob(blobs *store.Blobs, ref string) (string, error) {
	if blobs == nil {
		return "", errors.New("blob store is nil")
	}
	if strings.TrimSpace(ref) == "" {
		return "", errors.New("empty prompt ref")
	}
	var buf bytes.Buffer
	if err := blobs.Get(ref, &buf); err != nil {
		return "", err
	}
	return buf.String(), nil
}
