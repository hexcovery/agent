package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	corev1listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/tools/cache"

	"github.com/hexcovery/agent/internal/collector/logs"
)

const (
	// AnnotationServiceNamespace is the pod annotation for service namespace.
	AnnotationServiceNamespace = "hexcovery.com/service-namespace"
	// AnnotationService is the pod annotation for service name.
	AnnotationService = "hexcovery.com/service"
)

// LogEnricher watches K8s pods on the local node and provides metadata
// for enriching container log files. It resolves log file paths
// (from /var/log/pods/) to pod metadata including annotations.
type LogEnricher struct {
	clientset   kubernetes.Interface
	nodeName    string
	clusterName string
	clusterID   []byte

	mu   sync.RWMutex
	pods map[string]*podInfo // key: "namespace/podname"

	// The node-scoped pod informer is also the node agent's pod source
	// (NodeLocalCollector): one watch of this node's pods, not two.
	lister      corev1listers.PodLister
	updateHooks []func(obj any)
	deleteHooks []func(obj any)

	ctx    context.Context
	cancel context.CancelFunc
}

type podInfo struct {
	namespace        string
	name             string
	service          string
	serviceNamespace string
	lastSeen         time.Time
}

// maxPodCacheSize bounds how many pods we keep cached per node. Typical K8s
// node hosts ~110 pods, so 1000 is generous and prevents memory growth from
// missed Delete events.
const maxPodCacheSize = 1000

// NewLogEnricher creates a log enricher that watches pods on the given node.
// clusterName + clusterID are the cluster identity stamped onto every K8s log.
func NewLogEnricher(clientset kubernetes.Interface, nodeName, clusterName string, clusterID []byte) *LogEnricher {
	ctx, cancel := context.WithCancel(context.Background())
	return &LogEnricher{
		clientset:   clientset,
		nodeName:    nodeName,
		clusterName: clusterName,
		clusterID:   clusterID,
		pods:        make(map[string]*podInfo),
		ctx:         ctx,
		cancel:      cancel,
	}
}

// Start builds a node-scoped pod informer (LIST+WATCH, automatic re-list on
// watch errors, so the cache cannot drift across reconnects) and blocks until
// the initial list has synced; the event handlers then keep the cache current.
func (e *LogEnricher) Start() error {
	factory := informers.NewSharedInformerFactoryWithOptions(e.clientset, 0,
		informers.WithTweakListOptions(func(o *metav1.ListOptions) {
			if e.nodeName != "" {
				o.FieldSelector = "spec.nodeName=" + e.nodeName // only this node's pods
			}
		}),
	)
	inf := factory.Core().V1().Pods().Informer()
	e.lister = factory.Core().V1().Pods().Lister()
	if _, err := inf.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    e.onPodUpsert,
		UpdateFunc: func(_, obj any) { e.onPodUpsert(obj) },
		DeleteFunc: e.onPodDelete,
	}); err != nil {
		return fmt.Errorf("add pod event handler: %w", err)
	}

	factory.Start(e.ctx.Done())
	if !cache.WaitForCacheSync(e.ctx.Done(), inf.HasSynced) {
		return errors.New("pod informer cache did not sync")
	}

	slog.Info("K8s log enricher started", "node", e.nodeName, "pods_cached", e.podCount())
	return nil
}

// Stop halts the informer (its goroutines exit on ctx cancellation).
func (e *LogEnricher) Stop() {
	e.cancel()
}

// onPodUpsert caches a pod on add/update. onPodDelete drops it.
func (e *LogEnricher) onPodUpsert(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	e.mu.Lock()
	e.cachePod(pod)
	e.mu.Unlock()
	for _, hook := range e.updateHooks {
		hook(obj)
	}
}

func (e *LogEnricher) onPodDelete(obj any) {
	pod := podFromDelete(obj)
	if pod == nil {
		return
	}
	e.mu.Lock()
	delete(e.pods, pod.Namespace+"/"+pod.Name)
	e.mu.Unlock()
	for _, hook := range e.deleteHooks {
		hook(obj)
	}
}

// OnPodUpdate registers fn to run on every add and update of a pod of this
// node. Call it before Start.
func (e *LogEnricher) OnPodUpdate(fn func(obj any)) {
	e.updateHooks = append(e.updateHooks, fn)
}

