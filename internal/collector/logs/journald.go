package logs

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/collector/procout"
)

// UnitAttribution is the per-systemd-unit log identity attribution
// looked up by the journald tailer. Service goes to the OTel
// `service.name` attribute, Project to `service.namespace` —
// matching the per-path file tailer's vocabulary and the dashboard's
// Projects page. An empty UnitAttribution means "no attribution
// for this unit": the line is still sent, and belongs to no Project.
type UnitAttribution struct {
	Service string
	Project string
}

// Bounds on what one journal entry can bring into memory. journalctl runs
// with --all (without it anything over 4 KiB is nulled, which silently
// empties long messages), so the agent caps fields itself: a field is cut at
// maxJournalFieldBytes and the entry flagged, a JSON line over
// maxJournalLineBytes is skipped whole.
const (
	maxJournalLineBytes   = 1024 * 1024
	maxJournalFieldBytes  = 64 * 1024
	cursorPersistInterval = 5 * time.Second
)

// JournaldTailer tails systemd journal and sends logs to the sink.
type JournaldTailer struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string

	// Configuration
	units []string // filter passed to journalctl --unit=
	// attrs maps a normalised unit name (without the `.service`
	// suffix) to its attribution. Lookup happens in processLine
	// against the same normalisation of entry.Unit. Units absent
	// from this map (including system noise like sshd / fail2ban)
	// land unattributed by design.
	attrs map[string]UnitAttribution
	// CursorFile persists the last processed __CURSOR so a restart resumes
	// from it (--after-cursor) instead of losing the gap or replaying the
	// journal tail. Empty disables persistence.
	CursorFile string
	// coredumpPayload ships what systemd-coredump attaches to a crash entry.
	// The zero value withholds it, so a tailer built without saying anything
	// is the safe one.
	coredumpPayload bool
	// fieldScrubber masks the structured fields the operator named. Nil masks
	// nothing: unlike command lines, there is no built-in list here.
	fieldScrubber *FieldScrubber

	// State
	mu                sync.Mutex // guards cmd, stderr, cursor, startedWithCursor, processed
	cmd               *exec.Cmd
	stderr            *lastLines
	cursor            string
	startedWithCursor bool
	processed         int // entries handled by the current journalctl process
	lastPersisted     string
	persistFailed     bool
	skippedOversized  atomic.Uint64

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NormaliseUnitName strips the `.service` suffix if present. Used at
// both ends of the lookup (config side when building the attrs map,
// processLine side when looking up entry.Unit) so the operator can
// write `name: foo` or `name: foo.service` indifferently. Exported
// because cmd/agent calls it when building the attribution map —
// keeps the normalisation rule single-sourced.
func NormaliseUnitName(s string) string {
	return strings.TrimSuffix(s, ".service")
}

// journalField returns the journald entry's value for key as a string, or ""
// when it is absent or has several values.
func journalField(entry map[string]json.RawMessage, key string) string {
	v, _ := journalFieldOK(entry[key])
	return v
}

// journalFieldOK decodes one field. journald --output=json renders it as a
// string, or as an array of its bytes when it holds a control character or
// invalid UTF-8. An array of strings, a field set several times, is skipped.
func journalFieldOK(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var numbers []uint16
	if err := json.Unmarshal(raw, &numbers); err != nil {
		return "", false
	}
	b := make([]byte, len(numbers))
	for i, n := range numbers {
		if n > 0xFF {
			return "", false
		}
		b[i] = byte(n)
	}
	return strings.ToValidUTF8(string(b), "\uFFFD"), true
}

