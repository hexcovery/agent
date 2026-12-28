package exporter

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ingestpb "github.com/hexcovery/api/ingest/v1"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	grpcbackoff "google.golang.org/grpc/backoff"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/hexcovery/agent/internal/collector"
	"github.com/hexcovery/agent/internal/safeconv"
)

// Config holds exporter configuration.
type Config struct {
	Endpoint string
	//#nosec G117 -- APIKey is a config field, not a hardcoded secret
	APIKey        string
	TLS           bool
	BatchSize     int           // max items per batch slot before forcing a flush
	FlushInterval time.Duration // periodic flush cadence
	ChannelSize   int           // optional override; default 1000
	QueueBytes    int64         // optional override; default 16 MiB
	FlushTimeout  time.Duration // deadline on every flush, not only the last; default 10s
	MaxMessageMB  int           // max gRPC call size in MB; default 16
	HoldFor       time.Duration // how long a batch that failed in a way that may pass is sent again; default 5m
	ReconnectWait time.Duration // longest wait between two attempts to reconnect; default 10s
}

// Exporter handles batching and exporting metrics via gRPC.
type Exporter struct {
	cfg    Config
	client ingestpb.IngestServiceClient
	conn   *grpc.ClientConn

	ch     chan *collector.Message
	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// Serialized bytes currently sitting in ch and in held. Signed: the
	// decrement happens on the reader side and a transient negative is better
	// than an unsigned wrap, which would refuse every message from then on.
	queuedBytes atomic.Int64

	mu    sync.Mutex
	slots []batchSlot

	// Batches whose export failed in a way that may pass, oldest first, sent
	// again with the next rounds. They are the oldest data in the queue's
	// budget, so a full queue evicts them first.
	heldMu sync.Mutex
	held   []*pendingExport

	// Drop accounting (rate-limited log). Counts both messages refused by a
	// full queue and the items inside batches an export gave up on.
	dropped     atomic.Uint64
	lastDropLog atomic.Int64 // unix nano

	lastTurn atomic.Int64 // unix nano, when the export loop last went round

	// Reporting state, read and written only by flushAll's own goroutine
	// after every slot of a round has finished.
	reportedFirst bool
	accepted      chan struct{} // closed with it
	downSince     time.Time
	lostWhileDown int64

	// Backoff between rounds, same goroutine as the reporting state. A server
	// that is down gets a whole fleet retrying at collection speed exactly
	// when it can least afford it.
	backoff     time.Duration
	nextAttempt time.Time

	// rejected is closed when the server tells us the API key is no good.
	// Nothing this agent collects can be delivered after that, so main stops.
	rejected     chan struct{}
	rejectedOnce sync.Once

	failures failureLog // batches lost
	holds    failureLog // batches held to send again
}

// failureLog rate-limits an "export failed" line. With the server down every
// slot fails every flush, which would be a line per slot per flush interval;
// one line per window, carrying how many were suppressed, says the same.
type failureLog struct {
	mu         sync.Mutex
	last       time.Time
	suppressed int
}

const exportFailureLogInterval = 30 * time.Second

// due reports whether a line may be written now, with how many were held back
// since the last one.
func (l *failureLog) due() (int, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Sub(l.last) < exportFailureLogInterval {
		l.suppressed++
		return 0, false
	}
	suppressed := l.suppressed
	l.suppressed = 0
	l.last = now
	return suppressed, true
}

// lost reports an export that threw its items away, and how many.
func (l *failureLog) lost(kind string, n int, err error) {
	if suppressed, ok := l.due(); ok {
		slog.Error("export failed, the data in it is gone: "+describeExportFailure(err).advice,
			"kind", kind, "lost", n, "err", err, "suppressed", suppressed)
	}
}

// held reports an export whose items will be sent again, and for how long.
func (l *failureLog) held(kind string, n int, holdFor time.Duration, err error) {
	if suppressed, ok := l.due(); ok {
		slog.Warn("export failed, sending it again with the next rounds: "+describeExportFailure(err).advice,
			"kind", kind, "held", n, "for_at_most", holdFor, "err", err, "suppressed", suppressed)
	}
}

// batchSlot is one metric type's batch with its flush logic.
// Implementations are produced by newBatch[T] and stored homogeneously.
type batchSlot interface {
	name() string
	appendFrom(*collector.Message)
	carries(*collector.Message) bool
	len() int
	// takeSnapshot extracts the current items under the caller's lock, nil
	// when there are none. The export runs later, without the lock.
	takeSnapshot() *pendingExport
}

// flushFunc executes one export call. Returns the number of items sent.
type flushFunc func(ctx context.Context, client ingestpb.IngestServiceClient) (int, error)

// pendingExport is one batch on its way to the server. flush can be called
// again with the same items, which is what holding a failed batch does.
type pendingExport struct {
	kind  string
	items int
	bytes int64
	since time.Time // its first failure; zero until then
	after time.Time // the earliest it may be sent again
	flush flushFunc
}

// typedBatch is the generic per-type batch implementation.
type typedBatch[T proto.Message] struct {
	nameStr string
	items   []T
	extract func(*collector.Message) []T
	send    sendFunc[T]
	refused *rejectionLog
}

type sendFunc[T proto.Message] func(ctx context.Context, client ingestpb.IngestServiceClient, items []T) (rejectionReport, error)

