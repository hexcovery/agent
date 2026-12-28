//go:build unix

package logs

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A log directory is often owned by the service that writes to it —
// /var/log/postgresql belongs to postgres — so whoever takes over that service
// can put a name of their choosing next to the logs we tail. Pointed at a file
// the daemon may read (and with CAP_DAC_READ_SEARCH that is any file), a
// symlink turns a contained compromise into "read anything, delivered to the
// organization's Logs page".
func TestWatchFileRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(t.TempDir(), "shadow")
	if err := os.WriteFile(secret, []byte("root:$6$secret\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	link := filepath.Join(dir, "planted.log")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	real := filepath.Join(dir, "app.log")
	if err := os.WriteFile(real, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	tailer := newGlobTailer(t, filepath.Join(dir, "*.log"))
	tailer.discover()

	_, watchedLink := tailer.watchers[link]
	_, watchedReal := tailer.watchers[real]

	if watchedLink {
		t.Error("the symlink is being tailed: its target would leave the host")
	}
	if !watchedReal {
		t.Error("the regular file in the same directory is no longer tailed: discovery is broken")
	}
}

// An open on a FIFO with no writer blocks forever, and the call sits in the
// discovery loop, so one mkfifo in a tailed directory stops file log
// collection on the whole host until a restart.
func TestWatchFileRefusesFifoWithoutBlocking(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "planted.log")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	tailer := newGlobTailer(t, fifo)

	done := make(chan error, 1)
	go func() { done <- tailer.watchFile(fifo, &PathConfig{}) }()

	select {
	case err := <-done:
		if err == nil {
			t.Fatal("watchFile accepted a FIFO")
		}
		if !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("error = %q, want it to say the path is not a regular file", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watchFile blocked on a FIFO: the open must not wait for a writer")
	}
}

// A directory caught by a glob used to be opened and seeked, then failed on
// every read event for as long as it existed.
func TestWatchFileRefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "nested.log")
	if err := os.Mkdir(sub, 0o750); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	tailer := newGlobTailer(t, filepath.Join(dir, "*.log"))
	err := tailer.watchFile(sub, &PathConfig{})
	if err == nil {
		t.Fatal("watchFile accepted a directory")
	}
	if !strings.Contains(err.Error(), "not a regular file") {
		t.Errorf("error = %q, want it to say the path is not a regular file", err)
	}
}

// Discovery re-globs every 30s, so a path that stays refused would otherwise
// warn twice a minute for as long as it sits there. It is reported once, and
// again if it later becomes a file we do tail.
func TestRefusalIsReportedOnceAndRearms(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "planted.log")
	if err := os.Symlink(filepath.Join(t.TempDir(), "target"), link); err != nil {
		t.Fatalf("Symlink: %v", err)
	}
	tailer := newGlobTailer(t, filepath.Join(dir, "*.log"))

	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	tailer.discover()
	tailer.discover()
	tailer.discover()

	if got := strings.Count(buf.String(), "cannot watch log file"); got != 1 {
		t.Errorf("refusal reported %d times across three discovery passes, want 1", got)
	}

	// The path becomes a regular file: it is tailed, and a later refusal on the
	// same path is reported again rather than swallowed by the first one.
	if err := os.Remove(link); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := os.WriteFile(link, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer.discover()

	_, watched := tailer.watchers[link]
	reported := len(tailer.refused)

	if !watched {
		t.Error("the path is not tailed after it became a regular file")
	}
	if reported != 0 {
		t.Errorf("refused set holds %d paths after they became valid, want 0", reported)
	}
}

func newGlobTailer(t *testing.T, glob string) *FileTailer {
	t.Helper()
	tailer, err := NewFileTailer(&mockSink{}, uuid.New(), "test-host",
		[]PathConfig{{Path: glob}}, NewAutoParser(), nil)
	if err != nil {
		t.Fatalf("NewFileTailer: %v", err)
	}
	t.Cleanup(tailer.Stop)
	return tailer
}
