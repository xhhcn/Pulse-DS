package main

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func f64(v float64) *float64 { return &v }
func i64(v int64) *int64     { return &v }

func TestEvaluateHealthVerdicts(t *testing.T) {
	now := time.Now()
	if r := evaluateHealth(nil, now); r.Level != HealthUnknown || r.Issues != nil {
		t.Fatalf("nil snapshot: %s %v", r.Level, r.Issues)
	}
	healthy := &HardwareInfo{CollectedAt: now,
		CPU: &CPUHardware{Threads: 16}, Load: []float64{3, 2, 1},
		Disks:       []DiskHardware{{Device: "nvme0n1", Type: "nvme", SMARTStatus: "passed", TempC: f64(41), WearPct: f64(3), SpareAvailPct: f64(100), MediaErrors: i64(0)}},
		Filesystems: []FilesystemInfo{{Mount: "/", UsedPct: 40}},
		RAID:        []RAIDArray{{Name: "md0", Level: "raid1", DisksTotal: 2, DisksActive: 2}},
		Network:     []NetInterface{{Name: "eno1", SpeedMbps: 10000, Duplex: "full", OperState: "up"}},
		Memory:      &MemoryHardware{ECCSupported: true},
	}
	if r := evaluateHealth(healthy, now); r.Level != HealthOK || len(r.Issues) != 0 || r.Critical != 0 {
		t.Fatalf("healthy box: %s %v", r.Level, r.Issues)
	}

	warn := &HardwareInfo{CollectedAt: now,
		Disks:       []DiskHardware{{Device: "sda", Type: "hdd", SMARTStatus: "passed", Reallocated: i64(12), TempC: f64(58)}, {Device: "sdb", Type: "ssd", SMARTStatus: "passed", WearPct: f64(94)}},
		Filesystems: []FilesystemInfo{{Mount: "/data", UsedPct: 91}},
		Network: []NetInterface{
			{Name: "eno1", SpeedMbps: 100, Duplex: "half", OperState: "up"},
			{Name: "eno2", OperState: "down", AdminState: "down"}, // spare port: silent
			{Name: "eno3", OperState: "down", AdminState: "up"},   // configured, no carrier: alert
			{Name: "eno4", OperState: "down", RxBytes: 10},        // old probe, port was in use: alert
			{Name: "eno5", OperState: "down"},                     // old probe, never used: silent
		},
		Sensors: []Sensor{
			{Chip: "coretemp", Label: "Package id 0", Kind: "temp", Value: 90},
			{Chip: "ipmi", Label: "FAN2", Kind: "fan", Value: 0, Unit: "RPM", Status: "ok"},           // stopped fan: warn
			{Chip: "ipmi", Label: "FAN1", Kind: "fan", Value: 3500, Unit: "RPM", Status: "ok"},        // fine
			{Chip: "ipmi", Label: "PS1 Status", Kind: "psu", Text: "Presence detected", Status: "ok"}, // fine
		},
	}
	r := evaluateHealth(warn, now)
	if r.Level != HealthWarn || len(r.Issues) != 10 || r.Critical != 0 {
		t.Fatalf("warn box: %s %v", r.Level, r.Issues)
	}
	joinedWarn := strings.Join(r.Issues, "\n")
	if !strings.Contains(joinedWarn, "eno3 链路断开") || !strings.Contains(joinedWarn, "eno4 链路断开") || strings.Contains(joinedWarn, "eno2") || strings.Contains(joinedWarn, "eno5") {
		t.Fatalf("link-down rule: %v", r.Issues)
	}
	if !strings.Contains(strings.Join(r.Issues, "\n"), "剩余寿命仅 6%") {
		t.Fatalf("ssd life warning missing: %v", r.Issues)
	}

	crit := &HardwareInfo{CollectedAt: now.Add(-20 * time.Minute),
		Disks:  []DiskHardware{{Device: "sdb", SMARTStatus: "FAILED"}},
		RAID:   []RAIDArray{{Name: "md1", Level: "raid5", DisksTotal: 4, DisksActive: 3, Degraded: true, RebuildPct: f64(12.5)}},
		Memory: &MemoryHardware{ECCUncorrectable: 2, ECCCorrectable: 40},
		ZFS:    []ZFSPool{{Name: "tank", State: "DEGRADED", Errors: 3}},
		Sensors: []Sensor{
			{Chip: "ipmi", Label: "PS2 Status", Kind: "psu", Text: "Presence detected, Failure detected", Status: "cr"},
			{Chip: "ipmi", Label: "12V", Kind: "volt", Value: 10.9, Unit: "V", Status: "nc"},
		},
	}
	r = evaluateHealth(crit, now)
	issues, en := r.Issues, r.IssuesEN
	if r.Level != HealthCritical {
		t.Fatalf("critical box: %s %v", r.Level, issues)
	}
	// sdb FAILED, md1 degraded, ECC uncorrectable, tank degraded, PSU failure = 5 critical
	if r.Critical != 5 || len(issues) <= r.Critical {
		t.Fatalf("critical count: got %d of %d", r.Critical, len(issues))
	}
	joined := strings.Join(issues, "\n")
	for _, want := range []string{"S.M.A.R.T. 整体健康检查未通过", "md1（raid5）降级 3/4", "重建 12.5%", "不可纠正错误 2", "tank 降级", "未更新", "电源 PS2 Status：Presence detected, Failure detected", "电压 12V：10.9 V"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("issue list missing %q:\n%s", want, joined)
		}
	}
	if len(en) != len(issues) || !strings.Contains(strings.Join(en, "\n"), "S.M.A.R.T. overall health FAILED") || !strings.Contains(strings.Join(en, "\n"), "degraded 3/4") {
		t.Fatalf("english issue list should mirror the chinese one: %v", en)
	}
	// critical issues are listed before warnings
	if !strings.Contains(issues[0], "未通过") && !strings.Contains(issues[0], "降级") && !strings.Contains(issues[0], "不可纠正") {
		t.Fatalf("critical issues must come first, got %q", issues[0])
	}
}

