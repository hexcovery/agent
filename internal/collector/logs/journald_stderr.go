package logs

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"

	"github.com/hexcovery/agent/internal/collector/procout"
)

// lastLines reports what journalctl says about itself.
//
// journalctl explains a degraded run on stderr and keeps going — the classic
// one being the note that the process cannot see other users' messages, which
// is why a tailer reports itself registered and produces nothing. Each line is
// logged as it arrives, and the last one is kept so the restart warning can
// say why the stream ended.
type lastLines struct {
	mu   sync.Mutex
	buf  strings.Builder
	last string
}

func (l *lastLines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()

	rest := p
	for {
		chunk, after, complete := bytes.Cut(rest, []byte{'\n'})
		// A partial line is held until its newline; bounded so a chatty or
		// hostile binary cannot grow this without limit.
		if room := procout.Limit - l.buf.Len(); room > 0 {
			l.buf.Write(chunk[:min(len(chunk), room)])
		}
		if !complete {
			return len(p), nil
		}
		rest = after
		l.report(procout.Clean(l.buf.String()))
		l.buf.Reset()
	}
}

func (l *lastLines) report(line string) {
	if line == "" {
		return
	}
	l.last = line
	// An attribute, not part of the message: slog quotes attribute values,
	// so a newline journalctl emits cannot forge a second log line.
	slog.Warn("journald: journalctl reported a problem", "reason", line)
}

func (l *lastLines) Last() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.last
}

// lastStderr is what the current journalctl last complained about, if anything.
func (j *JournaldTailer) lastStderr() string {
	j.mu.Lock()
	s := j.stderr
	j.mu.Unlock()
	if s == nil {
		return ""
	}
	return s.Last()
}
