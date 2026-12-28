package k8s

import (
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// A resource the ClusterRole does not allow never syncs: the agent keeps
// waiting, since an empty cache would read as an empty cluster, and says which.
func TestInformers_StartNamesWhatItIsWaitingFor(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("list", "cronjobs", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("forbidden")
	})
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	defer log.SetOutput(prev)

	in := NewInformers(cs, "")
	in.syncWarnEvery = 200 * time.Millisecond
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	in.Start(ctx)

	if ctx.Err() == nil {
		t.Fatal("Start returned with a cache that never synced")
	}
	if got := buf.String(); !strings.Contains(got, "[CronJob]") {
		t.Errorf("the log does not name what is missing: %q", got)
	}
}
