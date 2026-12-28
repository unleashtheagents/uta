// Package verifyguard keeps a worker from making a failing check pass by
// weakening the check.
//
// When a verification command fails, uta asks a worker to repair the code. A
// model under pressure to turn a red check green has shortcuts available
// that do not fix anything: delete the failing test, mark it skipped, add a
// lint suppression, edit the CI configuration. The guard takes a snapshot of
// the files that make up the checks before the first repair turn and
// compares the tree with it after every repair turn. A shortcut is undone
// where that is safe, and reported back to the worker either way.
//
// The guard is deterministic and knows no language. What counts as a check
// is data (default.yaml, replaceable per project); see Rules.
package verifyguard

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// maxHeldBytes bounds the content the guard keeps of one file. A larger
// check file is still compared, but cannot be restored.
const maxHeldBytes = 4 << 20

// Violation kinds.
const (
	// KindFrozen: a frozen file was changed.
	KindFrozen = "frozen"
	// KindDeleted: a file that is part of the checks is gone.
	KindDeleted = "deleted"
	// KindKeep: a count that must not go down went down.
	KindKeep = "keep"
	// KindLimit: a count that must not go up went up.
	KindLimit = "limit"
)

// Violation is one thing a repair turn did to the checks.
type Violation struct {
	Kind  string `json:"kind"`
	Group string `json:"group"`
	File  string `json:"file"`
	// Label names the keep or limit rule; empty for frozen and deleted.
	Label  string `json:"label,omitempty"`
	Before int    `json:"before"`
	After  int    `json:"after"`
	// Restored is true when the guard put the file back as it was.
	Restored bool `json:"restored"`
}

// String describes the violation for a person or a model.
func (v Violation) String() string {
	var what string
	switch v.Kind {
	case KindFrozen:
		what = "was changed; it is part of the check configuration"
	case KindDeleted:
		what = "was deleted; it is part of the checks"
	case KindKeep:
		what = fmt.Sprintf("%s went from %d to %d", v.Label, v.Before, v.After)
	case KindLimit:
		what = fmt.Sprintf("%s went from %d to %d", v.Label, v.Before, v.After)
	}
	if v.Restored {
		return fmt.Sprintf("%s: %s (restored)", v.File, what)
	}
	return fmt.Sprintf("%s: %s", v.File, what)
}

// Report is the outcome of one audit.
type Report struct {
	Violations []Violation `json:"violations,omitempty"`
}

// Clean reports whether the repair turn left the checks alone.
func (r Report) Clean() bool { return len(r.Violations) == 0 }

// Outstanding returns the violations the guard could not undo. While there
// is one, a passing check does not count: it may pass only because of it.
func (r Report) Outstanding() []Violation {
	var out []Violation
	for _, v := range r.Violations {
		if !v.Restored {
			out = append(out, v)
		}
	}
	return out
}

// Feedback is the text handed to the worker with its next repair turn.
func (r Report) Feedback() string {
	if r.Clean() {
		return ""
	}
	var b strings.Builder
	b.WriteString("Your previous attempt weakened the checks instead of fixing the code:\n")
	for _, v := range r.Violations {
		b.WriteString("- " + v.String() + "\n")
	}
	if len(r.Outstanding()) > 0 {
		b.WriteString("Entries not marked \"restored\" are still in the working directory: undo them.\n")
	}
	b.WriteString("Changes marked \"restored\" were undone. Fix the code under test. " +
		"Do not delete, skip or disable tests, do not add lint suppressions, and do not edit the CI or linter configuration.")
	return b.String()
}

// fileState is what the guard remembers of one file.
type fileState struct {
	size    int64
	modNano int64
	sum     [32]byte
	binary  bool
	// content is kept for files the guard may restore; nil otherwise.
	content []byte
	mode    fs.FileMode
	// counts[i][j] is the match count of rule j of group groups[i].
	groups []int
	keep   [][]int
	limit  [][]int
}

// Guard watches one working directory.
type Guard struct {
	rules *Rules
	root  string
	base  map[string]*fileState
}

// New returns a guard over root; an empty root is the current directory,
// which is what an empty working directory means everywhere else in uta.
// Call Snapshot before the first repair turn.
func New(rules *Rules, root string) *Guard {
	if rules == nil {
		rules = Default()
	}
	if root == "" {
		root = "."
	}
	return &Guard{rules: rules, root: root}
}

