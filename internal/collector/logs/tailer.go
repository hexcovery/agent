package logs

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
)

// LogEnricher provides K8s pod metadata for log files.
type LogEnricher interface {
	EnrichFromPath(path string) *LogMetadata
}

// LogMetadata holds enrichment data from K8s.
type LogMetadata struct {
	Namespace        string
	Pod              string
	Container        string
	Service          string
	ServiceNamespace string
	// Cluster identity — present for K8s logs; the tailer stamps these and moves
	// the host fields into node/node_id (a pod runs on a node, not a host).
	Cluster   string
	ClusterID []byte
}

// defaultDiscoveryInterval is how often we re-glob for new files.
// Catches files created after Start, e.g. K8s pod logs at /var/log/pods/.../0.log.
const defaultDiscoveryInterval = 30 * time.Second

// defaultRotatedGrace is how long a renamed or deleted file is still read: its
// writer goes on with it until it reopens its log.
const defaultRotatedGrace = 60 * time.Second

// FileTailer tails log files and sends parsed logs to the sink.
type FileTailer struct {
	sink      collector.Sink
	hostIDBin []byte
	host      string
	enricher  LogEnricher // optional, nil if not in K8s mode

	// Configuration
	paths             []PathConfig
	parser            Parser
	discoveryInterval time.Duration
	rotatedGrace      time.Duration

	// State, owned by the run goroutine once started
	watchers map[string]*fileWatcher // path -> watcher
	// rotated holds the renamed and deleted files, read for rotatedGrace more.
	rotated []*fileWatcher
	// discovered is set after the first discovery: files found by it are tailed
	// from their end, or a start would send each one's history; files that
	// appear later are new, and are read whole.
	discovered bool
	// refused holds the paths discovery could not open, so each is reported
	// once instead of at every pass. Pruned to what the globs still match.
	refused map[string]bool
	watcher *fsnotify.Watcher
	ctx     context.Context
	cancel  context.CancelFunc
	wg      sync.WaitGroup
}

// PathConfig configures a log file path to tail.
type PathConfig struct {
	Path             string            // file path or glob pattern
	Labels           map[string]string // additional labels
	Parser           string            // "auto", "json", "cri"; empty = the tailer's default parser
	Service          string            // service name for these logs
	ServiceNamespace string            // service namespace for these logs
}

// Memory bounds for one read cycle. A line past maxLineBytes is truncated and
// flagged; the rest of it is discarded up to the newline. Batches leave the
// tailer every flushEveryLines lines or flushEveryBytes of message bytes, so
// a burst never accumulates in RAM up to EOF.
const (
	maxLineBytes    = 256 * 1024
	flushEveryLines = 500
	flushEveryBytes = 1024 * 1024
	readBufferBytes = 64 * 1024
)

// fileWatcher tracks state for a single file.
type fileWatcher struct {
	path   string
	file   *os.File
	reader *bufio.Reader
	info   os.FileInfo // as opened: which file this is, whatever its name
	// rotatedAt is when path stopped naming this file; zero while it does.
	rotatedAt time.Time
	// parser is the per-path parser (nil = the tailer's default); parserName
	// is the config value, carried so a rotation reopens with the same one.
	parser     Parser
	parserName string
	// partial holds the open line (no newline seen yet), capped at
	// maxLineBytes; truncated marks that the cap was hit and the remaining
	// bytes of this line are being discarded.
	partial   []byte
	truncated bool
	// criPartial holds, per stream, a container log line the runtime split
	// (CRI flag P) until its final F chunk arrives.
	criPartial map[string]*criFragment

	labels           map[string]string
	service          string
	serviceNamespace string
}

// criFragment is a split container log line being reassembled.
type criFragment struct {
	header    string // "<timestamp> <stream> F " of the first chunk
	message   []byte
	truncated bool
}

func (f *criFragment) append(s string) {
	room := maxLineBytes - len(f.message)
	if len(s) > room {
		f.message = append(f.message, s[:room]...)
		f.truncated = true
		return
	}
	f.message = append(f.message, s...)
}