func newBatch[T proto.Message](name string, extract func(*collector.Message) []T, send sendFunc[T]) *typedBatch[T] {
	return &typedBatch[T]{nameStr: name, extract: extract, send: send, refused: newRejectionLog()}
}

func (b *typedBatch[T]) name() string { return b.nameStr }

func (b *typedBatch[T]) appendFrom(msg *collector.Message) {
	if x := b.extract(msg); len(x) > 0 {
		b.items = append(b.items, x...)
	}
}

func (b *typedBatch[T]) carries(msg *collector.Message) bool { return len(b.extract(msg)) > 0 }

func (b *typedBatch[T]) len() int { return len(b.items) }

func (b *typedBatch[T]) takeSnapshot() *pendingExport {
	if len(b.items) == 0 {
		return nil
	}
	items := b.items
	b.items = nil
	name := b.nameStr
	send := b.send
	refused := b.refused
	return &pendingExport{
		kind:  name,
		items: len(items),
		bytes: sizeSlice(items),
		flush: func(ctx context.Context, client ingestpb.IngestServiceClient) (int, error) {
			var report rejectionReport
			err := sendWithRetry(ctx, name, func() error {
				var sendErr error
				report, sendErr = send(ctx, client, items)
				return sendErr
			})
			if err != nil {
				return len(items), fmt.Errorf("export %s: %w", name, err)
			}
			refused.note(name, report)
			return len(items), nil
		},
	}
}

// retryAttempts is the number of total tries (including the initial one)
// within one flush. At 3 attempts with 200ms / 400ms backoff between them,
// total worst case added latency on a flush is ~600ms. A batch that still
// fails is held for the next rounds when the failure may pass.
const retryAttempts = 3

// initialRetryBackoff is the wait before the second attempt. Subsequent
// retries double the backoff (exponential).
const initialRetryBackoff = 200 * time.Millisecond

// sendWithRetry retries fn() with exponential backoff while
// describeExportFailure says the failure is worth another attempt — a wrong
// key, a batch too large or a malformed request are not, and burning three
// attempts on them only delays the news. Honors ctx: cancellation aborts both
// the wait and the loop, and once the flush deadline passes the error that
// comes back is the context's, not the RPC's.
func sendWithRetry(ctx context.Context, name string, fn func() error) error {
	// Skip a wasted RPC attempt if the caller has already canceled.
	if err := ctx.Err(); err != nil {
		return err
	}

	backoff := initialRetryBackoff
	var err error
	for attempt := 1; attempt <= retryAttempts; attempt++ {
		err = fn()
		if err == nil {
			return nil
		}
		if !isRetryableGRPCError(err) {
			return err
		}
		if attempt == retryAttempts {
			return err
		}
		slog.Debug("export transient error, retrying", "kind", name, "attempt", attempt, "max_attempts", retryAttempts, "err", err)

		// Use NewTimer + Stop instead of time.After so an early ctx
		// cancellation doesn't leave a timer running until backoff fires.
		timer := time.NewTimer(backoff)
		select {
		case <-timer.C:
		case <-ctx.Done():
			// Drain timer.C if Stop reports the timer already fired,
			// so we don't leave a stale value in the buffered channel.
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			return ctx.Err()
		}
		backoff *= 2
	}
	return err
}

// exportFailure says what to do about a failed export and what to tell the
// operator it means. One description serves both, so the retry decision and
// the log line can never disagree about what happened.
type exportFailure struct {
	retry bool
	// timedOut is a call that got no answer in time: another attempt in the
	// same flush has no deadline left, a later round does.
	timedOut bool
	// wait is how long the server asks to wait before sending the batch again:
	// longer than a flush can, so it is a later round's.
	wait time.Duration
	// fatal marks the one failure the agent cannot work around and cannot
	// outwait: a key the server has rejected. Everything it collects from here
	// would be thrown away, so it stops and says so, where a service manager
	// and an operator can see it.
	fatal bool
	// advice is what the operator should do. The server's own message always
	// travels beside it in the log's err field, never paraphrased.
	advice string
}

// hold reports whether the batch is worth sending again in a later round.
func (f exportFailure) hold() bool { return f.retry || f.timedOut || f.wait > 0 }

// errPanicked marks an export that panicked: it would panic again on every
// round, so it is never held.
var errPanicked = errors.New("export panicked")

// A refused connection fails fast; a silently dropped one does not, so a
// firewall that blackholes the traffic lands here, not on Unavailable.
var timedOut = exportFailure{timedOut: true, advice: "no answer within the flush timeout: the server is unreachable " +
	"(traffic dropped without a refusal — a firewall?) or overloaded"}

