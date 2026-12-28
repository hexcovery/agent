package exporter

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/connectivity"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"

	"github.com/hexcovery/agent/internal/collector"
)

// fakeServer is a test gRPC server that records received data.
type fakeServer struct {
	ingestpb.UnimplementedIngestServiceServer
	mu          sync.Mutex
	hosts       []*ingestpb.HostMetric
	disks       []*ingestpb.DiskMetric
	filesystems []*ingestpb.FilesystemMetric
	networks    []*ingestpb.NetworkMetric
	processes   []*ingestpb.ProcessMetric
	lifecycle   []*ingestpb.LifecycleEvent
	failLife    codes.Code   // when not OK, ExportLifecycleEvents fails with this code
	lifeTimeout atomic.Int32 // ExportLifecycleEvents answers DeadlineExceeded this many more times
	apiKeys     []string
	encodings   []string   // grpc-encoding of each request, "" when uncompressed
	failHosts   codes.Code // when not OK, ExportHosts fails with this code
	hostCalls   atomic.Int32
	firstWait   time.Duration // when set, the first ExportHosts is refused asking to wait this long
	hostTimes   []time.Time   // when each ExportHosts arrived
}

// exhausted is a ResourceExhausted refusal that asks to send again after wait.
func exhausted(msg string, wait time.Duration) error {
	st, err := status.New(codes.ResourceExhausted, msg).
		WithDetails(&errdetails.RetryInfo{RetryDelay: durationpb.New(wait)})
	if err != nil {
		panic(err)
	}
	return st.Err()
}

