package sandbox

import (
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
)

// The sandbox does not hide the working directory: a model has to read the
// project to work on it. But a project often holds files that are not for
// a model's provider, a .env above all, and nobody decided that those
// should be readable: nobody thought of them. Hiding them by default would
// break every test suite that loads its .env. So they are found and named,
// and the operator decides: deny_read hides a file, read accepts it.

// secretScanLimits bound the search of one working directory. It runs at
// the start of a run, so it has to be quick in a directory of any size;
// where it stops early it says so.
var (
	secretScanEntries = 50000
	secretScanFound   = 100
)

// SecretFiles are the files in a working directory that look like secrets
// and that a command, and the file tools, can read without any rule having
// said so.
type SecretFiles struct {
	// Files are relative to the working directory, with forward slashes.
	Files []string `json:"files"`
	// Partial is set when the search stopped before it had seen everything.
	Partial bool `json:"partial,omitempty"`
}

// secretName reports whether a file name is on the list of names that
// usually hold secrets. A pattern that starts with "!" takes a name off the
// list, wherever it stands.
func secretName(patterns []string, name string) bool {
	name = strings.ToLower(name)
	found := false
	for _, pat := range patterns {
		except := strings.HasPrefix(pat, "!")
		ok, _ := path.Match(strings.ToLower(strings.TrimPrefix(pat, "!")), name)
		switch {
		case ok && except:
			return false
		case ok:
			found = true
		}
	}
	return found
}

// secretFiles searches the working directory, the nearest files first: a
// secret is rarely deep in a tree, and what fills a tree (dependencies,
// build output) is. Directories the rules hide are not entered, and
// symbolic links are not followed: what a link leads to has rules of its
// own.
func (p *Policy) secretFiles(patterns []string) SecretFiles {
	var out SecretFiles
	if len(patterns) == 0 || p.Workdir == "" {
		return out
	}
	seen := 0
	for level := []string{p.Workdir}; len(level) > 0; {
		var next []string
		for _, dir := range level {
			entries, err := os.ReadDir(dir)
			if err != nil {
				continue
			}
			for _, entry := range entries {
				if seen++; seen > secretScanEntries || len(out.Files) >= secretScanFound {
					out.Partial = true
					sort.Strings(out.Files)
					return out
				}
				full := filepath.Join(dir, entry.Name())
				switch {
				case entry.Type()&os.ModeSymlink != 0:
				case entry.IsDir():
					if p.Readable(full) {
						next = append(next, full)
					}
				case entry.Type().IsRegular() && secretName(patterns, entry.Name()):
					if p.unnoticed(full) {
						if info, err := entry.Info(); err == nil && info.Size() > 0 {
							rel, _ := filepath.Rel(p.Workdir, full)
							out.Files = append(out.Files, filepath.ToSlash(rel))
						}
					}
				}
			}
		}
		level = next
	}
	sort.Strings(out.Files)
	return out
}

// unnoticed reports whether target can be read only because no rule says
// anything about reading it. A file a rule hides cannot be read, and a file
// a rule makes readable was decided about.
func (p *Policy) unnoticed(target string) bool {
	allowed, by := p.decideRead(target)
	return allowed && (by == nil || by.kind == kindWrite && !p.hides(target))
}
