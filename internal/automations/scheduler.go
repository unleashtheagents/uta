package automations

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"text/template"
	"time"

	"github.com/unleashtheagents/uta/internal/redact"
	"github.com/unleashtheagents/uta/internal/trackers"
)

const (
	defaultPollInterval = 30 * time.Second
	defaultTrackerLimit = 20
)

// ExecutionResult reports the outcome of running a single queued automation.
type ExecutionResult struct {
	WorktreeID   string  `json:"worktree_id,omitempty"`
	SessionID    string  `json:"session_id,omitempty"`
	VerifyPassed bool    `json:"verify_passed"`
	CostUSD      float64 `json:"cost_usd"`
	Status       string  `json:"status,omitempty"`
	Summary      string  `json:"summary,omitempty"`
}

// Executor executes a single queued automation item. Callers and tests inject
// this callback to drive real UTA runs or deterministic test doubles.
type Executor func(ctx context.Context, spec AutomationSpec, item QueueItem) (*ExecutionResult, error)

// TrackerFactory resolves a tracker adapter for tracker triggers. Defaults to
// trackers.ResolveTracker.
type TrackerFactory func(name string, cfg trackers.TrackerConfig) (trackers.Tracker, error)

// SkippedEntry documents an automation skipped during a scheduler tick.
type SkippedEntry struct {
	Automation string `json:"automation"`
	Reason     string `json:"reason"`
}

// TickReport summarizes one Scheduler.Tick evaluation.
type TickReport struct {
	TickAt    time.Time      `json:"tick_at"`
	Evaluated int            `json:"evaluated"`
	Skipped   []SkippedEntry `json:"skipped,omitempty"`
	Enqueued  []QueueItem    `json:"enqueued,omitempty"`
	Executed  []QueueItem    `json:"executed,omitempty"`
	Errors    []string       `json:"errors,omitempty"`
}

// SchedulerOptions configures a Scheduler instance.
type SchedulerOptions struct {
	Specs          []AutomationSpec
	Queue          *Queue
	Executor       Executor
	TrackerFactory TrackerFactory
	TrackerLimit   int
	Interval       time.Duration
	DryRun         bool
	Now            func() time.Time
	Logger         io.Writer
}

// Scheduler evaluates CRON_TZ schedules and polls external issue trackers,
// fencing untrusted work items (OWASP ASI01), deduplicating into queue.json,
// and invoking the configured Executor.
type Scheduler struct {
	specs          []AutomationSpec
	queue          *Queue
	executor       Executor
	trackerFactory TrackerFactory
	trackerLimit   int
	interval       time.Duration
	dryRun         bool
	nowFn          func() time.Time
	logger         io.Writer

	mu           sync.Mutex
	lastCronSlot map[string]string
}

// NewScheduler constructs a Scheduler from opts.
func NewScheduler(opts SchedulerOptions) *Scheduler {
	tf := opts.TrackerFactory
	if tf == nil {
		tf = trackers.ResolveTracker
	}
	limit := opts.TrackerLimit
	if limit <= 0 {
		limit = defaultTrackerLimit
	}
	interval := opts.Interval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	specs := make([]AutomationSpec, len(opts.Specs))
	copy(specs, opts.Specs)
	return &Scheduler{
		specs:          specs,
		queue:          opts.Queue,
		executor:       opts.Executor,
		trackerFactory: tf,
		trackerLimit:   limit,
		interval:       interval,
		dryRun:         opts.DryRun,
		nowFn:          nowFn,
		logger:         opts.Logger,
		lastCronSlot:   make(map[string]string),
	}
}

func (s *Scheduler) logf(format string, args ...any) {
	if s.logger != nil {
		fmt.Fprintf(s.logger, format+"\n", args...)
	}
}

// TemplateContext holds the safe fields exposed to ActionSpec.GoalTemplate.
// Raw untrusted issue bodies and comments are intentionally omitted; templates
// receive only the OWASP ASI01-fenced and secret-redacted Fenced payload.
type TemplateContext struct {
	Automation string
	Now        string
	Tracker    string
	Ref        string
	ID         string
	Title      string
	URL        string
	Author     string
	State      string
	Labels     string
	Fenced     string
	Repo       string
}

