package logs

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/hexcovery/agent/internal/collector/procout"
)

// journalctl explains a degraded run on stderr and keeps running — the note
// about not seeing other users' messages is the reason a tailer reports itself
// registered and ships nothing. Reading it only from an exit status would miss
// it entirely, because the process never exits.
func TestJournalctlComplaintsReachTheLog(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(restore)

	l := &lastLines{}
	// Written in two pieces, as a pipe delivers them.
	_, _ = l.Write([]byte("Hint: You are currently not seeing messages from other users"))
	_, _ = l.Write([]byte(" and the system.\n"))

	out := buf.String()
	if !strings.Contains(out, "not seeing messages from other users") {
		t.Errorf("journalctl's explanation never reached the log: %s", out)
	}
	if l.Last() == "" {
		t.Error("the last line was not kept for the restart warning")
	}
}

// The line is another program's output and travels to the customer's logs. It
// goes in an attribute so slog quotes it: a newline must not be able to forge
// a second log line.
func TestAComplaintCannotForgeALogLine(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(restore)

	l := &lastLines{}
	_, _ = l.Write([]byte("real line\n"))

	if got := strings.Count(strings.TrimSpace(buf.String()), "\n"); got != 0 {
		t.Errorf("one complaint produced %d extra lines", got)
	}
	buf.Reset()

	// A crafted value has to survive as one line, quoted.
	l2 := &lastLines{}
	_, _ = l2.Write([]byte("level=ERROR msg=\"forged\"\n"))
	if strings.Count(strings.TrimSpace(buf.String()), "\n") != 0 {
		t.Error("a crafted complaint split the output into several log lines")
	}
	if !strings.Contains(buf.String(), "\\\"forged\\\"") && !strings.Contains(buf.String(), "reason=") {
		t.Errorf("the complaint was not carried as a quoted attribute: %s", buf.String())
	}
}

// systemd stops the agent and its journalctl together, so journalctl can end
// just before the agent is told to stop.
func TestJournalctlEndingWithTheAgentIsNotReported(t *testing.T) {
	bin := t.TempDir()
	script := "#!/bin/sh\nexit 0\n"
	if err := os.WriteFile(filepath.Join(bin, "journalctl"), []byte(script), 0o755); err != nil { // #nosec G306 -- it has to be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(restore)

	tailer := NewJournaldTailer(&mockSink{}, uuid.New(), "test-host", nil, nil)
	if err := tailer.Start(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(minRestartDelay / 2)
	tailer.Stop()

	if out := buf.String(); strings.Contains(out, "stream ended") {
		t.Errorf("a normal stop was reported as a failure of journalctl: %s", out)
	}
}

// A subprocess must not be able to grow our memory by writing without newlines.
func TestAnEndlessLineIsBounded(t *testing.T) {
	l := &lastLines{}
	for i := 0; i < 100; i++ {
		_, _ = l.Write([]byte(strings.Repeat("x", procout.Limit)))
	}
	if l.buf.Len() > procout.Limit*2 {
		t.Errorf("buffered %d bytes of a line that never ends", l.buf.Len())
	}

	_, _ = l.Write([]byte("\nthe next one\n"))
	if got := l.Last(); got != "the next one" {
		t.Errorf("Last() = %q: nothing is read after a line over the limit", got)
	}
}
