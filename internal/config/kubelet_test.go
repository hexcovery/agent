package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	content := "server:\n  endpoint: \"localhost:9090\"\n  api_key: \"k\"\n" + body
	if err := os.WriteFile(cfgPath, []byte(content), 0o600); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return cfgPath
}

func TestKubeletConfig_Defaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, ""))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	k := cfg.Collectors.Kubernetes.Kubelet
	if !k.VerifyTLS() {
		t.Error("tls_verify must default to true")
	}
	if k.PortOrDefault() != DefaultKubeletPort {
		t.Errorf("port = %d, want %d", k.PortOrDefault(), DefaultKubeletPort)
	}
}

func TestKubeletConfig_Explicit(t *testing.T) {
	cfg, err := Load(writeConfig(t, "collectors:\n  kubernetes:\n    kubelet:\n      tls_verify: false\n      port: 10255\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	k := cfg.Collectors.Kubernetes.Kubelet
	if k.VerifyTLS() {
		t.Error("tls_verify: false was not honored")
	}
	if k.PortOrDefault() != 10255 {
		t.Errorf("port = %d, want 10255", k.PortOrDefault())
	}
}

func TestKubeletConfig_RejectsPortOutOfRange(t *testing.T) {
	_, err := Load(writeConfig(t, "collectors:\n  kubernetes:\n    kubelet:\n      port: 70000\n"))
	if err == nil || !strings.Contains(err.Error(), "collectors.kubernetes.kubelet.port") {
		t.Fatalf("Load = %v, want an error naming collectors.kubernetes.kubelet.port", err)
	}
}

func TestHostRoot_FromFileAndEnv(t *testing.T) {
	cfg, err := Load(writeConfig(t, "host_root: /host\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HostRoot != "/host" {
		t.Errorf("host_root = %q, want /host", cfg.HostRoot)
	}

	t.Setenv("HEXCOVERY_HOST_ROOT", "/rootfs")
	cfg, err = Load(writeConfig(t, ""))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.HostRoot != "/rootfs" {
		t.Errorf("HEXCOVERY_HOST_ROOT not applied: host_root = %q", cfg.HostRoot)
	}
}

// A K8s profile with host metrics turns the host collector on inside a
// container: the host-install log defaults (system /var/log files, journald)
// must not follow, since neither is there.
func TestHostRoot_NoHostLogDefaults(t *testing.T) {
	cfg, err := Load(writeConfig(t, "profile: eks\nhost_root: /host\ncollectors:\n  host:\n    enabled: true\n"))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(cfg.Logs.Paths) != 0 {
		t.Errorf("log paths = %v, want none under a host root", cfg.Logs.Paths)
	}
	if cfg.Logs.Journald.ShouldStart() {
		t.Error("journald would start under a host root")
	}
}

func TestHostRoot_FilesystemSaysItHasNoEffect(t *testing.T) {
	path := writeConfig(t, "host_root: /host\ncollectors:\n  filesystem:\n    enabled: true\n")
	out := captureLog(t, func() {
		if _, err := Load(path); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	if !strings.Contains(out, "collectors.filesystem has no effect") {
		t.Errorf("an ignored collector is not reported: %q", out)
	}
}

func TestHostRoot_MustBeAbsolute(t *testing.T) {
	_, err := Load(writeConfig(t, "host_root: host\n"))
	if err == nil || !strings.Contains(err.Error(), "host_root") {
		t.Fatalf("Load = %v, want an error naming host_root", err)
	}
}
