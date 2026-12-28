package logs

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

func TestJournalctlArgs(t *testing.T) {
	tailer := NewJournaldTailer(&mockSink{}, uuid.New(), "test-host", []string{"nginx"}, nil)

	fresh := tailer.journalctlArgs("")
	for _, want := range []string{"--follow", "--output=json", "--all", "--lines=0", "--unit=nginx"} {
		if !slices.Contains(fresh, want) {
			t.Errorf("first start args %v missing %q", fresh, want)
		}
	}

	resumed := tailer.journalctlArgs("s=abc;i=1")
	if !slices.Contains(resumed, "--after-cursor=s=abc;i=1") {
		t.Errorf("resume args %v missing --after-cursor", resumed)
	}
	if slices.Contains(resumed, "--lines=0") {
		t.Errorf("resume args %v must not limit lines: the gap since the cursor is wanted", resumed)
	}
}

// A journalctl started from a cursor that exits at once without delivering a
// single entry is treated as rejecting that cursor; the next start follows the
// tail. One that ran for a while on a quiet host keeps it.
func TestCursorRejected(t *testing.T) {
	cases := []struct {
		startedWithCursor bool
		processed         int
		ran               time.Duration
		want              bool
	}{
		{true, 0, time.Second, true},
		{true, 5, time.Second, false},
		{true, 0, time.Hour, false},
		{false, 0, time.Second, false},
	}
	for _, c := range cases {
		if got := cursorRejected(c.startedWithCursor, c.processed, c.ran); got != c.want {
			t.Errorf("cursorRejected(%v, %d, %v) = %v, want %v", c.startedWithCursor, c.processed, c.ran, got, c.want)
		}
	}
}

// A journalctl that could not be started, as while its package is upgraded, has
// refused nothing.
func TestCursorKeptWhenJournalctlDoesNotStart(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	j := NewJournaldTailer(&mockSink{}, uuid.New(), "test-host", nil, nil)
	j.cursor = "s=1"
	if _, _, err := j.startProcess(); err == nil {
		t.Fatal("journalctl started from an empty PATH")
	}
	j.dropRejectedCursor(0)
	if got := j.currentCursor(); got != "s=1" {
		t.Errorf("cursor = %q, want it kept", got)
	}
}

func TestRestartDelay(t *testing.T) {
	delay := minRestartDelay
	for range 10 {
		delay = nextRestartDelay(delay, time.Second)
	}
	if delay != maxRestartDelay {
		t.Errorf("delay = %v after ten starts that ended at once, want %v", delay, maxRestartDelay)
	}
	if got := nextRestartDelay(delay, time.Hour); got != minRestartDelay {
		t.Errorf("delay = %v after a start that held, want %v", got, minRestartDelay)
	}
}

// journalctl renders a value with an escape character or invalid UTF-8 as an
// array of its bytes: every colored log line arrives this way.
func TestJournaldReadsValuesSentAsBytes(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	// "\x1b[31mred", and "a\xff" in a custom field.
	tailer.processLine(`{"MESSAGE":[27,91,51,49,109,114,101,100],"PRIORITY":"6","DETAIL":[97,255],"TAGS":["a","b"]}`)

	assertMessages(t, sink, "\x1b[31mred")
	attrs := sink.logs[0].Logs[0].Attributes
	if got := attrs["journald.DETAIL"]; got != "a\uFFFD" {
		t.Errorf("journald.DETAIL = %q, want the invalid byte replaced", got)
	}
	if v, ok := attrs["journald.TAGS"]; ok {
		t.Errorf("journald.TAGS = %q, want a field with several values left out", v)
	}
}

// An entry larger than the line cap is skipped and the stream keeps going:
// the process must not be left blocked on a pipe nobody reads.
func TestJournaldScanSkipsOversizedEntry(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	huge := `{"MESSAGE":"` + strings.Repeat("x", maxJournalLineBytes) + `","PRIORITY":"6"}` + "\n"
	ok := `{"MESSAGE":"after","PRIORITY":"6","__CURSOR":"s=1"}` + "\n"
	tailer.scan(strings.NewReader(huge + ok))

	assertMessages(t, sink, "after")
	if got := tailer.skippedOversized.Load(); got != 1 {
		t.Errorf("skippedOversized = %d, want 1", got)
	}
}