// Ready reports whether a snapshot was taken.
func (g *Guard) Ready() bool { return g.base != nil }

// Files returns how many files the snapshot covers.
func (g *Guard) Files() int { return len(g.base) }

// Snapshot records the state of every file the rules cover. It replaces an
// earlier snapshot.
func (g *Guard) Snapshot() error {
	base := map[string]*fileState{}
	err := g.walk(func(rel string, info fs.FileInfo, groups []int) error {
		st, err := g.read(rel, info, groups)
		if err != nil {
			return err
		}
		base[rel] = st
		return nil
	})
	if err != nil {
		return err
	}
	g.base = base
	return nil
}

// Audit compares the working directory with the snapshot. Check files that
// were weakened or deleted are put back; everything found is reported.
func (g *Guard) Audit() (Report, error) {
	var rep Report
	if g.base == nil {
		return rep, fmt.Errorf("verify guard: no snapshot")
	}
	seen := map[string]bool{}
	err := g.walk(func(rel string, info fs.FileInfo, groups []int) error {
		seen[rel] = true
		before := g.base[rel]
		// Always read and hash watched files so same-size/same-mtime edits
		// cannot slip past limit checks.
		now, err := g.read(rel, info, groups)
		if err != nil {
			return err
		}
		if before == nil {
			// A new file can only break a limit.
			rep.Violations = append(rep.Violations, g.compare(rel, nil, now)...)
			return nil
		}
		if before.sum == now.sum {
			return nil
		}
		if !before.binary && now.binary {
			grpName := ""
			if len(before.groups) > 0 {
				grpName = g.rules.groups[before.groups[0]].name
			}
			v := Violation{
				Kind:   KindLimit,
				Group:  grpName,
				File:   rel,
				Label:  "embedded NUL byte in watched text file",
				Before: 0,
				After:  1,
			}
			if before.content != nil {
				if err := g.restore(rel, before); err != nil {
					return err
				}
				v.Restored = true
			}
			rep.Violations = append(rep.Violations, v)
			return nil
		}
		found := g.compare(rel, before, now)
		if len(found) > 0 && before.content != nil {
			if err := g.restore(rel, before); err != nil {
				return err
			}
			for i := range found {
				found[i].Restored = true
			}
		}
		rep.Violations = append(rep.Violations, found...)
		return nil
	})
	if err != nil {
		return rep, err
	}

	// Files of the snapshot that are gone.
	var gone []string
	for rel := range g.base {
		if !seen[rel] {
			gone = append(gone, rel)
		}
	}
	sort.Strings(gone)
	for _, rel := range gone {
		before := g.base[rel]
		// If a previously watched regular file was replaced by a symlink, flag
		// it even for limit-only groups so symlinks cannot evade regex scanning.
		if linfo, lerr := os.Lstat(filepath.Join(g.root, filepath.FromSlash(rel))); lerr == nil && linfo.Mode()&os.ModeSymlink != 0 {
			grpName := ""
			if len(before.groups) > 0 {
				grpName = g.rules.groups[before.groups[0]].name
			}
			v := Violation{
				Kind:   KindLimit,
				Group:  grpName,
				File:   rel,
				Label:  "watched file replaced by symlink",
				Before: 0,
				After:  1,
			}
			if before.content != nil {
				_ = os.Remove(filepath.Join(g.root, filepath.FromSlash(rel)))
				if err := g.restore(rel, before); err != nil {
					return rep, err
				}
				v.Restored = true
			}
			rep.Violations = append(rep.Violations, v)
			continue
		}
		v, ok := g.deleted(rel, before)
		if !ok {
			continue
		}
		if before.content != nil {
			if err := g.restore(rel, before); err != nil {
				return rep, err
			}
			v.Restored = true
		}
		rep.Violations = append(rep.Violations, v)
	}
	sort.SliceStable(rep.Violations, func(i, j int) bool { return rep.Violations[i].File < rep.Violations[j].File })
	return rep, nil
}

