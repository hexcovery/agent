// Package health answers Kubernetes' probes.
//
// A pod that is not live is restarted, which loses what it holds in memory: only
// a loop of the agent's own that stopped turning counts, never a server that
// does not answer or a collector waiting on the node.
package health

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"
)

// Loop is a loop the agent cannot work without.
type Loop struct {
	Name string
	// LastTurn is when it last went round, zero while it has not started.
	LastTurn func() time.Time
	// MaxSilence is how long a turn may take at worst.
	MaxSilence time.Duration
}

// Checks is what the probes ask about.
type Checks struct {
	Loops []Loop
	// Ready is closed once the agent does its work; NotReady says what is
	// missing until then.
	Ready    <-chan struct{}
	NotReady string
}

// Serve answers /live and /ready on port, 0 for any free one, until stop.
func (c *Checks) Serve(port int) (addr *net.TCPAddr, stop func(), err error) {
	lis, err := net.ListenTCP("tcp", &net.TCPAddr{Port: port})
	if err != nil {
		return nil, nil, fmt.Errorf("cannot listen for the health probes, set the chart's healthPort to a free port: %w", err)
	}
	srv := &http.Server{Handler: c.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := srv.Serve(lis); !errors.Is(err, http.ErrServerClosed) {
			slog.Error("no longer answering the health probes, Kubernetes will restart the pod", "err", err)
		}
	}()
	return lis.Addr().(*net.TCPAddr), func() { _ = srv.Close() }, nil
}

func (c *Checks) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live", func(w http.ResponseWriter, _ *http.Request) {
		if stuck := c.stuck(time.Now()); len(stuck) > 0 {
			msg := "stuck: " + strings.Join(stuck, ", ")
			slog.Error("not live, Kubernetes restarts the pod if this lasts", "stuck", stuck)
			http.Error(w, msg, http.StatusServiceUnavailable)
		}
	})
	mux.HandleFunc("GET /ready", func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-c.Ready:
		default:
			http.Error(w, c.NotReady, http.StatusServiceUnavailable)
		}
	})
	return mux
}

// stuck names the loops silent for longer than a turn can take.
func (c *Checks) stuck(now time.Time) []string {
	var names []string
	for _, l := range c.Loops {
		if last := l.LastTurn(); !last.IsZero() && now.Sub(last) > l.MaxSilence {
			names = append(names, l.Name)
		}
	}
	return names
}