// RenderGoalTemplate renders spec.Action.GoalTemplate against item and its
// OWASP ASI01-fenced payload. When item is non-nil, the fenced boundary is
// guaranteed to appear in the resulting goal even if GoalTemplate omits
// {{.Fenced}}.
func RenderGoalTemplate(spec AutomationSpec, item *trackers.WorkItem, fenced string, now time.Time) (string, error) {
	data := TemplateContext{
		Automation: spec.Name,
		Now:        now.UTC().Format(time.RFC3339),
		Repo:       spec.Trigger.Repo,
		Fenced:     fenced,
	}
	if item != nil {
		title, _ := redact.String(strings.TrimSpace(item.Title))
		author, _ := redact.String(strings.TrimSpace(item.Author))
		data.Tracker = item.Tracker
		data.Ref = item.Ref
		data.ID = item.ID
		data.Title = title
		data.URL = item.URL
		data.Author = author
		data.State = item.State
		data.Labels = strings.Join(item.Labels, ", ")
	}

	rawTmpl := strings.TrimSpace(spec.Action.GoalTemplate)
	if rawTmpl == "" {
		if item != nil {
			rawTmpl = "Resolve {{.Tracker}} item {{.Ref}}: {{.Title}}\n\n{{.Fenced}}"
		} else {
			switch spec.Action.Kind {
			case ActionMemoryDream:
				return fmt.Sprintf("Run sleep-time memory consolidation (%s)", spec.Name), nil
			case ActionAudit:
				return fmt.Sprintf("Run automated codebase audit (%s)", spec.Name), nil
			default:
				return fmt.Sprintf("Execute automation %s", spec.Name), nil
			}
		}
	}

	tmpl, err := template.New("goal").Option("missingkey=zero").Parse(rawTmpl)
	if err != nil {
		return "", fmt.Errorf("automations: parse goal_template for %q: %w", spec.Name, err)
	}
	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("automations: render goal_template for %q: %w", spec.Name, err)
	}
	rendered := strings.TrimSpace(buf.String())

	// Defense in depth: guarantee untrusted tracker data is always present
	// inside its OWASP ASI01 boundary.
	if item != nil && fenced != "" && !strings.Contains(rendered, fenced) {
		rendered = rendered + "\n\n" + fenced
	}
	return rendered, nil
}

// Tick evaluates all enabled, trusted automations once at time now.
// Untrusted repository automations are strictly skipped and recorded in
// TickReport.Skipped.
func (s *Scheduler) Tick(ctx context.Context, now time.Time) (*TickReport, error) {
	if now.IsZero() {
		now = s.nowFn()
	}
	report := &TickReport{TickAt: now}

	for _, spec := range s.specs {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		if !spec.Enabled {
			report.Skipped = append(report.Skipped, SkippedEntry{
				Automation: spec.Name,
				Reason:     "disabled",
			})
			continue
		}
		if !spec.Trusted {
			report.Skipped = append(report.Skipped, SkippedEntry{
				Automation: spec.Name,
				Reason:     "untrusted repository",
			})
			s.logf("[automations] skipped %q: repository is untrusted (%s)", spec.Name, spec.Source)
			continue
		}

		report.Evaluated++
		switch spec.Trigger.Type {
		case TriggerCron:
			s.tickCron(ctx, spec, now, report)
		case TriggerTracker:
			s.tickTracker(ctx, spec, now, report)
		case TriggerWebhook:
			report.Skipped = append(report.Skipped, SkippedEntry{
				Automation: spec.Name,
				Reason:     "webhook trigger (push-only)",
			})
		default:
			report.Errors = append(report.Errors, fmt.Sprintf("%s: unsupported trigger type %q", spec.Name, spec.Trigger.Type))
		}
	}
	return report, nil
}

func (s *Scheduler) tickCron(ctx context.Context, spec AutomationSpec, now time.Time, report *TickReport) {
	sched, err := ParseCronWithTZ(spec.Trigger.Schedule, spec.Trigger.TZ)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: %v", spec.Name, err))
		return
	}
	if !sched.Matches(now) {
		return
	}

	loc := sched.locFor(now)
	slot := now.In(loc).Format("2006-01-02T15:04")
	sourceRef := "cron:" + slot

	s.mu.Lock()
	alreadyFired := s.lastCronSlot[spec.Name] == slot
	if !alreadyFired && !s.dryRun {
		s.lastCronSlot[spec.Name] = slot
	}
	s.mu.Unlock()
	if alreadyFired {
		return
	}

	goal, err := RenderGoalTemplate(spec, nil, "", now)
	if err != nil {
		report.Errors = append(report.Errors, err.Error())
		return
	}

	item := QueueItem{
		Automation: spec.Name,
		Source:     "cron",
		SourceRef:  sourceRef,
		Title:      fmt.Sprintf("%s (%s)", spec.Name, slot),
		Goal:       goal,
		Status:     StatusQueued,
	}
	s.enqueueAndMaybeExecute(ctx, spec, item, report)
}