// ZFS pools from agents that read `zpool status`: a degraded pool names its
// disks online and its resilver; a resilver on a healthy pool is a warning.
func TestEvaluateHealthZFSResilver(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now, ZFS: []ZFSPool{
		{Name: "tank", State: "DEGRADED", Layout: "raidz2 ×2", DevicesTotal: 9, DevicesOnline: 8, RebuildPct: f64(13.16), Errors: 107},
		{Name: "rpool", State: "ONLINE", Layout: "mirror", DevicesTotal: 2, DevicesOnline: 2, RebuildPct: f64(40)},
		{Name: "backup", State: "ONLINE", Layout: "stripe", DevicesTotal: 1, DevicesOnline: 1},
	}}
	r := evaluateHealth(hw, now)
	if r.Level != HealthCritical || r.Critical != 1 {
		t.Fatalf("one degraded pool: %s %v", r.Level, r.Issues)
	}
	joined, joinedEN := strings.Join(r.Issues, "\n"), strings.Join(r.IssuesEN, "\n")
	for _, want := range []string{"ZFS 池 tank 降级 8/9，重建 13.2%", "ZFS 池 tank 累计错误 107", "ZFS 池 rpool 正在重建 40.0%"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing %q:\n%s", want, joined)
		}
	}
	if !strings.Contains(joinedEN, "ZFS pool tank degraded 8/9, resilvering 13.2%") || !strings.Contains(joinedEN, "ZFS pool rpool resilvering 40.0%") {
		t.Fatalf("english: %v", r.IssuesEN)
	}
	if strings.Contains(joined, "backup") {
		t.Fatalf("a healthy pool says nothing: %v", r.Issues)
	}
}

func TestMaskHardwareForPublicStripsSerialsWithoutTouchingOriginal(t *testing.T) {
	hw := &HardwareInfo{Disks: []DiskHardware{{Device: "sda", Serial: "S3Z9NB0K123456"}}, System: &SystemHardware{Product: "Super Server", Serial: "S1234567890"}}
	masked := maskHardwareForPublic(hw)
	if masked.Disks[0].Serial != "" {
		t.Fatalf("serial not masked")
	}
	if hw.Disks[0].Serial == "" {
		t.Fatalf("original snapshot was mutated")
	}
	if masked.System.Serial != "" {
		t.Fatalf("chassis serial leaked to the public view")
	}
	if masked.System.Product != "Super Server" {
		t.Fatalf("the machine model is public information: %q", masked.System.Product)
	}
	if hw.System.Serial == "" {
		t.Fatalf("original system snapshot was mutated")
	}
	if maskHardwareForPublic(nil) != nil {
		t.Fatalf("nil must stay nil")
	}
}

func TestApplyHardwareKeepsPreviousSnapshotWhenAgentOmitsIt(t *testing.T) {
	prev := &HardwareInfo{CollectedAt: time.Now(), Disks: []DiskHardware{{Device: "sda", SMARTStatus: "failed"}}}
	existing := &SystemMetric{ID: "a", Hardware: prev, Health: HealthCritical}
	var m SystemMetric
	applyHardware(&m, nil, existing)
	if m.Hardware != prev || m.Health != HealthCritical || len(m.HealthIssues) == 0 {
		t.Fatalf("previous snapshot not kept: %+v", m)
	}
	fresh := &HardwareInfo{Disks: []DiskHardware{{Device: "sda", SMARTStatus: "passed"}}}
	applyHardware(&m, fresh, existing)
	if m.Hardware != fresh || m.Health != HealthOK || m.Hardware.CollectedAt.IsZero() {
		t.Fatalf("fresh snapshot not applied: %+v", m)
	}
}