// describeExportFailure classifies an export error.
//
// The context check comes first and matters: once the flush deadline passes,
// the retry loop returns the bare context error, and a gRPC status error does
// not compare equal to context.DeadlineExceeded — a switch on the code alone
// would never see it. The RPC's own deadline comes back as the status code.
func describeExportFailure(err error) exportFailure {
	switch {
	case errors.Is(err, context.Canceled):
		return exportFailure{advice: "export canceled while the agent was stopping"}
	case errors.Is(err, context.DeadlineExceeded):
		return timedOut
	case errors.Is(err, errPanicked):
		return exportFailure{advice: "the export panicked; this is an agent bug, please report it"}
	}

	st, ok := status.FromError(err)
	if !ok {
		// A transport error with no status: retry, a blip may pass.
		return exportFailure{retry: true, advice: "transport error"}
	}

	switch st.Code() {
	case codes.DeadlineExceeded:
		return timedOut
	case codes.Unauthenticated:
		return exportFailure{fatal: true, advice: "the server rejected the API key: check HEXCOVERY_API_KEY or server.api_key"}
	case codes.ResourceExhausted:
		return describeResourceExhausted(st)
	case codes.Unavailable:
		return exportFailure{retry: true, advice: "cannot reach the server, or it cannot answer now: if this lasts, check " +
			"server.endpoint, that this host may open connections to it, and whether server.tls matches what the endpoint expects"}
	case codes.Unimplemented:
		return exportFailure{advice: "the server does not know this RPC: it is older than this agent, " +
			"or the endpoint is not the ingest one"}
	case codes.InvalidArgument:
		return exportFailure{advice: "the server rejected the request as malformed; this is an agent bug, please report it"}
	case codes.Aborted, codes.Internal:
		return exportFailure{retry: true, advice: "the server failed to handle the export"}
	default:
		return exportFailure{advice: "export rejected"}
	}
}

// describeResourceExhausted tells a server that is full for now from a limit
// that waiting a few seconds does not lift: only the first carries RetryInfo
// (the OTLP rule, and the ingest contract's). The message is for people, and
// its wording may change under an installed agent: nothing is decided on it.
func describeResourceExhausted(st *status.Status) exportFailure {
	for _, detail := range st.Details() {
		info, ok := detail.(*errdetails.RetryInfo)
		if !ok {
			continue
		}
		wait := max(0, info.GetRetryDelay().AsDuration())
		return exportFailure{retry: wait == 0, wait: wait, advice: "the server is overloaded for now; backing off"}
	}
	return exportFailure{advice: "this organization has reached its ingest limit (raise it or wait for the window to roll over), " +
		"or the batch is over the 16 MB the server accepts (please report it): the server's message says which"}
}

// isRetryableGRPCError reports whether an export is worth retrying.
func isRetryableGRPCError(err error) bool {
	return describeExportFailure(err).retry
}

