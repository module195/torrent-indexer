package consts

import (
	"runtime/debug"
	"testing"
)

func TestStampedRevision(t *testing.T) {
	sha := debug.BuildSetting{Key: "vcs.revision", Value: "fb7036112233445566778899aabbccddeeff0011"}
	for want, settings := range map[string][]debug.BuildSetting{
		"unknown":       {{Key: "GOOS", Value: "linux"}},
		"fb70361":       {sha, {Key: "vcs.modified", Value: "false"}},
		"fb70361-dirty": {sha, {Key: "vcs.modified", Value: "true"}},
	} {
		if got := stampedRevision(settings); got != want {
			t.Errorf("stampedRevision(%v) = %q, want %q", settings, got, want)
		}
	}
}