// joinCRIPartial reassembles container log lines the runtime split at 16 KiB:
// P chunks are held per stream until the F chunk arrives, then the whole line
// is returned in CRI framing with the first chunk's timestamp so the parser
// sees it once. ok is false while a line is still being collected.
func (fw *fileWatcher) joinCRIPartial(line string) (joined string, truncated, ok bool) {
	cri, isCRI := parseCRILine(line)
	if !isCRI {
		return line, false, true
	}
	frag := fw.criPartial[cri.stream]
	if cri.partial {
		if frag == nil {
			if fw.criPartial == nil {
				fw.criPartial = make(map[string]*criFragment)
			}
			frag = &criFragment{header: cri.rawTimestamp + " " + cri.stream + " F "}
			fw.criPartial[cri.stream] = frag
		}
		frag.append(cri.message)
		return "", false, false
	}
	if frag == nil {
		return line, false, true
	}
	delete(fw.criPartial, cri.stream)
	frag.append(cri.message)
	return frag.header + string(frag.message), frag.truncated, true
}

// accumulate appends a chunk of the open line, honoring maxLineBytes.
func (fw *fileWatcher) accumulate(chunk []byte) {
	if fw.truncated {
		return
	}
	room := maxLineBytes - len(fw.partial)
	if len(chunk) > room {
		fw.partial = append(fw.partial, chunk[:room]...)
		fw.truncated = true
		return
	}
	fw.partial = append(fw.partial, chunk...)
}

// takeLine returns the completed line without its terminator and resets the
// open-line state.
func (fw *fileWatcher) takeLine() (line string, truncated bool) {
	line = string(bytes.TrimRight(fw.partial, "\r\n"))
	truncated = fw.truncated
	fw.partial = fw.partial[:0]
	fw.truncated = false
	return line, truncated
}

// readLine consumes bytes up to the next newline. ok is false when the
// reader hit EOF with the line still open (it stays buffered in partial) or
// on a read error, which is returned.
func (fw *fileWatcher) readLine() (line string, truncated, ok bool, err error) {
	for {
		chunk, readErr := fw.reader.ReadSlice('\n')
		fw.accumulate(chunk)
		switch {
		case readErr == nil:
			line, truncated = fw.takeLine()
			return line, truncated, true, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case errors.Is(readErr, io.EOF):
			return "", false, false, nil
		default:
			return "", false, false, readErr
		}
	}
}

// rewindIfTruncated goes back to the start of a file cut under us: logrotate's
// copytruncate, `> app.log`. One already past its old size again when we look
// reads as an append.
func (fw *fileWatcher) rewindIfTruncated() {
	offset, err := fw.file.Seek(0, io.SeekCurrent)
	if err != nil {
		return
	}
	stat, err := fw.file.Stat()
	if err != nil || stat.Size() >= offset {
		return
	}
	if _, err := fw.file.Seek(0, io.SeekStart); err != nil {
		return
	}
	fw.reader.Reset(fw.file)
	fw.partial = nil
	fw.truncated = false
	fw.criPartial = nil
}

// NewFileTailer creates a new file tailer. The enricher is optional (nil for non-K8s mode).
func NewFileTailer(
	sink collector.Sink,
	hostID uuid.UUID,
	host string,
	paths []PathConfig,
	parser Parser,
	enricher LogEnricher,
) (*FileTailer, error) {
	watcher, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("create fsnotify watcher: %w", err)
	}

	ctx, cancel := context.WithCancel(context.Background())

	return &FileTailer{
		sink:              sink,
		hostIDBin:         hostID[:],
		host:              host,
		enricher:          enricher,
		paths:             paths,
		parser:            parser,
		discoveryInterval: defaultDiscoveryInterval,
		rotatedGrace:      defaultRotatedGrace,
		watchers:          make(map[string]*fileWatcher),
		refused:           make(map[string]bool),
		watcher:           watcher,
		ctx:               ctx,
		cancel:            cancel,
	}, nil
}

// Start begins tailing configured files.
func (t *FileTailer) Start() error {
	t.discover()

	t.wg.Add(1)
	go t.run()

	return nil
}

// Stop stops tailing files.
func (t *FileTailer) Stop() {
	t.cancel()
	_ = t.watcher.Close()
	t.wg.Wait()

	for _, fw := range t.watchers {
		_ = fw.file.Close()
	}
	for _, fw := range t.rotated {
		_ = fw.file.Close()
	}
}