func TestErrorCountersAlertOnGrowthNotOnLifetimeTotals(t *testing.T) {
	now := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	snap := func(rxErr uint64, ecc int64) *HardwareInfo {
		return &HardwareInfo{CollectedAt: now,
			Network: []NetInterface{{Name: "eno1", SpeedMbps: 1000, Duplex: "full", OperState: "up", RxErrors: rxErr}},
			Memory:  &MemoryHardware{ECCSupported: true, ECCCorrectable: ecc},
		}
	}
	// A port that logged 244513 errors since boot but adds none is healthy.
	first := snap(244513, 40)
	carryCounters(first, nil, now)
	if r := evaluateHealth(first, now); len(r.Issues) != 0 {
		t.Fatalf("lifetime totals must not alert: %v", r.Issues)
	}
	// 30 more errors a minute later: growing, but under the threshold.
	second := snap(244543, 40)
	carryCounters(second, first, now.Add(time.Minute))
	if second.Network[0].ErrRecent != 30 || len(evaluateHealth(second, now.Add(time.Minute)).Issues) != 0 {
		t.Fatalf("small growth: recent=%d issues=%v", second.Network[0].ErrRecent, evaluateHealth(second, now).Issues)
	}
	// 60 within the window: alert, with the growth and the total in the text.
	third := snap(244603, 52)
	carryCounters(third, second, now.Add(2*time.Minute))
	r := evaluateHealth(third, now.Add(2*time.Minute))
	joined := strings.Join(r.Issues, "\n")
	if !strings.Contains(joined, "eno1 错误持续增加：近 20 分钟 +90（累计 244603）") || !strings.Contains(joined, "ECC 可纠正错误持续增加：近 24 小时 +12（累计 52）") {
		t.Fatalf("growth alerts missing: %v", r.Issues)
	}
	// The window rolls over: the last window's growth still counts once ...
	fourth := snap(244603, 52)
	carryCounters(fourth, third, now.Add(11*time.Minute))
	if fourth.Network[0].ErrRecent != 90 || fourth.Network[0].ErrTrack.Prev != 90 {
		t.Fatalf("rollover should carry the closed window: %+v", fourth.Network[0])
	}
	// ... and after a second quiet window the alert clears.
	fifth := snap(244603, 52)
	carryCounters(fifth, fourth, now.Add(22*time.Minute))
	if fifth.Network[0].ErrRecent != 0 || strings.Contains(strings.Join(evaluateHealth(fifth, now.Add(22*time.Minute)).Issues, "\n"), "eno1") {
		t.Fatalf("alert should clear once errors stop: %+v", fifth.Network[0])
	}
	// A counter reset (reboot) opens a fresh window instead of a bogus burst.
	sixth := snap(5, 0)
	carryCounters(sixth, fifth, now.Add(23*time.Minute))
	if sixth.Network[0].ErrRecent != 0 || sixth.Network[0].ErrTrack.Base != 5 || sixth.Memory.ECCRecent != 0 {
		t.Fatalf("counter reset: %+v %+v", sixth.Network[0], sixth.Memory)
	}
}

func TestBoundHardwareTrimsListsAndRejectsOversizedSnapshots(t *testing.T) {
	// A real large machine passes untouched.
	real := &HardwareInfo{Disks: make([]DiskHardware, 90), Sensors: make([]Sensor, 200), Memory: &MemoryHardware{DIMMs: make([]DIMMInfo, 48)}}
	if !boundHardware(real) || len(real.Disks) != 90 || len(real.Sensors) != 200 || len(real.Memory.DIMMs) != 48 {
		t.Fatalf("a large but genuine machine must be kept as reported")
	}
	// Absurd lists are trimmed to their limits and the snapshot is kept.
	big := &HardwareInfo{Sensors: make([]Sensor, 9000), Disks: make([]DiskHardware, 5000), Load: []float64{1, 2, 3, 4, 5}}
	for i := range big.Sensors {
		big.Sensors[i] = Sensor{Label: "t", Kind: "temp", Value: 40}
	}
	if !boundHardware(big) {
		t.Fatalf("trimmed snapshot should fit")
	}
	if len(big.Sensors) != maxHWSensors || len(big.Disks) != maxHWDisks || len(big.Load) != 3 {
		t.Fatalf("lists not trimmed: sensors=%d disks=%d load=%d", len(big.Sensors), len(big.Disks), len(big.Load))
	}
	ctrls := &HardwareInfo{Controllers: make([]RAIDController, 500)}
	ctrls.Controllers[0].Volumes = make([]string, 5000)
	if !boundHardware(ctrls) || len(ctrls.Controllers) != maxHWControllers || len(ctrls.Controllers[0].Volumes) != maxHWVolumes {
		t.Fatalf("controllers not trimmed: %d, volumes %d", len(ctrls.Controllers), len(ctrls.Controllers[0].Volumes))
	}
	// Giant strings survive list trimming, so the size ceiling has to catch them.
	huge := &HardwareInfo{System: &SystemHardware{Product: strings.Repeat("x", maxHardwareBytes)}}
	if boundHardware(huge) {
		t.Fatalf("an oversized snapshot must be rejected")
	}
	if !boundHardware(nil) {
		t.Fatalf("no snapshot is fine")
	}
}