func TestJournaldProcessLineRecordsCursor(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	tailer.processLine(`{"MESSAGE":"hi","PRIORITY":"6","__CURSOR":"s=abc;i=2"}`)

	if got := tailer.currentCursor(); got != "s=abc;i=2" {
		t.Errorf("cursor = %q, want the entry's __CURSOR", got)
	}
	entry := sink.logs[0].Logs[0]
	if _, leaked := entry.Attributes["journald.__CURSOR"]; leaked {
		t.Error("__CURSOR must not be passed through as an attribute")
	}
}

// With --all journalctl no longer nulls fields over 4 KiB, so the agent caps
// them itself and flags the entry.
func TestJournaldProcessLineTruncatesLongFields(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	long := strings.Repeat("é", maxJournalFieldBytes) // 2 bytes per rune
	tailer.processLine(`{"MESSAGE":"` + long + `","PRIORITY":"6","PAYLOAD":"` + long + `"}`)

	entry := sink.logs[0].Logs[0]
	if len(entry.Message) > maxJournalFieldBytes || !strings.HasPrefix(long, entry.Message) {
		t.Errorf("message length = %d, want a prefix of at most %d bytes", len(entry.Message), maxJournalFieldBytes)
	}
	if entry.Message[len(entry.Message)-1] == 0xC3 {
		t.Error("truncation split a UTF-8 sequence")
	}
	if got := len(entry.Attributes["journald.PAYLOAD"]); got == 0 || got > maxJournalFieldBytes {
		t.Errorf("attribute length = %d, want 1 to %d", got, maxJournalFieldBytes)
	}
	if entry.Attributes["log.truncated"] != "true" {
		t.Error("truncated entry must carry log.truncated=true")
	}

	sink.logs = nil
	tailer.processLine(`{"MESSAGE":"short","PRIORITY":"6"}`)
	if _, ok := sink.logs[0].Logs[0].Attributes["log.truncated"]; ok {
		t.Error("intact entry must not carry log.truncated")
	}
}

