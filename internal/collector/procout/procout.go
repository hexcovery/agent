// Package procout runs the system tools the agent reads from, and carries what
// they wrote to stderr into the message the operator actually reads.
//
// The agent runs on machines nobody can log into, and journalctl, systemctl
// and smartctl all explain themselves on stderr: "Failed to connect to bus",
// "Permission denied", "you may not see messages from other users". Reporting
// only the exit status throws the answer away and leaves an operator with
// "exit status 1".
package procout

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"time"
	"unicode/utf8"
)

// WaitDelay is how long to wait for a command's output to close once the
// command is over or its deadline has passed. A child of its own that inherited
// the pipe keeps it open, and without a bound the wait would last as long.
const WaitDelay = time.Second

// Output runs a command and returns what it wrote to stdout.
func Output(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...) //#nosec G204 -- no shell; callers pass a constant name and arguments of their own
	cmd.WaitDelay = WaitDelay
	return cmd.Output()
}

// Limit is how much of a subprocess's stderr travels with an error.
//
// These lines are written by another program and end up in the customer's own
// logs, so the size is ours to decide, not the subprocess's: os/exec retains
// ~64 KiB, journald truncates a line at 48 KiB, and slog's quoting can expand
// a control byte fourfold. The prefix is the part worth keeping — tools say
// what went wrong first and elaborate afterwards.
const Limit = 1024

// Reason returns the subprocess's own explanation, or "" when there is none.
//
// Pass the result as a log ATTRIBUTE, never concatenated into the message:
// slog quotes attribute values, so a newline stays a literal `\n` instead of
// becoming a second log line of the subprocess's choosing.
func Reason(err error) string {
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		// A command that never started (ErrNotFound) says so in its own error.
		return ""
	}
	return Clean(string(exitErr.Stderr))
}

// Clean bounds and sanitizes subprocess output for logging.
func Clean(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if len(s) > Limit {
		s = s[:Limit]
		// Do not end on half a rune: slog would quote the replacement and the
		// line would say less than it could.
		for s != "" && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}
