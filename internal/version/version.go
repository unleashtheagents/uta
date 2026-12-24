package version

import (
	"runtime/debug"
	"strings"
)

var (
	Version = "dev"
	Commit  = "unknown"
	Date    = "unknown"
)

// Resolved returns (version, commit, date), falling back to Go build info
// embedded by `go install` / `go build` whenever ldflags left the package
// defaults intact.
func Resolved() (ver, commit, date string) {
	ver, commit, date = Version, Commit, Date
	if ver != "dev" && commit != "unknown" && date != "unknown" {
		return ver, commit, date
	}
	bi, ok := debug.ReadBuildInfo()
	if !ok || bi == nil {
		return ver, commit, date
	}
	return resolveFromBuildInfo(ver, commit, date, bi)
}

func resolveFromBuildInfo(ver, commit, date string, bi *debug.BuildInfo) (string, string, string) {
	if bi == nil {
		return ver, commit, date
	}
	if ver == "dev" && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		ver = strings.TrimPrefix(bi.Main.Version, "v")
	}
	var modified bool
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			if commit == "unknown" && s.Value != "" {
				rev := s.Value
				if len(rev) > 7 {
					rev = rev[:7]
				}
				commit = rev
			}
		case "vcs.time":
			if date == "unknown" && s.Value != "" {
				date = s.Value
			}
		case "vcs.modified":
			modified = s.Value == "true"
		}
	}
	if modified && commit != "unknown" && !strings.HasSuffix(commit, "-dirty") {
		commit += "-dirty"
	}
	return ver, commit, date
}

func String() string {
	v, c, d := Resolved()
	return v + " (" + c + ", " + d + ")"
}