func TestJournaldCursorPersistence(t *testing.T) {
	cursorFile := filepath.Join(t.TempDir(), "journald-cursor")

	tailer := NewJournaldTailer(&mockSink{}, uuid.New(), "test-host", nil, nil)
	tailer.CursorFile = cursorFile
	tailer.processLine(`{"MESSAGE":"hi","PRIORITY":"6","__CURSOR":"s=abc;i=9"}`)
	tailer.persistCursor()

	info, err := os.Stat(cursorFile)
	if err != nil {
		t.Fatalf("cursor file not written: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("cursor file mode = %o, want 600", perm)
	}
	if got := loadCursor(cursorFile); got != "s=abc;i=9" {
		t.Errorf("loadCursor = %q, want the persisted cursor", got)
	}

	if err := os.WriteFile(cursorFile, []byte("garbage with spaces\n"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	if got := loadCursor(cursorFile); got != "" {
		t.Errorf("loadCursor on a malformed file = %q, want empty", got)
	}
	if got := loadCursor(filepath.Join(t.TempDir(), "missing")); got != "" {
		t.Errorf("loadCursor on a missing file = %q, want empty", got)
	}
}

func TestNewJournaldTailer(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", []string{"sshd", "nginx"}, nil)

	if tailer == nil {
		t.Fatal("NewJournaldTailer returned nil")
	}

	if len(tailer.units) != 2 {
		t.Errorf("units = %d, want 2", len(tailer.units))
	}
}

func TestJournaldTailerProcessLine(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	tests := []struct {
		name     string
		input    string
		wantLogs int
	}{
		{
			name:     "valid JSON entry",
			input:    `{"MESSAGE":"Server started","PRIORITY":"6","SYSLOG_IDENTIFIER":"myapp","__REALTIME_TIMESTAMP":"1704110400000000"}`,
			wantLogs: 1,
		},
		{
			name:     "error level",
			input:    `{"MESSAGE":"Connection failed","PRIORITY":"3","SYSLOG_IDENTIFIER":"myapp"}`,
			wantLogs: 1,
		},
		{
			name:     "malformed JSON",
			input:    `not valid json`,
			wantLogs: 0, // should be skipped
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sink.logs = nil // reset
			tailer.processLine(tt.input)

			count := sink.LogCount()
			if count != tt.wantLogs {
				t.Errorf("LogCount = %d, want %d", count, tt.wantLogs)
			}
		})
	}
}

// TestJournaldEmitsUnitAsTopLevelField pins the shape of journald log
// emission. The systemd unit is sent on two surfaces:
//   - LogEntry.Unit (top-level typed proto field)
//   - Attributes["systemd.unit"] (preserved in the map alongside the
//     column, OTel-semconv key)
//
// Both populated by design — agent rows match the shape an OTLP
// receiver would produce. The other journald attribute keys
// (syslog.identifier, journald._TRANSPORT) round-trip through the map
// with their OTel-aligned names.
func TestJournaldEmitsUnitAsTopLevelField(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	line := `{"MESSAGE":"hello","PRIORITY":"6",` +
		`"SYSLOG_IDENTIFIER":"caddy","_TRANSPORT":"stdout",` +
		`"_SYSTEMD_UNIT":"caddy.service",` +
		`"__REALTIME_TIMESTAMP":"1704110400000000"}`
	tailer.processLine(line)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]

	if got := entry.Unit; got != "caddy.service" {
		t.Errorf("LogEntry.Unit = %q, want caddy.service", got)
	}
	if got := entry.Attributes["systemd.unit"]; got != "caddy.service" {
		t.Errorf("Attributes[systemd.unit] = %q, want caddy.service (duplicate of LogEntry.Unit)", got)
	}
	if got := entry.Attributes["syslog.identifier"]; got != "caddy" {
		t.Errorf("Attributes[syslog.identifier] = %q, want caddy", got)
	}
	if got := entry.Attributes["journald._TRANSPORT"]; got != "stdout" {
		t.Errorf("Attributes[journald._TRANSPORT] = %q, want stdout", got)
	}
	// Only the OTel-aligned keys, never the bare journald names, nor
	// network.transport: that one is the network protocol.
	for _, bare := range []string{"unit", "syslog_identifier", "transport", "network.transport"} {
		if _, ok := entry.Attributes[bare]; ok {
			t.Errorf("attribute key %q present, agent should emit only the OTel-aligned name", bare)
		}
	}
}

// The names come from the systemd-journald table of the OpenTelemetry logs data
// model appendix.
func TestJournaldFieldNames(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	tailer.processLine(`{"MESSAGE":"m","PRIORITY":"6","SYSLOG_IDENTIFIER":"shop","_TRANSPORT":"journal",` +
		`"SYSLOG_FACILITY":"3","SYSLOG_PID":"123","SYSLOG_TIMESTAMP":"Dec 29 10:00:00 ",` +
		`"CODE_FILE":"main.c","CODE_LINE":"42","CODE_FUNC":"pay","ORDER_ID":"7"}`)

	want := map[string]string{
		"syslog.identifier":    "shop",
		"syslog.facility.code": "3",
		"syslog.pid":           "123",
		"syslog.timestamp":     "Dec 29 10:00:00 ",
		"code.file.path":       "main.c",
		"code.line.number":     "42",
		"code.function.name":   "pay",
		"journald._TRANSPORT":  "journal",
		"journald.ORDER_ID":    "7",
	}
	if got := sink.logs[0].Logs[0].Attributes; !maps.Equal(got, want) {
		t.Errorf("Attributes = %v, want %v", got, want)
	}
}

// TestJournaldStructuredFields pins the journald-native trace correlation +
// generic custom-field passthrough: an app emitting TRACE_ID/SPAN_ID as
// structured journald fields gets them promoted to the typed trace columns,
// other app fields flow to attributes under journald., and journald's own
// trusted `_`-prefixed fields are not leaked into attributes.
func TestJournaldStructuredFields(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	line := `{"MESSAGE":"http GET /x","PRIORITY":"6",` +
		`"_SYSTEMD_UNIT":"shop.service","_TRANSPORT":"stdout",` +
		`"TRACE_ID":"8e9d34db35f009322c315344f84d0b48","SPAN_ID":"04ef4b17ac15bdf7",` +
		`"USER_ID":"42","_PID":"123",` +
		`"__REALTIME_TIMESTAMP":"1704110400000000"}`
	tailer.processLine(line)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]

	// TRACE_ID/SPAN_ID promoted to typed columns, NOT the attributes map.
	if got := entry.TraceId; got != "8e9d34db35f009322c315344f84d0b48" {
		t.Errorf("LogEntry.TraceId = %q, want the structured TRACE_ID value", got)
	}
	if got := entry.SpanId; got != "04ef4b17ac15bdf7" {
		t.Errorf("LogEntry.SpanId = %q, want the structured SPAN_ID value", got)
	}
	for _, k := range []string{"trace_id", "span_id", "journald.TRACE_ID", "journald.SPAN_ID"} {
		if _, ok := entry.Attributes[k]; ok {
			t.Errorf("trace field %q leaked into attributes (should be a column only)", k)
		}
	}
	// Custom app field passed through.
	if got := entry.Attributes["journald.USER_ID"]; got != "42" {
		t.Errorf("Attributes[journald.USER_ID] = %q, want 42 (custom field passthrough)", got)
	}
	// journald trusted `_`-prefixed fields must not be passed through.
	for _, k := range []string{"_PID", "journald._PID", "journald._SYSTEMD_UNIT"} {
		if _, ok := entry.Attributes[k]; ok {
			t.Errorf("journald trusted field %q leaked into attributes", k)
		}
	}
	// Known envelope fields still mapped as before.
	if got := entry.Attributes["journald._TRANSPORT"]; got != "stdout" {
		t.Errorf("Attributes[journald._TRANSPORT] = %q, want stdout", got)
	}
	if got := entry.Unit; got != "shop.service" {
		t.Errorf("LogEntry.Unit = %q, want shop.service", got)
	}
}

