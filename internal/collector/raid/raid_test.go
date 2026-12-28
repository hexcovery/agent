package raid

import (
	"testing"
)

// A healthy raid1 + a degraded raid5 mid-recovery, in one /proc/mdstat.
const mdstat = `Personalities : [raid1] [raid5]
md0 : active raid1 sdb1[1] sda1[0]
      976630464 blocks super 1.2 [2/2] [UU]

md1 : active raid5 sde1[4](S) sdd1[3](F) sdc1[2] sdb2[1] sda2[0]
      1953260544 blocks super 1.2 level 5, 512k chunk, algorithm 2 [4/3] [UUU_]
      [======>..............]  recovery = 34.5% (1/3) finish=10.0min speed=100000K/sec

unused devices: <none>
`

func TestParseMdstat_Healthy(t *testing.T) {
	arrays := parseMdstat(mdstat, 1, nil, "h")
	if len(arrays) != 2 {
		t.Fatalf("expected 2 arrays, got %d", len(arrays))
	}
	md0 := arrays[0]
	if md0.Array != "md0" || md0.Level != "raid1" {
		t.Errorf("md0 header wrong: %+v", md0)
	}
	if md0.DevicesTotal != 2 || md0.DevicesActive != 2 {
		t.Errorf("md0 counts wrong: %d/%d", md0.DevicesActive, md0.DevicesTotal)
	}
	if md0.Degraded {
		t.Error("md0 [UU] must not be degraded")
	}
	if md0.State != "active" || md0.SyncAction != "idle" {
		t.Errorf("md0 state/sync wrong: %s / %s", md0.State, md0.SyncAction)
	}
}

func TestParseMdstat_DegradedRecovering(t *testing.T) {
	arrays := parseMdstat(mdstat, 1, nil, "h")
	md1 := arrays[1]
	if md1.Level != "raid5" {
		t.Errorf("md1 level wrong: %s", md1.Level)
	}
	if md1.DevicesTotal != 4 || md1.DevicesActive != 3 {
		t.Errorf("md1 counts wrong: %d/%d", md1.DevicesActive, md1.DevicesTotal)
	}
	if !md1.Degraded || md1.State != "degraded" {
		t.Errorf("md1 [4/3] [UUU_] must be degraded, got state=%s degraded=%v", md1.State, md1.Degraded)
	}
	if md1.DevicesFailed != 1 {
		t.Errorf("md1 must count 1 failed (F), got %d", md1.DevicesFailed)
	}
	if md1.DevicesSpare != 1 {
		t.Errorf("md1 must count 1 spare (S), got %d", md1.DevicesSpare)
	}
	if md1.SyncAction != "recover" {
		t.Errorf("md1 recovery must map SyncAction=recover, got %s", md1.SyncAction)
	}
	if md1.SyncCompletedPct == nil || *md1.SyncCompletedPct != 34.5 {
		t.Errorf("md1 recovery pct not parsed")
	}
}

// Every form of the header and of the sync line the kernel writes (md_seq_show
// and status_resync in drivers/md/md.c).
func TestParseMdstat_KernelForms(t *testing.T) {
	const raid1 = "\n      976630464 blocks super 1.2 [2/2] [UU]\n      "
	for _, tc := range []struct {
		name, mdstat                    string
		array, level, state, syncAction string
		degraded                        bool
	}{
		{"auto-read-only, resync waiting", "md0 : active (auto-read-only) raid1 sdb1[1] sda1[0]" + raid1 + "\tresync=PENDING\n      \n",
			"md0", "raid1", "active", "resync", false},
		{"read-only", "md0 : active (read-only) raid1 sdb1[1] sda1[0]" + raid1 + "\n",
			"md0", "raid1", "active", "idle", false},
		{"resync delayed by another array", "md0 : active raid1 sdb1[1] sda1[0]" + raid1 + "\tresync=DELAYED\n      \n",
			"md0", "raid1", "active", "resync", false},
		{"recovery on another node of the cluster", "md0 : active raid1 sdb1[1] sda1[0]" + raid1 + "\trecover=REMOTE\n      \n",
			"md0", "raid1", "active", "recover", false},
		{"inactive, one member", "md0 : inactive sdb1[0](S)\n      1046528 blocks super 1.2\n       \n",
			"md0", "", "inactive", "idle", false},
		{"inactive, two members", "md0 : inactive sdb1[0](S) sdc1[1](S)\n      2093056 blocks super 1.2\n       \n",
			"md0", "", "inactive", "idle", false},
		{"inactive, no member", "md0 : inactive super external:imsm\n       \n",
			"md0", "", "inactive", "idle", false},
		{"broken: a raid0 lost a member", "md0 : broken raid0 sdb1[1] sda1[0]\n      1953260544 blocks super 1.2 512k chunks\n      \n",
			"md0", "raid0", "degraded", "idle", true},
		{"named", "md_home : active raid1 sdb1[1] sda1[0]" + raid1 + "\n",
			"md_home", "raid1", "active", "idle", false},
		{"partitionable", "md_d0 : active raid1 sdb1[1] sda1[0]" + raid1 + "\n",
			"md_d0", "raid1", "active", "idle", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			arrays := parseMdstat("Personalities : [raid1] [raid0]\n"+tc.mdstat+"\nunused devices: <none>\n", 1, nil, "h")
			if len(arrays) != 1 {
				t.Fatalf("arrays = %d, want 1", len(arrays))
			}
			a := arrays[0]
			if a.Array != tc.array || a.Level != tc.level || a.State != tc.state || a.SyncAction != tc.syncAction || a.Degraded != tc.degraded {
				t.Errorf("array %q level %q state %q sync %q degraded %v, want %q %q %q %q %v",
					a.Array, a.Level, a.State, a.SyncAction, a.Degraded, tc.array, tc.level, tc.state, tc.syncAction, tc.degraded)
			}
			if a.SyncCompletedPct != nil {
				t.Errorf("sync completed %v%%, want absent", *a.SyncCompletedPct)
			}
		})
	}
}

func TestParseMdstat_Empty(t *testing.T) {
	arrays := parseMdstat("Personalities : [raid1]\nunused devices: <none>\n", 1, nil, "h")
	if len(arrays) != 0 {
		t.Errorf("no arrays expected, got %d", len(arrays))
	}
}
