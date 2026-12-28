package logs

import (
	"bufio"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
)

type mockSink struct {
	mu   sync.Mutex
	logs []*collector.Message
}

func (m *mockSink) Send(msg *collector.Message) {
	m.mu.Lock()
	m.logs = append(m.logs, msg)
	m.mu.Unlock()
}

func (m *mockSink) LogCount() int {
	return len(m.Messages())
}

// Messages returns every log body received so far, in arrival order.
func (m *mockSink) Messages() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, msg := range m.logs {
		for _, entry := range msg.Logs {
			out = append(out, entry.Message)
		}
	}
	return out
}

// waitFor polls cond until it holds or the deadline passes. fsnotify delivery
// is asynchronous, so tests that go through the real watcher wait this way
// instead of sleeping a fixed amount.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func appendTo(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("OpenFile: %v", err)
	}
	if _, err := f.WriteString(s); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
}

// openWatcher builds a tailer and a watcher over path with no fsnotify in the
// loop, so readNewLines can be driven synchronously from the test.
func openWatcher(t *testing.T, path string) (*FileTailer, *fileWatcher, *mockSink) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { f.Close() })
	sink := &mockSink{}
	tailer := &FileTailer{sink: sink, host: "test-host", hostIDBin: []byte{1}, parser: NewAutoParser()}
	fw := &fileWatcher{path: path, file: f, reader: bufio.NewReader(f)}
	return tailer, fw, sink
}