// coredumpLine is a systemd-coredump entry as journalctl renders it: the
// diagnosis fields sit next to COREDUMP_ENVIRON, which carries every
// environment variable the dead process held.
const coredumpLine = `{"MESSAGE":"Process 4242 (postgres) of user 108 dumped core.","PRIORITY":"2",` +
	`"_SYSTEMD_UNIT":"systemd-coredump@0-4243-0.service","_TRANSPORT":"journal",` +
	`"COREDUMP_UNIT":"postgresql.service","COREDUMP_COMM":"postgres",` +
	`"COREDUMP_EXE":"/usr/lib/postgresql/16/bin/postgres","COREDUMP_SIGNAL_NAME":"SIGSEGV",` +
	`"COREDUMP_PID":"4242",` +
	`"COREDUMP_ENVIRON":"PGPASSWORD=hunter2 AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI",` +
	`"COREDUMP_CMDLINE":"postgres --password=hunter2",` +
	`"COREDUMP_PROC_MAPS":"55a1c000-55a1d000 r--p 00000000 fd:01 1234",` +
	`"COREDUMP_OPEN_FDS":"0:/dev/null",` +
	`"COREDUMP":"the core image itself",` +
	`"__REALTIME_TIMESTAMP":"1704110400000000"}`

// A crashing process hands systemd-coredump its entire environment, so a
// coredump entry is the densest secret in the journal: every credential the
// process held, in one field, in clear. Nobody asked us to collect that, so it
// is withheld unless the operator turns sensitive data on. What survives is the
// diagnosis — which binary died of which signal.
func TestJournaldCoredumpFieldsWithheldByDefault(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	tailer.processLine(coredumpLine)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]

	// The whole map: a withheld field must not get through under any name.
	want := map[string]string{
		"systemd.unit":                  "systemd-coredump@0-4243-0.service",
		"journald._TRANSPORT":           "journal",
		"journald.COREDUMP_UNIT":        "postgresql.service",
		"journald.COREDUMP_COMM":        "postgres",
		"journald.COREDUMP_EXE":         "/usr/lib/postgresql/16/bin/postgres",
		"journald.COREDUMP_SIGNAL_NAME": "SIGSEGV",
		"journald.COREDUMP_PID":         "4242",
	}
	if !maps.Equal(entry.Attributes, want) {
		t.Errorf("Attributes = %v, want only the diagnosis: %v", entry.Attributes, want)
	}
	if got := entry.Message; got != "Process 4242 (postgres) of user 108 dumped core." {
		t.Errorf("Message = %q, want the coredump message untouched", got)
	}
}

