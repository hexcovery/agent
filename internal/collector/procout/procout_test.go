package procout

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// A child left behind keeps the pipe open: the command's own output comes back
// without waiting for it.
func TestOutputDoesNotWaitForAChildLeftBehind(t *testing.T) {
	start := time.Now()
	out, err := Output(t.Context(), "sh", "-c", "sleep 20 & echo done")
	if took := time.Since(start); took > 10*time.Second {
		t.Fatalf("Output waited %s for the child", took)
	}
	if string(out) != "done\n" {
		t.Errorf("output = %q (%v), want what the command wrote", out, err)
	}
}

func TestReasonCarriesTheSubprocessExplanation(t *testing.T) {
	err := &exec.ExitError{Stderr: []byte("Failed to connect to bus: No such file or directory\n")}
	if got := Reason(err); got != "Failed to connect to bus: No such file or directory" {
		t.Errorf("Reason = %q", got)
	}
	if got := Reason(errors.New("plain")); got != "" {
		t.Errorf("a non-exit error produced %q, want empty", got)
	}
	// A process killed by a deadline exits with an empty Stderr; appending an
	// empty reason to a message would only add a dangling separator.
	if got := Reason(&exec.ExitError{}); got != "" {
		t.Errorf("an empty stderr produced %q, want empty", got)
	}
}

// These bytes come from another program and land in the customer's logs. The
// size has to be ours: os/exec keeps ~64 KiB and journald truncates a line
// well before that, so an unbounded pass-through loses the message it was
// meant to carry.
func TestCleanBoundsWhatASubprocessCanPutInOurLogs(t *testing.T) {
	long := Clean(strings.Repeat("x", Limit*4))
	if len(long) > Limit+len("…") {
		t.Errorf("clean output is %d bytes, want at most %d", len(long), Limit+len("…"))
	}
	if !strings.HasSuffix(long, "…") {
		t.Error("truncation is not marked, so the reader cannot tell the reason was cut")
	}

	// Truncating mid-rune would leave invalid UTF-8, which slog quotes wholesale.
	cut := Clean(strings.Repeat("è", Limit))
	if !utf8.ValidString(strings.TrimSuffix(cut, "…")) {
		t.Error("truncation split a rune")
	}
}
