package k8s

import (
	"bytes"
	"errors"
	"log"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// syncBuffer is a thread-safe bytes.Buffer for capturing concurrent log writes.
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

func podEvent(uid string, count int32, at time.Time) *corev1.Event {
	return &corev1.Event{
		ObjectMeta:     metav1.ObjectMeta{Name: uid, Namespace: "team-a", UID: types.UID(uid)},
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "web-0"},
		Reason:         "BackOff",
		Source:         corev1.EventSource{Component: "kubelet"},
		Count:          count,
		LastTimestamp:  metav1.NewTime(at),
	}
}

func sentEvents(sink *collectortest.Sink) []*ingestpb.K8SEvent {
	var out []*ingestpb.K8SEvent
	for _, m := range sink.Messages() {
		out = append(out, m.K8sEvents...)
	}
	return out
}

// A watch opened without a resource version replays every event the API still
// holds: the ones from before this agent were sent by the previous one.
func TestEventCollector_ReplayedEventsAreNotSentAgain(t *testing.T) {
	sink := &collectortest.Sink{}
	c := NewEventCollector(newTestClient(), sink, uuid.New())
	started := time.Now()
	c.started = started
	var handed []types.UID
	c.OnEvent(func(ev *corev1.Event) { handed = append(handed, ev.UID) })

	c.processEvent(podEvent("old", 3, started.Add(-20*time.Minute)))
	at := started.Add(time.Minute).Truncate(time.Second)
	c.processEvent(podEvent("new", 1, at))
	c.processEvent(podEvent("new", 1, at))
	c.processEvent(podEvent("new", 2, at.Add(time.Minute)))

	got := sentEvents(sink)
	if len(got) != 2 || got[0].Count != 1 || got[1].Count != 2 {
		t.Fatalf("sent %v, want the new event once per occurrence", got)
	}
	if got[0].TimestampUnixNano != at.UnixNano() {
		t.Errorf("timestamp = %s, want the event's own %s", time.Unix(0, got[0].TimestampUnixNano), at)
	}
	if want := []types.UID{"old", "new", "new"}; !slices.Equal(handed, want) {
		t.Errorf("handed over %v, want %v: a node removed before the start is read from its old event", handed, want)
	}
}

// Events written through events.k8s.io carry their count, time and source in
// other fields.
func TestEventCollector_ReadsTheNewerEventFields(t *testing.T) {
	sink := &collectortest.Sink{}
	c := NewEventCollector(newTestClient(), sink, uuid.New())
	first := time.Now().Add(time.Minute).Truncate(time.Microsecond)
	last := first.Add(time.Minute)
	ev := &corev1.Event{
		ObjectMeta:          metav1.ObjectMeta{Name: "e", Namespace: "team-a", UID: "e"},
		Reason:              "FailedScheduling",
		EventTime:           metav1.NewMicroTime(first),
		ReportingController: "default-scheduler",
		ReportingInstance:   "default-scheduler-node-a",
	}
	c.processEvent(ev)
	again := ev.DeepCopy()
	again.Series = &corev1.EventSeries{Count: 4, LastObservedTime: metav1.NewMicroTime(last)}
	c.processEvent(again)

	got := sentEvents(sink)
	if len(got) != 2 {
		t.Fatalf("sent %d events, want 2", len(got))
	}
	if got[0].Count != 1 || got[0].TimestampUnixNano != first.UnixNano() ||
		got[0].SourceComponent != "default-scheduler" {
		t.Errorf("first = %v, want one occurrence at %s from default-scheduler", got[0], first)
	}
	if got[1].Count != 4 || got[1].TimestampUnixNano != last.UnixNano() {
		t.Errorf("second = %v, want 4 occurrences, the last at %s", got[1], last)
	}
}

// An API server that closes every watch at once must not be called in a loop.
func TestEventCollector_WaitsBeforeReopeningAWatch(t *testing.T) {
	cs := fake.NewSimpleClientset()
	var opened atomic.Int32
	cs.PrependWatchReactor("events", func(_ clienttesting.Action) (bool, watch.Interface, error) {
		opened.Add(1)
		w := watch.NewFake()
		w.Stop()
		return true, w, nil
	})
	client := newTestClient()
	client.Clientset = cs
	c := NewEventCollector(client, &collectortest.Sink{}, uuid.New())
	c.retryDelay = time.Hour

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	time.Sleep(50 * time.Millisecond)
	c.Stop()

	if n := opened.Load(); n != 1 {
		t.Errorf("the watch was opened %d times within the retry delay, want 1", n)
	}
}

// What the API has dropped cannot be replayed, and is not remembered.
func TestEventCollector_ForgetsDeletedEvents(t *testing.T) {
	cs := fake.NewSimpleClientset()
	w := watch.NewFake()
	cs.PrependWatchReactor("events", func(_ clienttesting.Action) (bool, watch.Interface, error) {
		return true, w, nil
	})
	client := newTestClient()
	client.Clientset = cs
	c := NewEventCollector(client, &collectortest.Sink{}, uuid.New())
	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	ev := podEvent("e", 1, time.Now())
	w.Add(ev)
	w.Delete(ev)
	w.Stop()
	c.Stop()

	if len(c.seen) != 0 {
		t.Errorf("%d events remembered, want none", len(c.seen))
	}
}

// TestEventCollectorLogsOnWatchFailure verifies that when the Events Watch
// call fails, the collector logs the error before retrying. Without this log,
// transient API problems would be invisible to the operator.
func TestEventCollectorLogsOnWatchFailure(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependWatchReactor("events", func(_ clienttesting.Action) (bool, watch.Interface, error) {
		return true, nil, errors.New("simulated watch failure")
	})

	client := newTestClient()
	client.Clientset = cs

	// Thread-safe log capture: the warning comes from watchEvents' goroutine.
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	sink := &collectortest.Sink{}
	c := NewEventCollector(client, sink, uuid.New())
	// Shrink the retry delay on this collector instance only — no global
	// state to restore.
	c.retryDelay = 10 * time.Millisecond

	if err := c.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Allow one or two retry cycles to fire.
	time.Sleep(50 * time.Millisecond)
	c.Stop()

	if !strings.Contains(buf.String(), "K8s event watch failed") {
		t.Errorf("expected log containing 'K8s event watch failed', got %q", buf.String())
	}
}