func (f *fakeServer) ExportHosts(ctx context.Context, req *ingestpb.ExportHostsRequest) (*ingestpb.ExportHostsResponse, error) {
	calls := f.hostCalls.Add(1)
	if f.failHosts != codes.OK {
		return nil, status.Error(f.failHosts, "simulated failure")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hostTimes = append(f.hostTimes, time.Now())
	if f.firstWait > 0 && calls == 1 {
		return nil, exhausted("full", f.firstWait)
	}
	f.hosts = append(f.hosts, req.Hosts...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportHostsResponse{Received: uint32(len(req.Hosts))}, nil
}

func (f *fakeServer) ExportDisks(ctx context.Context, req *ingestpb.ExportDisksRequest) (*ingestpb.ExportDisksResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disks = append(f.disks, req.Disks...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportDisksResponse{Received: uint32(len(req.Disks))}, nil
}

func (f *fakeServer) ExportFilesystems(
	ctx context.Context, req *ingestpb.ExportFilesystemsRequest,
) (*ingestpb.ExportFilesystemsResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filesystems = append(f.filesystems, req.Filesystems...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportFilesystemsResponse{Received: uint32(len(req.Filesystems))}, nil
}

func (f *fakeServer) ExportNetworks(ctx context.Context, req *ingestpb.ExportNetworksRequest) (*ingestpb.ExportNetworksResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks = append(f.networks, req.Networks...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportNetworksResponse{Received: uint32(len(req.Networks))}, nil
}

func (f *fakeServer) ExportProcesses(ctx context.Context, req *ingestpb.ExportProcessesRequest) (*ingestpb.ExportProcessesResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.processes = append(f.processes, req.Processes...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportProcessesResponse{Received: uint32(len(req.Processes))}, nil
}

func (f *fakeServer) ExportLifecycleEvents(
	ctx context.Context, req *ingestpb.ExportLifecycleEventsRequest,
) (*ingestpb.ExportLifecycleEventsResponse, error) {
	if f.failLife != codes.OK {
		return nil, status.Error(f.failLife, "simulated failure")
	}
	if f.lifeTimeout.Add(-1) >= 0 {
		return nil, status.Error(codes.DeadlineExceeded, "context deadline exceeded")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lifecycle = append(f.lifecycle, req.Events...)
	f.recordAPIKeyLocked(ctx)
	return &ingestpb.ExportLifecycleEventsResponse{Received: uint32(len(req.Events))}, nil
}

func (f *fakeServer) getLifecycle() []*ingestpb.LifecycleEvent {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lifecycle
}

func (f *fakeServer) recordAPIKeyLocked(ctx context.Context) {
	md, ok := metadata.FromIncomingContext(ctx)
	if ok {
		keys := md.Get("x-api-key")
		if len(keys) > 0 {
			f.apiKeys = append(f.apiKeys, keys[0])
		}
	}
}

func (f *fakeServer) getEncodings() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.encodings
}

// HandleRPC records each request's compression: gRPC strips the reserved
// grpc-encoding header from handler metadata, so stats are the only place to
// see it server-side.
func (f *fakeServer) HandleRPC(_ context.Context, s stats.RPCStats) {
	if h, ok := s.(*stats.InHeader); ok {
		f.mu.Lock()
		f.encodings = append(f.encodings, h.Compression)
		f.mu.Unlock()
	}
}

func (f *fakeServer) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context { return ctx }

func (f *fakeServer) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (f *fakeServer) HandleConn(context.Context, stats.ConnStats) {}

func (f *fakeServer) getHosts() []*ingestpb.HostMetric {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hosts
}

func (f *fakeServer) getDisks() []*ingestpb.DiskMetric {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.disks
}

func (f *fakeServer) getAPIKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.apiKeys
}

func startFakeServer(t *testing.T) (string, *fakeServer, func()) {
	return startFakeServerAt(t, "127.0.0.1:0")
}

func startFakeServerAt(t *testing.T, addr string) (string, *fakeServer, func()) {
	lis, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatalf("failed to listen: %v", err)
	}

	fake := &fakeServer{}
	s := grpc.NewServer(grpc.StatsHandler(fake))
	ingestpb.RegisterIngestServiceServer(s, fake)

	go func() {
		if err := s.Serve(lis); err != nil {
			t.Logf("server error: %v", err)
		}
	}()

	return lis.Addr().String(), fake, func() {
		s.GracefulStop()
	}
}

func TestExporter(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		TLS:           false,
		BatchSize:     10,
		FlushInterval: 100 * time.Millisecond,
	}

	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	// Send some host metrics
	hostID, _ := uuid.New().MarshalBinary()
	exp.Send(&collector.Message{
		Hosts: []*ingestpb.HostMetric{
			{
				HostId:            hostID,
				TimestampUnixNano: time.Now().UnixNano(),
				Host:              "test-host",
				CpuCount:          4,
				MemTotalBytes:     8 * 1024 * 1024 * 1024,
			},
		},
	})

	// Send some disk metrics
	exp.Send(&collector.Message{
		Disks: []*ingestpb.DiskMetric{
			{
				HostId:            hostID,
				TimestampUnixNano: time.Now().UnixNano(),
				Host:              "test-host",
				Device:            "sda",
				ReadsCompleted:    100,
			},
		},
	})

	// Poll until both batches are flushed; -race instrumentation can
	// delay the ticker beyond a single fixed sleep.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(fake.getHosts()) == 1 && len(fake.getDisks()) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	hosts := fake.getHosts()
	if len(hosts) != 1 {
		t.Errorf("len(hosts) = %d, want 1", len(hosts))
	}
	disks := fake.getDisks()
	if len(disks) != 1 {
		t.Errorf("len(disks) = %d, want 1", len(disks))
	}

	apiKeys := fake.getAPIKeys()
	if len(apiKeys) == 0 {
		t.Errorf("no API keys received")
	} else if apiKeys[0] != "test-key" {
		t.Errorf("api key = %s, want test-key", apiKeys[0])
	}

	// Every export is gzip-compressed on the wire (the README promises it).
	encodings := fake.getEncodings()
	if len(encodings) == 0 {
		t.Fatal("no request headers observed")
	}
	for _, enc := range encodings {
		if enc != "gzip" {
			t.Errorf("request compression = %q, want gzip", enc)
		}
	}
}

// A shutdown event cannot wait for the next flush or sit behind a full queue:
// SendLifecycle delivers it before returning, on a queue that never flushes.
func TestSendLifecycle_DeliversBeforeReturning(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	exp, err := New(&Config{Endpoint: addr, APIKey: "test-key", BatchSize: 1000, FlushInterval: time.Hour})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := exp.SendLifecycle(ctx, &ingestpb.LifecycleEvent{Event: "reboot", Host: "db1"}); err != nil {
		t.Fatalf("SendLifecycle: %v", err)
	}

	got := fake.getLifecycle()
	if len(got) != 1 || got[0].Event != "reboot" || got[0].Host != "db1" {
		t.Fatalf("server received %v, want the reboot of db1", got)
	}
	if keys := fake.getAPIKeys(); len(keys) != 1 || keys[0] != "test-key" {
		t.Errorf("api keys = %v, want [test-key]", keys)
	}
}

func TestSendLifecycle_ReturnsTheFailure(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failLife = codes.Unavailable

	exp, err := New(&Config{Endpoint: addr, APIKey: "test-key"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := exp.SendLifecycle(ctx, &ingestpb.LifecycleEvent{Event: "poweroff", Host: "db1"}); status.Code(err) != codes.Unavailable {
		t.Fatalf("err = %v, want Unavailable", err)
	}
}

// The cluster agent's node deletions travel the normal queue.
func TestExporter_LifecycleSlot(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	exp, err := New(&Config{Endpoint: addr, APIKey: "test-key", FlushInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	exp.Send(&collector.Message{Lifecycle: []*ingestpb.LifecycleEvent{{Event: "deleted", Host: "node-a", Node: "node-a"}}})

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && len(fake.getLifecycle()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := fake.getLifecycle(); len(got) != 1 || got[0].Event != "deleted" {
		t.Fatalf("server received %v, want one deleted event", got)
	}
}

// A node deletion is sent once and nothing sends it again, and the cluster
// agent's connection may go through the very node being removed. A batch that
// times out is sent again with the next rounds.
func TestExporter_TimedOutBatchIsSentAgain(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.lifeTimeout.Store(4) // more than one round's three attempts

	exp, err := New(&Config{Endpoint: addr, APIKey: "test-key", FlushInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	exp.Send(&collector.Message{Lifecycle: []*ingestpb.LifecycleEvent{{Event: "deleted", Host: "node-a", Node: "node-a"}}})

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(fake.getLifecycle()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if got := fake.getLifecycle(); len(got) != 1 || got[0].Event != "deleted" {
		t.Fatalf("server received %v, want the deleted event once the timeouts passed", got)
	}
	if got := exp.dropped.Load(); got != 0 {
		t.Errorf("dropped = %d, want 0: the batch was held, not lost", got)
	}
}

// Holding is for failures that may pass. A batch the server refuses as
// malformed fails the same way every time: it is lost at once, not resent.
func TestExporter_RefusedBatchIsNotSentAgain(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failHosts = codes.InvalidArgument

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && exp.dropped.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // ten more rounds
	if got := fake.hostCalls.Load(); got != 1 {
		t.Errorf("ExportHosts called %d times, want 1", got)
	}
	if got := exp.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want the refused item counted", got)
	}
}

func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

func TestAcceptedClosesAtTheFirstDelivery(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	defer cleanup()
	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	time.Sleep(50 * time.Millisecond) // rounds with nothing to send
	if closed(exp.Accepted()) {
		t.Fatal("Accepted closed before anything was sent")
	}
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	select {
	case <-exp.Accepted():
	case <-time.After(3 * time.Second):
		t.Fatal("Accepted still open after a delivery")
	}
}

// The loop turns whether or not the server answers: an outage must not read as
// a stuck agent, whose restart would lose the batches held for the server's return.
func TestLastTurnMovesWhileTheServerIsDown(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failHosts = codes.Unavailable
	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond, FlushTimeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()
	if exp.LastTurn().IsZero() {
		t.Error("LastTurn is zero on a new exporter: a loop that never started would read as healthy")
	}

	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && fake.hostCalls.Load() < retryAttempts {
		time.Sleep(5 * time.Millisecond)
	}
	failed := time.Now()
	for time.Now().Before(deadline) && !exp.LastTurn().After(failed) {
		time.Sleep(5 * time.Millisecond)
	}
	if !exp.LastTurn().After(failed) {
		t.Error("the loop stopped turning once the exports failed")
	}
	if closed(exp.Accepted()) {
		t.Error("Accepted closed though the server took nothing")
	}
}

// gRPC waits between connection attempts on its own, by default up to two
// minutes, and fails every call meanwhile: left alone, a server that is back
// goes unnoticed that much longer.
func TestReconnectsSoonAfterTheServerIsBack(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	cleanup()

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond, ReconnectWait: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	// By now gRPC's own schedule (1s, then 1.6s) has its next attempt a second away.
	time.Sleep(1500 * time.Millisecond)
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})

	_, fake, stop := startFakeServerAt(t, addr)
	defer stop()
	exp.conn.Connect()
	back := time.Now()
	for time.Since(back) < 500*time.Millisecond && exp.conn.GetState() != connectivity.Ready {
		time.Sleep(5 * time.Millisecond)
	}
	if got := exp.conn.GetState(); got != connectivity.Ready {
		t.Fatalf("connection %v half a second after the server came back, want ready", got)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) && len(fake.getHosts()) == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if len(fake.getHosts()) == 0 {
		t.Error("nothing delivered after the server came back")
	}
}

// A full server says how long to wait, and the batch comes back after that and
// not before.
func TestExporter_WaitsAsLongAsTheServerAsks(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.firstWait = 300 * time.Millisecond

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && len(fake.getHosts()) == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := len(fake.getHosts()); got != 1 {
		t.Fatalf("server received %d hosts, want the held one", got)
	}
	fake.mu.Lock()
	times := fake.hostTimes
	fake.mu.Unlock()
	if len(times) != 2 {
		t.Fatalf("ExportHosts called %d times, want 2: the refusal and the resend", len(times))
	}
	if waited := times[1].Sub(times[0]); waited < fake.firstWait {
		t.Errorf("sent again after %v, want at least the %v the server asked for", waited, fake.firstWait)
	}
	if got := exp.dropped.Load(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// Stopping cannot wait: the last flush is the batch's last chance.
func TestStopSendsABatchStillWaiting(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.firstWait = time.Minute

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond, FlushTimeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fake.hostCalls.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	exp.Stop()

	if got := len(fake.getHosts()); got != 1 {
		t.Errorf("server received %d hosts, want the waiting one sent at stop", got)
	}
	if got := exp.dropped.Load(); got != 0 {
		t.Errorf("dropped = %d, want 0", got)
	}
}

// Holding a batch for a wait that ends after HoldFor would only take memory
// from fresh data.
func TestAWaitLongerThanHoldForLosesTheBatch(t *testing.T) {
	e := &Exporter{cfg: Config{HoldFor: time.Minute, QueueBytes: 1 << 20}}
	var tally roundTally
	e.settle(&pendingExport{kind: "hosts", items: 2}, exhausted("full", time.Hour), &tally)

	if len(tally.held) != 0 || tally.lost.Load() != 2 {
		t.Errorf("held %d batches and lost %d items, want none held and 2 lost", len(tally.held), tally.lost.Load())
	}
}

// A batch is held for a bounded time: past it, what matters is fresh data.
func TestExporter_HeldBatchIsLostAfterHoldFor(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failHosts = codes.Unavailable

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond, HoldFor: 50 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && exp.dropped.Load() == 0 {
		time.Sleep(5 * time.Millisecond)
	}
	if got := exp.dropped.Load(); got != 1 {
		t.Fatalf("dropped = %d, want the item lost once HoldFor passed", got)
	}
	if got := fake.hostCalls.Load(); got <= retryAttempts {
		t.Errorf("ExportHosts called %d times, want more than one round's %d before giving up", got, retryAttempts)
	}
}

// Stopping ends the rounds: what the final flush cannot deliver is lost and
// counted, and its bytes leave the budget.
func TestStopCountsWhatIsStillHeld(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failHosts = codes.Unavailable

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", FlushInterval: 10 * time.Millisecond, FlushTimeout: time.Second})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}})
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && fake.hostCalls.Load() < retryAttempts {
		time.Sleep(5 * time.Millisecond)
	}
	exp.Stop()

	if got := exp.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want the held item counted at stop", got)
	}
	if got := exp.queuedBytes.Load(); got != 0 {
		t.Errorf("queued bytes = %d after stop, want 0", got)
	}
}

// A panic would happen again on every round: the batch is lost, not held.
func TestPanickedExportIsNotHeld(t *testing.T) {
	e := &Exporter{cfg: Config{HoldFor: time.Minute, QueueBytes: 1 << 20}}
	p := &pendingExport{kind: "hosts", items: 2, flush: func(context.Context, ingestpb.IngestServiceClient) (int, error) {
		panic("boom")
	}}
	var tally roundTally
	e.settle(p, e.export(context.Background(), p), &tally)

	if len(tally.held) != 0 {
		t.Errorf("held = %d, want the panicked batch lost", len(tally.held))
	}
	if got := tally.lost.Load(); got != 2 {
		t.Errorf("lost = %d, want 2", got)
	}
}

// While the server is still down, resending every held batch every round would
// hit it with all of them at once. They go oldest first and stop at the first
// one that fails again.
func TestResendStopsAtTheFirstFailure(t *testing.T) {
	e := &Exporter{cfg: Config{HoldFor: time.Minute, QueueBytes: 1 << 20}}
	var calls []string
	held := func(kind string, err error) *pendingExport {
		flush := func(context.Context, ingestpb.IngestServiceClient) (int, error) {
			calls = append(calls, kind)
			return 1, err
		}
		return &pendingExport{kind: kind, items: 1, since: time.Now(), flush: flush}
	}
	var tally roundTally
	e.resend(context.Background(), []*pendingExport{
		held("a", nil),
		held("b", status.Error(codes.Unavailable, "down")),
		held("c", nil),
	}, &tally)

	if strings.Join(calls, ",") != "a,b" {
		t.Errorf("sent %v, want a then b, and c left for a later round", calls)
	}
	var kept []string
	for _, p := range tally.held {
		kept = append(kept, p.kind)
	}
	if strings.Join(kept, ",") != "b,c" {
		t.Errorf("held %v, want b and c", kept)
	}
	if tally.delivered.Load() != 1 {
		t.Errorf("delivered = %d, want 1", tally.delivered.Load())
	}
}

// Held batches are the oldest data the agent has, so a full queue evicts them
// before anything that is still waiting in the channel.
func TestAFullQueueEvictsHeldBatchesFirst(t *testing.T) {
	e := &Exporter{cfg: Config{ChannelSize: 16, QueueBytes: 100}}
	e.ch = make(chan *collector.Message, e.cfg.ChannelSize)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	defer e.cancel()

	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: "queued"}}})
	e.hold([]*pendingExport{{kind: "logs", items: 3, bytes: 90, since: time.Now()}})
	if len(e.held) != 1 {
		t.Fatalf("held = %d batches, want the batch held within the budget", len(e.held))
	}

	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: "newest"}}})

	if len(e.held) != 0 {
		t.Errorf("held = %d batches, want the held one evicted", len(e.held))
	}
	if len(e.ch) != 2 {
		t.Errorf("queue holds %d messages, want both kept", len(e.ch))
	}
	if got := e.dropped.Load(); got != 3 {
		t.Errorf("dropped = %d, want the held batch's 3 items counted", got)
	}
}

// A held batch takes no slot, so evicting it makes no room when the message
// count is what binds.
func TestAFullChannelKeepsHeldBatches(t *testing.T) {
	e := &Exporter{cfg: Config{ChannelSize: 1, QueueBytes: 4096}}
	e.ch = make(chan *collector.Message, e.cfg.ChannelSize)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	defer e.cancel()

	e.hold([]*pendingExport{{kind: "logs", items: 3, bytes: 90, since: time.Now()}})
	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: "older"}}})
	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: "newest"}}})

	if len(e.held) != 1 {
		t.Errorf("held = %d batches, want the held one kept", len(e.held))
	}
	if got := (<-e.ch).Logs[0].Message; got != "newest" {
		t.Errorf("the queue holds %q, want the newest message", got)
	}
	if got := e.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want only the older message", got)
	}
}