func (s *Scheduler) tickTracker(ctx context.Context, spec AutomationSpec, now time.Time, report *TickReport) {
	tr, err := s.trackerFactory(spec.Trigger.Tracker, trackers.TrackerConfig{
		Repo: spec.Trigger.Repo,
	})
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: resolve tracker %q: %v", spec.Name, spec.Trigger.Tracker, err))
		return
	}
	items, err := tr.ListLabeled(ctx, spec.Trigger.Label, s.trackerLimit)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: poll %s label=%q: %v", spec.Name, tr.Name(), spec.Trigger.Label, err))
		return
	}

	for i := range items {
		wi := items[i]
		if matched, rule := trackers.DetectWorkItemInjection(&wi); matched {
			s.logf("[automations:security] warning: prompt-injection pattern (%s) detected in %s %s; enforcing OWASP ASI01 fence",
				rule, wi.Tracker, wi.Ref)
		}
		fenced := trackers.FenceWorkItem(&wi)
		goal, err := RenderGoalTemplate(spec, &wi, fenced, now)
		if err != nil {
			report.Errors = append(report.Errors, err.Error())
			continue
		}
		title, _ := redact.String(strings.TrimSpace(wi.Title))
		if title == "" {
			title = wi.Ref
		}
		qItem := QueueItem{
			Automation: spec.Name,
			Source:     "tracker:" + wi.Tracker,
			SourceRef:  wi.Ref,
			Title:      title,
			Goal:       goal,
			Status:     StatusQueued,
		}
		s.enqueueAndMaybeExecute(ctx, spec, qItem, report)
	}
}

func (s *Scheduler) enqueueAndMaybeExecute(ctx context.Context, spec AutomationSpec, item QueueItem, report *TickReport) {
	if s.dryRun {
		if s.queue != nil {
			exists, err := s.queue.HasItem(item.Automation, item.SourceRef)
			if err != nil {
				report.Errors = append(report.Errors, err.Error())
				return
			}
			if exists {
				return
			}
		}
		report.Enqueued = append(report.Enqueued, item)
		return
	}

	stored := item
	if s.queue != nil {
		created, qItem, err := s.queue.Enqueue(item)
		if err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: enqueue %s: %v", spec.Name, item.SourceRef, err))
			return
		}
		if !created {
			return
		}
		stored = qItem
	}
	report.Enqueued = append(report.Enqueued, stored)

	if s.executor == nil {
		return
	}
	finalItem, execErr := s.executeItem(ctx, spec, stored)
	report.Executed = append(report.Executed, finalItem)
	if execErr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s (%s): %v", spec.Name, stored.SourceRef, execErr))
	}
}

func (s *Scheduler) executeItem(ctx context.Context, spec AutomationSpec, item QueueItem) (QueueItem, error) {
	current := item
	if s.queue != nil {
		if updated, err := s.queue.Update(item.ID, func(it *QueueItem) {
			it.Status = StatusRunning
		}); err == nil {
			current = *updated
		}
	} else {
		current.Status = StatusRunning
	}

	res, err := s.executor(ctx, spec, current)
	if err != nil {
		errMsg, _ := redact.String(err.Error())
		if s.queue != nil {
			if updated, uErr := s.queue.Update(current.ID, func(it *QueueItem) {
				it.Status = StatusFailed
				it.Error = errMsg
				if res != nil {
					it.WorktreeID = res.WorktreeID
					it.SessionID = res.SessionID
					it.VerifyPassed = res.VerifyPassed
					it.CostUSD = res.CostUSD
				}
			}); uErr == nil {
				current = *updated
			}
		} else {
			current.Status = StatusFailed
			current.Error = errMsg
		}
		return current, err
	}

	finalStatus := StatusReview
	if res != nil && ValidStatus(res.Status) {
		finalStatus = res.Status
	}
	if s.queue != nil {
		if updated, uErr := s.queue.Update(current.ID, func(it *QueueItem) {
			it.Status = finalStatus
			it.Error = ""
			if res != nil {
				it.WorktreeID = res.WorktreeID
				it.SessionID = res.SessionID
				it.VerifyPassed = res.VerifyPassed
				it.CostUSD = res.CostUSD
			}
		}); uErr == nil {
			current = *updated
		}
	} else {
		current.Status = finalStatus
		if res != nil {
			current.WorktreeID = res.WorktreeID
			current.SessionID = res.SessionID
			current.VerifyPassed = res.VerifyPassed
			current.CostUSD = res.CostUSD
		}
	}
	return current, nil
}

