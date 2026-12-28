package consts

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"strings"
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

// The time is there even when nothing injected it.
func TestGetBuildInfo(t *testing.T) {
	if b := GetBuildInfo(); b["time"] != "unknown" || b["revision"] == "" || b["version"] != "unknown" {
		t.Errorf("plain build: %v", b)
	}
	oldSha, oldTime := gitSha, buildTime
	t.Cleanup(func() { gitSha, buildTime = oldSha, oldTime })
	gitSha, buildTime = "fb70361", "2026-12-28T01:02:03Z"
	if b := GetBuildInfo(); b["revision"] != gitSha || b["time"] != buildTime {
		t.Errorf("injected: %v", b)
	}
	if got := VersionLine(); got != "commit fb70361, built 2026-12-28T01:02:03Z" {
		t.Errorf("VersionLine() = %q", got)
	}
}

// docker/git-sha.sh finds the commit the image is built from.
func TestGitShaScript(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	script, err := filepath.Abs("../docker/git-sha.sh")
	if err != nil {
		t.Fatal(err)
	}
	const sha, other = "fb7036112233445566778899aabbccddeeff0011", "0123456789abcdef0123456789abcdef01234567"
	// a git that answers, and one that refuses ("dubious ownership")
	gitOK, gitFails := t.TempDir(), t.TempDir()
	for dir, body := range map[string]string{gitOK: "echo fb703611", gitFails: "echo fatal >&2; exit 128"} {
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, arg, git string
		files          map[string]string // inside .git
		want           string
	}{
		{"argument first", other, gitOK, nil, "0123456"},
		{"argument that is not a commit", "main; rm x", gitOK, nil, "fb70361"},
		{"short argument", "abc", gitOK, nil, "fb70361"},
		{"git", "", gitOK, map[string]string{"HEAD": other}, "fb70361"},
		{"detached HEAD", "", gitFails, map[string]string{"HEAD": sha + "\n"}, "fb70361"},
		{"branch", "", gitFails, map[string]string{"HEAD": "ref: refs/heads/main\n", "refs/heads/main": sha + "\n", "packed-refs": other + " refs/heads/main\n"}, "fb70361"},
		{"packed branch", "", gitFails, map[string]string{"HEAD": "ref: refs/heads/main\n", "packed-refs": "# pack-refs with: peeled\n" + other + " refs/heads/main2\n" + sha + " refs/heads/main\n"}, "fb70361"},
		{"branch without commit", "", gitFails, map[string]string{"HEAD": "ref: refs/heads/main\n"}, "unknown"},
		{"no .git", "", gitFails, nil, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, body := range c.files {
				path := filepath.Join(dir, ".git", name)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cmd := exec.Command(sh, script, c.arg)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "PATH="+c.git+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.Output()
			if got := strings.TrimSpace(string(out)); err != nil || got != c.want {
				t.Errorf("printed %q (%v), want %q", got, err, c.want)
			}
		})
	}
}