// New creates a new exporter. It does not connect: grpc.NewClient builds the
// client and the first RPC dials, which is what an agent wants — a server that
// is down at startup must not stop the agent from starting. The caller's
// Config is left untouched; defaults are applied to the exporter's own copy.
func New(config *Config) (*Exporter, error) {
	cfg := *config
	if cfg.BatchSize == 0 {
		cfg.BatchSize = 100
	}
	if cfg.FlushInterval == 0 {
		cfg.FlushInterval = 5 * time.Second
	}
	if cfg.ChannelSize == 0 {
		cfg.ChannelSize = defaultChannelSize
	}
	if cfg.QueueBytes == 0 {
		cfg.QueueBytes = defaultQueueBytes
	}
	if cfg.FlushTimeout == 0 {
		cfg.FlushTimeout = 10 * time.Second
	}
	// Fall back to 16 MB on zero or negative; gRPC would reject a
	// negative max size at dial-time, but failing fast with a sane
	// default is friendlier.
	if cfg.MaxMessageMB <= 0 {
		cfg.MaxMessageMB = 16
	}
	// The OTel Collector's retry_on_failure gives up after 5 minutes too.
	if cfg.HoldFor <= 0 {
		cfg.HoldFor = 5 * time.Minute
	}
	if cfg.ReconnectWait <= 0 {
		cfg.ReconnectWait = 10 * time.Second
	}

	opts := dialOptions(&cfg)

	conn, err := grpc.NewClient(cfg.Endpoint, opts...)
	if err != nil {
		// Nothing was dialed: this is the endpoint or the options being
		// unusable, which is the operator's to fix before anything connects.
		return nil, fmt.Errorf("cannot build a client for %q: %w", cfg.Endpoint, err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	e := &Exporter{
		cfg:      cfg,
		client:   ingestpb.NewIngestServiceClient(conn),
		conn:     conn,
		ch:       make(chan *collector.Message, cfg.ChannelSize),
		ctx:      ctx,
		cancel:   cancel,
		rejected: make(chan struct{}),
		accepted: make(chan struct{}),
	}
	e.slots = e.buildSlots()
	e.lastTurn.Store(time.Now().UnixNano())

	e.wg.Add(1)
	go e.run()

	// Not "connected": nothing has been dialed yet, and saying otherwise sends
	// an operator with a wrong endpoint looking everywhere but at it.
	slog.Info("exporter configured", "endpoint", cfg.Endpoint, "tls", cfg.TLS)

	return e, nil
}

// tlsServerName extracts the host portion of an endpoint for TLS SNI.
//
// Handles four forms gRPC accepts:
//
//   - "host:port"               → "host"
//   - "host"                    → "host"
//   - "scheme:///host:port"     → "host"  (e.g. "dns:///host:443", "passthrough:///host:443")
//   - "unix:..."                → ""      (no SNI for unix sockets)
//
// Falls back to the raw endpoint if parsing yields nothing usable; downstream
// TLS handshake will then fail loudly rather than silently using a bogus name.
func tlsServerName(endpoint string) string {
	target := endpoint
	// Unix-socket endpoints have no meaningful hostname; skip SNI entirely.
	// gRPC accepts "unix:/path" (relative or abs) and "unix:///path".
	// We deliberately don't match arbitrary "unix:..." strings — only the
	// two canonical forms — so a typo like "unixfoo:host" doesn't silently
	// disable SNI.
	if target == "unix:" || strings.HasPrefix(target, "unix:/") {
		return ""
	}
	// Strip a "scheme:///" prefix if present (gRPC name-resolver syntax).
	if i := strings.Index(target, ":///"); i > 0 {
		target = target[i+len(":///"):]
	}
	host, _, err := net.SplitHostPort(target)
	if err != nil {
		// No port — the address is already the host (e.g. "ingest.example.com").
		return target
	}
	return host
}

// dialOptions builds gRPC dial options.
// Adds gzip on every call, TLS with explicit ServerName + min version, keepalive,
// and bounded message size.
func dialOptions(cfg *Config) []grpc.DialOption {
	maxBytes := cfg.MaxMessageMB * 1024 * 1024
	// gRPC's own default waits up to two minutes between attempts and fails
	// every export meanwhile, long after the server is back.
	reconnect := grpcbackoff.DefaultConfig
	reconnect.MaxDelay = cfg.ReconnectWait
	opts := []grpc.DialOption{
		grpc.WithConnectParams(grpc.ConnectParams{Backoff: reconnect, MinConnectTimeout: 20 * time.Second}),
		grpc.WithDefaultCallOptions(
			// Telemetry batches are repetitive protobuf: gzip cuts the bytes on
			// the wire several-fold.
			grpc.UseCompressor(gzip.Name),
			grpc.MaxCallRecvMsgSize(maxBytes),
			grpc.MaxCallSendMsgSize(maxBytes),
		),
		// The server closes a connection that pings much more often than this
		// as too chatty. PermitWithoutStream keeps idle connections warm
		// without a fresh stream per ping.
		grpc.WithKeepaliveParams(keepalive.ClientParameters{
			Time:                30 * time.Second,
			Timeout:             10 * time.Second,
			PermitWithoutStream: true,
		}),
	}

	if cfg.TLS {
		creds := credentials.NewTLS(&tls.Config{
			ServerName: tlsServerName(cfg.Endpoint),
			MinVersion: tls.VersionTLS12,
		})
		opts = append(opts, grpc.WithTransportCredentials(creds))
	} else {
		opts = append(opts, grpc.WithTransportCredentials(insecure.NewCredentials()))
	}

	return opts
}

// buildSlots wires one batch per protobuf metric type.
// The send closures take the gRPC client as a parameter (passed by flushAll),
// so they don't need to capture e.client.
func (e *Exporter) buildSlots() []batchSlot {
	slots := []batchSlot{
		newBatch("hosts",
			func(m *collector.Message) []*ingestpb.HostMetric { return m.Hosts },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.HostMetric) (rejectionReport, error) {
				return cl.ExportHosts(ctx, &ingestpb.ExportHostsRequest{Hosts: items})
			}),
		newBatch("disks",
			func(m *collector.Message) []*ingestpb.DiskMetric { return m.Disks },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.DiskMetric) (rejectionReport, error) {
				return cl.ExportDisks(ctx, &ingestpb.ExportDisksRequest{Disks: items})
			}),
		newBatch("filesystems",
			func(m *collector.Message) []*ingestpb.FilesystemMetric { return m.Filesystems },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.FilesystemMetric) (rejectionReport, error) {
				return cl.ExportFilesystems(ctx, &ingestpb.ExportFilesystemsRequest{Filesystems: items})
			}),
		newBatch("networks",
			func(m *collector.Message) []*ingestpb.NetworkMetric { return m.Networks },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.NetworkMetric) (rejectionReport, error) {
				return cl.ExportNetworks(ctx, &ingestpb.ExportNetworksRequest{Networks: items})
			}),
		newBatch("processes",
			func(m *collector.Message) []*ingestpb.ProcessMetric { return m.Processes },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.ProcessMetric) (rejectionReport, error) {
				return cl.ExportProcesses(ctx, &ingestpb.ExportProcessesRequest{Processes: items})
			}),
		newBatch("k8s_nodes",
			func(m *collector.Message) []*ingestpb.K8SNodeMetric { return m.K8sNodes },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SNodeMetric) (rejectionReport, error) {
				return cl.ExportK8SNodes(ctx, &ingestpb.ExportK8SNodesRequest{Nodes: items})
			}),
		newBatch("k8s_namespaces",
			func(m *collector.Message) []*ingestpb.K8SNamespaceMetric { return m.K8sNamespaces },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SNamespaceMetric) (rejectionReport, error) {
				return cl.ExportK8SNamespaces(ctx, &ingestpb.ExportK8SNamespacesRequest{Namespaces: items})
			}),
		newBatch("k8s_pods",
			func(m *collector.Message) []*ingestpb.K8SPodMetric { return m.K8sPods },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SPodMetric) (rejectionReport, error) {
				return cl.ExportK8SPods(ctx, &ingestpb.ExportK8SPodsRequest{Pods: items})
			}),
		newBatch("k8s_containers",
			func(m *collector.Message) []*ingestpb.K8SContainerMetric { return m.K8sContainers },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SContainerMetric) (rejectionReport, error) {
				return cl.ExportK8SContainers(ctx, &ingestpb.ExportK8SContainersRequest{Containers: items})
			}),
		newBatch("k8s_workloads",
			func(m *collector.Message) []*ingestpb.K8SWorkloadMetric { return m.K8sWorkloads },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SWorkloadMetric) (rejectionReport, error) {
				return cl.ExportK8SWorkloads(ctx, &ingestpb.ExportK8SWorkloadsRequest{Workloads: items})
			}),
		newBatch("k8s_jobs",
			func(m *collector.Message) []*ingestpb.K8SJobMetric { return m.K8sJobs },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SJobMetric) (rejectionReport, error) {
				return cl.ExportK8SJobs(ctx, &ingestpb.ExportK8SJobsRequest{Jobs: items})
			}),
		newBatch("k8s_cronjobs",
			func(m *collector.Message) []*ingestpb.K8SCronJobMetric { return m.K8sCronJobs },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SCronJobMetric) (rejectionReport, error) {
				return cl.ExportK8SCronJobs(ctx, &ingestpb.ExportK8SCronJobsRequest{Cronjobs: items})
			}),
		newBatch("k8s_hpas",
			func(m *collector.Message) []*ingestpb.K8SHPAMetric { return m.K8sHPAs },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SHPAMetric) (rejectionReport, error) {
				return cl.ExportK8SHPAs(ctx, &ingestpb.ExportK8SHPAsRequest{Hpas: items})
			}),
		newBatch("k8s_pvcs",
			func(m *collector.Message) []*ingestpb.K8SPVCMetric { return m.K8sPVCs },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SPVCMetric) (rejectionReport, error) {
				return cl.ExportK8SPVCs(ctx, &ingestpb.ExportK8SPVCsRequest{Pvcs: items})
			}),
		newBatch("k8s_volumes",
			func(m *collector.Message) []*ingestpb.K8SVolumeMetric { return m.K8sVolumes },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SVolumeMetric) (rejectionReport, error) {
				return cl.ExportK8SVolumes(ctx, &ingestpb.ExportK8SVolumesRequest{Volumes: items})
			}),
		newBatch("k8s_events",
			func(m *collector.Message) []*ingestpb.K8SEvent { return m.K8sEvents },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.K8SEvent) (rejectionReport, error) {
				return cl.ExportK8SEvents(ctx, &ingestpb.ExportK8SEventsRequest{Events: items})
			}),
		newBatch("logs",
			func(m *collector.Message) []*ingestpb.LogEntry { return m.Logs },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.LogEntry) (rejectionReport, error) {
				return cl.ExportLogs(ctx, &ingestpb.ExportLogsRequest{Logs: items})
			}),
	}
	return append(slots, hostExtraSlots()...)
}