// HandleWebhook processes an inbound webhook WorkItem (e.g., from Slack) for a
// named automation, strictly enforcing repository trust, OWASP ASI01 fencing,
// and queue deduplication.
func (s *Scheduler) HandleWebhook(ctx context.Context, automationName string, item *trackers.WorkItem) (*QueueItem, error) {
	if item == nil {
		return nil, fmt.Errorf("automations webhook: work item is nil")
	}
	var found *AutomationSpec
	for i := range s.specs {
		if s.specs[i].Name == automationName {
			cp := s.specs[i]
			found = &cp
			break
		}
	}
	if found == nil {
		return nil, fmt.Errorf("automations webhook: automation %q not found", automationName)
	}
	if !found.Trusted {
		return nil, fmt.Errorf("%w: %q from %s", ErrUntrustedAutomation, found.Name, found.Source)
	}
	if !found.Enabled {
		return nil, fmt.Errorf("automations webhook: automation %q is disabled", found.Name)
	}

	now := s.nowFn()
	fenced := trackers.FenceWorkItem(item)
	goal, err := RenderGoalTemplate(*found, item, fenced, now)
	if err != nil {
		return nil, err
	}
	title, _ := redact.String(strings.TrimSpace(item.Title))
	if title == "" {
		title = item.Ref
	}
	qItem := QueueItem{
		Automation: found.Name,
		Source:     "webhook:" + item.Tracker,
		SourceRef:  item.Ref,
		Title:      title,
		Goal:       goal,
		Status:     StatusQueued,
	}
	if s.dryRun {
		return &qItem, nil
	}
	stored := qItem
	if s.queue != nil {
		created, existing, err := s.queue.Enqueue(qItem)
		if err != nil {
			return nil, err
		}
		stored = existing
		if !created {
			return &stored, nil
		}
	}
	if s.executor == nil {
		return &stored, nil
	}
	finalItem, err := s.executeItem(ctx, *found, stored)
	return &finalItem, err
}

// TriggerManual runs a single automation on demand (`uta automations run`).
// Untrusted repo-local automations are strictly refused with ErrUntrustedAutomation.
func (s *Scheduler) TriggerManual(ctx context.Context, spec AutomationSpec, now time.Time) (*QueueItem, error) {
	if !spec.Trusted {
		return nil, fmt.Errorf("%w: %q from %s (trust via UTA_TRUST_REPO=1 or ~/.uta/trusted_repos.json)",
			ErrUntrustedAutomation, spec.Name, spec.Source)
	}
	if now.IsZero() {
		now = s.nowFn()
	}

	goal, err := RenderGoalTemplate(spec, nil, "", now)
	if err != nil {
		return nil, err
	}
	item := QueueItem{
		Automation: spec.Name,
		Source:     "manual",
		SourceRef:  "manual:" + now.UTC().Format(time.RFC3339Nano),
		Title:      fmt.Sprintf("%s (manual)", spec.Name),
		Goal:       goal,
		Status:     StatusQueued,
	}
	if s.dryRun {
		return &item, nil
	}

	stored := item
	if s.queue != nil {
		_, qItem, err := s.queue.Enqueue(item)
		if err != nil {
			return nil, err
		}
		stored = qItem
	}
	if s.executor == nil {
		return &stored, nil
	}
	finalItem, err := s.executeItem(ctx, spec, stored)
	return &finalItem, err
}

// Run executes an initial Tick immediately and then polls on Scheduler.interval
// until ctx is canceled.
func (s *Scheduler) Run(ctx context.Context) error {
	if _, err := s.Tick(ctx, s.nowFn()); err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	ticker := time.NewTicker(s.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case t := <-ticker.C:
			if _, err := s.Tick(ctx, t); err != nil && ctx.Err() != nil {
				return ctx.Err()
			}
		}
	}
}
