//go:build unix

package sandbox

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
)

// A sandbox made of mounts can only protect a directory that exists. uta's
// project directory (<workdir>/.uta) must be protected even where it does
// not exist yet: a command that could create it could put a permissions
// file with hooks there, and uta would run those unconfined the next time.
//
// holdDir makes sure dir exists while a command runs. When it has to create
// the directory it creates a placeholder: a directory with the sticky bit
// set that contains one marker file per command using it. The last command
// to finish removes it again, so a run leaves nothing behind. Several uta
// processes may do this in the same directory at once; every step is a
// single file system operation that either happens or fails.

const holdPrefix = ".sandbox-hold-"

// placeholderMode marks a directory as one of ours. The sticky bit has no
// business on a project's .uta directory otherwise.
const placeholderMode = 0o755 | os.ModeSticky

var holdSeq atomic.Int64

// holdDir returns a function to call when the command has finished.
func holdDir(dir string) (release func(), err error) {
	for range 50 {
		info, err := os.Lstat(dir)
		switch {
		case err == nil && info.Mode()&os.ModeSymlink != 0:
			return nil, fmt.Errorf("%s is a symbolic link; the sandbox cannot keep a command from replacing it", dir)
		case err == nil && !info.IsDir():
			return nil, fmt.Errorf("%s is not a directory", dir)
		case err == nil && info.Mode()&os.ModeSticky == 0:
			return func() {}, nil // a real directory: it is there, and stays
		case err == nil:
			// A placeholder of another command. Join it.
			reapStaleHolds(dir)
			marker, err := createHold(dir)
			if err != nil {
				continue // it was removed in between
			}
			return releaseHold(dir, marker), nil
		case errors.Is(err, os.ErrNotExist):
			// Build the placeholder next to its place, marker included, and
			// move it there in one step, so nobody ever sees it empty.
			tmp, err := os.MkdirTemp(filepath.Dir(dir), ".uta-hold-")
			if err != nil {
				return nil, err
			}
			marker, err := createHold(tmp)
			if err == nil {
				err = os.Chmod(tmp, placeholderMode)
			}
			if err == nil {
				err = os.Rename(tmp, dir)
			}
			if err != nil {
				_ = os.RemoveAll(tmp)
				if _, statErr := os.Lstat(dir); statErr == nil {
					continue // somebody else was faster
				}
				return nil, err
			}
			return releaseHold(dir, filepath.Join(dir, filepath.Base(marker))), nil
		default:
			return nil, err
		}
	}
	return nil, fmt.Errorf("could not secure %s: it keeps appearing and disappearing", dir)
}

func createHold(dir string) (string, error) {
	name := fmt.Sprintf("%s%d-%d", holdPrefix, os.Getpid(), holdSeq.Add(1))
	marker := filepath.Join(dir, name)
	f, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return "", err
	}
	return marker, f.Close()
}

func releaseHold(dir, marker string) func() {
	return func() {
		_ = os.Remove(marker)
		// Removes the placeholder only when no other command holds it: a
		// directory that is not empty is not removed.
		_ = os.Remove(dir)
	}
}

// reapStaleHolds removes the markers of processes that no longer exist, so
// that a uta that was killed does not leave a placeholder behind forever.
func reapStaleHolds(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), holdPrefix)
		if !ok {
			continue
		}
		pidText, _, _ := strings.Cut(rest, "-")
		pid, err := strconv.Atoi(pidText)
		if err != nil || pid <= 0 || pid == os.Getpid() {
			continue
		}
		if errors.Is(syscall.Kill(pid, 0), syscall.ESRCH) {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

var (
	fileHoldMu sync.Mutex
	fileHolds  = map[string]int{}
)

// holdFile makes sure file exists while a command runs so bubblewrap can
// bind-mount it read-only (e.g., .git/config.worktree). A real existing file
// is left untouched; a missing file gets an empty read-only placeholder that
// is removed once the last command holding it finishes.
func holdFile(file string) (release func(), err error) {
	file = filepath.Clean(file)
	fileHoldMu.Lock()
	defer fileHoldMu.Unlock()

	if fileHolds[file] > 0 {
		if info, statErr := os.Lstat(file); statErr == nil && info.Mode().IsRegular() {
			fileHolds[file]++
			return releaseFileHold(file), nil
		}
		delete(fileHolds, file)
	}
	info, err := os.Lstat(file)
	switch {
	case err == nil && info.Mode()&os.ModeSymlink != 0:
		return nil, fmt.Errorf("%s is a symbolic link; the sandbox cannot keep a command from replacing it", file)
	case err == nil && info.IsDir():
		return nil, fmt.Errorf("%s is a directory", file)
	case err == nil:
		return func() {}, nil // a real file: already there, stays untouched
	case errors.Is(err, os.ErrNotExist):
		f, openErr := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o444)
		if openErr != nil {
			if errors.Is(openErr, os.ErrExist) {
				if st, stErr := os.Lstat(file); stErr == nil && st.Mode().IsRegular() {
					return func() {}, nil
				}
			}
			return nil, openErr
		}
		if closeErr := f.Close(); closeErr != nil {
			_ = os.Remove(file)
			return nil, closeErr
		}
		fileHolds[file] = 1
		return releaseFileHold(file), nil
	default:
		return nil, err
	}
}

func releaseFileHold(file string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			fileHoldMu.Lock()
			defer fileHoldMu.Unlock()
			fileHolds[file]--
			if fileHolds[file] <= 0 {
				delete(fileHolds, file)
				if info, err := os.Lstat(file); err == nil && info.Mode().IsRegular() && info.Size() == 0 {
					_ = os.Remove(file)
				}
			}
		})
	}
}

// isolateProcess gives the command a session of its own. It then has no
// controlling terminal, so it cannot type into the terminal uta was started
// from, and it leads a process group that can be stopped as a whole.
func isolateProcess(attr *syscall.SysProcAttr) *syscall.SysProcAttr {
	if attr == nil {
		attr = &syscall.SysProcAttr{}
	}
	attr.Setsid = true
	return attr
}

// killGroup stops the command and everything it started.
func killGroup(pid int) error {
	if err := syscall.Kill(-pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	return nil
}