// hostExtraSlots wires the host-extra metric batches (systemd units, hardware
// sensors). Kept separate from buildSlots purely to bound that function's
// length; the wiring pattern is identical to the slots above.
func hostExtraSlots() []batchSlot {
	return []batchSlot{
		newBatch("systemd",
			func(m *collector.Message) []*ingestpb.SystemdUnitMetric { return m.SystemdUnits },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.SystemdUnitMetric) (rejectionReport, error) {
				return cl.ExportSystemdUnits(ctx, &ingestpb.ExportSystemdUnitsRequest{Units: items})
			}),
		newBatch("sensors",
			func(m *collector.Message) []*ingestpb.HostSensorMetric { return m.Sensors },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.HostSensorMetric) (rejectionReport, error) {
				return cl.ExportSensors(ctx, &ingestpb.ExportSensorsRequest{Sensors: items})
			}),
		newBatch("smart",
			func(m *collector.Message) []*ingestpb.SmartDeviceMetric { return m.Smart },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.SmartDeviceMetric) (rejectionReport, error) {
				return cl.ExportSmartDevices(ctx, &ingestpb.ExportSmartDevicesRequest{Devices: items})
			}),
		newBatch("raid",
			func(m *collector.Message) []*ingestpb.RaidArrayMetric { return m.Raid },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.RaidArrayMetric) (rejectionReport, error) {
				return cl.ExportRaidArrays(ctx, &ingestpb.ExportRaidArraysRequest{Arrays: items})
			}),
		newBatch("lifecycle",
			func(m *collector.Message) []*ingestpb.LifecycleEvent { return m.Lifecycle },
			func(ctx context.Context, cl ingestpb.IngestServiceClient, items []*ingestpb.LifecycleEvent) (rejectionReport, error) {
				return cl.ExportLifecycleEvents(ctx, &ingestpb.ExportLifecycleEventsRequest{Events: items})
			}),
	}
}

// Two limits guard the queue and they protect against different things: the
// message count against a flood of tiny messages, the byte budget against a
// handful of large ones. 1000 messages alone says nothing about memory when a
// log batch is a megabyte and a host metric is a few hundred bytes.
const (
	defaultChannelSize = 1000
	defaultQueueBytes  = 16 << 20
)

func sizeSlice[T proto.Message](items []T) int64 {
	var n int64
	for _, m := range items {
		n += int64(proto.Size(m))
	}
	return n
}

// sizeOf is the serialized size of everything the message carries. It is the
// wire size, not the heap footprint — smaller than the real cost by roughly
// 3x for short log lines — so the budget is set low enough to absorb that
// rather than the estimate being made clever.
func sizeOf(msg *collector.Message) int64 {
	return sizeSlice(msg.Hosts) + sizeSlice(msg.Disks) + sizeSlice(msg.Filesystems) +
		sizeSlice(msg.Networks) + sizeSlice(msg.Processes) +
		sizeSlice(msg.K8sNodes) + sizeSlice(msg.K8sNamespaces) + sizeSlice(msg.K8sPods) +
		sizeSlice(msg.K8sContainers) + sizeSlice(msg.K8sWorkloads) + sizeSlice(msg.K8sJobs) +
		sizeSlice(msg.K8sCronJobs) + sizeSlice(msg.K8sHPAs) + sizeSlice(msg.K8sPVCs) + sizeSlice(msg.K8sVolumes) +
		sizeSlice(msg.K8sEvents) +
		sizeSlice(msg.Logs) +
		sizeSlice(msg.SystemdUnits) + sizeSlice(msg.Sensors) + sizeSlice(msg.Smart) +
		sizeSlice(msg.Raid) + sizeSlice(msg.Lifecycle)
}

