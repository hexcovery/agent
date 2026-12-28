package collector

import (
	"bytes"
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"
)

// mockCollector is a test collector that counts collections.
type mockCollector struct {
	name       string
	collectErr error
	mu         sync.Mutex
	count      int
}

func (m *mockCollector) Name() string {
	return m.name
}

func (m *mockCollector) Collect(ctx context.Context) error {
	m.mu.Lock()
	m.count++
	m.mu.Unlock()
	return m.collectErr
}

func (m *mockCollector) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count
}

// waitForCount blocks until the collector has run n times, instead of sleeping
// for however long the ticks ought to take: a loaded runner makes that estimate
// wrong, and the failure it produces ("count = 1, want >= 2") describes the
// machine rather than the registry.
func waitForCount(t *testing.T, c *mockCollector, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if c.Count() >= n {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("%s collected %d times in 2s, want %d — the registry stopped ticking it", c.name, c.Count(), n)
}

func TestRegistry(t *testing.T) {
	registry := NewRegistry()

	collector1 := &mockCollector{name: "test1"}
	collector2 := &mockCollector{name: "test2"}

	registry.Register(collector1, 10*time.Millisecond)
	registry.Register(collector2, 10*time.Millisecond)
	registry.Start()
	defer registry.Stop()

	// Twice each: the collection on registration, plus at least one tick.
	waitForCount(t, collector1, 2)
	waitForCount(t, collector2, 2)
}

func TestRegistryPanicRecovery(t *testing.T) {
	registry := NewRegistry()

	panicCollector := &panicCollector{name: "panic"}
	normalCollector := &mockCollector{name: "normal"}

	registry.Register(panicCollector, 10*time.Millisecond)
	registry.Register(normalCollector, 10*time.Millisecond)
	registry.Start()
	defer registry.Stop()

	// The panicking collector must not take its neighbour's ticker with it.
	waitForCount(t, normalCollector, 2)
}

// A logs-only agent registers no periodic collector: Start and Stop must be
// harmless no-ops, not a startup failure.
func TestRegistryNoCollectors(t *testing.T) {
	registry := NewRegistry()

	done := make(chan struct{})
	go func() {
		registry.Start()
		registry.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("an empty registry did not start and stop")
	}
}

// panicCollector panics on every collection.
type panicCollector struct {
	name string
}

func (p *panicCollector) Name() string {
	return p.name
}

func (p *panicCollector) Collect(ctx context.Context) error {
	panic("intentional panic")
}

// blockingCollector ignores cancellation, the way a collector stuck inside a
// syscall does: the context is a signal, and a thread in the kernel is not
// listening. release lets the test end it.
type blockingCollector struct {
	name    string
	release chan struct{}
	ctxErr  chan error
}

func (b *blockingCollector) Name() string { return b.name }

func (b *blockingCollector) Collect(ctx context.Context) error {
	<-b.release
	if b.ctxErr != nil {
		b.ctxErr <- ctx.Err()
	}
	return nil
}

// A collector gets no more than its own interval: running past it buys
// nothing, since the tick it would land on is already lost.
func TestCollectGetsItsIntervalAsDeadline(t *testing.T) {
	deadlines := make(chan time.Duration, 1)
	r := NewRegistry()
	r.Register(&deadlineCollector{deadlines: deadlines}, 30*time.Second)

	r.Start()
	defer r.Stop()

	select {
	case got := <-deadlines:
		// Allow for the time between deriving the context and reading it.
		if got < 29*time.Second || got > 30*time.Second {
			t.Errorf("deadline in %v, want just under the 30s interval", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the collector never ran")
	}
}

// deadlineCollector reports how long its context has left.
type deadlineCollector struct {
	deadlines chan time.Duration
}

func (d *deadlineCollector) Name() string { return "deadline" }

func (d *deadlineCollector) Collect(ctx context.Context) error {
	deadline, ok := ctx.Deadline()
	if !ok {
		d.deadlines <- 0
		return nil
	}
	select {
	case d.deadlines <- time.Until(deadline):
	default:
	}
	return nil
}

// Most collectors cannot be canceled — they are file reads and syscalls that
// never look at the context — so the one thing the registry can still do about
// a collection that hangs is say so: the ticker keeps firing into a goroutine
// that is not there.
func TestSlowCollectionIsReported(t *testing.T) {
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	release := make(chan struct{})
	r := NewRegistry()
	r.Register(&blockingCollector{name: "wedged", release: release}, 20*time.Millisecond)

	r.Start()
	time.Sleep(200 * time.Millisecond)
	close(release)
	r.Stop()

	if got := buf.String(); !strings.Contains(got, "wedged") || !strings.Contains(got, "has not returned") {
		t.Errorf("no overrun warning naming the collector, got:\n%s", got)
	}
}

// Shutdown cannot wait for a goroutine parked in a syscall: nothing will ever
// wake it, and systemd (90s) or Kubernetes (30s) ends the process with SIGKILL
// while the exporter's final flush is still queued behind it.
func TestStopGivesUpOnAStuckCollector(t *testing.T) {
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	release := make(chan struct{})
	defer close(release)

	r := NewRegistry()
	r.stopTimeout = 100 * time.Millisecond
	r.Register(&blockingCollector{name: "wedged", release: release}, time.Second)
	r.Start()

	done := make(chan struct{})
	go func() {
		r.Stop()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop waited for a collector that will never return")
	}
	if got := buf.String(); !strings.Contains(got, "wedged") {
		t.Errorf("shutdown did not name the collector that did not stop, got:\n%s", got)
	}
}

// syncBuffer is a bytes.Buffer safe for the concurrent log writes of several
// collector goroutines.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}
