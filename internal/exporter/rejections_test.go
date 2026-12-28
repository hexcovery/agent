package exporter

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector"
)

func capturedRejectionLog(now *time.Time) (*rejectionLog, *[]string) {
	var lines []string
	l := newRejectionLog()
	l.now = func() time.Time { return *now }
	l.warn = func(msg string, args ...any) { lines = append(lines, msg+" "+fmt.Sprint(args...)) }
	return l, &lines
}

func refused(n uint32) *ingestpb.ExportHostsResponse {
	return &ingestpb.ExportHostsResponse{Received: 1, Rejected: n,
		RejectedReason: "timestamp outside the accepted window (48 h back, 10 min ahead)"}
}

func TestRejectionLog_WarnsOnceAMinuteWithTheRowsSinceTheLastWarning(t *testing.T) {
	now := time.Now()
	l, lines := capturedRejectionLog(&now)

	l.note("hosts", refused(2))
	now = now.Add(20 * time.Second)
	l.note("hosts", refused(3))
	l.note("hosts", refused(0))
	now = now.Add(41 * time.Second)
	l.note("hosts", refused(4))

	if len(*lines) != 2 {
		t.Fatalf("want 2 warnings in a minute and a bit, got %q", *lines)
	}
	want := "the server refused 2 rows: timestamp outside the accepted window (48 h back, 10 min ahead); check this host's clock"
	if !strings.Contains((*lines)[0], want) {
		t.Errorf("first warning = %q", (*lines)[0])
	}
	if !strings.Contains((*lines)[1], "refused 7 rows") {
		t.Errorf("the second warning carries the rows refused since the first, got %q", (*lines)[1])
	}
}

func TestRejectionLog_AnOlderServerSaysNothing(t *testing.T) {
	now := time.Now()
	l, lines := capturedRejectionLog(&now)
	l.note("hosts", &ingestpb.ExportHostsResponse{Received: 5})
	l.note("hosts", (*ingestpb.ExportHostsResponse)(nil))
	if len(*lines) != 0 {
		t.Errorf("no refusal, no warning: got %q", *lines)
	}
}

func TestTypedBatch_ReportsTheServersRefusals(t *testing.T) {
	now := time.Now()
	l, lines := capturedRejectionLog(&now)
	b := newBatch("hosts",
		func(m *collector.Message) []*ingestpb.HostMetric { return m.Hosts },
		func(ctx context.Context, _ ingestpb.IngestServiceClient, items []*ingestpb.HostMetric) (rejectionReport, error) {
			return refused(uint32(len(items))), nil
		})
	b.refused = l
	b.appendFrom(&collector.Message{Hosts: []*ingestpb.HostMetric{{}, {}}})

	if _, err := b.takeSnapshot().flush(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "refused 2 rows") || !strings.Contains((*lines)[0], "hosts") {
		t.Errorf("want one warning naming the RPC and the rows, got %q", *lines)
	}
}