// SendLifecycle delivers the host's own shutdown before returning, on the
// caller's deadline. It skips the queue on purpose: the process is about to
// stop, and the event must neither wait for a flush nor be evicted by metrics.
// One attempt — a shutdown has no time for backoff, and a lost event only means
// the alert fires as it would have anyway.
func (e *Exporter) SendLifecycle(ctx context.Context, ev *ingestpb.LifecycleEvent) error {
	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("x-api-key", e.cfg.APIKey))
	_, err := e.client.ExportLifecycleEvents(authCtx, &ingestpb.ExportLifecycleEventsRequest{Events: []*ingestpb.LifecycleEvent{ev}})
	return err
}

// Send queues a message for export. There is no on-disk buffer, so something
// has to go when the queue is full — and it is the OLDEST that goes. The queue
// only fills while the server is unreachable, and what an operator needs when
// it comes back is the present: a queue that refused new arrivals would hold a
// snapshot of when the outage started and nothing since.
//
// Every eviction is counted exactly like a refusal, so the drop total keeps
// meaning "data this agent did not deliver".
func (e *Exporter) Send(msg *collector.Message) {
	size := sizeOf(msg)

	// One message larger than the entire budget can never fit. Evicting for it
	// would empty the queue and still fail, so it goes on its own, named.
	if size > e.cfg.QueueBytes {
		e.recordDropReason(e.kindOf(msg), "message larger than the whole queue budget", 1)
		return
	}

	// Reserve before publishing: the reader's decrement then always happens
	// after this add (the channel orders them), so the counter cannot be driven
	// negative by a fast drain. Each turn of the loop either succeeds, gives
	// up, or removes one message, and the queue is finite.
	for {
		if e.queuedBytes.Add(size) > e.cfg.QueueBytes {
			e.queuedBytes.Add(-size)
			if !e.evictOldest() {
				// Another sender emptied it first and it still does not fit.
				e.recordDropReason(e.kindOf(msg), "queue byte budget", 1)
				return
			}
			continue
		}
		select {
		case e.ch <- msg:
			return
		case <-e.ctx.Done():
			e.queuedBytes.Add(-size)
			return
		default:
			// Room in bytes, none in slots: a held batch takes no slot, so
			// evicting one would not help.
			e.queuedBytes.Add(-size)
			if !e.evictQueued() {
				e.recordDropReason(e.kindOf(msg), "queue message limit", 1)
				return
			}
		}
	}
}

// dequeued releases a message's reservation. It sits at the two points that
// read the channel rather than inside append, which is also called with
// messages that never went through the queue.
func (e *Exporter) dequeued(msg *collector.Message) {
	e.queuedBytes.Add(-sizeOf(msg))
}

// evictOldest removes the oldest held batch, or else the message at the head,
// returning false when there is neither.
func (e *Exporter) evictOldest() bool {
	return e.evictHeld() || e.evictQueued()
}

func (e *Exporter) evictQueued() bool {
	select {
	case old := <-e.ch:
		e.queuedBytes.Add(-sizeOf(old))
		e.recordDropReason(e.kindOf(old), "evicted to make room for newer data", 1)
		return true
	default:
		return false
	}
}

func (e *Exporter) evictHeld() bool {
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	if len(e.held) == 0 {
		return false
	}
	old := e.held[0]
	e.held = e.held[1:]
	e.queuedBytes.Add(-old.bytes)
	e.recordDropReason(old.kind, "evicted to make room for newer data", old.items)
	return true
}

// hold keeps batches to send again, inside the queue's budget: past it, the
// oldest go first.
func (e *Exporter) hold(batches []*pendingExport) {
	if len(batches) == 0 {
		return
	}
	e.heldMu.Lock()
	for _, p := range batches {
		e.queuedBytes.Add(p.bytes)
	}
	e.held = append(e.held, batches...)
	sort.SliceStable(e.held, func(i, j int) bool { return e.held[i].since.Before(e.held[j].since) })
	e.heldMu.Unlock()

	for e.queuedBytes.Load() > e.cfg.QueueBytes && e.evictHeld() {
	}
}

// takeHeld removes the held batches a round may send: those whose wait is over,
// or every one when the agent is stopping and there is no later round.
func (e *Exporter) takeHeld(stopping bool) []*pendingExport {
	e.heldMu.Lock()
	defer e.heldMu.Unlock()
	now := time.Now()
	var taken, waiting []*pendingExport
	for _, p := range e.held {
		if !stopping && now.Before(p.after) {
			waiting = append(waiting, p)
			continue
		}
		taken = append(taken, p)
		e.queuedBytes.Add(-p.bytes)
	}
	e.held = waiting
	return taken
}

// kindOf names the metric type a message carries (the batch slot name).
func (e *Exporter) kindOf(msg *collector.Message) string {
	for _, s := range e.slots {
		if s.carries(msg) {
			return s.name()
		}
	}
	return "unknown"
}