// OnPodDelete registers fn to run on every delete of a pod of this node. Call
// it before Start.
func (e *LogEnricher) OnPodDelete(fn func(obj any)) {
	e.deleteHooks = append(e.deleteHooks, fn)
}

// Pods lists this node's pods from the informer cache. Valid after Start.
func (e *LogEnricher) Pods() ([]*corev1.Pod, error) {
	if e.lister == nil {
		return nil, errors.New("the node pod informer has not started")
	}
	return e.lister.List(labels.Everything())
}

// podCount returns the number of cached pods (lock-safe).
func (e *LogEnricher) podCount() int {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return len(e.pods)
}

// The tailer consumes the enricher directly through this interface.
var _ logs.LogEnricher = (*LogEnricher)(nil)

// EnrichFromPath extracts pod metadata from a /var/log/pods/ file path.
// Path format: /var/log/pods/<namespace>_<podname>_<uid>/<container>/<N>.log
func (e *LogEnricher) EnrichFromPath(path string) *logs.LogMetadata {
	ns, podName, container := parseLogPath(path)
	if ns == "" || podName == "" {
		return nil
	}

	meta := &logs.LogMetadata{
		Namespace: ns,
		Pod:       podName,
		Container: container,
		Cluster:   e.clusterName,
		ClusterID: e.clusterID,
	}

	e.mu.RLock()
	pi, ok := e.pods[ns+"/"+podName]
	e.mu.RUnlock()
	if ok {
		meta.Service = pi.service
		meta.ServiceNamespace = pi.serviceNamespace
	}
	return meta
}

func (e *LogEnricher) cachePod(pod *corev1.Pod) {
	key := pod.Namespace + "/" + pod.Name

	svc, svcNs := podAttribution(pod)

	e.pods[key] = &podInfo{
		namespace:        pod.Namespace,
		name:             pod.Name,
		service:          svc,
		serviceNamespace: svcNs,
		lastSeen:         time.Now(),
	}

	// Evict stale entries if cache is too large.
	if len(e.pods) > maxPodCacheSize {
		e.evictLocked()
	}
}

// evictLocked enforces maxPodCacheSize. First removes entries older than
// the staleness cutoff; if the cache is still over the limit (e.g. all pods
// are recent because Delete events never arrived), evicts the oldest entries
// by lastSeen until back under cap.
func (e *LogEnricher) evictLocked() {
	cutoff := time.Now().Add(-30 * time.Minute)
	for k, p := range e.pods {
		if p.lastSeen.Before(cutoff) {
			delete(e.pods, k)
		}
	}
	if len(e.pods) <= maxPodCacheSize {
		return
	}

	// Fallback: cache is full of fresh entries. Evict the oldest until
	// we are back under cap. Done in O(n*log n) by collecting (key,
	// lastSeen) pairs and sorting.
	type kv struct {
		key      string
		lastSeen time.Time
	}
	all := make([]kv, 0, len(e.pods))
	for k, p := range e.pods {
		all = append(all, kv{key: k, lastSeen: p.lastSeen})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].lastSeen.Before(all[j].lastSeen) })
	for i := 0; i < len(all) && len(e.pods) > maxPodCacheSize; i++ {
		delete(e.pods, all[i].key)
	}
}

// /var/log/pods/<namespace>_<podname>_<uid>/<container>/<N>.log
var logPathRegex = regexp.MustCompile(`/var/log/pods/([^_]+)_([^_]+)_[^/]+/([^/]+)/\d+\.log`)

func parseLogPath(path string) (namespace, podName, container string) {
	// Try /var/log/pods/ format first
	matches := logPathRegex.FindStringSubmatch(path)
	if len(matches) == 4 {
		return matches[1], matches[2], matches[3]
	}

	// Try /var/log/containers/ format: <podname>_<namespace>_<container>-<containerid>.log
	if strings.Contains(path, "/var/log/containers/") {
		base := path[strings.LastIndex(path, "/")+1:]
		base = strings.TrimSuffix(base, ".log")
		// Format: podname_namespace_containername-containerid
		parts := strings.SplitN(base, "_", 3)
		if len(parts) == 3 {
			podName = parts[0]
			namespace = parts[1]
			// container part: "containername-containerid"
			if idx := strings.LastIndex(parts[2], "-"); idx > 0 {
				container = parts[2][:idx]
			}
			return
		}
	}

	return "", "", ""
}