func TestExporterFinalFlushOnStop(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		TLS:           false,
		BatchSize:     1000,             // never trip size-based flush
		FlushInterval: 30 * time.Second, // never trip ticker
		FlushTimeout:  2 * time.Second,
	}

	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	hostID, _ := uuid.New().MarshalBinary()
	for i := 0; i < 3; i++ {
		exp.Send(&collector.Message{
			Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "test-host"}},
		})
	}

	// Allow the run loop to drain the channel into the batch.
	time.Sleep(50 * time.Millisecond)

	// Stop must perform a final flush with a fresh context, even though e.ctx is canceled.
	exp.Stop()

	if got := len(fake.getHosts()); got != 3 {
		t.Errorf("len(hosts) after Stop = %d, want 3 (final flush should have run)", got)
	}
}

func TestExporterDropCounter(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		TLS:           false,
		BatchSize:     100,
		FlushInterval: 30 * time.Second,
		ChannelSize:   1, // smallest possible buffer
	}

	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	// Block the run loop by sending faster than it can drain. With ChannelSize=1
	// and no parallel consumers (run consumes serially while flushing), most
	// concurrent sends should drop.
	hostID, _ := uuid.New().MarshalBinary()
	const totalSends = 5000
	for i := 0; i < totalSends; i++ {
		exp.Send(&collector.Message{
			Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "h"}},
		})
	}

	if got := exp.dropped.Load(); got == 0 {
		t.Error("dropped counter is zero; expected at least some drops with ChannelSize=1 and 5000 rapid sends")
	}
}

