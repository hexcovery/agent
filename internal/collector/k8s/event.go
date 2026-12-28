package k8s

import (
	"cmp"
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/watch"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// defaultEventRetryDelay is the default pause between two watches. Stored on EventCollector.retryDelay so tests can
// shorten it without mutating package-level state.
const defaultEventRetryDelay = 5 * time.Second

// EventCollector watches and collects Kubernetes events.
//
// API note: this watches only the legacy core/v1 Events API. Kubernetes 1.19+
// also has events.k8s.io/v1, used by some newer controllers. In practice the
// kubelet, scheduler, and controller-manager dual-write to both APIs for
// backward compatibility, so we still see the events that matter. If a future
// component emits only to events.k8s.io/v1 we will need to add a second
// watcher with cross-API dedup.
type EventCollector struct {
	client       *Client
	sink         collector.Sink
	clusterIDBin []byte

	// retryDelay is how long the watcher waits before opening a watch again.
	// Defaults to defaultEventRetryDelay; tests may change it on a
	// freshly-constructed collector.
	retryDelay time.Duration

	// started tells the events that happened under this collector from the ones
	// a new watch replays.
	started time.Time

	// seen is the count each event was last handled with, for as long as the API
	// keeps the event: every new watch replays them all. Only the watch
	// goroutine uses it.
	seen map[types.UID]uint32

	onEvent func(*corev1.Event)

	// Watch management
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewEventCollector creates a new event collector.
func NewEventCollector(client *Client, sink collector.Sink, clusterID uuid.UUID) *EventCollector {
	ctx, cancel := context.WithCancel(context.Background())

	return &EventCollector{
		client:       client,
		sink:         sink,
		clusterIDBin: clusterID[:],
		retryDelay:   defaultEventRetryDelay,
		seen:         make(map[types.UID]uint32),
		ctx:          ctx,
		cancel:       cancel,
	}
}

// OnEvent hands every event to fn as well, those from before Start included.
// Set it before Start.
func (c *EventCollector) OnEvent(fn func(*corev1.Event)) {
	c.onEvent = fn
}

// Start begins watching events.
func (c *EventCollector) Start() error {
	c.started = time.Now()
	c.wg.Add(1)
	go c.watchEvents(c.client.Namespace)

	return nil
}

// Stop stops watching events.
func (c *EventCollector) Stop() {
	c.cancel()
	c.wg.Wait()
}

// watchEvents watches for new events, opening the watch again whenever the API
// server ends it. The pause in between loses nothing, since a new watch replays
// what the API holds, and keeps a server that ends every watch at once from
// being called in a loop.
func (c *EventCollector) watchEvents(namespace string) {
	defer c.wg.Done()

	for {
		if err := c.watchOnce(namespace); err != nil && c.ctx.Err() == nil {
			slog.Warn("K8s event watch failed, retrying", "err", err, "retry_in", c.retryDelay)
		}
		select {
		case <-time.After(c.retryDelay):
		case <-c.ctx.Done():
			return
		}
	}
}

// watchOnce handles the events of one watch until it ends.
func (c *EventCollector) watchOnce(namespace string) error {
	watcher, err := c.client.Clientset.CoreV1().Events(namespace).Watch(c.ctx, metav1.ListOptions{})
	if err != nil {
		return err
	}
	defer watcher.Stop()

	for change := range watcher.ResultChan() {
		if change.Type == watch.Error {
			return apierrors.FromObject(change.Object)
		}
		event, ok := change.Object.(*corev1.Event)
		if !ok {
			continue
		}
		switch change.Type {
		case watch.Added, watch.Modified:
			c.processEvent(event)
		case watch.Deleted:
			delete(c.seen, event.UID)
		}
	}
	return nil
}

// processEvent reports an event once per occurrence. One that last happened
// before this collector started is a replay, already sent by the agent that was
// running then.
func (c *EventCollector) processEvent(event *corev1.Event) {
	count := eventCount(event)
	if last, ok := c.seen[event.UID]; ok && last == count {
		return
	}
	c.seen[event.UID] = count

	if c.onEvent != nil {
		c.onEvent(event)
	}
	at := eventTime(event)
	// Event times can be whole seconds.
	if at.Before(c.started.Truncate(time.Second)) {
		return
	}

	metric := &ingestpb.K8SEvent{
		ClusterId:         c.clusterIDBin,
		TimestampUnixNano: at.UnixNano(),
		Cluster:           c.client.ClusterName,
		Namespace:         event.Namespace,
		ObjectKind:        event.InvolvedObject.Kind,
		ObjectName:        event.InvolvedObject.Name,
		Type:              event.Type,
		Reason:            event.Reason,
		Message:           event.Message,
		Count:             count,
		SourceComponent:   cmp.Or(event.Source.Component, event.ReportingController),
		SourceHost:        event.Source.Host,
	}

	c.sink.Send(&collector.Message{
		K8sEvents: []*ingestpb.K8SEvent{metric},
	})
}

// eventCount is how many times an event happened. Those written through
// events.k8s.io leave Count at 0 and have a series only from the second time.
func eventCount(event *corev1.Event) uint32 {
	if event.Series != nil {
		return max(1, safeconv.U32(event.Series.Count))
	}
	return max(1, safeconv.U32(event.Count))
}