const dropLogInterval = 30 * time.Second

func (e *Exporter) recordDrop(kind string) {
	e.recordDropReason(kind, "batch slot full while backing off", 1)
}

// The reason matters because three different limits produce the same line
// otherwise, and "queue full" sends the reader looking at the wrong one.
func (e *Exporter) recordDropReason(kind, reason string, n int) {
	total := e.dropped.Add(safeconv.U64(n))
	now := time.Now().UnixNano()
	last := e.lastDropLog.Load()
	if time.Duration(now-last) < dropLogInterval {
		return
	}
	if e.lastDropLog.CompareAndSwap(last, now) {
		slog.Warn("Exporter queue full: exports are failing or slower than collection, check the export errors above",
			"dropped", total, "latest", kind, "reason", reason)
	}
}

// run is the main export loop. Each flush uses an independent context
// (derived from background) so that a shutdown signal in the middle of
// a flush does not cancel the in-flight RPC and lose data.
func (e *Exporter) run() {
	defer e.wg.Done()

	ticker := time.NewTicker(e.cfg.FlushInterval)
	defer ticker.Stop()

	for {
		e.lastTurn.Store(time.Now().UnixNano())
		select {
		case <-e.ctx.Done():
			// Final flush is performed by Stop() with a fresh context.
			return

		case msg := <-e.ch:
			e.dequeued(msg)
			e.append(msg)
			// The size trigger has to respect the backoff as well, or a
			// server that is down would still be hit at collection speed as
			// soon as a batch fills.
			if e.shouldFlush() && !e.backingOff() {
				e.flushWithTimeout()
			}

		case <-ticker.C:
			if !e.backingOff() {
				e.flushWithTimeout()
			}
		}
	}
}

// flushWithTimeout performs a flush with an independent timeout-bound context,
// so it cannot be aborted mid-flight by exporter shutdown.
func (e *Exporter) flushWithTimeout() {
	ctx, cancel := context.WithTimeout(context.Background(), e.cfg.FlushTimeout)
	defer cancel()
	e.flushAll(ctx)
}

// append adds a message to the appropriate batch slot, unless the slot that
// would take it is already full while exports are backing off. Holding it
// would only grow the batch past what the server accepts and the host can
// spare, for data that is being lost anyway; dropping it is the same answer
// the full queue already gives, and it is counted the same way.
func (e *Exporter) append(msg *collector.Message) {
	backingOff := e.backingOff()

	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.slots {
		if !s.carries(msg) {
			continue
		}
		if backingOff && s.len() >= e.cfg.BatchSize {
			e.recordDrop(s.name())
			continue
		}
		s.appendFrom(msg)
	}
}

// shouldFlush returns true if any batch slot has reached the size limit.
func (e *Exporter) shouldFlush() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, s := range e.slots {
		if s.len() >= e.cfg.BatchSize {
			return true
		}
	}
	return false
}

// roundTally is what one flush round did, written by its export goroutines.
type roundTally struct {
	delivered, failed, lost atomic.Int64

	mu   sync.Mutex
	held []*pendingExport
}

// flushAll snapshots every slot under the lock, then performs all exports
// in parallel without holding any lock. Held batches go too, in one goroutine
// of their own (see resend).
func (e *Exporter) flushAll(ctx context.Context) {
	e.mu.Lock()
	var fresh []*pendingExport
	for _, s := range e.slots {
		if p := s.takeSnapshot(); p != nil {
			fresh = append(fresh, p)
		}
	}
	e.mu.Unlock()
	held := e.takeHeld(e.ctx.Err() != nil)

	if len(fresh) == 0 && len(held) == 0 {
		return
	}

	authCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs("x-api-key", e.cfg.APIKey))
	var tally roundTally

	var wg sync.WaitGroup
	for _, p := range fresh {
		wg.Go(func() { e.settle(p, e.export(authCtx, p), &tally) })
	}
	if len(held) > 0 {
		wg.Go(func() { e.resend(authCtx, held, &tally) })
	}
	wg.Wait()

	e.hold(tally.held)
	e.reportRound(tally.delivered.Load(), tally.failed.Load(), tally.lost.Load())
	e.setBackoff(tally.delivered.Load() > 0)
}

// export runs one batch's export.
func (e *Exporter) export(ctx context.Context, p *pendingExport) (err error) {
	// Defensive: a panic in proto encoding or the gRPC layer would otherwise
	// crash the agent and leave the round's wg.Wait hung.
	defer func() {
		if r := recover(); r != nil {
			slog.Error("export panicked", "kind", p.kind, "panic", r)
			err = fmt.Errorf("%w: %s: %v", errPanicked, p.kind, r)
		}
	}()
	_, err = p.flush(ctx, e.client)
	return err
}

// resend sends the held batches oldest first and stops at the first that
// fails again in a way that may pass: the server is still not taking them, and
// sending the rest would only hit it with all of them at once. Those not tried
// stay held.
func (e *Exporter) resend(ctx context.Context, held []*pendingExport, tally *roundTally) {
	for i, p := range held {
		err := e.export(ctx, p)
		e.settle(p, err, tally)
		if err != nil && describeExportFailure(err).hold() {
			for _, rest := range held[i+1:] {
				e.settle(rest, err, tally)
			}
			return
		}
	}
}

