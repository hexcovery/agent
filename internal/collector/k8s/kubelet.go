package k8s

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"
	"k8s.io/client-go/rest"
	statsapi "k8s.io/kubelet/pkg/apis/stats/v1alpha1"
)

const (
	kubeletTimeout = 10 * time.Second
	// A summary is ~5 KB per pod; cadvisor ~90 KB per pod before filtering, so a
	// full 110-pod node sends ~10 MB. The caps are what no real node reaches.
	summaryMaxBytes  = 16 << 20
	cadvisorMaxBytes = 64 << 20
)

// cadvisorFamilies are the only /metrics/cadvisor series the agent reads; every
// other line is dropped while streaming, before parsing.
var cadvisorFamilies = map[string]bool{
	"container_cpu_cfs_throttled_periods_total": true,
	"container_cpu_cfs_throttled_seconds_total": true,
	"container_memory_cache":                    true,
}

// KubeletClient reads the local node's kubelet over its authenticated port, with
// the agent's ServiceAccount token (RBAC nodes/stats + nodes/metrics). It talks
// to the kubelet directly, never through the API server's nodes/proxy.
type KubeletClient struct {
	base             string
	http             *http.Client
	verifyTLS        bool
	summaryMaxBytes  int64
	cadvisorMaxBytes int64
}

// NewKubeletClient builds a client for the kubelet at host:port from the agent's
// in-cluster config, which carries the token file (re-read on rotation) and the
// cluster CA.
func NewKubeletClient(base *rest.Config, host, port string, verifyTLS bool) (*KubeletClient, error) {
	cfg := rest.CopyConfig(base)
	cfg.Host = "https://" + net.JoinHostPort(host, port)
	cfg.Timeout = kubeletTimeout
	if !verifyTLS {
		// client-go refuses Insecure together with a CA.
		cfg.TLSClientConfig = rest.TLSClientConfig{Insecure: true}
	}
	hc, err := rest.HTTPClientFor(cfg)
	if err != nil {
		return nil, fmt.Errorf("build kubelet client: %w", err)
	}
	// The transport adds the token to every request, a redirected one too.
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &KubeletClient{
		base:             cfg.Host,
		http:             hc,
		verifyTLS:        verifyTLS,
		summaryMaxBytes:  summaryMaxBytes,
		cadvisorMaxBytes: cadvisorMaxBytes,
	}, nil
}

// Summary reads /stats/summary: node, pod and container usage, filesystems
// included.
func (k *KubeletClient) Summary(ctx context.Context) (*statsapi.Summary, error) {
	const path = "/stats/summary"
	body, err := k.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	data, err := readCapped(body, k.summaryMaxBytes, path)
	if err != nil {
		return nil, err
	}
	var s statsapi.Summary
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("kubelet %s: decode: %w", path, err)
	}
	return &s, nil
}

// cadvisorContainer is what the agent takes from /metrics/cadvisor for one
// container: the counters /stats/summary does not carry, nil where it has no
// such series (a container without a CPU limit is never throttled).
type cadvisorContainer struct {
	throttledPeriods *uint64
	throttledTimeNs  *uint64
	cacheBytes       *uint64
}

// containerKey indexes per-container stats as "namespace/pod/container".
func containerKey(namespace, pod, container string) string {
	return namespace + "/" + pod + "/" + container
}

