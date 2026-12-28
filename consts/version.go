package consts

import "runtime/debug"

// These will be injected via -ldflags at build time
var (
	gitSha    string = "unknown"
	gitTag    string = "unknown"
	buildTime string = "unknown" // RFC 3339, UTC
)

// GetBuildInfo returns what -ldflags injected (the release binaries and the
// Dockerfile). For a plain "go build" the revision is the commit Go stamps
// from .git, and the time is "unknown".
func GetBuildInfo() map[string]string {
	revision := gitSha
	if info, ok := debug.ReadBuildInfo(); ok && revision == "unknown" {
		revision = stampedRevision(info.Settings)
	}
	return map[string]string{
		"revision": revision,
		"version":  gitTag,
		"time":     buildTime,
	}
}

// VersionLine is what the -version option prints.
func VersionLine() string {
	b := GetBuildInfo()
	return "commit " + b["revision"] + ", built " + b["time"]
}

func stampedRevision(settings []debug.BuildSetting) string {
	revision, dirty := "", false
	for _, s := range settings {
		switch s.Key {
		case "vcs.revision":
			revision = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	if revision == "" {
		return "unknown"
	}
	revision = revision[:min(len(revision), 7)]
	if dirty {
		revision += "-dirty"
	}
	return revision
}