func TestApplyHardwareKeepsPreviousSnapshotWhenIncomingIsOversized(t *testing.T) {
	prev := &SystemMetric{ID: "a", Hardware: &HardwareInfo{CollectedAt: time.Now(), System: &SystemHardware{Product: "Super Server"}}}
	m := &SystemMetric{ID: "a"}
	applyHardware(m, &HardwareInfo{System: &SystemHardware{Product: strings.Repeat("x", maxHardwareBytes)}}, prev)
	if m.Hardware == nil || m.Hardware.System.Product != "Super Server" {
		t.Fatalf("oversized push must not replace the stored snapshot: %+v", m.Hardware)
	}
}

func TestBoundAgentFieldsClipsOversizedStringsOnRuneBoundaries(t *testing.T) {
	m := &SystemMetric{
		OS:       strings.Repeat("o", 300000),
		CPUModel: strings.Repeat("中", 500), // multi-byte: must not be cut mid-character
		IPv4:     "203.0.113.7",
	}
	boundAgentFields(m)
	if len([]rune(m.OS)) != 128 || len([]rune(m.CPUModel)) != 192 || m.IPv4 != "203.0.113.7" {
		t.Fatalf("os=%d cpu=%d ipv4=%q", len([]rune(m.OS)), len([]rune(m.CPUModel)), m.IPv4)
	}
	if !utf8.ValidString(m.CPUModel) {
		t.Fatalf("clipping produced invalid UTF-8")
	}
}

// Drive temperatures are judged by the drive's type: a hard disk at 58 °C is
// past its comfortable range, an NVMe drive at 58 °C is idling.
func TestDiskTemperatureLimitsFollowTheDriveType(t *testing.T) {
	now := time.Now()
	cases := []struct {
		typ   string
		temp  float64
		level string
	}{
		{"hdd", 50, ""}, {"hdd", 55, "warn"}, {"hdd", 64, "warn"}, {"hdd", 65, "crit"},
		{"ssd", 69, ""}, {"ssd", 70, "warn"}, {"ssd", 80, "crit"},
		{"nvme", 74, ""}, {"nvme", 75, "warn"}, {"nvme", 84, "warn"}, {"nvme", 85, "crit"},
		{"", 72, "warn"}, // unknown type: the SSD limits
	}
	for _, c := range cases {
		r := evaluateHealth(&HardwareInfo{CollectedAt: now, Disks: []DiskHardware{{Device: "sda", Type: c.typ, TempC: f64(c.temp)}}}, now)
		if got := r.Marks["disks/0/temp"]; got != c.level {
			t.Errorf("%s at %.0f °C: mark %q, want %q (%v)", c.typ, c.temp, got, c.level, r.Issues)
		}
		if (c.level == "crit") != (r.Critical == 1) {
			t.Errorf("%s at %.0f °C: %d critical", c.typ, c.temp, r.Critical)
		}
	}
}

// Board sensors: a chip's own limits where it has believable ones, nothing
// from readings that are not temperatures, the BMC's verdict for its own
// sensors, and a drive's temperature only once (from the disk list).
func TestSensorTemperatureRules(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now,
		Disks: []DiskHardware{{Device: "nvme0n1", Type: "nvme", TempC: f64(78)}},
		Sensors: []Sensor{
			{Chip: "coretemp", Label: "Package id 0", Kind: "temp", Value: 82, Max: f64(80), Crit: f64(100)}, // 0: over its own "high"
			{Chip: "coretemp", Label: "Core 0", Kind: "temp", Value: 100, Max: f64(80), Crit: f64(100)},      // 1: at its "crit"
			{Chip: "nct6798", Label: "AUXTIN1", Kind: "temp", Value: 127},                                    // 2: unconnected input
			{Chip: "nct6798", Label: "AUXTIN3", Kind: "temp", Value: -62},                                    // 3: unconnected input
			{Chip: "nct6798", Label: "SYSTIN", Kind: "temp", Value: 70, Max: f64(0)},                         // 4: unset limit, under 85
			{Chip: "ipmi", Label: "VRM Temp", Kind: "temp", Value: 95, Unit: "C", Status: "ok"},              // 5: the BMC says fine
			{Chip: "ipmi", Label: "CPU Temp", Kind: "temp", Value: 92, Unit: "C", Status: "cr"},              // 6: the BMC says critical
			{Chip: "nvme", Label: "Composite", Kind: "temp", Value: 78, Max: f64(70), Crit: f64(80)},         // 7: same drive as nvme0n1
		},
	}
	r := evaluateHealth(hw, now)
	want := map[string]string{"sensors/0": "warn", "sensors/1": "crit", "sensors/6": "crit", "disks/0/temp": "warn"}
	for p, lv := range want {
		if r.Marks[p] != lv {
			t.Errorf("%s: %q, want %q", p, r.Marks[p], lv)
		}
	}
	for _, p := range []string{"sensors/2", "sensors/3", "sensors/4", "sensors/5", "sensors/7"} {
		if r.Marks[p] != "" {
			t.Errorf("%s should raise nothing: %q (%v)", p, r.Marks[p], r.Issues)
		}
	}
	joined := strings.Join(r.Issues, "\n")
	if !strings.Contains(joined, "温度 CPU Temp：92°C") || !strings.Contains(strings.Join(r.IssuesEN, "\n"), "Temperature CPU Temp: 92°C") {
		t.Errorf("BMC reading without its unit: %v / %v", r.Issues, r.IssuesEN)
	}
	if len(r.Issues) != 4 {
		t.Errorf("%d issues: %v", len(r.Issues), r.Issues)
	}
	// Without smartctl the drive's own sensor is all there is, held to the
	// drive's own limits.
	hw.Disks[0].TempC = nil
	if r := evaluateHealth(hw, now); r.Marks["sensors/7"] != "warn" {
		t.Errorf("nvme sensor without a SMART temperature: %q (%v)", r.Marks["sensors/7"], r.Issues)
	}
}

