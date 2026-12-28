package health

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func get(t *testing.T, c *Checks, path string) (int, string) {
	t.Helper()
	rec := httptest.NewRecorder()
	c.handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	return rec.Code, rec.Body.String()
}

func TestLive(t *testing.T) {
	ago := func(d time.Duration) func() time.Time {
		return func() time.Time { return time.Now().Add(-d) }
	}
	never := func() time.Time { return time.Time{} }
	for _, c := range []struct {
		name  string
		loops []Loop
		want  int
	}{
		{"every loop turning", []Loop{{"export", ago(time.Second), time.Minute}, {"collect", ago(2 * time.Second), time.Minute}}, http.StatusOK},
		{
			"one loop stuck",
			[]Loop{{"export", ago(time.Hour), time.Minute}, {"collect", ago(time.Second), time.Minute}},
			http.StatusServiceUnavailable,
		},
		// A replica waiting to be elected collects nothing, and is healthy.
		{"a loop not started", []Loop{{"collect", never, time.Minute}}, http.StatusOK},
	} {
		code, body := get(t, &Checks{Loops: c.loops}, "/live")
		if code != c.want {
			t.Errorf("%s: /live = %d %q, want %d", c.name, code, body, c.want)
		}
		if c.want != http.StatusOK && (!strings.Contains(body, "export") || strings.Contains(body, "collect")) {
			t.Errorf("%s: /live says %q, want it to name the stuck loop only", c.name, body)
		}
	}
}

func TestReady(t *testing.T) {
	ready := make(chan struct{})
	c := &Checks{Ready: ready, NotReady: "no export accepted yet"}

	if code, body := get(t, c, "/ready"); code != http.StatusServiceUnavailable || !strings.Contains(body, "no export accepted yet") {
		t.Errorf("/ready before = %d %q, want 503 saying what is missing", code, body)
	}
	if code, _ := get(t, c, "/live"); code != http.StatusOK {
		t.Errorf("/live = %d while not ready, want 200: a restart would not help", code)
	}
	close(ready)
	if code, body := get(t, c, "/ready"); code != http.StatusOK {
		t.Errorf("/ready after = %d %q, want 200", code, body)
	}
}

func TestServe(t *testing.T) {
	ready := make(chan struct{})
	close(ready)
	addr, stop, err := (&Checks{Ready: ready}).Serve(0)
	if err != nil {
		t.Fatalf("Serve: %v", err)
	}
	url := fmt.Sprintf("http://127.0.0.1:%d/ready", addr.Port)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("/ready = %d, want 200", resp.StatusCode)
	}

	if _, _, err := (&Checks{Ready: ready}).Serve(addr.Port); err == nil || !strings.Contains(err.Error(), "healthPort") {
		t.Errorf("Serve on a taken port = %v, want an error naming the chart value to change", err)
	}
	stop()
	if resp, err := http.Get(url); err == nil {
		_ = resp.Body.Close()
		t.Error("still answering after stop")
	}
}
