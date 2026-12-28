package config

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestJournaldShouldStart pins the gating that keeps a K8s-only agent from
// attempting journald (no journalctl in the container) purely because all_units
// defaults on — the crash-loop root cause.
func TestJournaldShouldStart(t *testing.T) {
	falseVal := false
	tests := []struct {
		name string
		j    JournaldConfig
		want bool
	}{
		{"default: nil all_units, not enabled, no units (K8s)", JournaldConfig{}, false},
		{"explicitly enabled (host default)", JournaldConfig{Enabled: boolPtr(true)}, true},
		{"units listed", JournaldConfig{Units: []JournaldUnit{{}}}, true},
		{"units listed but turned off", JournaldConfig{Enabled: &falseVal, Units: []JournaldUnit{{}}}, false},
		{"all_units false, nothing else", JournaldConfig{AllUnits: &falseVal}, false},
	}
	for _, tt := range tests {
		if got := tt.j.ShouldStart(); got != tt.want {
			t.Errorf("%s: ShouldStart()=%v want %v", tt.name, got, tt.want)
		}
	}
	// all_units still defaults true (used for the unit-filter logic); it just no
	// longer *triggers* the tailer on its own.
	if !(JournaldConfig{}).CollectAllUnits() {
		t.Error("CollectAllUnits should still default true")
	}
}

func writeConfigFile(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatalf("write config: %v", err)
	}
	return path
}

func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	fn()
	return buf.String()
}

// TestLoad_NoPermsWarnWhenKeyFromEnv: in K8s the config is a mounted ConfigMap
// (0644) with NO api_key — the key comes from the HEXCOVERY_API_KEY env — so the
// lax-permissions warning must NOT fire.
func TestLoad_NoPermsWarnWhenKeyFromEnv(t *testing.T) {
	path := writeConfigFile(t, "server:\n  endpoint: ingest.example.com:4317\n  tls: true\nprofile: eks\n", 0o644)
	t.Setenv("HEXCOVERY_API_KEY", "hex_fromenv")
	out := captureLog(t, func() {
		if _, err := Load(path); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	if strings.Contains(out, "world-readable") {
		t.Errorf("must NOT warn about perms when the key is not in the file; log: %q", out)
	}
}

// TestLoad_PermsWarnWhenKeyInFile: a host config with the key inline in a
// world-readable file gets the warning.
func TestLoad_PermsWarnWhenKeyInFile(t *testing.T) {
	path := writeConfigFile(t, "server:\n  endpoint: ingest.example.com:4317\n  api_key: hex_infile\n  tls: true\nprofile: eks\n", 0o644)
	out := captureLog(t, func() {
		if _, err := Load(path); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	if !strings.Contains(out, "world-readable") {
		t.Errorf("must warn when the key is inline in a world-readable file; log: %q", out)
	}
}

// The installer's layout (root:hexcovery-agent 0640) is the recommended one
// and must not trigger the warning.
func TestLoad_NoPermsWarnForGroupReadableFile(t *testing.T) {
	path := writeConfigFile(t, "server:\n  endpoint: ingest.example.com:4317\n  api_key: hex_infile\n  tls: true\nprofile: eks\n", 0o640)
	out := captureLog(t, func() {
		if _, err := Load(path); err != nil {
			t.Fatalf("Load: %v", err)
		}
	})
	if strings.Contains(out, "world-readable") {
		t.Errorf("0640 is the recommended layout and must not warn; log: %q", out)
	}
}
