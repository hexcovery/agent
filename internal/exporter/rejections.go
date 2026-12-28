package exporter

import (
	"fmt"
	"log/slog"
	"sync"
	"time"
)

// The rows the server accepted the request with but did not write. A server
// older than these fields answers zero.
type rejectionReport interface {
	GetRejected() uint32
	GetRejectedReason() string
}

const rejectionLogInterval = time.Minute

type rejectionLog struct {
	mu      sync.Mutex
	pending uint64
	last    time.Time
	now     func() time.Time
	warn    func(msg string, args ...any)
}

func newRejectionLog() *rejectionLog {
	return &rejectionLog{now: time.Now, warn: slog.Warn}
}

func (l *rejectionLog) note(kind string, r rejectionReport) {
	if r == nil || r.GetRejected() == 0 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.pending += uint64(r.GetRejected())
	now := l.now()
	if now.Sub(l.last) < rejectionLogInterval {
		return
	}
	reason := r.GetRejectedReason()
	if reason == "" {
		reason = "no reason given"
	}
	l.warn(fmt.Sprintf("the server refused %d rows: %s; check this host's clock", l.pending, reason), "kind", kind)
	l.pending = 0
	l.last = now
}