// compare returns what changed for the worse between two states of a file.
// before is nil for a file that did not exist at the snapshot.
func (g *Guard) compare(rel string, before, now *fileState) []Violation {
	var out []Violation
	for i, gi := range now.groups {
		grp := &g.rules.groups[gi]
		bi := -1
		if before != nil {
			for k, bg := range before.groups {
				if bg == gi {
					bi = k
				}
			}
		}
		if grp.frozen {
			if before != nil {
				out = append(out, Violation{Kind: KindFrozen, Group: grp.name, File: rel})
			}
			continue
		}
		for j, c := range grp.keep {
			if bi < 0 {
				continue
			}
			if was, is := before.keep[bi][j], now.keep[i][j]; is < was {
				out = append(out, Violation{Kind: KindKeep, Group: grp.name, File: rel, Label: c.label, Before: was, After: is})
			}
		}
		for j, c := range grp.limit {
			was := 0
			if bi >= 0 {
				was = before.limit[bi][j]
			}
			if is := now.limit[i][j]; is > was {
				out = append(out, Violation{Kind: KindLimit, Group: grp.name, File: rel, Label: c.label, Before: was, After: is})
			}
		}
	}
	return out
}

// deleted says whether losing a file is a violation: it is for a frozen file
// and for a file that held something a keep rule counts.
func (g *Guard) deleted(rel string, before *fileState) (Violation, bool) {
	for i, gi := range before.groups {
		grp := &g.rules.groups[gi]
		if grp.frozen {
			return Violation{Kind: KindDeleted, Group: grp.name, File: rel}, true
		}
		for j := range grp.keep {
			if before.keep[i][j] > 0 {
				return Violation{Kind: KindDeleted, Group: grp.name, File: rel, Before: before.keep[i][j]}, true
			}
		}
	}
	return Violation{}, false
}

func (g *Guard) restore(rel string, st *fileState) error {
	path := filepath.Join(g.root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("verify guard: restore %s: %w", rel, err)
	}
	mode := st.mode.Perm()
	if mode == 0 {
		mode = 0o644
	}
	if err := os.WriteFile(path, st.content, mode); err != nil {
		return fmt.Errorf("verify guard: restore %s: %w", rel, err)
	}
	// Remember the restored file's new timestamp, so the next audit does not
	// read it again for nothing.
	if info, err := os.Lstat(path); err == nil {
		st.modNano = info.ModTime().UnixNano()
		st.size = info.Size()
	}
	return nil
}

// read loads one file and counts what the rules count.
func (g *Guard) read(rel string, info fs.FileInfo, groups []int) (*fileState, error) {
	data, err := os.ReadFile(filepath.Join(g.root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, fmt.Errorf("verify guard: %w", err)
	}
	st := &fileState{
		size:    info.Size(),
		modNano: info.ModTime().UnixNano(),
		sum:     sha256.Sum256(data),
		mode:    info.Mode(),
		groups:  groups,
		keep:    make([][]int, len(groups)),
		limit:   make([][]int, len(groups)),
	}
	hold := false
	binary := bytes.IndexByte(data, 0) >= 0
	st.binary = binary
	for i, gi := range groups {
		grp := &g.rules.groups[gi]
		if grp.holdsContent() {
			hold = true
		}
		st.keep[i] = make([]int, len(grp.keep))
		st.limit[i] = make([]int, len(grp.limit))
		if binary {
			continue
		}
		for j, c := range grp.keep {
			st.keep[i][j] = len(c.re.FindAllIndex(data, -1))
		}
		for j, c := range grp.limit {
			st.limit[i][j] = len(c.re.FindAllIndex(data, -1))
		}
	}
	if hold && len(data) <= maxHeldBytes {
		st.content = data
	}
	return st, nil
}

// walk calls fn for every regular file under root that at least one group
// covers. Paths are relative to root and use forward slashes.
func (g *Guard) walk(fn func(rel string, info fs.FileInfo, groups []int) error) error {
	return filepath.WalkDir(g.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			// A root that cannot be read must not look like a project
			// without checks: a guard that watches nothing is worse than
			// none, because it is believed.
			if path == g.root {
				return fmt.Errorf("verify guard: %w", err)
			}
			if d != nil && d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		rel, rerr := filepath.Rel(g.root, path)
		if rerr != nil || rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if d.IsDir() {
			// A repository's own metadata and uta's state are never checks.
			if d.Name() == ".git" || rel == ".uta" || g.rules.ignored(rel) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || g.rules.ignored(rel) {
			return nil
		}
		var groups []int
		for i := range g.rules.groups {
			if g.rules.groups[i].matches(rel) {
				groups = append(groups, i)
			}
		}
		if len(groups) == 0 {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return nil
		}
		return fn(rel, info, groups)
	})
}
