package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// `hexcovery-agent version` without a dash is what people try first, and Go's
// flag package silently ignores positional arguments — left to it, `version` or
// an unknown subcommand would start a second agent on a host that already runs
// one, under the same host id.
func TestBareArgumentsDoNotStartAnAgent(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "agent")
	// No VCS stamp: git refuses a checkout owned by another user, as in a container.
	if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}

	out, err := exec.Command(bin, "version").CombinedOutput()
	if err != nil {
		t.Errorf("`version` exited %v: %s", err, out)
	}
	if strings.Contains(string(out), "starting") {
		t.Errorf("`version` started the agent: %s", out)
	}

	out, err = exec.Command(bin, "status").CombinedOutput()
	if err == nil {
		t.Error("an unknown argument was accepted")
	}
	if !strings.Contains(string(out), "status") {
		t.Errorf("the error does not name the argument it did not understand: %s", out)
	}
	if strings.Contains(string(out), "starting") {
		t.Errorf("an unknown argument started the agent: %s", out)
	}
}