// A board's fan headers all read, and an empty one reads 0 RPM for ever: it
// is a stopped fan only once it has been seen turning.
func TestFanStoppedOnlyOnceItTurned(t *testing.T) {
	now := time.Now()
	snap := func(fan2 float64) *HardwareInfo {
		return &HardwareInfo{CollectedAt: now, Sensors: []Sensor{
			{Chip: "nct6798", Label: "fan1", Kind: "fan", Value: 1200, Unit: "RPM"},
			{Chip: "nct6798", Label: "fan2", Kind: "fan", Value: fan2, Unit: "RPM"},
			{Chip: "nct6798", Label: "fan3", Kind: "fan", Value: 0, Unit: "RPM"}, // empty header
		}}
	}
	a := snap(900)
	carryCounters(a, nil, now)
	if r := evaluateHealth(a, now); r.Level != HealthOK || !a.Sensors[1].Spun || a.Sensors[2].Spun {
		t.Fatalf("all turning or empty: %s %v, spun %v %v", r.Level, r.Issues, a.Sensors[1].Spun, a.Sensors[2].Spun)
	}
	b := snap(0)
	carryCounters(b, a, now)
	r := evaluateHealth(b, now)
	if r.Level != HealthWarn || len(r.Issues) != 1 || r.Marks["sensors/1"] != "warn" || !strings.Contains(r.Issues[0], "fan2 停转") {
		t.Fatalf("fan2 stopped: %s %v %v", r.Level, r.Issues, r.Marks)
	}
	// It stays a stopped fan on the next snapshot too.
	c := snap(0)
	carryCounters(c, b, now)
	if r := evaluateHealth(c, now); len(r.Issues) != 1 {
		t.Fatalf("still stopped: %v", r.Issues)
	}
	// An agent cannot claim it.
	d := snap(0)
	d.Sensors[2].Spun = true
	carryCounters(d, nil, now)
	if d.Sensors[2].Spun {
		t.Fatal("spun is the server's to set")
	}
}

// Only a recovery rebuilds a member: the monthly check, a resync and a
// Issue texts follow their language's punctuation, as the hardware tab does:
// full-width brackets and colon in Chinese with no space around them, a space
// between a bare Latin name and the Chinese after it; English keeps its own.
func TestIssuePunctuationFollowsLanguage(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now,
		Disks: []DiskHardware{
			{Device: "sda", Model: "WDC WD4000FYYZ", Type: "hdd", Reallocated: i64(5)},
			{Device: "sdb", Type: "hdd", TempC: f64(70)},
		},
		RAID: []RAIDArray{
			{Name: "md1", Level: "raid1", State: "active", DisksTotal: 2, DisksActive: 1, Degraded: true},
			{Name: "md9", State: "active", DisksTotal: 2, DisksActive: 1, Degraded: true},
		},
	}
	r := evaluateHealth(hw, now)
	want := map[string]string{
		"sda（WDC WD4000FYYZ）：重映射扇区 5": "sda (WDC WD4000FYYZ): 5 reallocated sectors",
		"sdb：温度 70°C":                 "sdb: temperature 70°C",
		"md1（raid1）降级 1/2":            "md1 (raid1) degraded 1/2",
		"md9 降级 1/2":                  "md9 degraded 1/2",
	}
	if len(r.Issues) != len(want) {
		t.Fatalf("issues %q", r.Issues)
	}
	for i, zh := range r.Issues {
		en, ok := want[zh]
		if !ok || r.IssuesEN[i] != en {
			t.Errorf("issue %d: %q / %q", i, zh, r.IssuesEN[i])
		}
		for _, bad := range []string{": ", " (", " （", "： ", "） "} {
			if strings.Contains(zh, bad) {
				t.Errorf("%q in the Chinese %q", bad, zh)
			}
		}
	}
}