func TestTLSServerName(t *testing.T) {
	tests := []struct {
		endpoint string
		want     string
	}{
		{"ingest.example.com:4317", "ingest.example.com"},
		{"ingest.example.com", "ingest.example.com"},
		{"dns:///ingest.example.com:4317", "ingest.example.com"},
		{"passthrough:///ingest.example.com:443", "ingest.example.com"},
		{"127.0.0.1:4317", "127.0.0.1"},
		// Unix sockets have no meaningful hostname; SNI must be empty.
		{"unix:", ""},                      // canonical empty form
		{"unix:/var/run/agent.sock", ""},   // unix:/path
		{"unix:///var/run/agent.sock", ""}, // unix:///path
		// Look-alike that is NOT a unix scheme — must NOT silently disable SNI.
		// SplitHostPort interprets the colon as host:port → returns "unixfoo".
		{"unixfoo:host", "unixfoo"},
	}
	for _, tt := range tests {
		t.Run(tt.endpoint, func(t *testing.T) {
			got := tlsServerName(tt.endpoint)
			if got != tt.want {
				t.Errorf("tlsServerName(%q) = %q, want %q", tt.endpoint, got, tt.want)
			}
		})
	}
}

// TestExporterDropLogRateLimit verifies that even with thousands of drops,
// the warning log is emitted at most once per dropLogInterval.
func TestExporterDropLogRateLimit(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	defer cleanup()

	// Thread-safe buffer because log.Printf may fire from a background goroutine.
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		BatchSize:     100,
		FlushInterval: 30 * time.Second,
		ChannelSize:   1,
	}
	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	hostID, _ := uuid.New().MarshalBinary()
	for i := 0; i < 5000; i++ {
		exp.Send(&collector.Message{
			Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "h"}},
		})
	}

	out := buf.String()
	count := strings.Count(out, "Exporter queue full")
	if count > 1 {
		t.Errorf("got %d 'queue full' log lines for thousands of drops, want at most 1 within the rate-limit window", count)
	}
	if count == 0 && exp.dropped.Load() > 0 {
		t.Error("had drops but never logged once")
	}
	// The line says what was lost and why, not just a number.
	if count == 1 && (!strings.Contains(out, "hosts") || !strings.Contains(out, "export")) {
		t.Errorf("drop log must name the dropped kind and point at the exports, got %q", out)
	}
}