// discover expands every configured glob and starts watching any newly
// matching files. Idempotent — already-watched paths are skipped.
func (t *FileTailer) discover() {
	matched := make(map[string]bool)
	for _, pathCfg := range t.paths {
		matches, err := filepath.Glob(pathCfg.Path)
		if err != nil {
			slog.Warn("invalid log glob", "glob", pathCfg.Path, "err", err)
			continue
		}
		for _, match := range matches {
			matched[match] = true
			err := t.watchFile(match, &pathCfg)
			if t.firstRefusal(match, err) {
				slog.Warn("cannot watch log file", "path", match, "err", err)
			}
		}
	}
	t.forgetUnmatched(matched)
	t.discovered = true
}

// firstRefusal records the outcome for path and reports whether this failure
// is the one worth logging: discovery re-globs every 30s, so a path that stays
// refused — a planted symlink, a file we may not read — would otherwise warn
// twice a minute for as long as it sits there.
func (t *FileTailer) firstRefusal(path string, err error) bool {
	if err == nil {
		delete(t.refused, path)
		return false
	}
	if t.refused[path] {
		return false
	}
	t.refused[path] = true
	return true
}

// forgetUnmatched drops the paths the globs no longer return, so the set stays
// the size of what is on disk rather than of everything ever seen — on a K8s
// node container log paths come and go with every pod.
func (t *FileTailer) forgetUnmatched(matched map[string]bool) {
	for path := range t.refused {
		if !matched[path] {
			delete(t.refused, path)
		}
	}
}

// refresh is the periodic pass. Notifications can be missed (a full queue, a
// remote filesystem), so it looks at every file as well as for new ones.
// Rotations come before discovery, which has to know the files set aside.
func (t *FileTailer) refresh() {
	for _, fw := range slices.Collect(maps.Values(t.watchers)) {
		t.checkRotation(fw)
		if fw.rotatedAt.IsZero() {
			t.readNewLines(fw)
		}
	}
	t.discover()
	t.drainRotated()
}

// watchFile starts watching a file, from its end in the first discovery and
// from its start afterwards. Returns nil if already being watched.
func (t *FileTailer) watchFile(path string, cfg *PathConfig) error {
	// Unset = the tailer's default. Config validation rejects unknown names;
	// one slipping through keeps the default rather than dropping the file.
	var parser Parser
	if cfg.Parser != "" {
		parser, _ = ParserByName(cfg.Parser)
	}

	if _, exists := t.watchers[path]; exists {
		return nil
	}

	//#nosec G304 -- path is from user config, intentional file access
	file, err := os.OpenFile(path, os.O_RDONLY|openLogFileFlags, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			// Go renders ELOOP as "too many levels of symbolic links", which
			// reads as a broken link rather than as our refusal.
			return fmt.Errorf("refusing to follow the symlink at %s: a log path must be a regular file, "+
				"so point the configuration at the target instead", path)
		}
		return err
	}

	// The type comes from the descriptor we hold, not from a second look at the
	// path. Before the seek, or a FIFO that got this far would surface as an
	// opaque ESPIPE.
	stat, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return err
	}
	if !stat.Mode().IsRegular() {
		_ = file.Close()
		return fmt.Errorf("refusing to tail %s: it is not a regular file (%s)", path, stat.Mode().Type())
	}

	if known := t.knownFile(stat); known != nil {
		_ = file.Close()
		if known.rotatedAt.IsZero() {
			return nil // a hard link, or a rename its own check has yet to see
		}
		return t.adopt(known, path)
	}

	if !t.discovered {
		if _, err := file.Seek(0, io.SeekEnd); err != nil {
			_ = file.Close()
			return err
		}
	}

	// Only writes from here on are notified: what is already there is read below.
	notifyErr := t.notify(path)
	fw := &fileWatcher{
		path:             path,
		file:             file,
		reader:           bufio.NewReaderSize(file, readBufferBytes),
		info:             stat,
		parser:           parser,
		parserName:       cfg.Parser,
		labels:           cfg.Labels,
		service:          cfg.Service,
		serviceNamespace: cfg.ServiceNamespace,
	}
	t.watchers[path] = fw
	t.readNewLines(fw)
	return notifyErr
}

// notify asks for the file's changes. Without them (the host is out of inotify
// watches) the periodic pass still reads it.
func (t *FileTailer) notify(path string) error {
	if err := t.watcher.Add(path); err != nil {
		return fmt.Errorf("no change notifications, so it is read every %s only: %w", t.discoveryInterval, err)
	}
	return nil
}