// reshape are routine and raise nothing. Agents before 1.1.1 say nothing of
// the kind, and their progress stays a rebuild.
func TestRAIDSyncKinds(t *testing.T) {
	now := time.Now()
	for _, c := range []struct {
		sync     string
		degraded bool
		want     string
	}{
		{"check", false, ""}, {"resync", false, ""}, {"reshape", false, ""},
		{"recovery", false, "md0 正在重建 12.5%"}, {"", false, "md0 正在重建 12.5%"},
		{"recovery", true, "md0（raid1）降级 1/2，重建 12.5%"},
	} {
		arr := RAIDArray{Name: "md0", Level: "raid1", State: "active", DisksTotal: 2, DisksActive: 2, RebuildPct: f64(12.5), Sync: c.sync}
		if c.degraded {
			arr.DisksActive, arr.Degraded = 1, true
		}
		r := evaluateHealth(&HardwareInfo{CollectedAt: now, RAID: []RAIDArray{arr}}, now)
		got := strings.Join(r.Issues, "\n")
		if got != c.want {
			t.Errorf("%q degraded=%v: %q, want %q", c.sync, c.degraded, got, c.want)
		}
	}
	// An array that did not assemble says so, without "() 0/0".
	r := evaluateHealth(&HardwareInfo{CollectedAt: now, RAID: []RAIDArray{{Name: "md127", State: "inactive", Degraded: true}}}, now)
	if r.Level != HealthCritical || len(r.Issues) != 1 || r.Issues[0] != "md127 未激活" || r.IssuesEN[0] != "md127 inactive" || r.Marks["raid/0/state"] != "crit" {
		t.Fatalf("inactive array: %s %v %v", r.Level, r.Issues, r.IssuesEN)
	}
}

// The marks name exactly the readings the issues are about, with the
// issue's level; an agent's own marks never survive a write.
func TestMarksFollowTheIssues(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now,
		Disks:       []DiskHardware{{Device: "sda", Type: "ssd", SMARTStatus: "failed", Reallocated: i64(3), TempC: f64(40)}},
		Filesystems: []FilesystemInfo{{Mount: "/", UsedPct: 50}, {Mount: "/data", UsedPct: 96}},
		Network:     []NetInterface{{Name: "eno1", OperState: "up", SpeedMbps: 100}, {Name: "eno2", OperState: "down", AdminState: "up"}},
		Memory:      &MemoryHardware{ECCSupported: true, ECCCorrectable: 5},
		GPUs:        []GPUInfo{{Name: "A", TempC: 60}, {Name: "B", TempC: 90}},
	}
	r := evaluateHealth(hw, now)
	want := map[string]string{
		"disks/0/smart": "crit", "disks/0/realloc": "warn", "filesystems/1/usage": "crit",
		"network/0/speed": "warn", "network/1/link": "warn", "gpus/1/temp": "warn",
	}
	if len(r.Marks) != len(want) {
		t.Fatalf("marks %v, want %v", r.Marks, want)
	}
	for p, lv := range want {
		if r.Marks[p] != lv {
			t.Errorf("%s: %q, want %q", p, r.Marks[p], lv)
		}
	}
	if r := evaluateHealth(&HardwareInfo{CollectedAt: now}, now); r.Marks != nil {
		t.Fatalf("a healthy snapshot has no marks: %v", r.Marks)
	}

	m := SystemMetric{ID: "x"}
	in := &HardwareInfo{CollectedAt: now, Marks: map[string]string{"disks/0/temp": "crit"}}
	applyHardware(&m, in, nil)
	if m.Hardware.Marks != nil {
		t.Fatalf("agent-sent marks kept: %v", m.Hardware.Marks)
	}
}

func TestSensorReadingUnits(t *testing.T) {
	for _, c := range []struct {
		s    Sensor
		want string
	}{
		{Sensor{Value: 92, Unit: "C"}, "92°C"},
		{Sensor{Value: 12000, Unit: "RPM"}, "12000 RPM"},
		{Sensor{Value: 12.448, Unit: "V"}, "12.448 V"},
		{Sensor{Value: 10.9, Unit: "V"}, "10.9 V"},
		{Sensor{Text: "Presence detected, Failure detected"}, "Presence detected, Failure detected"},
	} {
		if got := sensorReading(c.s); got != c.want {
			t.Errorf("%+v: %q, want %q", c.s, got, c.want)
		}
	}
}

// The public view leaves out the disk firmware and the ports' addresses,
// like the serials, and never touches the stored snapshot.
func TestMaskHardwareForPublicStripsFirmwareAndMAC(t *testing.T) {
	hw := &HardwareInfo{
		Disks:   []DiskHardware{{Device: "sda", Serial: "S1", Firmware: "SN04"}},
		Network: []NetInterface{{Name: "eno1", Model: "Intel I210", MAC: "0c:c4:7a:00:00:01"}},
	}
	pub := maskHardwareForPublic(hw)
	if pub.Disks[0].Firmware != "" || pub.Network[0].MAC != "" || pub.Network[0].Model != "Intel I210" {
		t.Fatalf("public: %+v %+v", pub.Disks[0], pub.Network[0])
	}
	if hw.Disks[0].Firmware != "SN04" || hw.Network[0].MAC == "" {
		t.Fatal("the stored snapshot was changed")
	}
}