// truncateUTF8 cuts s to at most maxBytes without splitting a rune: the
// proto string fields must stay valid UTF-8 or the whole export batch fails
// to marshal.
func truncateUTF8(s string, maxBytes int) (string, bool) {
	if len(s) <= maxBytes {
		return s, false
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// NewJournaldTailer creates a new journald tailer.
//
// `units` is the list of systemd unit names (normalised — no
// `.service` suffix) to pass to journalctl's --unit= filter. Empty
// means tail everything. `attrs` is the per-unit attribution map
// (keyed by the same normalised name). A unit may appear in `units`
// without appearing in `attrs` — its lines are sent without
// service.name / service.namespace.
func NewJournaldTailer(
	sink collector.Sink,
	hostID uuid.UUID,
	host string,
	units []string,
	attrs map[string]UnitAttribution,
	opts ...Option,
) *JournaldTailer {
	ctx, cancel := context.WithCancel(context.Background())

	j := &JournaldTailer{
		sink:      sink,
		hostIDBin: hostID[:],
		host:      host,
		units:     units,
		attrs:     attrs,
		ctx:       ctx,
		cancel:    cancel,
	}
	for _, opt := range opts {
		opt(j)
	}
	return j
}

// Option configures a tailer at construction, where it cannot be changed
// afterwards.
type Option func(*JournaldTailer)

// WithCoredumpPayload lets systemd-coredump's payload through — the dead
// process's environment, command line and memory map. Driven by
// logs.journald.coredump_payload.
func WithCoredumpPayload(send bool) Option {
	return func(j *JournaldTailer) { j.coredumpPayload = send }
}

// WithFieldScrubber masks the structured fields whose name the operator
// matched. Driven by logs.journald.scrub_fields + custom_sensitive_patterns.
func WithFieldScrubber(s *FieldScrubber) Option {
	return func(j *JournaldTailer) { j.fieldScrubber = s }
}

// journalctlArgs builds the journalctl invocation. No --output-fields filter:
// the agent needs whatever structured fields the app set (TRACE_ID/SPAN_ID and
// other custom fields are promoted/passed through in processLine), and
// journalctl would otherwise strip anything not explicitly listed.
//
// With a cursor every entry after it is delivered, then the stream follows;
// without one only new entries are followed (--lines=0), so a first install
// does not ingest the host's whole journal history.
func (j *JournaldTailer) journalctlArgs(cursor string) []string {
	args := []string{
		"--follow",
		"--output=json",
		"--all",
	}
	if cursor != "" {
		args = append(args, "--after-cursor="+cursor)
	} else {
		args = append(args, "--lines=0")
	}
	for _, unit := range j.units {
		args = append(args, "--unit="+unit)
	}
	return args
}

const (
	// journalctlHeld is how long a journalctl must have run to have started well.
	journalctlHeld = 10 * time.Second

	minRestartDelay = time.Second
	maxRestartDelay = 30 * time.Second
)

// cursorRejected reports whether a process that exited had refused the cursor
// it was started from: journalctl fails to seek to one it does not know, and
// exits without an entry. The next start then follows the tail instead of
// retrying the same cursor forever.
func cursorRejected(startedWithCursor bool, processed int, ran time.Duration) bool {
	return startedWithCursor && processed == 0 && ran < journalctlHeld
}

// nextRestartDelay doubles the wait while journalctl keeps exiting at once.
func nextRestartDelay(delay, ran time.Duration) time.Duration {
	if ran >= journalctlHeld {
		return minRestartDelay
	}
	return min(delay*2, maxRestartDelay)
}

// startProcess spawns a journalctl --follow process and returns it with its
// stdout pipe. It also records the process so Stop can kill it.
func (j *JournaldTailer) startProcess() (*exec.Cmd, io.ReadCloser, error) {
	j.mu.Lock()
	cursor := j.cursor
	j.startedWithCursor = false
	j.processed = 0
	j.mu.Unlock()

	//#nosec G204 -- "journalctl" is a constant; args are constant flags, the
	// persisted cursor and operator-config unit names passed as slice elements
	// ("--unit="+name), so there is no shell and no way to inject a command or flag.
	cmd := exec.CommandContext(j.ctx, "journalctl", j.journalctlArgs(cursor)...)
	// Assigned before Start so os/exec owns the draining goroutine: a pipe
	// nobody reads fills at 64 KiB and blocks journalctl's writes, which stops
	// stdout too — the tailer would go quiet with no error anywhere.
	//
	// It has to be read while the process LIVES, not from an ExitError. The
	// case worth catching does not make journalctl exit at all: without access
	// to /var/log/journal it prints "you may not see messages from other
	// users" and follows the empty user journal forever, which is exactly the
	// "registered, zero lines" an operator cannot otherwise explain.
	stderr := &lastLines{}
	cmd.Stderr = stderr
	cmd.WaitDelay = procout.WaitDelay
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start journalctl: %w", err)
	}
	j.mu.Lock()
	j.cmd = cmd
	j.stderr = stderr
	j.startedWithCursor = cursor != ""
	j.mu.Unlock()
	return cmd, stdout, nil
}

// Start begins tailing the journal. The first journalctl start is synchronous
// so a wholly broken invocation (missing binary, bad args) surfaces to the
// caller; once running, the read loop restarts journalctl with backoff if it
// ever exits (crash, journal rotation, OOM) so log collection never silently
// stops.
func (j *JournaldTailer) Start() error {
	if j.CursorFile != "" {
		j.cursor = loadCursor(j.CursorFile)
		j.lastPersisted = j.cursor
	}
	cmd, stdout, err := j.startProcess()
	if err != nil {
		return err
	}
	j.wg.Add(2)
	go j.readLoop(cmd, stdout)
	go j.persistLoop()
	return nil
}

// readLoop scans the current journalctl stream and, when it ends, restarts the
// process (with capped exponential backoff) until the tailer is stopped.
func (j *JournaldTailer) readLoop(cmd *exec.Cmd, stdout io.ReadCloser) {
	defer j.wg.Done()

	delay := minRestartDelay
	for {
		started := time.Now()
		if cmd != nil {
			j.scan(stdout)
			// scan returns once the pipe is closed; killing before Wait
			// guarantees a process still trying to write cannot block here.
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		// Stop() was called → exit quietly, no restart.
		if j.ctx.Err() != nil {
			return
		}
		ran := time.Since(started)
		j.dropRejectedCursor(ran)

		select {
		case <-j.ctx.Done():
			return
		case <-time.After(delay):
		}
		if cmd != nil {
			// A stream that ends usually says why on stderr — a rejected cursor
			// after a journal rotation is the common one, and without this the
			// restart looks spontaneous. Said only after the wait: systemd stops
			// journalctl together with the agent, and that is not a failure.
			slog.Warn("journald: journalctl stream ended, restarting",
				"waited", delay, "reason", j.lastStderr())
		}
		delay = nextRestartDelay(delay, ran)

		var err error
		cmd, stdout, err = j.startProcess()
		if err != nil {
			slog.Warn("journald: journalctl did not start, trying again", "delay", delay, "err", err)
			cmd, stdout = nil, nil
		}
	}
}

func (j *JournaldTailer) dropRejectedCursor(ran time.Duration) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if cursorRejected(j.startedWithCursor, j.processed, ran) {
		j.cursor = ""
	}
}

// scan reads JSON lines from one journalctl stream until it ends. An entry
// over maxJournalLineBytes is skipped (counted and logged) and the stream
// keeps going, so a single oversized entry never stalls collection.
func (j *JournaldTailer) scan(stdout io.Reader) {
	reader := bufio.NewReaderSize(stdout, readBufferBytes)
	var line []byte
	skipping := false
	for {
		chunk, err := reader.ReadSlice('\n')
		if !skipping {
			if len(line)+len(chunk) > maxJournalLineBytes {
				skipping = true
				line = line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		switch {
		case err == nil:
			if skipping {
				n := j.skippedOversized.Add(1)
				slog.Warn("journald: skipped an oversized entry", "max_bytes", maxJournalLineBytes, "skipped_total", n)
				skipping = false
				continue
			}
			j.processLine(string(line))
			line = line[:0]
		case errors.Is(err, bufio.ErrBufferFull):
			continue
		case errors.Is(err, io.EOF):
			return
		default:
			slog.Warn("journald: read error", "err", err)
			return
		}
	}
}

// Stop stops tailing the journal and persists the last cursor.
func (j *JournaldTailer) Stop() {
	j.cancel()
	j.mu.Lock()
	if j.cmd != nil && j.cmd.Process != nil {
		_ = j.cmd.Process.Kill()
	}
	j.mu.Unlock()
	j.wg.Wait()
	j.persistCursor()
}

func (j *JournaldTailer) recordEntry(cursor string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.processed++
	if cursor != "" {
		j.cursor = cursor
	}
}

func (j *JournaldTailer) currentCursor() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.cursor
}

// persistLoop writes the cursor every cursorPersistInterval rather than per
// entry: the journal can deliver thousands of entries a second, and losing a
// few seconds on a crash costs only duplicates, never a gap.
func (j *JournaldTailer) persistLoop() {
	defer j.wg.Done()
	ticker := time.NewTicker(cursorPersistInterval)
	defer ticker.Stop()
	for {
		select {
		case <-j.ctx.Done():
			return
		case <-ticker.C:
			j.persistCursor()
		}
	}
}

// persistCursor writes the current cursor to CursorFile when it changed.
// Only persistLoop and Stop (after the loop has exited) call it.
func (j *JournaldTailer) persistCursor() {
	if j.CursorFile == "" {
		return
	}
	cursor := j.currentCursor()
	if cursor == "" || cursor == j.lastPersisted {
		return
	}
	if err := writeFileAtomic(j.CursorFile, cursor+"\n"); err != nil {
		if !j.persistFailed {
			slog.Warn("journald: cannot persist the cursor; a restart will follow the journal tail", "path", j.CursorFile, "err", err)
			j.persistFailed = true
		}
		return
	}
	j.persistFailed = false
	j.lastPersisted = cursor
}

// writeFileAtomic writes through a temp file and rename, so a crash mid-write
// leaves the previous cursor intact rather than a half-written one.
func writeFileAtomic(path, content string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(content), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadCursor reads a persisted cursor. A missing file means a first start;
// a malformed one is ignored (journalctl would refuse to seek to it and exit).
func loadCursor(path string) string {
	raw, err := os.ReadFile(path) // #nosec G304 -- path is inside the agent's state directory, not user input
	if err != nil {
		return ""
	}
	cursor := strings.TrimSpace(string(raw))
	if !strings.HasPrefix(cursor, "s=") || strings.ContainsAny(cursor, " \t\r\n") {
		slog.Warn("journald: ignoring a malformed cursor; following the journal tail", "path", path)
		return ""
	}
	return cursor
}

// processLine parses and sends a journal entry. The entry is decoded into a
// generic field map (rather than a fixed struct) so app-set structured fields
// survive: TRACE_ID/SPAN_ID are promoted to typed trace columns, and any other
// custom field is passed through to attributes.
func (j *JournaldTailer) processLine(line string) {
	var entry map[string]json.RawMessage
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		// Skip malformed entries
		return
	}
	j.recordEntry(journalField(entry, "__CURSOR"))

	unit := journalField(entry, "_SYSTEMD_UNIT")
	message, truncated := truncateUTF8(journalField(entry, "MESSAGE"), maxJournalFieldBytes)
	attrs, cut := j.journalAttributes(entry, unit)
	if truncated || cut {
		attrs["log.truncated"] = "true"
	}

	logEntry := &ingestpb.LogEntry{
		TimestampUnixNano: journalTimestamp(entry).UnixNano(),
		Level:             priorityToLevel(journalField(entry, "PRIORITY")),
		Source:            "journald",
		Host:              j.host,
		HostId:            j.hostIDBin,
		Message:           message,
		Attributes:        attrs,
		Unit:              unit,
		TraceId:           journalField(entry, "TRACE_ID"),
		SpanId:            journalField(entry, "SPAN_ID"),
	}

	j.sink.Send(&collector.Message{
		Logs: []*ingestpb.LogEntry{logEntry},
	})
}

// journalTimestamp reads __REALTIME_TIMESTAMP (microseconds since epoch).
// Falls back to now() when the field is absent OR malformed — a parse error
// must not silently emit a 1970 timestamp (time.Unix(0,0)).
func journalTimestamp(entry map[string]json.RawMessage) time.Time {
	rt := journalField(entry, "__REALTIME_TIMESTAMP")
	if rt == "" {
		return time.Now()
	}
	usec, err := strconv.ParseInt(rt, 10, 64)
	if err != nil {
		return time.Now()
	}
	return time.Unix(usec/1000000, (usec%1000000)*1000)
}

// journalAttributeNames are the journald fields with an OpenTelemetry name of
// their own.
var journalAttributeNames = map[string]string{
	"CODE_FILE":        "code.file.path",
	"CODE_FUNC":        "code.function.name",
	"CODE_LINE":        "code.line.number",
	"SYSLOG_FACILITY":  "syslog.facility.code",
	"SYSLOG_PID":       "syslog.pid",
	"SYSLOG_TIMESTAMP": "syslog.timestamp",
}

// journalAttributeName names a field as the OpenTelemetry logs data model does:
// one without a name of its own keeps journald's, under "journald.".
// https://github.com/open-telemetry/opentelemetry-specification/blob/main/specification/logs/data-model-appendix.md#systemd-journald
func journalAttributeName(field string) string {
	if name, ok := journalAttributeNames[field]; ok {
		return name
	}
	return "journald." + field
}

// journalAttributes builds the attributes map for one entry and reports
// whether any passthrough value was truncated. systemd.unit is the one key
// outside the OpenTelemetry table: it repeats LogEntry.Unit, as service.name
// and service.namespace repeat the unit's attribution.
func (j *JournaldTailer) journalAttributes(entry map[string]json.RawMessage, unit string) (map[string]string, bool) {
	attrs := make(map[string]string)
	if v := journalField(entry, "SYSLOG_IDENTIFIER"); v != "" {
		attrs["syslog.identifier"] = v
	}
	if v := journalField(entry, "_TRANSPORT"); v != "" {
		attrs[journalAttributeName("_TRANSPORT")] = v
	}
	if unit != "" {
		attrs["systemd.unit"] = unit
		// The map key was normalised at config-load time; normalise the
		// journal's unit the same way (strip `.service`) for the lookup.
		if ua, ok := j.attrs[NormaliseUnitName(unit)]; ok {
			if ua.Service != "" {
				attrs["service.name"] = ua.Service
			}
			if ua.Project != "" {
				attrs["service.namespace"] = ua.Project
			}
		}
	}

	// Generic passthrough of app-set structured fields. journald's own
	// trusted fields are `_`-prefixed and are skipped; the envelope fields
	// we already handle are skipped too. TRACE_ID/SPAN_ID are promoted to
	// the typed trace columns, not the attributes map.
	truncated := false
	for k, raw := range entry {
		if strings.HasPrefix(k, "_") {
			continue
		}
		switch k {
		case "MESSAGE", "PRIORITY", "SYSLOG_IDENTIFIER", "TRACE_ID", "SPAN_ID":
			continue
		case "COREDUMP": // the core image itself, with Storage=journal
			continue
		}
		if !j.coredumpPayload && withheldCoredumpField(k) {
			continue
		}
		if v, ok := journalFieldOK(raw); ok {
			value, cut := truncateUTF8(j.fieldScrubber.Mask(k, v), maxJournalFieldBytes)
			truncated = truncated || cut
			attrs[journalAttributeName(k)] = value
		}
	}
	return attrs, truncated
}

// coredumpDiagnosisFields are the systemd-coredump fields worth shipping: they
// say which unit, which binary and which signal, which is the whole point of
// noticing a crash.
var coredumpDiagnosisFields = map[string]bool{
	"COREDUMP_UNIT":        true,
	"COREDUMP_COMM":        true,
	"COREDUMP_EXE":         true,
	"COREDUMP_SIGNAL_NAME": true,
	"COREDUMP_PID":         true,
}

// withheldCoredumpField reports whether a field belongs to systemd-coredump's
// payload rather than its diagnosis. The payload carries the dead process's
// entire environment (COREDUMP_ENVIRON), its raw command line and its memory
// map — every credential it held, in clear, in one entry. The whole family is
// dropped rather than enumerated, so a field systemd adds tomorrow is withheld
// too.
func withheldCoredumpField(key string) bool {
	return strings.HasPrefix(key, "COREDUMP_") && !coredumpDiagnosisFields[key]
}

// priorityToLevel maps journald priority (0-7) to log level.
// See: https://www.freedesktop.org/software/systemd/man/sd-daemon.html
func priorityToLevel(priority string) string {
	switch priority {
	case "0", "1", "2": // emerg, alert, crit
		return levelFatal
	case "3": // err
		return levelError
	case "4": // warning
		return levelWarn
	case "5": // notice
		return levelInfo
	case "6": // info
		return levelInfo
	case "7": // debug
		return levelDebug
	default:
		return levelInfo
	}
}
