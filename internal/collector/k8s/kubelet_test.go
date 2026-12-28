package k8s

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"k8s.io/client-go/rest"
)

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatalf("read fixture %s: %v", name, err)
	}
	return b
}

// kubeletServer serves the testdata kubelet responses and records the
// Authorization header of the last request.
func kubeletServer(t *testing.T) (*httptest.Server, *string) {
	t.Helper()
	var auth string
	summary := readFixture(t, "kubelet-summary.json")
	cadvisor := readFixture(t, "kubelet-cadvisor.txt")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/stats/summary":
			_, _ = w.Write(summary)
		case "/metrics/cadvisor":
			_, _ = w.Write(cadvisor)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &auth
}

func kubeletFor(t *testing.T, srv *httptest.Server, verifyTLS bool) *KubeletClient {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	k, err := NewKubeletClient(&rest.Config{BearerToken: "sa-token"}, host, port, verifyTLS)
	if err != nil {
		t.Fatalf("NewKubeletClient: %v", err)
	}
	return k
}

func TestKubeletSummary_ParsesTheNodeAndPods(t *testing.T) {
	srv, auth := kubeletServer(t)
	k := kubeletFor(t, srv, false)

	s, err := k.Summary(context.Background())
	if err != nil {
		t.Fatalf("Summary: %v", err)
	}
	if *auth != "Bearer sa-token" {
		t.Errorf("Authorization = %q, want the service-account token", *auth)
	}
	if got := *s.Node.Fs.UsedBytes; got != 13542998016 {
		t.Errorf("node fs used = %d", got)
	}
	if got := *s.Node.Runtime.ImageFs.UsedBytes; got != 7768018944 {
		t.Errorf("imagefs used = %d", got)
	}
	if len(s.Pods) != 3 {
		t.Fatalf("pods = %d, want 3", len(s.Pods))
	}
}

func TestKubeletCadvisor_KeepsContainerSeriesOnly(t *testing.T) {
	srv, _ := kubeletServer(t)
	k := kubeletFor(t, srv, false)

	stats, err := k.Cadvisor(context.Background())
	if err != nil {
		t.Fatalf("Cadvisor: %v", err)
	}
	worker := stats[containerKey("shop", "worker-6d54548c55-64jwd", "worker")]
	if num(worker.throttledPeriods) != 83 {
		t.Errorf("throttled periods = %v, want 83", num(worker.throttledPeriods))
	}
	if num(worker.throttledTimeNs) != 4794566000 {
		t.Errorf("throttled time = %v ns, want 4794566000", num(worker.throttledTimeNs))
	}
	web := stats[containerKey("shop", "web-76cc5d4c56-4frqv", "web")]
	if num(web.cacheBytes) != 5857280 {
		t.Errorf("web cache = %v, want 5857280", num(web.cacheBytes))
	}
	// Pod-level cgroups (container="") and the pause container (container="POD"
	// on older runtimes, "" with an image on newer) never become containers.
	for key := range stats {
		if strings.HasSuffix(key, "/") || strings.HasSuffix(key, "/POD") {
			t.Errorf("pod-level series kept as a container: %q", key)
		}
	}
}

func TestKubeletClient_VerifiesTheCertificateByDefault(t *testing.T) {
	srv, _ := kubeletServer(t)
	k := kubeletFor(t, srv, true) // httptest's certificate is not signed by any CA we trust

	_, err := k.Summary(context.Background())
	if err == nil {
		t.Fatal("an unverifiable kubelet certificate was accepted")
	}
	if !strings.Contains(err.Error(), "kubelet.tlsVerify=false") {
		t.Errorf("error does not tell the operator how to proceed: %v", err)
	}
}

func TestKubeletClient_ForbiddenNamesTheMissingPermission(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Forbidden (user=system:serviceaccount:x:y, verb=get, resource=nodes, subresource=stats)", http.StatusForbidden)
	}))
	t.Cleanup(srv.Close)
	k := kubeletFor(t, srv, false)

	_, err := k.Summary(context.Background())
	if err == nil || !strings.Contains(err.Error(), "nodes/stats") {
		t.Fatalf("err = %v, want one naming the nodes/stats permission", err)
	}
}

// The token rides on every request the transport sends, redirected ones
// included, so a redirect must never be followed: the kubelet does not issue
// them, and following one would hand the token to another host.
func TestKubeletClient_DoesNotFollowRedirects(t *testing.T) {
	var leaked string
	other := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		leaked = r.Header.Get("Authorization")
	}))
	t.Cleanup(other.Close)
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/stats/summary", http.StatusFound)
	}))
	t.Cleanup(srv.Close)
	k := kubeletFor(t, srv, false)

	if _, err := k.Summary(context.Background()); err == nil || !strings.Contains(err.Error(), "302") {
		t.Fatalf("err = %v, want the redirect reported, not followed", err)
	}
	if leaked != "" {
		t.Errorf("the token reached the redirect target: %q", leaked)
	}
}

// A 401 is the token, not a permission: the kubelet did not authenticate it.
func TestKubeletClient_UnauthorizedNamesTheToken(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)
	k := kubeletFor(t, srv, false)

	_, err := k.Summary(context.Background())
	if err == nil || !strings.Contains(err.Error(), "token") || strings.Contains(err.Error(), "upgrade the Helm chart") {
		t.Fatalf("err = %v, want one about the token not being accepted", err)
	}
}

func TestKubeletClient_RejectsAnOversizedResponse(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat(" ", 2048)))
	}))
	t.Cleanup(srv.Close)
	k := kubeletFor(t, srv, false)
	k.summaryMaxBytes = 1024

	if _, err := k.Summary(context.Background()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("summary err = %v, want the size cap to stop the read", err)
	}
	k.cadvisorMaxBytes = 1024
	if _, err := k.Cadvisor(context.Background()); err == nil || !strings.Contains(err.Error(), "larger than") {
		t.Fatalf("cadvisor err = %v, want the size cap to stop the read", err)
	}
}

func TestKubeletClient_TimesOut(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	k := kubeletFor(t, srv, false)
	k.http.Timeout = 50 * time.Millisecond

	start := time.Now()
	if _, err := k.Summary(context.Background()); err == nil {
		t.Fatal("a kubelet that never answers did not time out")
	}
	if time.Since(start) > 5*time.Second {
		t.Error("the timeout did not bound the call")
	}
}
