package raid

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A host with no software RAID and a host whose /proc/mdstat cannot be read
// look identical from here, and only one of them is fine. Reporting the second
// as the first is how a collector goes quiet for good with nobody able to say
// why.
func TestAnUnreadableMdstatIsNotAHostWithoutRaid(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(restore)

	// A directory: unlike a file without permissions, root cannot read it either.
	unreadable := filepath.Join(t.TempDir(), "mdstat")
	if err := os.Mkdir(unreadable, 0o750); err != nil {
		t.Fatalf("mkdir: %v", err)
	}

	c := newWithPath(nil, uuid.New(), "h", unreadable)
	if err := c.Collect(context.Background()); err != nil {
		t.Errorf("Collect returned %v; an unreadable file is reported, not fatal", err)
	}
	if !strings.Contains(buf.String(), "mdstat") {
		t.Errorf("nothing was said about the unreadable file: %s", buf.String())
	}

	// Once said, not repeated on every tick.
	before := strings.Count(buf.String(), "mdstat")
	_ = c.Collect(context.Background())
	if strings.Count(buf.String(), "mdstat") != before {
		t.Error("the warning repeats on every collection")
	}
}

// Absence is the normal case on most hosts and must stay silent.
func TestAMissingMdstatSaysNothing(t *testing.T) {
	var buf bytes.Buffer
	restore := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(restore)

	c := newWithPath(nil, uuid.New(), "h", filepath.Join(t.TempDir(), "absent"))
	if err := c.Collect(context.Background()); err != nil {
		t.Errorf("Collect returned %v for a host without software RAID", err)
	}
	if buf.Len() != 0 {
		t.Errorf("a host without software RAID produced a log line: %s", buf.String())
	}
}