// settle records how one batch's export went. A failure that may pass holds
// the batch until HoldFor after its first failure; any other loses it.
//
// Successful exports are intentionally silent: the dashboard shows that data is
// flowing, and a line per flush would be collected from the journal and shipped
// as "I am working" noise.
func (e *Exporter) settle(p *pendingExport, err error, tally *roundTally) {
	if err == nil {
		tally.delivered.Add(1)
		return
	}
	tally.failed.Add(1)
	failure := describeExportFailure(err)
	if failure.fatal {
		e.rejectedOnce.Do(func() { close(e.rejected) })
	}

	now := time.Now()
	if p.since.IsZero() {
		p.since = now
	}
	if again := now.Add(failure.wait); failure.hold() && again.Sub(p.since) < e.cfg.HoldFor {
		p.after = again
		tally.mu.Lock()
		tally.held = append(tally.held, p)
		tally.mu.Unlock()
		e.holds.held(p.kind, p.items, e.cfg.HoldFor, err)
		return
	}
	tally.lost.Add(int64(p.items))
	e.dropped.Add(safeconv.U64(p.items))
	e.failures.lost(p.kind, p.items, err)
}

// maxExportBackoff caps the wait between rounds while the server is failing.
// A minute is short enough that the agent notices the server is back almost
// at once, and long enough to take a fleet's retries off its neck.
const maxExportBackoff = time.Minute

// setBackoff spaces out the rounds while nothing is getting through. Without
// it the agent keeps exporting at collection speed against a server that is
// down or overloaded — a whole fleet doing so at once, at the worst moment.
func (e *Exporter) setBackoff(delivered bool) {
	if delivered {
		e.backoff = 0
		e.nextAttempt = time.Time{}
		return
	}
	if e.backoff == 0 {
		e.backoff = e.cfg.FlushInterval
	} else if e.backoff < maxExportBackoff {
		e.backoff *= 2
	}
	if e.backoff > maxExportBackoff {
		e.backoff = maxExportBackoff
	}
	e.nextAttempt = time.Now().Add(e.backoff)
}

// backingOff reports whether the next round is still being held back.
func (e *Exporter) backingOff() bool {
	return !e.nextAttempt.IsZero() && time.Now().Before(e.nextAttempt)
}

// exportDownGrace is how long every export must keep failing before the
// recovery that follows is worth a line. Without it, a server dropping the odd
// request would produce a "working again" line every few seconds — the noise
// the silence-on-success rule exists to avoid.
const exportDownGrace = 30 * time.Second

// reportRound turns one flush round into the two lines an operator actually
// needs: the first time the server takes anything, and the moment exports come
// back after a real outage. Called from flushAll's own goroutine, after every
// slot has finished, so it needs no lock of its own.
func (e *Exporter) reportRound(delivered, failed, lost int64) {
	if delivered > 0 && !e.reportedFirst {
		e.reportedFirst = true
		close(e.accepted)
		slog.Info("first export accepted by the server; from here the Hosts page is where to look",
			"endpoint", e.cfg.Endpoint)
	}

	if delivered == 0 && failed > 0 {
		if e.downSince.IsZero() {
			e.downSince = time.Now()
		}
		e.lostWhileDown += lost
		return
	}
	if e.downSince.IsZero() {
		return
	}

	// Something got through again. Only say so if the outage lasted long
	// enough to have been worth noticing.
	if down := time.Since(e.downSince); down >= exportDownGrace {
		slog.Info("exports are getting through again", "down_for", down.Round(time.Second), "lost", e.lostWhileDown)
	}
	e.downSince = time.Time{}
	e.lostWhileDown = 0
}

// drainChannel pulls any pending messages out of the channel into batches.
// Called only during Stop, after the run loop has exited.
func (e *Exporter) drainChannel() {
	for {
		select {
		case msg := <-e.ch:
			e.dequeued(msg)
			e.append(msg)
		default:
			return
		}
	}
}

// Rejected is closed when the server has told the agent its API key is no
// good. Nothing collected after that can be delivered, so the caller should
// stop rather than keep a process alive that looks healthy and ships nothing.
// A key the server merely could not *check* does not close it — that is the
// server's failure and it is retried.
func (e *Exporter) Rejected() <-chan struct{} { return e.rejected }

// Accepted is closed when the server has taken a first batch.
func (e *Exporter) Accepted() <-chan struct{} { return e.accepted }

// LastTurn is when the export loop last went round. It keeps moving while the
// server is down.
func (e *Exporter) LastTurn() time.Time { return time.Unix(0, e.lastTurn.Load()) }

// Stop gracefully stops the exporter. Performs a final flush with a fresh
// context (so the cancellation of e.ctx does not abort the in-flight RPCs)
// and closes the connection.
func (e *Exporter) Stop() {
	slog.Info("stopping exporter")
	e.cancel()
	e.wg.Wait()

	// Drain anything still queued by collectors that produced messages
	// between the run loop's last iteration and shutdown.
	e.drainChannel()

	flushCtx, cancel := context.WithTimeout(context.Background(), e.cfg.FlushTimeout)
	defer cancel()
	e.flushAll(flushCtx)
	for _, p := range e.takeHeld(true) {
		e.dropped.Add(safeconv.U64(p.items))
	}

	if dropped := e.dropped.Load(); dropped > 0 {
		slog.Warn("exporter dropped messages during its lifetime", "dropped", dropped)
	}

	if err := e.conn.Close(); err != nil {
		slog.Warn("error closing the connection", "err", err)
	}
	slog.Info("exporter stopped")
}