// Cadvisor reads /metrics/cadvisor, keeping the container-level throttling and
// page-cache series, keyed by containerKey.
func (k *KubeletClient) Cadvisor(ctx context.Context) (map[string]cadvisorContainer, error) {
	const path = "/metrics/cadvisor"
	body, err := k.get(ctx, path)
	if err != nil {
		return nil, err
	}
	defer body.Close()
	filtered, err := filterFamilies(body, k.cadvisorMaxBytes, path)
	if err != nil {
		return nil, err
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(filtered)
	if err != nil {
		return nil, fmt.Errorf("kubelet %s: parse: %w", path, err)
	}
	return cadvisorByContainer(families), nil
}

func cadvisorByContainer(families map[string]*dto.MetricFamily) map[string]cadvisorContainer {
	out := map[string]cadvisorContainer{}
	set := func(name string, apply func(*cadvisorContainer, float64)) {
		f := families[name]
		if f == nil {
			return
		}
		for _, m := range f.GetMetric() {
			ns, pod, container := labelValue(m, "namespace"), labelValue(m, "pod"), labelValue(m, "container")
			// "" is the pod-level cgroup and, on containerd, the sandbox;
			// "POD" is the sandbox on dockershim-era runtimes.
			if container == "" || container == "POD" || pod == "" {
				continue
			}
			key := containerKey(ns, pod, container)
			c := out[key]
			apply(&c, sampleValue(m))
			out[key] = c
		}
	}
	set("container_cpu_cfs_throttled_periods_total", func(c *cadvisorContainer, v float64) { c.throttledPeriods = new(toUint(v)) })
	set("container_cpu_cfs_throttled_seconds_total", func(c *cadvisorContainer, v float64) { c.throttledTimeNs = new(toUint(v * 1e9)) })
	set("container_memory_cache", func(c *cadvisorContainer, v float64) { c.cacheBytes = new(toUint(v)) })
	return out
}

func labelValue(m *dto.Metric, name string) string {
	for _, l := range m.GetLabel() {
		if l.GetName() == name {
			return l.GetValue()
		}
	}
	return ""
}

func sampleValue(m *dto.Metric) float64 {
	switch {
	case m.GetCounter() != nil:
		return m.GetCounter().GetValue()
	case m.GetGauge() != nil:
		return m.GetGauge().GetValue()
	default:
		return m.GetUntyped().GetValue()
	}
}

func toUint(v float64) uint64 {
	if v <= 0 || math.IsNaN(v) {
		return 0
	}
	if v >= math.MaxUint64 {
		return math.MaxUint64
	}
	return uint64(math.Round(v))
}

// filterFamilies streams a Prometheus text exposition and keeps only the
// cadvisorFamilies lines (samples and their HELP/TYPE), so a 10 MB response is
// never held or parsed whole.
func filterFamilies(r io.Reader, maxBytes int64, path string) (io.Reader, error) {
	limited := &io.LimitedReader{R: r, N: maxBytes + 1}
	sc := bufio.NewScanner(limited)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	var out bytes.Buffer
	for sc.Scan() {
		line := sc.Bytes()
		if keepExpositionLine(line) {
			out.Write(line)
			out.WriteByte('\n')
		}
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("kubelet %s: read: %w", path, err)
	}
	if limited.N <= 0 {
		return nil, tooLargeError(path, maxBytes)
	}
	return &out, nil
}

func keepExpositionLine(line []byte) bool {
	s := string(line)
	if comment, ok := strings.CutPrefix(s, "# "); ok {
		fields := strings.Fields(comment)
		return len(fields) >= 2 && (fields[0] == "HELP" || fields[0] == "TYPE") && cadvisorFamilies[fields[1]]
	}
	name, _, _ := strings.Cut(s, "{")
	name, _, _ = strings.Cut(name, " ")
	return cadvisorFamilies[name]
}

// get issues an authenticated GET and turns every failure into a message that
// says what to do about it.
func (k *KubeletClient) get(ctx context.Context, path string) (io.ReadCloser, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, k.base+path, http.NoBody)
	if err != nil {
		return nil, fmt.Errorf("kubelet %s: %w", path, err)
	}
	resp, err := k.http.Do(req)
	if err != nil {
		return nil, k.transportError(path, err)
	}
	if resp.StatusCode == http.StatusOK {
		return resp.Body, nil
	}
	defer resp.Body.Close()
	snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
	body := strings.TrimSpace(string(snippet))
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, fmt.Errorf("kubelet did not accept the agent's ServiceAccount token on %s (401 %s): "+
			"the kubelet must authenticate tokens through the API server (--authentication-token-webhook)", path, body)
	case http.StatusForbidden:
		return nil, fmt.Errorf("kubelet refused %s (403 %s): the agent's ServiceAccount needs get on nodes/stats and nodes/metrics; "+
			"upgrade the Helm chart, which grants them", path, body)
	}
	return nil, fmt.Errorf("kubelet %s answered %d: %s", path, resp.StatusCode, body)
}

func (k *KubeletClient) transportError(path string, err error) error {
	var certErr *tls.CertificateVerificationError
	if k.verifyTLS && errors.As(err, &certErr) {
		return fmt.Errorf("kubelet %s: its certificate could not be verified against the cluster CA (%v); "+
			"if this cluster's kubelets serve self-signed certificates, set collectors.kubernetes.kubelet.tls_verify: false "+
			"(Helm: kubelet.tlsVerify=false)", path, certErr.Err)
	}
	return fmt.Errorf("kubelet %s: %w", path, err)
}

func readCapped(r io.Reader, maxBytes int64, path string) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, maxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("kubelet %s: read: %w", path, err)
	}
	if int64(len(data)) > maxBytes {
		return nil, tooLargeError(path, maxBytes)
	}
	return data, nil
}

func tooLargeError(path string, maxBytes int64) error {
	return fmt.Errorf("kubelet %s: response larger than the %d-byte limit, skipped this collection", path, maxBytes)
}