// failingExporter runs an exporter against a server whose ExportHosts fails
// with code, flushing every 10ms, and returns the captured log once at least
// minCalls exports were attempted.
func failingExporter(t *testing.T, code codes.Code, minCalls int32) string {
	t.Helper()
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()
	fake.failHosts = code

	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	exp, err := New(&Config{Endpoint: addr, APIKey: "k", BatchSize: 1, FlushInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	hostID, _ := uuid.New().MarshalBinary()
	deadline := time.Now().Add(5 * time.Second)
	for fake.hostCalls.Load() < minCalls && time.Now().Before(deadline) {
		exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "h"}}})
		time.Sleep(5 * time.Millisecond)
	}
	if got := fake.hostCalls.Load(); got < minCalls {
		t.Fatalf("only %d export attempts, want at least %d", got, minCalls)
	}
	return buf.String()
}

// With the server down every slot fails every flush; the operator needs one
// line that says so, not hundreds a minute.
func TestExportFailuresAreRateLimited(t *testing.T) {
	out := failingExporter(t, codes.Unavailable, 9) // three flushes of three attempts
	if n := strings.Count(out, "export failed"); n != 1 {
		t.Errorf("got %d 'export failed' lines for 3 failed flushes, want exactly 1 within the rate-limit window\n%s", n, out)
	}
	if strings.Contains(out, "transient error") {
		t.Errorf("per-attempt retry lines must stay at debug level\n%s", out)
	}
}

// A rejected API key is not a transient error: the log has to say what to check.
func TestUnauthenticatedExportNamesTheAPIKey(t *testing.T) {
	out := failingExporter(t, codes.Unauthenticated, 3)
	if !strings.Contains(out, "HEXCOVERY_API_KEY") {
		t.Errorf("an Unauthenticated export must point at the API key\n%s", out)
	}
}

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

func (s *syncBuffer) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.buf.Reset()
}

// TestFlushAllPanicRecover verifies that a panic in the send func of one
// batch slot does not bring down the agent and does not leave wg.Wait
// hung. Implemented by replacing one slot's send func with a panicking
// closure and triggering a flush.
func TestFlushAllPanicRecover(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		BatchSize:     10,
		FlushInterval: 100 * time.Millisecond,
	}
	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	// Capture log to assert the panic was reported. log.Printf may fire
	// from a different goroutine, so use a thread-safe buffer.
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	// Replace the "hosts" batch slot with one whose send func panics.
	exp.mu.Lock()
	for i, s := range exp.slots {
		if s.name() == "hosts" {
			exp.slots[i] = newBatch("hosts",
				func(m *collector.Message) []*ingestpb.HostMetric { return m.Hosts },
				func(_ context.Context, _ ingestpb.IngestServiceClient, _ []*ingestpb.HostMetric) (rejectionReport, error) {
					panic("simulated proto encode panic")
				})
			break
		}
	}
	exp.mu.Unlock()

	// Send a host metric to trigger the panicking send + a disk metric so
	// we can verify a non-panicking peer slot still flushes.
	hostID, _ := uuid.New().MarshalBinary()
	exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "h"}}})
	exp.Send(&collector.Message{Disks: []*ingestpb.DiskMetric{{HostId: hostID, Host: "h", Device: "sda"}}})

	// Wait for both: the panic to be logged AND the peer slot's disk batch
	// to arrive. flushAll must not have hung after the panic.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(fake.getDisks()) >= 1 && strings.Contains(buf.String(), "panicked") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := len(fake.getDisks()); got < 1 {
		t.Errorf("disk metrics never arrived (%d) — flushAll likely hung after the panic", got)
	}
	if !strings.Contains(buf.String(), "panicked") {
		t.Errorf("expected log mentioning the panic, got %q", buf.String())
	}
}

