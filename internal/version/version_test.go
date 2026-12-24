package version

import (
	"runtime/debug"
	"testing"
)

func TestResolveFromBuildInfo_PopulatesMissingDefaults(t *testing.T) {
	bi := &debug.BuildInfo{
		Main: debug.Module{Version: "v0.18.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "71ffe24abcdef1234567890"},
			{Key: "vcs.time", Value: "2026-11-27T16:54:48Z"},
			{Key: "vcs.modified", Value: "true"},
		},
	}
	v, c, d := resolveFromBuildInfo("dev", "unknown", "unknown", bi)
	if v != "0.18.0" {
		t.Errorf("version = %q, want 0.18.0", v)
	}
	if c != "71ffe24-dirty" {
		t.Errorf("commit = %q, want 71ffe24-dirty", c)
	}
	if d != "2026-11-27T16:54:48Z" {
		t.Errorf("date = %q, want 2026-11-27T16:54:48Z", d)
	}
}

func TestResolveFromBuildInfo_PreservesLdflags(t *testing.T) {
	bi := &debug.BuildInfo{
		Main: debug.Module{Version: "v0.99.0"},
		Settings: []debug.BuildSetting{
			{Key: "vcs.revision", Value: "aaaaaaa"},
			{Key: "vcs.time", Value: "2026-01-01T00:00:00Z"},
		},
	}
	v, c, d := resolveFromBuildInfo("0.18.0", "71ffe24", "2026-11-27T16:54:48Z", bi)
	if v != "0.18.0" || c != "71ffe24" || d != "2026-11-27T16:54:48Z" {
		t.Errorf("ldflags overwritten: got (%q, %q, %q)", v, c, d)
	}
}