// Staging hosts hold no real secrets and full dumps are useful there, so the
// operator can opt in.
func TestJournaldCoredumpFieldsSentWhenPayloadAllowed(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil, WithCoredumpPayload(true))

	tailer.processLine(coredumpLine)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]

	if got := entry.Attributes["journald.COREDUMP_ENVIRON"]; got != "PGPASSWORD=hunter2 AWS_SECRET_ACCESS_KEY=wJalrXUtnFEMI" {
		t.Errorf("Attributes[journald.COREDUMP_ENVIRON] = %q, want the raw environment", got)
	}
	if got := entry.Attributes["journald.COREDUMP_CMDLINE"]; got != "postgres --password=hunter2" {
		t.Errorf("Attributes[journald.COREDUMP_CMDLINE] = %q, want the raw command line", got)
	}
}

// A structured journald field exists because the operator's code or runtime
// emits it — Docker's journald driver with --log-opt env= copies container
// environment variables in under their own names. We do not guess which of
// those are secrets: the operator names them, by glob, and the value is
// replaced while the key stays visible so they can see it happened.
func TestJournaldScrubsFieldsMatchingThePatterns(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil,
		WithFieldScrubber(NewFieldScrubber([]string{"*PASSWORD*", "acme_*_key"})))

	line := `{"MESSAGE":"started","PRIORITY":"6",` +
		`"PGPASSWORD":"hunter2","ACME_VAULT_KEY":"s3cr3t",` +
		`"USER_ID":"42","__REALTIME_TIMESTAMP":"1704110400000000"}`
	tailer.processLine(line)

	entry := sink.logs[0].Logs[0]
	for _, k := range []string{"journald.PGPASSWORD", "journald.ACME_VAULT_KEY"} {
		if got := entry.Attributes[k]; got != "********" {
			t.Errorf("Attributes[%s] = %q, want it masked", k, got)
		}
	}
	if got := entry.Attributes["journald.USER_ID"]; got != "42" {
		t.Errorf("Attributes[journald.USER_ID] = %q, want 42 — an unmatched field is untouched", got)
	}
}

// Nothing is masked until the operator says what: the patterns are the whole
// policy, there is no built-in list to fall back on.
func TestJournaldScrubsNothingWithoutPatterns(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil,
		WithFieldScrubber(NewFieldScrubber(nil)))

	tailer.processLine(`{"MESSAGE":"started","PRIORITY":"6","PGPASSWORD":"hunter2"}`)

	if got := sink.logs[0].Logs[0].Attributes["journald.PGPASSWORD"]; got != "hunter2" {
		t.Errorf("Attributes[journald.PGPASSWORD] = %q, want it untouched", got)
	}
}