// TestSendWithRetry checks the retry classification: retries on Unavailable,
// gives up immediately on Unauthenticated, respects ctx cancellation.
func TestSendWithRetry(t *testing.T) {
	t.Run("retries transient and eventually succeeds", func(t *testing.T) {
		var calls int
		err := sendWithRetry(context.Background(), "hosts", func() error {
			calls++
			if calls < 3 {
				return status.Error(codes.Unavailable, "server temporarily unavailable")
			}
			return nil
		})
		if err != nil {
			t.Errorf("got %v, want nil after retry success", err)
		}
		if calls != 3 {
			t.Errorf("calls = %d, want 3", calls)
		}
	})

	t.Run("returns immediately on permanent error", func(t *testing.T) {
		var calls int
		err := sendWithRetry(context.Background(), "hosts", func() error {
			calls++
			return status.Error(codes.Unauthenticated, "bad api key")
		})
		if err == nil {
			t.Error("got nil, want error")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (no retries on permanent error)", calls)
		}
	})

	t.Run("ctx cancellation aborts retry wait", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := sendWithRetry(ctx, "hosts", func() error {
			return status.Error(codes.Unavailable, "down")
		})
		if err == nil {
			t.Error("got nil, want error")
		}
	})

	t.Run("context.Canceled is not retried", func(t *testing.T) {
		var calls int
		err := sendWithRetry(context.Background(), "hosts", func() error {
			calls++
			return context.Canceled
		})
		if err == nil {
			t.Error("got nil, want error")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (context.Canceled must not be retried)", calls)
		}
	})

	t.Run("context.DeadlineExceeded is not retried", func(t *testing.T) {
		var calls int
		err := sendWithRetry(context.Background(), "hosts", func() error {
			calls++
			return context.DeadlineExceeded
		})
		if err == nil {
			t.Error("got nil, want error")
		}
		if calls != 1 {
			t.Errorf("calls = %d, want 1 (context.DeadlineExceeded must not be retried)", calls)
		}
	})

	t.Run("already-canceled ctx skips fn entirely", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var calls int
		err := sendWithRetry(ctx, "hosts", func() error {
			calls++
			return nil
		})
		if err == nil {
			t.Error("got nil, want error")
		}
		if calls != 0 {
			t.Errorf("calls = %d, want 0 (already-canceled ctx must short-circuit before fn)", calls)
		}
	})
}

// TestNewExporterDefaultsCfg verifies that bogus Config values fall back to
// sensible defaults.
func TestNewExporterDefaultsCfg(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:     addr,
		APIKey:       "test-key",
		MaxMessageMB: -1, // negative — must default
	}
	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	if exp.cfg.MaxMessageMB <= 0 {
		t.Errorf("MaxMessageMB = %d, want positive default", exp.cfg.MaxMessageMB)
	}
	if exp.cfg.HoldFor != 5*time.Minute {
		t.Errorf("HoldFor = %v, want 5m", exp.cfg.HoldFor)
	}
}

func TestExporterBatching(t *testing.T) {
	addr, fake, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		TLS:           false,
		BatchSize:     5,
		FlushInterval: 1 * time.Second, // long interval to test size-based flush
	}

	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer exp.Stop()

	// Send 10 metrics (should trigger two batches of 5)
	hostID, _ := uuid.New().MarshalBinary()
	for i := 0; i < 10; i++ {
		exp.Send(&collector.Message{
			Hosts: []*ingestpb.HostMetric{
				{
					HostId:            hostID,
					TimestampUnixNano: time.Now().UnixNano(),
					Host:              "test-host",
				},
			},
		})
	}

	// Poll until all 10 are flushed; -race can delay scheduling.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(fake.getHosts()) >= 10 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	hosts := fake.getHosts()
	if len(hosts) != 10 {
		t.Errorf("len(hosts) = %d, want 10", len(hosts))
	}
}

