package sensors

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/uuid"

	ingestpb "github.com/hexcovery/api/ingest/v1"

	"github.com/hexcovery/agent/internal/collector/collectortest"
)

// TestCollect_Fixtures reads thermal zones + a hwmon chip from the fixture
// sysfs and asserts millidegree → °C conversion, type/zone naming, and the
// hwmon label preference.
func TestCollect_Fixtures(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newWithRoots(sink, uuid.New(), "fixture-host", "testdata/thermal", "testdata/hwmon")

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	msgs := sink.Messages()
	if len(msgs) != 1 {
		t.Fatalf("expected 1 message, got %d", len(msgs))
	}

	type key struct{ chip, sensor string }
	byKey := map[key]*ingestpb.HostSensorMetric{}
	for _, s := range msgs[0].Sensors {
		if s.Host != "fixture-host" {
			t.Errorf("Host = %q, want fixture-host", s.Host)
		}
		if s.Type != "temp" {
			t.Errorf("Type = %q, want temp", s.Type)
		}
		byKey[key{s.Chip, s.Sensor}] = s
	}

	// thermal_zone0: chip = zone dir base, sensor = `type` file, 45000 m°C.
	z0 := byKey[key{"thermal_zone0", "x86_pkg_temp"}]
	if z0 == nil {
		t.Fatalf("thermal_zone0 missing; got %+v", byKey)
	}
	if z0.Value != 45.0 {
		t.Errorf("zone0 value = %v, want 45.0", z0.Value)
	}

	// thermal_zone1: 52500 m°C = 52.5°C.
	z1 := byKey[key{"thermal_zone1", "acpitz"}]
	if z1 == nil || z1.Value != 52.5 {
		t.Errorf("zone1 = %+v, want value 52.5", z1)
	}

	// hwmon0: chip = `name` file (coretemp), sensor = `temp1_label` (Core 0).
	hw := byKey[key{"coretemp", "Core 0"}]
	if hw == nil {
		t.Fatalf("coretemp/Core 0 missing; got %+v", byKey)
	}
	if hw.Value != 38.0 {
		t.Errorf("hwmon value = %v, want 38.0", hw.Value)
	}
}

// Two drives, or two CPU packages, are two chips with one name.
func TestCollect_ChipsWithTheSameNameAreToldApart(t *testing.T) {
	root := t.TempDir()
	for i, device := range []string{"nvme0", "nvme1"} {
		dir := filepath.Join(root, fmt.Sprintf("hwmon%d", i))
		if err := os.Mkdir(dir, 0o750); err != nil {
			t.Fatal(err)
		}
		for name, content := range map[string]string{"name": "nvme\n", "temp1_label": "Composite\n", "temp1_input": "40000\n"} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.Symlink("../../"+device, filepath.Join(dir, "device")); err != nil {
			t.Fatal(err)
		}
	}
	sink := &collectortest.Sink{}
	if err := newWithRoots(sink, uuid.New(), "h", "testdata/none", root).Collect(context.Background()); err != nil {
		t.Fatal(err)
	}
	var chips []string
	for _, s := range sink.Messages()[0].Sensors {
		chips = append(chips, s.Chip)
	}
	if want := []string{"nvme nvme0", "nvme nvme1"}; !slices.Equal(chips, want) {
		t.Errorf("chips = %q, want %q", chips, want)
	}
}

// TestCollect_AbsentSysfs asserts a host with no sensor trees produces no
// metrics and no error.
func TestCollect_AbsentSysfs(t *testing.T) {
	sink := &collectortest.Sink{}
	col := newWithRoots(sink, uuid.New(), "h", "testdata/does-not-exist", "testdata/also-missing")

	if err := col.Collect(context.Background()); err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(sink.Messages()) != 0 {
		t.Errorf("expected no messages, got %d", len(sink.Messages()))
	}
}

func TestName(t *testing.T) {
	col := New(&collectortest.Sink{}, uuid.New(), "h")
	if col.Name() != "sensors" {
		t.Errorf("Name() = %q, want sensors", col.Name())
	}
}