func assertMessages(t *testing.T, sink *mockSink, want ...string) {
	t.Helper()
	got := sink.Messages()
	if len(got) != len(want) {
		t.Fatalf("messages = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("message[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// A write event that carries complete lines followed by an unterminated tail
// must deliver the complete lines now and keep only the tail buffered.
func TestReadNewLinesSendsCompleteLinesBeforePartial(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	appendTo(t, logFile, "line one\nline two\ntrailing")
	tailer.readNewLines(fw)
	assertMessages(t, sink, "line one", "line two")
	if string(fw.partial) != "trailing" {
		t.Errorf("partial = %q, want %q", fw.partial, "trailing")
	}

	appendTo(t, logFile, " end\n")
	tailer.readNewLines(fw)
	assertMessages(t, sink, "line one", "line two", "trailing end")
	if len(fw.partial) != 0 {
		t.Errorf("partial = %q, want empty after the line completed", fw.partial)
	}
}

// A line longer than maxLineBytes is delivered truncated and flagged; the
// rest of it is discarded and the following line is intact.
func TestReadNewLinesTruncatesOversizedLine(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	huge := strings.Repeat("x", maxLineBytes+1000)
	if err := os.WriteFile(logFile, []byte(huge+"\nnext\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	tailer.readNewLines(fw)

	got := sink.Messages()
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2", len(got))
	}
	if len(got[0]) != maxLineBytes {
		t.Errorf("truncated message length = %d, want %d", len(got[0]), maxLineBytes)
	}
	if got[1] != "next" {
		t.Errorf("message after the oversized line = %q, want %q", got[1], "next")
	}
	first := sink.logs[0].Logs[0]
	if first.Attributes["log.truncated"] != "true" {
		t.Errorf("truncated entry must carry log.truncated=true, got %q", first.Attributes["log.truncated"])
	}
	if _, ok := sink.logs[0].Logs[1].Attributes["log.truncated"]; ok {
		t.Error("intact line must not carry log.truncated")
	}
}

// An oversized line arriving across several write events must never hold
// more than maxLineBytes in memory, and is still delivered once terminated.
func TestReadNewLinesOversizedLineAcrossReads(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	appendTo(t, logFile, strings.Repeat("a", maxLineBytes+50_000))
	tailer.readNewLines(fw)
	if got := sink.LogCount(); got != 0 {
		t.Fatalf("LogCount before the line ends = %d, want 0", got)
	}
	if len(fw.partial) > maxLineBytes {
		t.Fatalf("buffered partial = %d bytes, must not exceed %d", len(fw.partial), maxLineBytes)
	}

	appendTo(t, logFile, strings.Repeat("b", 50_000)+"\ntail\n")
	tailer.readNewLines(fw)
	got := sink.Messages()
	if len(got) != 2 {
		t.Fatalf("got %d messages, want 2", len(got))
	}
	if len(got[0]) != maxLineBytes || strings.ContainsRune(got[0], 'b') {
		t.Errorf("truncated message must keep only the first %d bytes", maxLineBytes)
	}
	if got[1] != "tail" {
		t.Errorf("message after the oversized line = %q, want %q", got[1], "tail")
	}
}

// A burst is delivered in bounded batches instead of one message holding
// everything read up to EOF.
func TestReadNewLinesFlushesEveryNLines(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	var b strings.Builder
	for i := 0; i < flushEveryLines*2+200; i++ {
		b.WriteString("line\n")
	}
	if err := os.WriteFile(logFile, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	tailer.readNewLines(fw)

	if got := sink.LogCount(); got != flushEveryLines*2+200 {
		t.Fatalf("LogCount = %d, want %d", got, flushEveryLines*2+200)
	}
	sizes := make([]int, 0, len(sink.logs))
	for _, m := range sink.logs {
		sizes = append(sizes, len(m.Logs))
	}
	want := []int{flushEveryLines, flushEveryLines, 200}
	if len(sizes) != len(want) {
		t.Fatalf("batch sizes = %v, want %v", sizes, want)
	}
	for i := range want {
		if sizes[i] != want[i] {
			t.Errorf("batch sizes = %v, want %v", sizes, want)
			break
		}
	}
}

func TestReadNewLinesFlushesOnBytes(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	lineSize := flushEveryBytes/5 + 1 // five lines cross the threshold
	var b strings.Builder
	for i := 0; i < 7; i++ {
		b.WriteString(strings.Repeat("y", lineSize))
		b.WriteByte('\n')
	}
	if err := os.WriteFile(logFile, []byte(b.String()), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	tailer.readNewLines(fw)

	if got := sink.LogCount(); got != 7 {
		t.Fatalf("LogCount = %d, want 7", got)
	}
	// 5 lines reach the byte threshold and flush; the remaining 2 follow.
	if len(sink.logs) != 2 || len(sink.logs[0].Logs) != 5 || len(sink.logs[1].Logs) != 2 {
		sizes := make([]int, 0, len(sink.logs))
		for _, m := range sink.logs {
			sizes = append(sizes, len(m.Logs))
		}
		t.Fatalf("batch sizes = %v, want [5 2]", sizes)
	}
}

// The runtime splits container log lines over 16 KiB into chunks flagged P
// and a final F. They come back as one entry per stream, stamped with the
// first chunk's timestamp; other streams interleave freely.
func TestReadNewLinesJoinsCRIPartialLines(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "0.log")
	content := "2024-01-15T10:30:00.000000001Z stdout P first \n" +
		"2024-01-15T10:30:00.000000002Z stderr F other stream\n" +
		"2024-01-15T10:30:00.000000003Z stdout P second \n" +
		"2024-01-15T10:30:00.000000004Z stdout F third\n"
	if err := os.WriteFile(logFile, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)
	tailer.parser = NewCRIParser()

	tailer.readNewLines(fw)

	assertMessages(t, sink, "other stream", "first second third")
	joined := sink.logs[0].Logs[1]
	if joined.Attributes["log.iostream"] != "stdout" {
		t.Errorf("log.iostream = %q, want stdout", joined.Attributes["log.iostream"])
	}
	if want := time.Date(2024, 1, 15, 10, 30, 0, 1, time.UTC).UnixNano(); joined.TimestampUnixNano != want {
		t.Errorf("joined timestamp = %d, want the first chunk's %d", joined.TimestampUnixNano, want)
	}
	if _, ok := joined.Attributes["log.truncated"]; ok {
		t.Error("a line reassembled under the cap must not be flagged truncated")
	}
}

func TestReadNewLinesCRIPartialWaitsForFinalChunk(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "0.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)
	tailer.parser = NewCRIParser()

	appendTo(t, logFile, "2024-01-15T10:30:00Z stdout P head\n")
	tailer.readNewLines(fw)
	if got := sink.LogCount(); got != 0 {
		t.Fatalf("LogCount with the line still open = %d, want 0", got)
	}

	appendTo(t, logFile, "2024-01-15T10:30:01Z stdout F tail\n")
	tailer.readNewLines(fw)
	assertMessages(t, sink, "headtail")
}

func TestReadNewLinesCRIPartialCap(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "0.log")
	content := "2024-01-15T10:30:00Z stdout P " + strings.Repeat("a", maxLineBytes) + "\n" +
		"2024-01-15T10:30:00Z stdout P " + strings.Repeat("b", 100) + "\n" +
		"2024-01-15T10:30:00Z stdout F end\n"
	if err := os.WriteFile(logFile, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)
	tailer.parser = NewCRIParser()

	tailer.readNewLines(fw)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]
	if len(entry.Message) != maxLineBytes {
		t.Errorf("reassembled message length = %d, want %d", len(entry.Message), maxLineBytes)
	}
	if entry.Attributes["log.truncated"] != "true" {
		t.Error("a reassembled line over the cap must carry log.truncated=true")
	}
}

// A proto string field must be valid UTF-8 or the whole export batch fails
// to marshal: binary bytes in a log line, or a cap that lands inside a
// multi-byte rune, must never reach the wire as they are.
func TestReadNewLinesKeepsMessagesValidUTF8(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	content := []byte("bad \xff\xfe bytes\n")
	content = append(content, []byte(strings.Repeat("é", maxLineBytes/2)+"é\nnext\n")...) // cap splits the last é
	if err := os.WriteFile(logFile, content, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	tailer.readNewLines(fw)

	got := sink.Messages()
	if len(got) != 3 {
		t.Fatalf("got %d messages, want 3", len(got))
	}
	for i, m := range got {
		if !utf8.ValidString(m) {
			t.Errorf("message[%d] is not valid UTF-8", i)
		}
	}
	// A run of invalid bytes collapses into one replacement character.
	if got[0] != "bad � bytes" {
		t.Errorf("message[0] = %q, want the invalid bytes replaced", got[0])
	}
	if len(got[1]) > maxLineBytes+len("�") {
		t.Errorf("truncated message length = %d, want about %d", len(got[1]), maxLineBytes)
	}
}

func TestBuildLogEntryKeepsThePathValidUTF8(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	tailer, fw, _ := openWatcher(t, logFile)
	fw.path = "/var/log/caf\xe9.log"

	entry := tailer.buildLogEntry(fw, "hello", nil, time.Now(), nil)

	const want = "/var/log/caf\uFFFD.log"
	if entry.FilePath != want || entry.Attributes["log.file.path"] != want {
		t.Errorf("file path = %q, attribute = %q, want %q", entry.FilePath, entry.Attributes["log.file.path"], want)
	}
}

// A host out of inotify watches still has its logs read, by the periodic pass.
func TestFileWithoutNotificationsIsStillRead(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	sink := &mockSink{}
	tailer, err := NewFileTailer(sink, uuid.New(), "h", []PathConfig{{Path: logFile}}, NewAutoParser(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := tailer.watcher.Close(); err != nil { // every Add fails from here on
		t.Fatal(err)
	}
	t.Cleanup(tailer.Stop)

	tailer.discover()
	appendTo(t, logFile, "one\n")
	tailer.refresh()

	assertMessages(t, sink, "one")
}

// Each path parses with its own parser; the one passed to NewFileTailer is
// the default for paths that do not set one.
func TestPerPathParser(t *testing.T) {
	dir := t.TempDir()
	jsonFile := filepath.Join(dir, "strict.log")
	criFile := filepath.Join(dir, "0.log")
	plainFile := filepath.Join(dir, "plain.log")
	for _, p := range []string{jsonFile, criFile, plainFile} {
		if err := os.WriteFile(p, nil, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
	}

	sink := &mockSink{}
	paths := []PathConfig{{Path: jsonFile, Parser: "json"}, {Path: criFile, Parser: "cri"}, {Path: plainFile}}
	tailer, err := NewFileTailer(sink, uuid.New(), "test-host", paths, NewAutoParser(), nil)
	if err != nil {
		t.Fatalf("NewFileTailer: %v", err)
	}
	defer tailer.Stop()
	tailer.discover()

	// The same non-JSON line: the strict JSON parser falls back to a raw
	// "info" entry, the auto parser infers the level from the text.
	appendTo(t, jsonFile, "ERROR not json\n")
	appendTo(t, plainFile, "ERROR not json\n")
	appendTo(t, criFile, "2024-01-15T10:30:00Z stdout F from container\n")

	byPath := map[string]*ingestpb.LogEntry{}
	for _, p := range []string{jsonFile, criFile, plainFile} {
		tailer.readNewLines(tailer.watchers[p])
	}
	for _, m := range sink.logs {
		for _, e := range m.Logs {
			byPath[e.FilePath] = e
		}
	}

	if got := byPath[jsonFile]; got == nil || got.Level != "info" {
		t.Errorf("json path entry = %+v, want level info (strict parser fallback)", got)
	}
	if got := byPath[plainFile]; got == nil || got.Level != "error" {
		t.Errorf("plain path entry = %+v, want level error (auto parser)", got)
	}
	if got := byPath[criFile]; got == nil || got.Attributes["log.iostream"] != "stdout" || got.Message != "from container" {
		t.Errorf("cri path entry = %+v, want the CRI framing parsed", got)
	}
}

func TestReadNewLinesStripsLineTerminator(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	if err := os.WriteFile(logFile, []byte("crlf line\r\nlf line\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	tailer.readNewLines(fw)
	assertMessages(t, sink, "crlf line", "lf line")
}

// The CRI path goes through the same read loop: the terminator must not end
// up inside the container log body either.
func TestReadNewLinesCRIMessageHasNoTerminator(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "0.log")
	line := "2024-01-15T10:30:00.123456789Z stdout F hello from container\n"
	if err := os.WriteFile(logFile, []byte(line), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)
	tailer.parser = NewCRIParser()

	tailer.readNewLines(fw)
	assertMessages(t, sink, "hello from container")
}

func TestFileTailer(t *testing.T) {
	// Create temp directory
	tmpDir, err := os.MkdirTemp("", "logs-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	logFile := filepath.Join(tmpDir, "test.log")

	// Create initial log file
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.Close()

	// Setup tailer
	sink := &mockSink{}
	parser := NewAutoParser()

	paths := []PathConfig{
		{
			Path:   logFile,
			Labels: map[string]string{"source": "test"},
		},
	}

	tailer, err := NewFileTailer(sink, uuid.New(), "test-host", paths, parser, nil)
	if err != nil {
		t.Fatalf("NewFileTailer: %v", err)
	}

	if startErr := tailer.Start(); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	defer tailer.Stop()

	appendTo(t, logFile, "INFO: Server started\nERROR: Connection failed\n")

	waitFor(t, "both lines to be tailed", func() bool { return sink.LogCount() == 2 })
	assertMessages(t, sink, "INFO: Server started", "ERROR: Connection failed")
}

func TestFileTailerGlob(t *testing.T) {
	// Create temp directory
	tmpDir, err := os.MkdirTemp("", "logs-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(tmpDir)

	// Create log file
	logFile := filepath.Join(tmpDir, "app.log")
	f, err := os.Create(logFile)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	f.Close()

	// Setup tailer with glob pattern
	sink := &mockSink{}
	parser := NewAutoParser()

	paths := []PathConfig{
		{
			Path:   filepath.Join(tmpDir, "*.log"),
			Labels: map[string]string{"app": "test"},
		},
	}

	tailer, err := NewFileTailer(sink, uuid.New(), "test-host", paths, parser, nil)
	if err != nil {
		t.Fatalf("NewFileTailer: %v", err)
	}
	defer tailer.Stop()
	tailer.discover()

	if watchCount := len(tailer.watchers); watchCount < 1 {
		t.Errorf("watching %d files, want >= 1", watchCount)
	}
}

// startedTailer has done its first discovery over glob; the test drives every
// later pass with refresh, so nothing depends on when notifications arrive.
func startedTailer(t *testing.T, glob string) (*FileTailer, *mockSink) {
	t.Helper()
	sink := &mockSink{}
	tailer, err := NewFileTailer(sink, uuid.New(), "test-host", []PathConfig{{Path: glob}}, NewAutoParser(), nil)
	if err != nil {
		t.Fatalf("NewFileTailer: %v", err)
	}
	t.Cleanup(tailer.Stop)
	tailer.discover()
	return tailer, sink
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
}

func rename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatalf("Rename: %v", err)
	}
}

func TestRotationLosesNoLine(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, logFile, "history\n")
	tailer, sink := startedTailer(t, logFile)

	appendTo(t, logFile, "last before the rename\n")
	rename(t, logFile, logFile+".1")
	appendTo(t, logFile+".1", "last before the writer reopens\n")
	writeFile(t, logFile, "first after the rotation\n")
	tailer.refresh()
	assertMessages(t, sink, "last before the rename", "last before the writer reopens", "first after the rotation")

	appendTo(t, logFile+".1", "a late writer\n")
	tailer.refresh()
	assertMessages(t, sink, "last before the rename", "last before the writer reopens", "first after the rotation",
		"a late writer")
}

// With the rotated name inside the glob the file is one we already read: it
// goes on from where it was, whichever step of the chain is seen first.
func TestRotatedFileStillMatchedIsNotReadTwice(t *testing.T) {
	dir := t.TempDir()
	app, app1, app2 := filepath.Join(dir, "app.log"), filepath.Join(dir, "app.1.log"), filepath.Join(dir, "app.2.log")
	writeFile(t, app, "history\n")
	tailer, sink := startedTailer(t, filepath.Join(dir, "*.log"))

	rename(t, app, app1)
	writeFile(t, app, "second file\n")
	tailer.refresh()
	assertMessages(t, sink, "second file")

	rename(t, app1, app2)
	rename(t, app, app1)
	writeFile(t, app, "third file\n")
	tailer.refresh()
	assertMessages(t, sink, "second file", "third file")

	appendTo(t, app1, "late line\n")
	tailer.refresh()
	assertMessages(t, sink, "second file", "third file", "late line")
	if got := sink.logs[len(sink.logs)-1].Logs[0].FilePath; got != app1 {
		t.Errorf("FilePath = %q, want the name the file has now, %q", got, app1)
	}
}

// A deleted file keeps its disk space until the last descriptor on it closes,
// and inotify reports the deletion only then: the tailer has to look.
func TestDeletedFileIsReleased(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, logFile, "history\n")
	tailer, sink := startedTailer(t, logFile)
	held := tailer.watchers[logFile].file

	appendTo(t, logFile, "last words\n")
	if err := os.Remove(logFile); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	tailer.refresh()
	assertMessages(t, sink, "last words")

	tailer.rotatedGrace = 0
	tailer.refresh()
	if _, err := held.Stat(); !errors.Is(err, os.ErrClosed) {
		t.Errorf("Stat on the deleted file's descriptor = %v, want it closed", err)
	}

	writeFile(t, logFile, "a new file\n")
	tailer.refresh()
	assertMessages(t, sink, "last words", "a new file")
}

// logrotate's copytruncate, or a plain `> app.log`.
func TestTruncatedFileIsReadFromItsStart(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "app.log")
	writeFile(t, logFile, "a history longer than what follows\n")
	tailer, sink := startedTailer(t, logFile)

	appendTo(t, logFile, "an unterminated line")
	tailer.refresh()
	if err := os.Truncate(logFile, 0); err != nil {
		t.Fatalf("Truncate: %v", err)
	}
	appendTo(t, logFile, "after\n")
	tailer.refresh()
	assertMessages(t, sink, "after")
}

// A write that ends without a newline is buffered until the line completes;
// nothing is emitted for it in the meantime.
func TestFileTailerPartialLine(t *testing.T) {
	logFile := filepath.Join(t.TempDir(), "partial.log")
	if err := os.WriteFile(logFile, nil, 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	tailer, fw, sink := openWatcher(t, logFile)

	appendTo(t, logFile, "hello ")
	tailer.readNewLines(fw)
	if got := sink.LogCount(); got != 0 {
		t.Fatalf("LogCount after partial write = %d, want 0", got)
	}

	appendTo(t, logFile, "world\n")
	tailer.readNewLines(fw)
	assertMessages(t, sink, "hello world")
}

// Files created after Start are read whole: on a K8s node every new container
// is one, and a short-lived one has written everything before it is found.
func TestFileTailerDiscoversNewFiles(t *testing.T) {
	tmpDir, mkErr := os.MkdirTemp("", "logs-discover-*")
	if mkErr != nil {
		t.Fatalf("MkdirTemp: %v", mkErr)
	}
	defer os.RemoveAll(tmpDir)

	sink := &mockSink{}
	tailer, newErr := NewFileTailer(sink, uuid.New(), "test-host",
		[]PathConfig{{Path: filepath.Join(tmpDir, "*.log")}}, NewAutoParser(), nil)
	if newErr != nil {
		t.Fatalf("NewFileTailer: %v", newErr)
	}
	tailer.discoveryInterval = 100 * time.Millisecond // accelerate for the test
	if startErr := tailer.Start(); startErr != nil {
		t.Fatalf("Start: %v", startErr)
	}
	defer tailer.Stop()

	logFile := filepath.Join(tmpDir, "new.log")
	writeFile(t, logFile, "first\n")
	waitFor(t, "the line the file was created with", func() bool { return sink.LogCount() == 1 })

	appendTo(t, logFile, "second\n")
	waitFor(t, "the line written later", func() bool { return sink.LogCount() == 2 })
	assertMessages(t, sink, "first", "second")
}

// TestBuildLogEntryAttributePrecedence pins the precedence rules for the
// `service.name` and `service.namespace` attributes:
//
//  1. parsed log content with OTel-aligned key wins over agent config
//     ({"service.name":"..."} in JSON)
//  2. agent config fills in when log content has no OTel-aligned key
//  3. K8s annotation always overrides
//
// Apps that emit short-form `service` in JSON (not the OTel `service.name`)
// are setting a custom attribute that does NOT influence the canonical
// identity column.
func TestBuildLogEntryAttributePrecedence(t *testing.T) {
	host := "test-host"
	hostID := []byte{0}
	now := time.Now()

	build := func(t *FileTailer, fw *fileWatcher, line string, meta *LogMetadata) *ingestpb.LogEntry {
		return t.buildLogEntry(fw, line, meta, now, hostID)
	}

	t.Run("log content with OTel key beats agent config", func(t *testing.T) {
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{service: "config-service", serviceNamespace: "config-ns"}
		entry := build(tailer, fw, `{"level":"info","message":"hi","service.name":"log-service","service.namespace":"log-ns"}`, nil)
		if entry.Attributes["service.name"] != "log-service" {
			t.Errorf("service.name = %q, want log-service (log content takes precedence over config)", entry.Attributes["service.name"])
		}
		if entry.Attributes["service.namespace"] != "log-ns" {
			t.Errorf("service.namespace = %q, want log-ns", entry.Attributes["service.namespace"])
		}
	})

	t.Run("config fills in when log content has no service.name", func(t *testing.T) {
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{service: "config-service"}
		entry := build(tailer, fw, "plain text line", nil)
		if entry.Attributes["service.name"] != "config-service" {
			t.Errorf("service.name = %q, want config-service", entry.Attributes["service.name"])
		}
	})

	t.Run("short-form service in JSON does not win over config", func(t *testing.T) {
		// An app that emits short-form `service` in JSON is setting a custom
		// attribute, not the canonical identity. To override the agent
		// config, the app must use the OTel-aligned `service.name` key.
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{service: "config-service"}
		entry := build(tailer, fw, `{"level":"info","message":"hi","service":"app-custom"}`, nil)
		if entry.Attributes["service.name"] != "config-service" {
			t.Errorf("service.name = %q, want config-service (app's short-form 'service' does NOT override)", entry.Attributes["service.name"])
		}
		// The app's short-form `service` value lands in the map as a
		// custom attribute (parser passes it through) — it just doesn't
		// influence the identity column.
		if entry.Attributes["service"] != "app-custom" {
			t.Errorf("Attributes[service] = %q, want app-custom (parser passes app's custom keys through)", entry.Attributes["service"])
		}
	})

	t.Run("K8s annotation overrides everything", func(t *testing.T) {
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{service: "config-service"}
		meta := &LogMetadata{Service: "k8s-service", ServiceNamespace: "k8s-ns"}
		entry := build(tailer, fw, `{"level":"info","message":"hi","service.name":"log-service"}`, meta)
		if entry.Attributes["service.name"] != "k8s-service" {
			t.Errorf("service.name = %q, want k8s-service (K8s annotation wins)", entry.Attributes["service.name"])
		}
		if entry.Attributes["service.namespace"] != "k8s-ns" {
			t.Errorf("service.namespace = %q, want k8s-ns", entry.Attributes["service.namespace"])
		}
	})
}

// TestBuildLogEntry_K8sNodeCluster: a K8s log (meta present) carries
// node/node_id + cluster/cluster_id and leaves host/host_id EMPTY — a pod runs on
// a node in a cluster, not a host. A non-K8s file log (meta nil) keeps host/host_id
// and has empty node/cluster.
func TestBuildLogEntry_K8sNodeCluster(t *testing.T) {
	host := "node-xyz"
	hostID := []byte{1, 2, 3}
	clusterID := []byte{9, 9, 9}
	now := time.Now()

	tailer := &FileTailer{host: host, parser: NewAutoParser()}
	fw := &fileWatcher{}

	meta := &LogMetadata{Namespace: "ns", Pod: "p", Container: "c", Cluster: "prod", ClusterID: clusterID}
	k := tailer.buildLogEntry(fw, "line", meta, now, hostID)
	if k.Node != host {
		t.Errorf("Node = %q, want %q (node identity moved from host)", k.Node, host)
	}
	if string(k.NodeId) != string(hostID) {
		t.Errorf("NodeId = %v, want %v", k.NodeId, hostID)
	}
	if k.Host != "" || k.HostId != nil {
		t.Errorf("K8s log must have empty host/host_id, got host=%q host_id=%v", k.Host, k.HostId)
	}
	if k.Cluster != "prod" || string(k.ClusterId) != string(clusterID) {
		t.Errorf("cluster = %q/%v, want prod/%v", k.Cluster, k.ClusterId, clusterID)
	}

	h := tailer.buildLogEntry(fw, "line", nil, now, hostID)
	if h.Host != host || string(h.HostId) != string(hostID) {
		t.Errorf("host log must keep host/host_id, got host=%q host_id=%v", h.Host, h.HostId)
	}
	if h.Node != "" || h.Cluster != "" {
		t.Errorf("host log must have empty node/cluster, got node=%q cluster=%q", h.Node, h.Cluster)
	}
}

// TestBuildLogEntryIncludesPath pins the shape of file-source log emission.
// The originating path is sent on two surfaces:
//   - LogEntry.FilePath (top-level typed proto field)
//   - Attributes["log.file.path"] (preserved in the map, OTel-semconv key)
//
// Both populated so agent rows match the shape an OTLP receiver would
// produce. The system fact runs after the user-labels loop, so a malicious
// or accidental `labels: { "log.file.path": "..." }` in config can't spoof
// the path — the third subtest pins this.
func TestBuildLogEntryIncludesPath(t *testing.T) {
	host := "test-host"
	hostID := []byte{0}
	now := time.Now()

	t.Run("plain file watcher sets FilePath and log.file.path", func(t *testing.T) {
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{path: "/var/log/dpkg.log"}
		entry := tailer.buildLogEntry(fw, "some line", nil, now, hostID)
		if got := entry.FilePath; got != "/var/log/dpkg.log" {
			t.Errorf("FilePath = %q, want /var/log/dpkg.log", got)
		}
		if got := entry.Attributes["log.file.path"]; got != "/var/log/dpkg.log" {
			t.Errorf("Attributes[log.file.path] = %q, want /var/log/dpkg.log (duplicate of FilePath)", got)
		}
		// Only the OTel-aligned key: no bare "path".
		if _, ok := entry.Attributes["path"]; ok {
			t.Errorf("attribute key 'path' present, agent should emit only the OTel-aligned 'log.file.path'")
		}
	})

	t.Run("user labels cannot overwrite log.file.path or FilePath", func(t *testing.T) {
		tailer := &FileTailer{host: host, parser: NewAutoParser()}
		fw := &fileWatcher{
			path:   "/var/log/auth.log",
			labels: map[string]string{"log.file.path": "/totally/spoofed"},
		}
		entry := tailer.buildLogEntry(fw, "some line", nil, now, hostID)
		if got := entry.FilePath; got != "/var/log/auth.log" {
			t.Errorf("FilePath = %q, want /var/log/auth.log (system fact must win)", got)
		}
		// The labels loop assigns "/totally/spoofed" first; then the
		// system fact `parsed.Attributes["log.file.path"] = fw.path`
		// overwrites it. The map ends with the truthful value.
		if got := entry.Attributes["log.file.path"]; got != "/var/log/auth.log" {
			t.Errorf("Attributes[log.file.path] = %q, want /var/log/auth.log (system fact must overwrite user labels)", got)
		}
	})
}
