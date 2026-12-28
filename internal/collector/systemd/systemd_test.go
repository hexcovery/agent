package systemd

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// sampleOutput mimics `systemctl list-units --type=service --all --no-legend
// --no-pager --plain`: four whitespace-separated columns then a free-text
// description. Includes a failed unit to exercise non-"active" states.
const sampleOutput = `nginx.service          loaded active   running Web server
ssh.service            loaded active   running OpenSSH server
broken.service         loaded failed   failed  A unit that failed to start
mounted.service        loaded inactive dead    Some inactive unit
not-found.service      not-found inactive dead  Unit file vanished
`

func TestCollect_ParsesUnits(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newWithList(sink, uuid.New(), "fixture-host",
		func(_ context.Context) ([]byte, error) { return []byte(sampleOutput), nil })

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	byName := map[string]struct{ load, active, sub string }{}
	for _, u := range msgs[0].SystemdUnits {
		if u.Host != "fixture-host" {
			t.Errorf("Host = %q, want fixture-host", u.Host)
		}
		byName[u.Unit] = struct{ load, active, sub string }{u.LoadState, u.ActiveState, u.SubState}
	}
	if len(byName) != 5 {
		t.Fatalf("expected 5 units, got %d: %v", len(byName), byName)
	}

	nginx := byName["nginx.service"]
	if nginx.load != "loaded" || nginx.active != "active" || nginx.sub != "running" {
		t.Errorf("nginx = %+v, want loaded/active/running", nginx)
	}
	broken := byName["broken.service"]
	if broken.active != "failed" || broken.sub != "failed" {
		t.Errorf("broken = %+v, want active=failed/sub=failed", broken)
	}
	nf := byName["not-found.service"]
	if nf.load != "not-found" {
		t.Errorf("not-found load = %q, want not-found", nf.load)
	}
}

// TestCollect_NoSystemd asserts that a systemctl error (non-systemd host) is
// swallowed: Collect returns nil and emits nothing.
func TestCollect_NoSystemd(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newWithList(sink, uuid.New(), "fixture-host",
		func(_ context.Context) ([]byte, error) { return nil, errors.New("exec: systemctl not found") })

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect should swallow the error, got %v", err)
	}
	if len(sink.Messages()) != 0 {
		t.Errorf("expected no messages on systemctl failure, got %d", len(sink.Messages()))
	}
}

// A systemctl killed by the collection deadline means a stalled D-Bus, not a
// host without systemd. Reporting it as the latter would be wrong and, since
// the notice is held back while the condition persists, would silence the next
// real failure.
func TestCollect_DeadlineIsNotAMissingSystemd(t *testing.T) {
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	var deadline bool
	col := newWithList(&collectortest.Sink{}, uuid.New(), "fixture-host",
		func(ctx context.Context) ([]byte, error) {
			if deadline {
				return nil, ctx.Err()
			}
			return nil, errors.New("exec: systemctl not found")
		})

	deadline = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := col.Collect(ctx); err != nil {
		t.Fatalf("Collect should swallow the error, got %v", err)
	}
	if got := buf.String(); strings.Contains(got, "not answering") {
		t.Errorf("a canceled systemctl was reported as a missing systemd:\n%s", got)
	}

	// The condition was not marked: a real failure on the same collector is
	// still reported.
	buf.Reset()
	deadline = false
	_ = col.Collect(context.Background())
	if got := buf.String(); !strings.Contains(got, "not answering") {
		t.Errorf("a real systemctl failure went unreported:\n%s", got)
	}
}

// A D-Bus that breaks, recovers and breaks again is two separate outages, and
// the operator has to hear about the second one. Warning once per process
// would report the first and hide every one after it.
func TestSystemctlFailureIsReportedAgainAfterARecovery(t *testing.T) {
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	var fail bool
	col := newWithList(&collectortest.Sink{}, uuid.New(), "fixture-host",
		func(_ context.Context) ([]byte, error) {
			if fail {
				return nil, errors.New("Failed to connect to bus")
			}
			return []byte("nginx.service loaded active running desc\n"), nil
		})

	warnings := func() int {
		return strings.Count(buf.String(), "systemctl is not answering")
	}

	fail = true
	_ = col.Collect(context.Background())
	_ = col.Collect(context.Background())
	if got := warnings(); got != 1 {
		t.Fatalf("a persistent failure logged %d times, want 1", got)
	}

	fail = false
	_ = col.Collect(context.Background())

	fail = true
	_ = col.Collect(context.Background())
	if got := warnings(); got != 2 {
		t.Errorf("the failure after a recovery logged %d times in total, want 2", got)
	}
}

// TestParseUnits_SkipsShortRows ensures malformed rows (fewer than 4 columns)
// are dropped rather than emitted with empty states.
func TestParseUnits_SkipsShortRows(t *testing.T) {
	out := "good.service loaded active running desc\nbad row only\n\n"
	units := parseUnits([]byte(out))
	if len(units) != 1 || units[0].name != "good.service" {
		t.Fatalf("expected only good.service, got %+v", units)
	}
}

func TestName(t *testing.T) {
	col := New(&collectortest.Sink{}, uuid.New(), "h")
	if col.Name() != "systemd" {
		t.Errorf("Name() = %q, want systemd", col.Name())
	}
}