// `ipmitool sdr elist` names the side of the threshold crossed; agents before
// 1.1.1 pass that on. The BMC's discrete sensors come as power supplies and
// as states.
func TestBMCVerdicts(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now, Sensors: []Sensor{
		{Chip: "ipmi", Label: "CPU Temp", Kind: "temp", Value: 92, Unit: "C", Status: "ucr"},                            // 0
		{Chip: "ipmi", Label: "FAN2", Kind: "fan", Value: 300, Unit: "RPM", Status: "lcr"},                              // 1
		{Chip: "ipmi", Label: "VBAT", Kind: "volt", Value: 2.8, Unit: "V", Status: "lnc"},                               // 2
		{Chip: "ipmi", Label: "12V", Kind: "volt", Value: 10.682, Unit: "V", Status: "lnr"},                             // 3
		{Chip: "ipmi", Label: "Drive 0", Kind: "state", Text: "Drive Present, Drive Fault", Status: "cr"},               // 4
		{Chip: "ipmi", Label: "Fan Redundancy", Kind: "state", Text: "Fully Redundant", Status: "ok"},                   // 5
		{Chip: "ipmi", Label: "Intrusion", Kind: "state", Text: "General Chassis intrusion", Status: "nc"},              // 6
		{Chip: "ipmi", Label: "PS2 Status", Kind: "psu", Text: "Presence detected, Power Supply AC lost", Status: "cr"}, // 7
		{Chip: "ipmi", Label: "PS1 Status", Kind: "psu", Text: "Presence detected", Status: "ok"},                       // 8
	}}
	r := evaluateHealth(hw, now)
	want := map[string]string{"sensors/0": "crit", "sensors/1": "crit", "sensors/2": "warn", "sensors/3": "crit",
		"sensors/4": "crit", "sensors/5": "", "sensors/6": "warn", "sensors/7": "crit", "sensors/8": ""}
	for p, lv := range want {
		if r.Marks[p] != lv {
			t.Errorf("%s: %q, want %q (%v)", p, r.Marks[p], lv, r.Issues)
		}
	}
	joined := strings.Join(r.Issues, "\n")
	for _, s := range []string{"温度 CPU Temp：92°C", "风扇 FAN2：300 RPM", "部件 Drive 0：Drive Present, Drive Fault", "电源 PS2 Status：Presence detected, Power Supply AC lost"} {
		if !strings.Contains(joined, s) {
			t.Errorf("missing %q in %v", s, r.Issues)
		}
	}
	if !strings.Contains(strings.Join(r.IssuesEN, "\n"), "Component Intrusion: General Chassis intrusion") {
		t.Errorf("english: %v", r.IssuesEN)
	}
	if len(r.Issues) != 7 {
		t.Errorf("%d issues: %v", len(r.Issues), r.Issues)
	}
}

func TestZFSPoolCapacity(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now, ZFS: []ZFSPool{
		{Name: "rpool", State: "ONLINE", SizeBytes: 2e12, AllocBytes: 1.58e12, CapPct: 79},
		{Name: "tank", State: "ONLINE", SizeBytes: 48e12, AllocBytes: 40.8e12, CapPct: 85},
		{Name: "vm", State: "ONLINE", SizeBytes: 4e12, AllocBytes: 3.68e12, CapPct: 92},
		{Name: "old", State: "ONLINE"}, // an agent before 1.1.1: no size
	}}
	r := evaluateHealth(hw, now)
	if r.Marks["zfs/0/capacity"] != "" || r.Marks["zfs/1/capacity"] != "warn" || r.Marks["zfs/2/capacity"] != "crit" || r.Marks["zfs/3/capacity"] != "" {
		t.Fatalf("marks: %v (%v)", r.Marks, r.Issues)
	}
	if !strings.Contains(strings.Join(r.Issues, "\n"), "ZFS 池 vm 已用 92%") || !strings.Contains(strings.Join(r.IssuesEN, "\n"), "ZFS pool tank is 85% full") {
		t.Fatalf("texts: %v / %v", r.Issues, r.IssuesEN)
	}
	if len(r.Issues) != 2 {
		t.Fatalf("%d issues: %v", len(r.Issues), r.Issues)
	}
}

func TestSSDWearPastRatedEndurance(t *testing.T) {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now, Disks: []DiskHardware{
		{Device: "nvme0n1", Type: "nvme", WearPct: f64(92)},
		{Device: "sdc", Type: "ssd", WearPct: f64(120)},
	}}
	r := evaluateHealth(hw, now)
	joined := strings.Join(r.Issues, "\n")
	if !strings.Contains(joined, "nvme0n1：SSD 剩余寿命仅 8%") || !strings.Contains(joined, "sdc：SSD 已超出额定写入寿命（已用 120%）") {
		t.Fatalf("%v", r.Issues)
	}
	if !strings.Contains(strings.Join(r.IssuesEN, "\n"), "sdc: SSD past its rated endurance (120% used)") {
		t.Fatalf("%v", r.IssuesEN)
	}
}

