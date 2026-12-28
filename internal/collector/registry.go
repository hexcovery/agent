package collector

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"
)

// defaultStopTimeout bounds how long shutdown waits for collectors. A
// collector parked in a syscall — statfs on a mount whose server is gone —
// never returns, and waiting for it only burns the grace period systemd (90s)
// or Kubernetes (30s) allows before SIGKILL, taking the exporter's final flush
// with it.
const defaultStopTimeout = 5 * time.Second

// Registry manages the lifecycle of collectors.
type Registry struct {
	collectors  []collectorEntry
	wg          sync.WaitGroup
	cancel      context.CancelFunc
	stopTimeout time.Duration

	// running tracks the collectors whose goroutine has not returned, so a
	// shutdown that gives up can name them.
	runningMu sync.Mutex
	running   map[string]bool
}

// collectorEntry pairs a collector with its collection interval.
type collectorEntry struct {
	collector Collector
	interval  time.Duration
}

// NewRegistry creates a new collector registry.
func NewRegistry() *Registry {
	return &Registry{
		collectors:  make([]collectorEntry, 0),
		stopTimeout: defaultStopTimeout,
		running:     make(map[string]bool),
	}
}

// Register adds a collector to the registry with the specified interval.
func (r *Registry) Register(collector Collector, interval time.Duration) {
	r.collectors = append(r.collectors, collectorEntry{
		collector: collector,
		interval:  interval,
	})
}

// Len is how many collectors are registered.
func (r *Registry) Len() int { return len(r.collectors) }

// Start begins collection for all registered collectors, each on its own
// ticker in a separate goroutine. An empty registry is a legitimate setup (a
// logs-only DaemonSet has no periodic collector) and starts nothing.
func (r *Registry) Start() {
	if len(r.collectors) == 0 {
		slog.Info("no periodic collectors configured")
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel

	for _, entry := range r.collectors {
		r.wg.Add(1)
		go r.run(ctx, entry.collector, entry.interval)
	}

	slog.Info("collectors started", "count", len(r.collectors))
}

// run executes a collector on a ticker.
func (r *Registry) run(ctx context.Context, collector Collector, interval time.Duration) {
	defer r.wg.Done()
	r.markRunning(collector.Name(), true)
	defer r.markRunning(collector.Name(), false)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	slog.Info("collector started", "collector", collector.Name(), "interval", interval)

	// Collect immediately on start
	if err := r.collectSafe(ctx, collector, interval); err != nil {
		slog.Warn("initial collection failed", "collector", collector.Name(), "err", err)
	}

	for {
		select {
		case <-ctx.Done():
			slog.Info("collector stopped", "collector", collector.Name())
			return
		case <-ticker.C:
			if err := r.collectSafe(ctx, collector, interval); err != nil {
				slog.Warn("collection failed", "collector", collector.Name(), "err", err)
			}
		}
	}
}

// collectSafe runs one collection with panic recovery, a deadline of the
// collector's own interval, and a watchdog.
//
// The deadline reaches only the collectors that observe cancellation —
// systemd's `systemctl`, the Kubernetes API calls. Most read files and
// syscalls and never look at a context, and a goroutine already inside
// statfs(2) on a dead NFS mount cannot be reached at all: the context is a
// signal, and nothing in the kernel is listening for it.
//
// Which is why the watchdog matters more than the deadline. Unannounced, a
// collection that never returns is silent — the ticker keeps firing into a
// goroutine that is not waiting for it, ticks are dropped rather than queued,
// and the collector simply stops producing while the agent looks healthy.
// Saying so out loud is the difference between a mystery and a log line.
func (r *Registry) collectSafe(ctx context.Context, collector Collector, interval time.Duration) (err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("panic: %v", rec)
		}
	}()

	ctx, cancel := context.WithTimeout(ctx, interval)
	defer cancel()

	overrun := time.AfterFunc(2*interval, func() {
		slog.Warn("collector has not returned, its metrics are not being collected",
			"collector", collector.Name(), "after", 2*interval)
	})
	defer overrun.Stop()

	return collector.Collect(ctx)
}

// Stop gracefully stops all collectors, giving up on the ones that cannot be
// stopped. A goroutine parked in an uninterruptible syscall will not come back
// however long we wait, and waiting spends the shutdown budget that the
// exporter's final flush needs.
func (r *Registry) Stop() {
	if r.cancel == nil {
		return
	}
	slog.Info("stopping collectors")
	r.cancel()

	stopped := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(stopped)
	}()

	select {
	case <-stopped:
		slog.Info("all collectors stopped")
	case <-time.After(r.stopTimeout):
		slog.Warn("giving up on collectors that did not stop; they are stuck in a call that ignores cancellation",
			"waited", r.stopTimeout, "collectors", r.runningNames())
	}
}

func (r *Registry) markRunning(name string, running bool) {
	r.runningMu.Lock()
	defer r.runningMu.Unlock()
	if running {
		r.running[name] = true
		return
	}
	delete(r.running, name)
}

// runningNames lists the collectors whose goroutine has not returned, so the
// shutdown line names them instead of leaving the operator to guess.
func (r *Registry) runningNames() []string {
	r.runningMu.Lock()
	defer r.runningMu.Unlock()
	names := make([]string, 0, len(r.running))
	for name := range r.running {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
