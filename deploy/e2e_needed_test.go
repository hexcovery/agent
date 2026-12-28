package deploy

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// e2e-needed.sh decides whether edge runs the package e2e: anything it cannot
// establish must answer "run it".
func TestE2ENeededComparesWithThePublishedCommit(t *testing.T) {
	script, err := filepath.Abs("packaging/e2e-needed.sh")
	if err != nil {
		t.Fatal(err)
	}
	repo, bin := t.TempDir(), t.TempDir()
	marker := filepath.Join(t.TempDir(), "edge-commit")

	// A curl that serves the marker file, or fails as curl -f does on a 404.
	stub := "#!/bin/sh\nwhile [ $# -gt 0 ]; do [ \"$1\" = -o ] && out=$2; shift; done\n" +
		"[ -f \"$MARKER\" ] || exit 22\ncp \"$MARKER\" \"$out\"\n"
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}

	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	commit := func(path, content string) string {
		t.Helper()
		full := filepath.Join(repo, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		git("add", path)
		git("commit", "-q", "-m", path)
		return git("rev-parse", "HEAD")
	}
	needed := func() string {
		t.Helper()
		cmd := exec.Command("sh", script, "https://example.invalid/edge-commit")
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), "PATH="+bin+":"+os.Getenv("PATH"), "MARKER="+marker)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("e2e-needed.sh: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	publish := func(sha string) {
		t.Helper()
		if err := os.WriteFile(marker, []byte(sha+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	git("init", "-q")
	published := commit("deploy/install.sh", "v1")

	if got := needed(); got != "e2e=true" {
		t.Errorf("no marker: %s, want e2e=true", got)
	}
	publish("not a commit")
	if got := needed(); got != "e2e=true" {
		t.Errorf("a marker holding no commit: %s, want e2e=true", got)
	}
	publish(strings.Repeat("a", 40))
	if got := needed(); got != "e2e=true" {
		t.Errorf("a marker naming a commit not in the clone: %s, want e2e=true", got)
	}

	publish(published)
	commit("internal/collector/x.go", "code")
	if got := needed(); got != "e2e=false" {
		t.Errorf("a code-only change: %s, want e2e=false", got)
	}
	// A packaging change in a run GitHub dropped is still seen from a later push.
	commit("deploy/packaging/postinstall.sh", "changed")
	commit("internal/collector/x.go", "more code")
	if got := needed(); got != "e2e=true" {
		t.Errorf("a packaging change since the published commit: %s, want e2e=true", got)
	}
}
