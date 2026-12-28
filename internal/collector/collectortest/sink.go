// Package collectortest holds the fakes every collector's tests need.
package collectortest

import (
	"sync"

	"github.com/hexcovery/agent/internal/collector"
)

// Sink records what a collector sends. Collectors that stream (the K8s event
// watcher, the log tailers) write from their own goroutine, so it is
// mutex-guarded even where the test is single-threaded.
type Sink struct {
	mu       sync.Mutex
	messages []collector.Message
}

func (s *Sink) Send(msg *collector.Message) {
	s.mu.Lock()
	s.messages = append(s.messages, *msg)
	s.mu.Unlock()
}

func (s *Sink) Messages() []collector.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]collector.Message(nil), s.messages...)
}

func (s *Sink) Reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = nil
}
