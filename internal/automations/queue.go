package automations

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/unleashtheagents/uta/internal/paths"
	"github.com/unleashtheagents/uta/internal/redact"
)

const (
	StatusQueued    = "queued"
	StatusRunning   = "running"
	StatusReview    = "review"
	StatusMerged    = "merged"
	StatusDismissed = "dismissed"
	StatusFailed    = "failed"
)

// QueueFile is the on-disk JSON schema stored at <stateDir>/automations/queue.json
// and read by the Web Cockpit Kanban / Automation Review Queue view.
type QueueFile struct {
	UpdatedAt string      `json:"updated_at"`
	Items     []QueueItem `json:"items"`
}

// QueueItem is a single entry in the automation review queue.
type QueueItem struct {
	ID           string  `json:"id"`
	Automation   string  `json:"automation"`
	Source       string  `json:"source"`
	SourceRef    string  `json:"source_ref"`
	Title        string  `json:"title"`
	Goal         string  `json:"goal"`
	Status       string  `json:"status"`
	WorktreeID   string  `json:"worktree_id,omitempty"`
	SessionID    string  `json:"session_id,omitempty"`
	VerifyPassed bool    `json:"verify_passed"`
	CostUSD      float64 `json:"cost_usd"`
	Error        string  `json:"error,omitempty"`
	CreatedAt    string  `json:"created_at"`
	UpdatedAt    string  `json:"updated_at"`
}

// ValidStatus reports whether s is one of the recognized QueueItem statuses.
func ValidStatus(s string) bool {
	switch s {
	case StatusQueued, StatusRunning, StatusReview, StatusMerged, StatusDismissed, StatusFailed:
		return true
	default:
		return false
	}
}

// QueuePath returns <stateDir>/automations/queue.json.
func QueuePath(stateDir string) string {
	return filepath.Join(stateDir, "automations", "queue.json")
}

// Queue provides thread-safe, atomic JSON persistence for the automation
// review queue with deduplication by (Automation, SourceRef).
type Queue struct {
	mu   sync.Mutex
	path string
}

// NewQueue returns a Queue backed by <stateDir>/automations/queue.json.
func NewQueue(stateDir string) *Queue {
	return &Queue{path: QueuePath(stateDir)}
}

// NewQueueAt returns a Queue backed by an explicit file path.
func NewQueueAt(path string) *Queue {
	return &Queue{path: path}
}

// Path returns the queue.json file path.
func (q *Queue) Path() string { return q.path }

// Load reads the current QueueFile from disk. If queue.json does not yet
// exist, it returns an empty QueueFile without error.
func (q *Queue) Load() (*QueueFile, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.loadLocked()
}

func (q *Queue) loadLocked() (*QueueFile, error) {
	raw, err := os.ReadFile(q.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return &QueueFile{Items: []QueueItem{}}, nil
		}
		return nil, fmt.Errorf("automations queue: read %s: %w", q.path, err)
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return &QueueFile{Items: []QueueItem{}}, nil
	}
	var qf QueueFile
	if err := json.Unmarshal(raw, &qf); err != nil {
		return nil, fmt.Errorf("automations queue: decode %s: %w", q.path, err)
	}
	if qf.Items == nil {
		qf.Items = []QueueItem{}
	}
	return &qf, nil
}

// Save atomically persists qf to disk.
func (q *Queue) Save(qf *QueueFile) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.saveLocked(qf)
}

func (q *Queue) saveLocked(qf *QueueFile) error {
	if qf == nil {
		qf = &QueueFile{}
	}
	if qf.Items == nil {
		qf.Items = []QueueItem{}
	}
	qf.UpdatedAt = time.Now().UTC().Format(time.RFC3339)

	dir := filepath.Dir(q.path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("automations queue: create dir %s: %w", dir, err)
	}
	data, err := json.MarshalIndent(qf, "", "  ")
	if err != nil {
		return fmt.Errorf("automations queue: encode JSON: %w", err)
	}
	data = append(data, '\n')
	if err := paths.WriteFileAtomic(q.path, data, 0o600); err != nil {
		return fmt.Errorf("automations queue: write %s: %w", q.path, err)
	}
	return nil
}