// The server answers one code for six different situations, and the operator
// needs a different thing from each. Retrying also has to follow from the same
// description, or the log and the behavior drift apart.
func TestDescribeExportFailure(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantRetry bool
		wantHold  bool
		wantSays  string
	}{
		{"deadline", context.DeadlineExceeded, false, true, "firewall"},
		{"rpc deadline", status.Error(codes.DeadlineExceeded, "context deadline exceeded"), false, true, "firewall"},
		{"canceled", context.Canceled, false, false, "stopping"},
		{"unreachable", status.Error(codes.Unavailable, "connection refused"), true, true, "server.endpoint"},
		{"wrong key", status.Error(codes.Unauthenticated, "invalid or missing API key"), false, false, "HEXCOVERY_API_KEY"},
		// What the server means is in the code and in RetryInfo, never in the
		// words: the same code with any message reads the same.
		{"wrong key, other words", status.Error(codes.Unauthenticated, "retry"), false, false, "HEXCOVERY_API_KEY"},
		{
			"server cannot check the key",
			status.Error(codes.Unavailable, "cannot verify the API key right now, retry"),
			true, true, "cannot answer",
		},
		// Held for the wait the server asks for, not tried again at once.
		{"server full", exhausted("ingest backpressure: server buffers are full", 5*time.Second), false, true, "backing off"},
		{"server full, other words", exhausted("ingestion limit exceeded", 5*time.Second), false, true, "backing off"},
		{"server full, no delay given", exhausted("full", 0), true, true, "backing off"},
		{
			"daily limit",
			status.Error(codes.ResourceExhausted, "ingestion limit exceeded: daily ingestion limit exceeded (used: 9, limit: 8)"),
			false, false, "ingest limit",
		},
		{"daily limit, other words", status.Error(codes.ResourceExhausted, "daily quota reached"), false, false, "ingest limit"},
		{
			"batch too large",
			status.Error(codes.ResourceExhausted, "grpc: received message larger than max (20000000 vs. 16777216)"),
			false, false, "16 MB",
		},
		{"agent too new", status.Error(codes.Unimplemented, "unknown method"), false, false, "older than this agent"},
		{"malformed", status.Error(codes.InvalidArgument, "invalid host_id"), false, false, "agent bug"},
		{"panic", fmt.Errorf("%w: hosts: boom", errPanicked), false, false, "agent bug"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := describeExportFailure(c.err)
			if got.retry != c.wantRetry {
				t.Errorf("retry = %v, want %v", got.retry, c.wantRetry)
			}
			if got.hold() != c.wantHold {
				t.Errorf("hold = %v, want %v", got.hold(), c.wantHold)
			}
			if !strings.Contains(got.advice, c.wantSays) {
				t.Errorf("advice = %q, want it to mention %q", got.advice, c.wantSays)
			}
			if isRetryableGRPCError(c.err) != c.wantRetry {
				t.Error("the retry decision and the description disagree")
			}
		})
	}
}

// A failed export either threw its batch away or is holding it. Saying only
// that something failed leaves the operator to guess which, and how much.
func TestFailureLogSaysWhatWasLost(t *testing.T) {
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	var lost, held failureLog
	lost.lost("logs", 412, status.Error(codes.Unavailable, "connection refused"))
	held.held("hosts", 7, 5*time.Minute, status.Error(codes.Unavailable, "connection refused"))

	out := buf.String()
	if !strings.Contains(out, "lost=412") {
		t.Errorf("the failure line does not say how much was lost:\n%s", out)
	}
	if !strings.Contains(out, "held=7") || !strings.Contains(out, "5m0s") {
		t.Errorf("the holding line does not say how much is held, or for how long:\n%s", out)
	}
	if strings.Count(out, "server.endpoint") != 2 {
		t.Errorf("each failure line carries the advice:\n%s", out)
	}
}

// The first time the server takes anything is worth one line. A brief blip is
// not worth any: with the odd request failing, a line per recovery would be
// the per-flush noise the silence rule exists to prevent.
func TestRoundReportingIsQuietUntilItMatters(t *testing.T) {
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	e := &Exporter{cfg: Config{Endpoint: "ingest.example.com:4317"}, accepted: make(chan struct{})}

	e.reportRound(3, 0, 0)
	if got := strings.Count(buf.String(), "first export accepted"); got != 1 {
		t.Errorf("first success logged %d times, want 1", got)
	}
	e.reportRound(3, 0, 0)
	if got := strings.Count(buf.String(), "first export accepted"); got != 1 {
		t.Errorf("first success logged again on a later round (%d)", got)
	}

	// A blip: one round fails, the next works. Nothing to report.
	buf.Reset()
	e.reportRound(0, 2, 40)
	e.reportRound(3, 0, 0)
	if strings.Contains(buf.String(), "getting through again") {
		t.Errorf("a momentary failure produced a recovery line:\n%s", buf.String())
	}

	// A real outage: down long enough to be worth a line, with the toll.
	e.reportRound(0, 2, 500)
	e.downSince = time.Now().Add(-2 * time.Minute)
	e.reportRound(3, 0, 0)
	out := buf.String()
	if !strings.Contains(out, "getting through again") {
		t.Errorf("recovery after a real outage went unreported:\n%s", out)
	}
	if !strings.Contains(out, "lost=500") {
		t.Errorf("the recovery line does not say what the outage cost:\n%s", out)
	}
}

// A rejected key is the one failure waiting cannot fix: everything collected
// from here would be thrown away at the first export, so the agent stops and
// lets the service manager show it. A key the server merely could not check
// is the server's problem and must not stop anything.
func TestRejectedKeyIsFatalButAnUncheckedOneIsNot(t *testing.T) {
	cases := []struct {
		name      string
		err       error
		wantFatal bool
	}{
		{"key refused", status.Error(codes.Unauthenticated, "invalid or missing API key"), true},
		{"key could not be checked", status.Error(codes.Unavailable, "cannot verify the API key right now, retry"), false},
		{"server down", status.Error(codes.Unavailable, "connection refused"), false},
		{"over the ingest limit", status.Error(codes.ResourceExhausted, "ingestion limit exceeded: daily"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := describeExportFailure(c.err).fatal; got != c.wantFatal {
				t.Errorf("fatal = %v, want %v", got, c.wantFatal)
			}
		})
	}
}

