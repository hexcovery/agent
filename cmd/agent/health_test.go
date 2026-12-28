package main

import (
	"testing"
	"time"
)

func TestHealthPort(t *testing.T) {
	for _, c := range []struct {
		value   string
		want    int
		wantErr bool
	}{
		{"", 0, false}, // a plain host: nothing asks, nothing listens
		{"5317", 5317, false},
		{"0", 0, true},
		{"70000", 0, true},
		{"http", 0, true},
	} {
		t.Setenv("HEALTH_PORT", c.value)
		got, err := healthPort()
		if got != c.want || (err != nil) != c.wantErr {
			t.Errorf("HEALTH_PORT=%q: %d, %v; want %d, error %v", c.value, got, err, c.want, c.wantErr)
		}
	}
}

func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// A pod with no periodic collector may have nothing to send for hours: waiting
// for its first export would hold up a rollout.
func TestNodeReadyWaitsForAnExportOnlyIfOneIsDue(t *testing.T) {
	accepted := make(chan struct{})
	if isClosed(nodeReady(3, accepted)) {
		t.Error("ready before the server accepted anything")
	}
	if !isClosed(nodeReady(0, accepted)) {
		t.Error("not ready though nothing is due")
	}
	close(accepted)
	if !isClosed(nodeReady(3, accepted)) {
		t.Error("not ready after the first accepted export")
	}
}

// Every collection is bounded by the interval, so a silence longer than two of
// them is not a slow one.
func TestClusterSilenceFollowsTheInterval(t *testing.T) {
	if got := clusterMaxSilence(15 * time.Second); got < 2*time.Minute {
		t.Errorf("max silence = %v, want at least 2m", got)
	}
	if got := clusterMaxSilence(10 * time.Minute); got <= 20*time.Minute {
		t.Errorf("max silence with a 10m interval = %v, want more than two intervals", got)
	}
}
