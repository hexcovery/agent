package config

import (
	"os"
	"regexp"
	"strings"
	"testing"
	"time"
)

// TestConfigExampleSmartAnchor guards the coupling between config.example.yaml
// (shipped as config.yaml.default, copied to config.yaml on first install) and
// deploy/install.sh, which turns SMART on with
//
//	sed '/^  smart:/,/enabled:/ s|enabled: false|enabled: true|'
//
// That needs exactly one `  smart:` block whose first `enabled:` line reads
// `enabled: false`. A reflow that moves or re-spells it would leave SMART off on
// a host whose operator asked for it, with the device capabilities granted.
func TestConfigExampleSmartAnchor(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}
	lines := strings.Split(string(data), "\n")
	blocks := 0
	for i, line := range lines {
		if line != "  smart:" {
			continue
		}
		blocks++
		for _, next := range lines[i+1:] {
			if strings.Contains(next, "enabled:") {
				if !strings.Contains(next, "enabled: false") {
					t.Errorf("the first enabled: line of the smart block is %q, install.sh expects enabled: false", next)
				}
				break
			}
		}
	}
	if blocks != 1 {
		t.Errorf(`config.example.yaml must have exactly one "  smart:" block (install.sh sed anchor), got %d`, blocks)
	}
}

// The file's own premise is that a commented value IS the built-in default, so
// a reader uncomments one believing nothing changes.
//
// This checks the numbers that ARE shown, and deliberately does not require the
// rest: which cadences the reference config advertises is a product decision —
// lowering one is a last resort, not a knob to lead with — so completeness here
// is not the test's business. Drift is: a shown value that no longer matches the
// binary turns the premise into a lie.
func TestConfigExampleIntervalsMatchTheBinary(t *testing.T) {
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatalf("read config.example.yaml: %v", err)
	}

	var cfg Config
	applyIntervalDefaults(&cfg)
	want := map[string]time.Duration{
		"host":       cfg.Collectors.Host.Interval,
		"network":    cfg.Collectors.Network.Interval,
		"disk":       cfg.Collectors.Disk.Interval,
		"filesystem": cfg.Collectors.Filesystem.Interval,
		"process":    cfg.Collectors.Process.Interval,
		"kubernetes": cfg.Collectors.Kubernetes.Interval,
		"smart":      cfg.Collectors.Smart.Interval,
		"raid":       cfg.Collectors.Raid.Interval,
	}

	// The commented interval that follows each collector's key, e.g.
	//   host:
	//     enabled: true
	//     # interval: 5s
	collector := regexp.MustCompile(`^  ([a-z]+):$`)
	commented := regexp.MustCompile(`^\s*# interval: (\S+)`)
	documented := map[string]string{}
	current := ""
	for _, line := range strings.Split(string(data), "\n") {
		if m := collector.FindStringSubmatch(line); m != nil {
			current = m[1]
			continue
		}
		if m := commented.FindStringSubmatch(line); m != nil && current != "" {
			documented[current] = m[1]
		}
	}

	checked := 0
	for name, d := range want {
		got, ok := documented[name]
		if !ok {
			continue // not advertised, by choice
		}
		checked++
		// Compare durations, not spellings: 60s and 1m are the same interval.
		parsed, err := time.ParseDuration(got)
		if err != nil {
			t.Errorf("config.example.yaml documents %s interval %q, which is not a duration: %v", name, got, err)
			continue
		}
		if parsed != d {
			t.Errorf("config.example.yaml documents %s interval %s, the binary defaults to %v", name, got, d)
		}
	}
	// Guards the guard: if a reflow broke the parsing above, every collector
	// would look "not advertised" and the test would pass having checked nothing.
	if checked == 0 {
		t.Error("no commented interval was found at all — the parsing above stopped matching the file")
	}
}