// Agents 1.1.2+ read the disks behind a MegaRAID / PERC card. A disk that
// stops answering is a warning on its own S.M.A.R.T. reading; a controller
// that has answered nothing for an hour is one warning for itself, not one per
// disk behind it; a verdict of failed stands whatever the controller does;
// "direct" (JBOD, the system reads the disks) is no issue.
func TestRAIDPassthroughVerdicts(t *testing.T) {
	now := time.Now()
	ctl := func(path, pt string) RAIDController {
		return RAIDController{Name: "PERC H730P Mini", Driver: "megaraid_sas", Path: path, Passthrough: pt}
	}
	disk := func(dev, via, smart string) DiskHardware {
		return DiskHardware{Device: dev, Via: via, Model: "ST4000NM0035", Type: "hdd", SMARTStatus: smart}
	}

	hw := &HardwareInfo{CollectedAt: now,
		Controllers: []RAIDController{ctl("/dev/bus/0", "ok")},
		Disks:       []DiskHardware{disk("megaraid,0", "/dev/bus/0", "passed"), disk("megaraid,1", "/dev/bus/0", "no-answer")},
	}
	r := evaluateHealth(hw, now)
	if r.Level != HealthWarn || len(r.Issues) != 1 || r.Marks["disks/1/smart"] != "warn" || len(r.Marks) != 1 {
		t.Fatalf("one disk not answering: %s %v %v", r.Level, r.Issues, r.Marks)
	}
	if r.Issues[0] != "megaraid,1（ST4000NM0035）：经控制器读取 S.M.A.R.T. 无应答" || r.IssuesEN[0] != "megaraid,1 (ST4000NM0035): no S.M.A.R.T. answer through the controller" || r.Keys[0] != "disk:/dev/bus/0:megaraid,1:no-answer" {
		t.Fatalf("issue %q / %q, key %q", r.Issues[0], r.IssuesEN[0], r.Keys[0])
	}

	// Two controllers: the disk's name says which one it is behind.
	hw.Controllers = append(hw.Controllers, ctl("/dev/bus/6", "ok"))
	hw.Disks = append(hw.Disks, disk("megaraid,1", "/dev/bus/6", "passed"))
	if r := evaluateHealth(hw, now); len(r.Issues) != 1 || !strings.HasPrefix(r.Issues[0], "megaraid,1 · /dev/bus/0（ST4000NM0035）：") {
		t.Fatalf("two controllers: %v", r.Issues)
	}

	// The first controller goes quiet for an hour: one warning for it, the
	// disk behind it raises nothing of its own, a failed one behind it still
	// does, and the second controller's disks are judged as before.
	hw.Controllers[0].Passthrough = "no-answer"
	hw.Disks[0].SMARTStatus = "failed"
	hw.Disks[1].SMARTStatus = "no-answer"
	hw.Disks[2].SMARTStatus = "no-answer"
	r = evaluateHealth(hw, now)
	want := map[string]string{"disks/0/smart": "crit", "controllers/0/passthrough": "warn", "disks/2/smart": "warn"}
	if r.Level != HealthCritical || len(r.Issues) != 3 || r.Critical != 1 || len(r.Marks) != len(want) {
		t.Fatalf("quiet controller: %s %v %v", r.Level, r.Issues, r.Marks)
	}
	for p, lv := range want {
		if r.Marks[p] != lv {
			t.Errorf("%s: %q, want %q", p, r.Marks[p], lv)
		}
	}
	joined := strings.Join(r.Issues, "\n")
	for _, s := range []string{"megaraid,0 · /dev/bus/0（ST4000NM0035）：S.M.A.R.T. 整体健康检查未通过", "PERC H730P Mini（/dev/bus/0）：超过 1 小时未读到其后的物理盘", "megaraid,1 · /dev/bus/6（ST4000NM0035）：经控制器读取 S.M.A.R.T. 无应答"} {
		if !strings.Contains(joined, s) {
			t.Errorf("missing %q in\n%s", s, joined)
		}
	}
	if strings.Contains(joined, "megaraid,1 · /dev/bus/0") {
		t.Errorf("a disk behind the quiet controller raised its own issue:\n%s", joined)
	}
	if k := strings.Join(r.Keys, " "); !strings.Contains(k, "raidctl:/dev/bus/0:no-answer") {
		t.Errorf("keys %s", k)
	}

	// JBOD: the system reads the disks itself; nothing to say.
	if r := evaluateHealth(&HardwareInfo{CollectedAt: now, Controllers: []RAIDController{ctl("/dev/bus/0", "direct")}}, now); r.Level != HealthOK || r.Marks != nil {
		t.Fatalf("direct: %s %v", r.Level, r.Issues)
	}
}