// A server that is down gets the whole fleet retrying at collection speed,
// exactly when it can least afford it. Each failed round waits longer, up to a
// minute; the first delivery clears it.
func TestBackoffGrowsWhileNothingGetsThroughAndResetsOnSuccess(t *testing.T) {
	e := &Exporter{cfg: Config{FlushInterval: 5 * time.Second}}

	e.setBackoff(false)
	if e.backoff != 5*time.Second {
		t.Fatalf("first backoff = %v, want the flush interval", e.backoff)
	}
	if !e.backingOff() {
		t.Error("a failed round did not hold the next one back")
	}

	for range 10 {
		e.setBackoff(false)
	}
	if e.backoff != maxExportBackoff {
		t.Errorf("backoff = %v, want it capped at %v", e.backoff, maxExportBackoff)
	}

	e.setBackoff(true)
	if e.backoff != 0 || e.backingOff() {
		t.Errorf("a delivery did not clear the backoff (backoff=%v)", e.backoff)
	}
}

// While exports are held back the batches keep filling, and holding them would
// grow past what the server accepts and what the host can spare — for data
// that is already lost. The newest is dropped, and counted like any other.
func TestFullSlotDropsWhileBackingOff(t *testing.T) {
	e := &Exporter{cfg: Config{BatchSize: 2, FlushInterval: time.Second}}
	e.slots = e.buildSlots()

	msg := func() *collector.Message {
		return &collector.Message{Hosts: []*ingestpb.HostMetric{{Host: "h"}}}
	}
	e.append(msg())
	e.append(msg())
	if got := e.dropped.Load(); got != 0 {
		t.Fatalf("dropped %d before any backoff", got)
	}

	e.setBackoff(false)
	e.append(msg())
	if got := e.dropped.Load(); got != 1 {
		t.Errorf("dropped = %d, want the message past a full batch counted", got)
	}
}

// A message admitted to the queue adds to the byte counter and a message taken
// off it subtracts. Miss one path and the counter only ever rises: the queue
// shrinks to nothing and refuses everything, silently and permanently, looking
// exactly like a slow server. This is the failure this whole mechanism can
// introduce, so it is the first thing asserted.
func TestQueuedBytesReturnToZeroAfterDraining(t *testing.T) {
	addr, _, cleanup := startFakeServer(t)
	defer cleanup()

	cfg := Config{
		Endpoint:      addr,
		APIKey:        "test-key",
		BatchSize:     1000,
		FlushInterval: 20 * time.Millisecond,
	}
	exp, err := New(&cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	hostID, _ := uuid.New().MarshalBinary()
	for i := 0; i < 200; i++ {
		exp.Send(&collector.Message{Hosts: []*ingestpb.HostMetric{{HostId: hostID, Host: "h"}}})
	}
	exp.Stop()

	if got := exp.queuedBytes.Load(); got != 0 {
		t.Errorf("queued bytes = %d after draining, want 0", got)
	}
}

// The queue exists because the server is unreachable, and what an operator
// needs when it comes back is the present, not a snapshot of when the outage
// began. A queue that refuses new arrivals keeps the oldest and goes silent;
// this one evicts from the head instead.
func TestAFullQueueKeepsTheRecentAndEvictsTheOld(t *testing.T) {
	e := &Exporter{cfg: Config{ChannelSize: 64, QueueBytes: 4096}}
	e.ch = make(chan *collector.Message, e.cfg.ChannelSize)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	defer e.cancel()

	// Nothing drains, so admission is the only thing moving. Each message is
	// tagged so the survivors can be identified.
	const sent = 400
	for i := 0; i < sent; i++ {
		e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: fmt.Sprintf("line-%03d", i)}}})
	}

	var got []string
	for {
		select {
		case msg := <-e.ch:
			got = append(got, msg.Logs[0].Message)
			continue
		default:
		}
		break
	}
	if len(got) == 0 {
		t.Fatal("the queue is empty; nothing was admitted at all")
	}
	// The survivors must be the tail of what was sent, not the head.
	if first := got[0]; first == "line-000" {
		t.Errorf("the queue kept the oldest message (%s): it is dropping new arrivals instead of evicting", first)
	}
	if last := got[len(got)-1]; last != fmt.Sprintf("line-%03d", sent-1) {
		t.Errorf("the newest message is %s, want line-%03d: the most recent data did not survive", last, sent-1)
	}
}

// A message larger than the whole budget can never fit. Evicting to make room
// for it would empty the queue and still fail, so it is dropped on its own
// terms.
func TestAMessageBiggerThanTheBudgetIsDroppedWithoutEmptyingTheQueue(t *testing.T) {
	e := &Exporter{cfg: Config{ChannelSize: 16, QueueBytes: 2048}}
	e.ch = make(chan *collector.Message, e.cfg.ChannelSize)
	e.ctx, e.cancel = context.WithCancel(context.Background())
	defer e.cancel()

	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: "keep me"}}})
	before := len(e.ch)

	e.Send(&collector.Message{Logs: []*ingestpb.LogEntry{{Message: strings.Repeat("x", 8192)}}})

	if len(e.ch) != before {
		t.Errorf("queue holds %d messages after the oversized one, want %d unchanged", len(e.ch), before)
	}
	if e.dropped.Load() == 0 {
		t.Error("the oversized message was not counted as dropped")
	}
	if got := e.queuedBytes.Load(); got <= 0 {
		t.Errorf("queued bytes = %d: the oversized message corrupted the counter", got)
	}
}