// TestJournaldProcessLineAttributesPerUnit pins the per-unit
// attribution lookup. The map drives `service.name` /
// `service.namespace` for the matching unit; other units land
// unattributed even when they're listed in the units filter.
//
// Normalisation: the operator may write `shop` or
// `shop.service` indifferently; entry.Unit from journalctl
// always carries the full `.service` form. The lookup strips the
// suffix on both sides — this test pins the `shop` →
// `shop.service` match.
func TestJournaldProcessLineAttributesPerUnit(t *testing.T) {
	sink := &mockSink{}
	attrs := map[string]UnitAttribution{
		"shop": {Service: "shop", Project: "shop"},
	}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, attrs)

	cases := []struct {
		name             string
		unit             string
		wantServiceName  string
		wantServiceNS    string
		wantUnitTopLevel string
	}{
		{
			name:             "attributed unit (full name) gets both attrs",
			unit:             "shop.service",
			wantServiceName:  "shop",
			wantServiceNS:    "shop",
			wantUnitTopLevel: "shop.service",
		},
		{
			name:             "unattributed unit stays without service attrs",
			unit:             "sshd.service",
			wantServiceName:  "",
			wantServiceNS:    "",
			wantUnitTopLevel: "sshd.service",
		},
		{
			name:             "unit with no .service suffix in journal still matches",
			unit:             "shop",
			wantServiceName:  "shop",
			wantServiceNS:    "shop",
			wantUnitTopLevel: "shop",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sink.logs = nil
			line := `{"MESSAGE":"hello","PRIORITY":"6",` +
				`"_SYSTEMD_UNIT":"` + c.unit + `",` +
				`"__REALTIME_TIMESTAMP":"1704110400000000"}`
			tailer.processLine(line)

			if got := sink.LogCount(); got != 1 {
				t.Fatalf("LogCount = %d, want 1", got)
			}
			entry := sink.logs[0].Logs[0]

			if got := entry.Attributes["service.name"]; got != c.wantServiceName {
				t.Errorf("Attributes[service.name] = %q, want %q", got, c.wantServiceName)
			}
			if got := entry.Attributes["service.namespace"]; got != c.wantServiceNS {
				t.Errorf("Attributes[service.namespace] = %q, want %q", got, c.wantServiceNS)
			}
			if got := entry.Unit; got != c.wantUnitTopLevel {
				t.Errorf("LogEntry.Unit = %q, want %q (the raw field is always the unmodified value from journalctl)", got, c.wantUnitTopLevel)
			}
		})
	}
}

// TestJournaldProcessLine_PartialAttribution pins the case where a
// unit has only Service set (no Project). The lookup must still
// hit and set service.name; service.namespace stays empty, so the
// line belongs to a service and to no Project.
func TestJournaldProcessLine_PartialAttribution(t *testing.T) {
	sink := &mockSink{}
	attrs := map[string]UnitAttribution{
		"caddy": {Service: "caddy"}, // no Project
	}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, attrs)

	line := `{"MESSAGE":"x","PRIORITY":"6","_SYSTEMD_UNIT":"caddy.service","__REALTIME_TIMESTAMP":"1704110400000000"}`
	tailer.processLine(line)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	entry := sink.logs[0].Logs[0]
	if got := entry.Attributes["service.name"]; got != "caddy" {
		t.Errorf("service.name = %q, want caddy", got)
	}
	if _, ok := entry.Attributes["service.namespace"]; ok {
		t.Errorf("service.namespace must NOT be set when only Service is configured")
	}
}

func TestPriorityToLevel(t *testing.T) {
	tests := []struct {
		priority string
		want     string
	}{
		{"0", "fatal"}, // emerg
		{"1", "fatal"}, // alert
		{"2", "fatal"}, // crit
		{"3", "error"}, // err
		{"4", "warn"},  // warning
		{"5", "info"},  // notice
		{"6", "info"},  // info
		{"7", "debug"}, // debug
		{"9", "info"},  // unknown -> info
	}

	for _, tt := range tests {
		t.Run(tt.priority, func(t *testing.T) {
			got := priorityToLevel(tt.priority)
			if got != tt.want {
				t.Errorf("priorityToLevel(%s) = %s, want %s", tt.priority, got, tt.want)
			}
		})
	}
}

// TestJournaldMalformedTimestampFallsBackToNow pins that a malformed
// __REALTIME_TIMESTAMP falls back to the current time rather than silently
// emitting a 1970 timestamp (time.Unix(0,0)).
func TestJournaldMalformedTimestampFallsBackToNow(t *testing.T) {
	sink := &mockSink{}
	tailer := NewJournaldTailer(sink, uuid.New(), "test-host", nil, nil)

	before := time.Now().Add(-time.Minute)
	tailer.processLine(`{"MESSAGE":"hi","PRIORITY":"6","__REALTIME_TIMESTAMP":"not-a-number"}`)

	if got := sink.LogCount(); got != 1 {
		t.Fatalf("LogCount = %d, want 1", got)
	}
	ts := time.Unix(0, sink.logs[0].Logs[0].TimestampUnixNano)
	if ts.Before(before) {
		t.Errorf("timestamp = %s, want ~now (malformed timestamp must not yield 1970)", ts)
	}
}
