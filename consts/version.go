package consts

import "runtime/debug"

// These will be injected via -ldflags at build time
var (
	gitSha string = "unknown"
	gitTag string = "unknown"
)

// GetBuildInfo returns what -ldflags injected (the release binaries) or, for
// a plain "go build" such as the Dockerfile's, the commit Go stamps from .git.
func GetBuildInfo() map[string]string {
	revision := gitSha
	if info, ok := debug.ReadBuildInfo(); ok && revision == "unknown" {
		revision = stampedRevision(info.Settings)
	}
	return map[string]string{
		"revision": revision,
		"version":  gitTag,
	}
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