// knownFile returns the watcher that already holds this file under another
// name, nil when there is none.
func (t *FileTailer) knownFile(info os.FileInfo) *fileWatcher {
	for _, fw := range t.watchers {
		if os.SameFile(fw.info, info) {
			return fw
		}
	}
	for _, fw := range t.rotated {
		if os.SameFile(fw.info, info) {
			return fw
		}
	}
	return nil
}

// adopt goes on tailing a file set aside by a rotation under its new name,
// which the globs also match, from where it had been read to.
func (t *FileTailer) adopt(fw *fileWatcher, path string) error {
	notifyErr := t.notify(path)
	t.rotated = slices.DeleteFunc(t.rotated, func(r *fileWatcher) bool { return r == fw })
	fw.path = path
	fw.rotatedAt = time.Time{}
	t.watchers[path] = fw
	t.readNewLines(fw)
	return notifyErr
}

// run is the one goroutine that owns the watchers.
func (t *FileTailer) run() {
	defer t.wg.Done()

	ticker := time.NewTicker(t.discoveryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-t.ctx.Done():
			return

		case <-ticker.C:
			t.refresh()

		case event, ok := <-t.watcher.Events:
			if !ok {
				return
			}
			t.handleEvent(event)

		case err, ok := <-t.watcher.Errors:
			if !ok {
				return
			}
			slog.Warn("file watcher error", "err", err)
		}
	}
}

// handleEvent processes a single fsnotify event.
func (t *FileTailer) handleEvent(event fsnotify.Event) {
	fw, exists := t.watchers[event.Name]
	if !exists {
		return
	}

	switch {
	case event.Has(fsnotify.Write):
		t.readNewLines(fw)

	// Deleting a file that is open arrives as Chmod: Remove waits for the last
	// descriptor on it to close, ours included.
	case event.Has(fsnotify.Remove), event.Has(fsnotify.Rename), event.Has(fsnotify.Chmod):
		t.checkRotation(fw)
	}
}

// readNewLines reads available data from a file. An open line at EOF stays
// buffered in the watcher and completes on a later call.
func (t *FileTailer) readNewLines(fw *fileWatcher) {
	fw.rewindIfTruncated()

	now := time.Now()
	hostID := t.hostIDBin
	// Resolve enrichment metadata fresh on each read cycle (not per line)
	// so pod annotation updates on long-lived containers are picked up
	// without waiting for the file to rotate.
	var meta *LogMetadata
	if t.enricher != nil {
		meta = t.enricher.EnrichFromPath(fw.path)
	}

	var logs []*ingestpb.LogEntry
	batchBytes := 0
	flush := func() {
		if len(logs) == 0 {
			return
		}
		t.sink.Send(&collector.Message{Logs: logs})
		logs = nil
		batchBytes = 0
	}

	_, criMode := t.parserFor(fw).(*CRIParser)
	for {
		line, truncated, ok, err := fw.readLine()
		if err != nil {
			slog.Warn("log file read error", "path", fw.path, "err", err)
		}
		if !ok {
			break
		}
		if criMode {
			joined, cut, complete := fw.joinCRIPartial(line)
			if !complete {
				continue
			}
			line = joined
			truncated = truncated || cut
		}
		entry := t.buildLogEntry(fw, line, meta, now, hostID)
		if truncated {
			entry.Attributes["log.truncated"] = "true"
		}
		logs = append(logs, entry)
		batchBytes += len(line)
		if len(logs) >= flushEveryLines || batchBytes >= flushEveryBytes {
			flush()
		}
	}
	flush()
}

func (t *FileTailer) parserFor(fw *fileWatcher) Parser {
	if fw.parser != nil {
		return fw.parser
	}
	return t.parser
}

