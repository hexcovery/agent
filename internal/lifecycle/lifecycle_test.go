package lifecycle

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	ingestpb "github.com/hexcovery/api/ingest/v1"
)

// What `systemctl list-jobs --no-legend` prints while a reboot stops the agent.
const rebootJobs = `33674 systemd-reboot.service start waiting
33673 reboot.target          start waiting
33675 shutdown.target        start waiting
`

func jobs(out string, err error) jobsFunc {
	return func(context.Context) ([]byte, error) { return []byte(out), err }
}

func TestDetect(t *testing.T) {
	cases := []struct {
		name   string
		out    string
		err    error
		want   string
		wantOK bool
	}{
		{"reboot", rebootJobs, nil, "reboot", true},
		{"kexec is a reboot", "12 kexec.target start waiting\n", nil, "reboot", true},
		{"soft reboot is a reboot", "12 soft-reboot.target start waiting\n", nil, "reboot", true},
		{"poweroff", "40 poweroff.target start waiting\n41 shutdown.target start waiting\n", nil, "poweroff", true},
		{"halt is a poweroff", "40 halt.target start waiting\n", nil, "poweroff", true},
		{"plain stop of the agent", "", nil, "", false},
		{"other jobs only", "7 apt-daily.service start running\n", nil, "", false},
		{"no systemd", "", errors.New("exec: \"systemctl\": executable file not found in $PATH"), "", false},
		{"shutdown.target alone says nothing", "41 shutdown.target start waiting\n", nil, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, ok := detect(context.Background(), jobs(c.out, c.err))
			if got != c.want || ok != c.wantOK {
				t.Errorf("detect = (%q, %v), want (%q, %v)", got, ok, c.want, c.wantOK)
			}
		})
	}
}

func TestReport_SendsTheQueuedShutdown(t *testing.T) {
	hostID := uuid.New()
	var sent *ingestpb.LifecycleEvent
	send := func(_ context.Context, ev *ingestpb.LifecycleEvent) error { sent = ev; return nil }
	at := time.Unix(1_700_000_000, 0)

	event, err := report(context.Background(), jobs(rebootJobs, nil), send, hostID, "db1", at)

	if err != nil || event != "reboot" {
		t.Fatalf("report = (%q, %v), want (reboot, nil)", event, err)
	}
	if sent == nil || sent.Event != "reboot" || sent.Host != "db1" ||
		uuid.UUID(sent.HostId) != hostID || sent.TimestampUnixNano != at.UnixNano() {
		t.Errorf("sent %+v", sent)
	}
}

func TestReport_NothingOnAPlainStop(t *testing.T) {
	called := false
	send := func(context.Context, *ingestpb.LifecycleEvent) error { called = true; return nil }

	event, err := report(context.Background(), jobs("", nil), send, uuid.New(), "db1", time.Now())

	if event != "" || err != nil || called {
		t.Errorf("report = (%q, %v), sent=%v; a plain stop sends nothing", event, err, called)
	}
}

func TestReport_ReturnsTheSendFailure(t *testing.T) {
	boom := errors.New("unavailable")
	send := func(context.Context, *ingestpb.LifecycleEvent) error { return boom }

	event, err := report(context.Background(), jobs("40 poweroff.target start waiting\n", nil), send, uuid.New(), "db1", time.Now())

	if event != "poweroff" || !errors.Is(err, boom) {
		t.Errorf("report = (%q, %v), want (poweroff, %v)", event, err, boom)
	}
}
