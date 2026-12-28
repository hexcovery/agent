package identity

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
)

func TestHostIDPersistedFileWins(t *testing.T) {
	dir := t.TempDir()
	want := uuid.New()
	if err := os.WriteFile(filepath.Join(dir, hostIDFile), []byte(want.String()+"\n"), 0o600); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	if got := HostID(dir); got != want {
		t.Errorf("HostID: want %s, got %s", want, got)
	}
}

func TestHostIDPersistsBetweenCalls(t *testing.T) {
	dir := t.TempDir()
	first := HostID(dir)
	second := HostID(dir)
	if first != second {
		t.Errorf("second call returned %s, want %s (must be stable across restarts)", second, first)
	}
	// And the file should exist after the first call.
	raw, err := os.ReadFile(filepath.Join(dir, hostIDFile))
	if err != nil {
		t.Fatalf("file not persisted: %v", err)
	}
	persisted, err := uuid.Parse(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("persisted file not a valid UUID: %v", err)
	}
	if persisted != first {
		t.Errorf("persisted UUID %s differs from returned %s", persisted, first)
	}
}

func TestHostIDMalformedFileFallsThrough(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, hostIDFile), []byte("not-a-uuid\n"), 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
	id := HostID(dir)
	if id == uuid.Nil {
		t.Fatal("HostID returned Nil UUID")
	}
	// File is overwritten with a valid UUID on fall-through.
	raw, _ := os.ReadFile(filepath.Join(dir, hostIDFile))
	if _, err := uuid.Parse(strings.TrimSpace(string(raw))); err != nil {
		t.Errorf("file not overwritten with valid UUID after fall-through: %q", raw)
	}
}

func TestDerivedFromMachineIDIsStable(t *testing.T) {
	dir := t.TempDir()
	// 32-char hex string, standard machine-id format.
	midFile := filepath.Join(dir, "machine-id")
	if err := os.WriteFile(midFile, []byte("e0d0c9c8a3f74a5a96b1e0d59c0f1b2a\n"), 0o644); err != nil {
		t.Fatalf("seed: %v", err)
	}
	a, okA := derivedFromMachineID(midFile)
	b, okB := derivedFromMachineID(midFile)
	if !okA || !okB {
		t.Fatalf("derivation failed: a=%v b=%v", okA, okB)
	}
	if a != b {
		t.Errorf("derivation not deterministic: %s != %s", a, b)
	}
	if a == uuid.Nil {
		t.Error("derivation returned Nil UUID")
	}
}

func TestDerivedFromMachineIDRejectsMalformed(t *testing.T) {
	dir := t.TempDir()
	cases := []string{
		"",
		"too-short",
		"way-too-long-and-not-even-hex-formatted-properly",
	}
	for i, content := range cases {
		path := filepath.Join(dir, "mid")
		_ = os.WriteFile(path, []byte(content), 0o644)
		if _, ok := derivedFromMachineID(path); ok {
			t.Errorf("case %d: derived from malformed %q", i, content)
		}
	}
}

func TestClusterIDFromKubeSystem(t *testing.T) {
	wantUID := "c0d49c2e-1a3b-4f5d-8a7c-9b8e6f5d4c3b"
	client := fake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system",
			UID:  types.UID(wantUID),
		},
	})
	got, err := ClusterID(context.Background(), client)
	if err != nil {
		t.Fatalf("ClusterID: %v", err)
	}
	if got.String() != wantUID {
		t.Errorf("ClusterID: want %s, got %s", wantUID, got)
	}
}

func TestClusterIDMissingKubeSystem(t *testing.T) {
	client := fake.NewSimpleClientset() // no namespaces at all
	_, err := ClusterID(context.Background(), client)
	if err == nil {
		t.Fatal("ClusterID: want error when kube-system is absent, got nil")
	}
}

func TestClusterIDMalformedUID(t *testing.T) {
	client := fake.NewSimpleClientset(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: "kube-system",
			UID:  types.UID("not-a-uuid"),
		},
	})
	_, err := ClusterID(context.Background(), client)
	if err == nil {
		t.Fatal("ClusterID: want parse error on malformed UID, got nil")
	}
}

// TestNodeID: the K8s per-node host identity is deterministic + stable (no random
// UUID churn), and distinct per node name and per cluster.
func TestNodeID(t *testing.T) {
	clusterA := uuid.MustParse("c0d49c2e-1a3b-4f5d-8a7c-9b8e6f5d4c3b")
	clusterB := uuid.MustParse("5b1f6c7a-2d4e-4a6b-9c8d-0e1f2a3b4c5d")
	a := NodeID(clusterA, "worker-1")
	if a != NodeID(clusterA, "worker-1") {
		t.Error("NodeID must be deterministic for the same node of the same cluster")
	}
	if a == NodeID(clusterA, "worker-2") {
		t.Error("different node names must yield different ids")
	}
	if a == NodeID(clusterB, "worker-1") {
		t.Error("nodes with the same name in two clusters must yield different ids")
	}
	if a == uuid.Nil {
		t.Error("NodeID must not be the nil UUID")
	}
}