// buildLogEntry converts a parsed line into a LogEntry, applying labels,
// service metadata, and K8s enrichment.
func (t *FileTailer) buildLogEntry(
	fw *fileWatcher,
	line string,
	meta *LogMetadata,
	now time.Time,
	hostID []byte,
) *ingestpb.LogEntry {
	parsed, err := t.parserFor(fw).Parse(line)
	if err != nil {
		parsed = &ParsedLog{
			Message:    line,
			Level:      "info",
			Attributes: make(map[string]string),
		}
	}
	// The proto string fields must be valid UTF-8 or the whole batch fails to
	// marshal: binary bytes in a log line, or a cap landing inside a rune,
	// are replaced rather than shipped.
	parsed.Message = strings.ToValidUTF8(parsed.Message, "�")
	for k, v := range parsed.Attributes {
		parsed.Attributes[k] = strings.ToValidUTF8(v, "�")
	}
	path := strings.ToValidUTF8(fw.path, "�") // a file name is any bytes

	for k, v := range fw.labels {
		parsed.Attributes[k] = v
	}
	// log.file.path is set AFTER the labels loop so a user-set
	// `labels: { "log.file.path": "..." }` in config can't spoof the
	// system fact. Duplicate of LogEntry.FilePath (typed top-level
	// field) — both surfaces populated for shape consistency with
	// OTLP-ingested rows.
	parsed.Attributes["log.file.path"] = path
	// Attribute precedence (lowest → highest):
	//   1. agent config service / service_namespace
	//   2. parsed log content with OTel-aligned keys (e.g. JSON {"service.name":"..."})
	//   3. K8s annotation (hexcovery.com/service-namespace etc.)
	// A short-form `service` in a JSON log is a custom attribute, not the
	// service identity: only `service.name` overrides the configured one.
	if fw.service != "" {
		if _, ok := parsed.Attributes["service.name"]; !ok {
			parsed.Attributes["service.name"] = fw.service
		}
	}
	if fw.serviceNamespace != "" {
		if _, ok := parsed.Attributes["service.namespace"]; !ok {
			parsed.Attributes["service.namespace"] = fw.serviceNamespace
		}
	}

	var k8sNs, k8sPod, k8sContainer string
	if meta != nil {
		k8sNs = meta.Namespace
		k8sPod = meta.Pod
		k8sContainer = meta.Container
		// K8s annotation is treated as the authoritative override —
		// the operator deliberately set it on the pod.
		if meta.Service != "" {
			parsed.Attributes["service.name"] = meta.Service
		}
		if meta.ServiceNamespace != "" {
			parsed.Attributes["service.namespace"] = meta.ServiceNamespace
		}
	}

	source := "container"
	if k8sPod == "" {
		source = "file"
	}

	entry := &ingestpb.LogEntry{
		TimestampUnixNano: now.UnixNano(),
		Level:             parsed.Level,
		Source:            source,
		Host:              t.host,
		HostId:            hostID,
		Namespace:         k8sNs,
		Pod:               k8sPod,
		Container:         k8sContainer,
		Message:           parsed.Message,
		Attributes:        parsed.Attributes,
		// Promoted out of attributes — see comment above the labels loop.
		FilePath: path,
	}
	if meta != nil {
		// K8s log: it belongs to a node in a cluster, not a host. In DaemonSet
		// mode the agent's host fields ARE the node identity — move them into
		// node/node_id and clear host/host_id, then stamp the cluster from the
		// enricher. (host/host_id stay set for non-K8s file logs.)
		entry.Node = entry.Host
		entry.NodeId = entry.HostId
		entry.Host = ""
		entry.HostId = nil
		entry.Cluster = meta.Cluster
		entry.ClusterId = meta.ClusterID
	}
	if !parsed.Timestamp.IsZero() {
		entry.TimestampUnixNano = parsed.Timestamp.UnixNano()
	}
	return entry
}

// checkRotation sets the file aside when its path no longer names it — renamed
// or deleted — after reading what was left in it, and opens the one that took
// its place, if any.
func (t *FileTailer) checkRotation(fw *fileWatcher) {
	stat, err := os.Stat(fw.path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return // the path cannot be read now, which says nothing about the file
	}
	if err == nil && os.SameFile(stat, fw.info) {
		return
	}

	t.readNewLines(fw)
	fw.rotatedAt = time.Now()
	t.rotated = append(t.rotated, fw)
	delete(t.watchers, fw.path)
	_ = t.watcher.Remove(fw.path)
	if err != nil {
		return
	}
	cfg := PathConfig{Labels: fw.labels, Service: fw.service, ServiceNamespace: fw.serviceNamespace, Parser: fw.parserName}
	if err := t.watchFile(fw.path, &cfg); err != nil {
		slog.Warn("failed to re-watch the rotated file", "path", fw.path, "err", err)
	}
}

// drainRotated reads the files set aside and closes those past rotatedGrace.
func (t *FileTailer) drainRotated() {
	kept := t.rotated[:0]
	for _, fw := range t.rotated {
		t.readNewLines(fw)
		if time.Since(fw.rotatedAt) < t.rotatedGrace {
			kept = append(kept, fw)
			continue
		}
		_ = fw.file.Close()
	}
	clear(t.rotated[len(kept):])
	t.rotated = kept
}