// HasItem reports whether an item with the same (automation, sourceRef) key is
// already stored in the queue.
func (q *Queue) HasItem(automation, sourceRef string) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	qf, err := q.loadLocked()
	if err != nil {
		return false, err
	}
	_, ok := findByDedupKey(qf.Items, automation, sourceRef)
	return ok, nil
}

func findByDedupKey(items []QueueItem, automation, sourceRef string) (QueueItem, bool) {
	auto := strings.TrimSpace(automation)
	ref := strings.TrimSpace(sourceRef)
	if ref == "" {
		return QueueItem{}, false
	}
	for _, it := range items {
		if it.Automation == auto && it.SourceRef == ref {
			return it, true
		}
	}
	return QueueItem{}, false
}

// Enqueue inserts item into queue.json atomically, deduplicating by
// (Automation, SourceRef). When an item with the same non-empty dedup key
// already exists, Enqueue returns (false, existingItem, nil) without writing.
func (q *Queue) Enqueue(item QueueItem) (created bool, stored QueueItem, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	qf, err := q.loadLocked()
	if err != nil {
		return false, QueueItem{}, err
	}

	item.Automation = strings.TrimSpace(item.Automation)
	item.Source = strings.TrimSpace(item.Source)
	item.SourceRef = strings.TrimSpace(item.SourceRef)
	item.Title, _ = redact.String(strings.TrimSpace(item.Title))
	item.Goal, _ = redact.String(item.Goal)
	item.Error, _ = redact.String(strings.TrimSpace(item.Error))

	if existing, ok := findByDedupKey(qf.Items, item.Automation, item.SourceRef); ok {
		return false, existing, nil
	}

	now := time.Now().UTC().Format(time.RFC3339)
	if strings.TrimSpace(item.ID) == "" {
		item.ID = "auto-" + uuid.NewString()[:8]
	}
	if !ValidStatus(item.Status) {
		item.Status = StatusQueued
	}
	if item.CreatedAt == "" {
		item.CreatedAt = now
	}
	item.UpdatedAt = now

	qf.Items = append(qf.Items, item)
	if err := q.saveLocked(qf); err != nil {
		return false, QueueItem{}, err
	}
	return true, item, nil
}

// Update finds the queue item by id, applies fn, refreshes UpdatedAt, redacts
// sensitive fields, and atomically writes queue.json.
func (q *Queue) Update(id string, fn func(*QueueItem)) (*QueueItem, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	qf, err := q.loadLocked()
	if err != nil {
		return nil, err
	}
	for i := range qf.Items {
		if qf.Items[i].ID == id {
			if fn != nil {
				fn(&qf.Items[i])
			}
			qf.Items[i].Title, _ = redact.String(qf.Items[i].Title)
			qf.Items[i].Goal, _ = redact.String(qf.Items[i].Goal)
			qf.Items[i].Error, _ = redact.String(qf.Items[i].Error)
			if !ValidStatus(qf.Items[i].Status) {
				return nil, fmt.Errorf("automations queue: invalid status %q", qf.Items[i].Status)
			}
			qf.Items[i].UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			updated := qf.Items[i]
			if err := q.saveLocked(qf); err != nil {
				return nil, err
			}
			return &updated, nil
		}
	}
	return nil, fmt.Errorf("automations queue: item %q not found", id)
}

// Get fetches a single QueueItem by id.
func (q *Queue) Get(id string) (*QueueItem, bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()

	qf, err := q.loadLocked()
	if err != nil {
		return nil, false, err
	}
	for i := range qf.Items {
		if qf.Items[i].ID == id {
			it := qf.Items[i]
			return &it, true, nil
		}
	}
	return nil, false, nil
}

// List returns queue items, optionally filtered to a single status.
func (q *Queue) List(statusFilter string) ([]QueueItem, error) {
	filter := strings.ToLower(strings.TrimSpace(statusFilter))
	if filter != "" && !ValidStatus(filter) {
		return nil, fmt.Errorf("automations queue: invalid status %q (valid: queued, running, review, merged, dismissed, failed)", statusFilter)
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	qf, err := q.loadLocked()
	if err != nil {
		return nil, err
	}
	out := make([]QueueItem, 0, len(qf.Items))
	for _, it := range qf.Items {
		if filter != "" && it.Status != filter {
			continue
		}
		out = append(out, it)
	}
	return out, nil
}
