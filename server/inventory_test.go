package main

import "testing"

func TestCacheText(t *testing.T) {
	for _, c := range []struct {
		size string
		n    int
		want string
		zh   string
	}{
		{"8192K", 0, "8 MiB", "8 MiB"},
		{"8192K", 1, "8 MiB", "8 MiB"},
		{"28160K", 1, "27.5 MiB", "27.5 MiB"},
		{"16384K", 8, "128 MiB (8 × 16 MiB)", "128 MiB（8 × 16 MiB）"},
		{"32768K", 2, "64 MiB (2 × 32 MiB)", "64 MiB（2 × 32 MiB）"},
		{"512K", 0, "512 KiB", "512 KiB"},
		{"odd", 2, "odd", "odd"},
	} {
		if got := cacheText(c.size, c.n, false); got != c.want {
			t.Errorf("cacheText(%q, %d, en) = %q, want %q", c.size, c.n, got, c.want)
		}
		if got := cacheText(c.size, c.n, true); got != c.zh {
			t.Errorf("cacheText(%q, %d, zh) = %q, want %q", c.size, c.n, got, c.zh)
		}
	}
}

func TestBIOSText(t *testing.T) {
	for _, c := range []struct{ in, en, zh string }{
		// Linux agents: SMBIOS's month-first date.
		{"2.4 (04/12/2022)", "2.4 (2022-04-12)", "2.4（2022-04-12）"},
		{"U54 v2.16 (03/01/2024)", "U54 v2.16 (2024-03-01)", "U54 v2.16（2024-03-01）"},
		{"S1200SP.86B.03.01.0042 (10/26/2018)", "S1200SP.86B.03.01.0042 (2018-10-26)", "S1200SP.86B.03.01.0042（2018-10-26）"},
		{"P89 (1/5/2021)", "P89 (2021-01-05)", "P89（2021-01-05）"},
		// Windows agents: already year first.
		{"F.42 (2022-04-12)", "F.42 (2022-04-12)", "F.42（2022-04-12）"},
		// Kept as reported: no date, a two-digit year, no such month, other notes.
		{"2.4", "2.4", "2.4"},
		{"iBoot-11881.140.96", "iBoot-11881.140.96", "iBoot-11881.140.96"},
		{"1.0 (04/12/22)", "1.0 (04/12/22)", "1.0 (04/12/22)"},
		{"1.0 (13/01/2022)", "1.0 (13/01/2022)", "1.0 (13/01/2022)"},
		{"1.0 (Beta)", "1.0 (Beta)", "1.0 (Beta)"},
		{"(04/12/2022)", "(04/12/2022)", "(04/12/2022)"},
	} {
		if got := biosText(c.in, false); got != c.en {
			t.Errorf("biosText(%q, en) = %q, want %q", c.in, got, c.en)
		}
		if got := biosText(c.in, true); got != c.zh {
			t.Errorf("biosText(%q, zh) = %q, want %q", c.in, got, c.zh)
		}
	}
}

func TestInventoryRAIDControllers(t *testing.T) {
	hot := 61.0
	hw := &HardwareInfo{
		Disks: []DiskHardware{
			{Device: "sda", Model: "PERC H730P Mini", Type: "raid", SizeBytes: 4e12},
			{Device: "megaraid,0", Via: "/dev/bus/6", Model: "SEAGATE ST4000NM0295", Serial: "ZC1A2B3C", Type: "hdd", SizeBytes: 4e12, SMARTStatus: "passed", TempC: &hot},
			{Device: "megaraid,1", Via: "/dev/bus/6", Type: "ssd"},
			{Device: "sdc", Model: "LOGICAL VOLUME", Type: "raid"},
		},
		Controllers: []RAIDController{
			{Name: "Smart Array P440ar", Driver: "hpsa", Volumes: []string{"sdc"}, Passthrough: "unsupported"},
			{Name: "PERC H730P Mini", Driver: "megaraid_sas", Path: "/dev/bus/6", Volumes: []string{"sda"}, Passthrough: "ok"},
		},
	}
	rows := inventoryRows(SystemMetric{Hardware: hw}, true)
	find := func(cat, item string) invRow {
		for _, r := range rows {
			if r.cat == cat && r.item == item {
				return r
			}
		}
		t.Fatalf("no %s row %q in %+v", cat, item, rows)
		return invRow{}
	}
	if r := find("磁盘", "sda"); r.spec != "4 TB · RAID 卷" {
		t.Errorf("volume: %+v", r)
	}
	if r := find("磁盘", "megaraid,0"); r.serial != "ZC1A2B3C" || r.spec != "4 TB · HDD · 经 PERC H730P Mini" || r.status != "S.M.A.R.T. 通过" {
		t.Errorf("disk behind the controller: %+v", r)
	}
	if r := find("RAID 卡", "/dev/bus/6"); r.model != "PERC H730P Mini" || r.spec != "megaraid_sas · 卷 sda · 2 块物理盘" || r.status != "物理盘经控制器读取" {
		t.Errorf("PERC: %+v", r)
	}
	if r := find("RAID 卡", "hpsa"); r.model != "Smart Array P440ar" || r.spec != "卷 sdc" || r.status != "不读取此类控制器的物理盘" {
		t.Errorf("Smart Array: %+v", r)
	}
	en := inventoryRows(SystemMetric{Hardware: hw}, false)
	for _, r := range en {
		if r.item == "/dev/bus/6" && (r.cat != "RAID controller" || r.spec != "megaraid_sas · volumes sda · 2 physical disks") {
			t.Errorf("English: %+v", r)
		}
	}

	// A disk that stopped answering, a controller quiet for an hour, and
	// one whose disks the system reads itself (JBOD).
	hw.Disks[1].SMARTStatus = "no-answer"
	hw.Controllers[1].Passthrough = "no-answer"
	rows = inventoryRows(SystemMetric{Hardware: hw}, true)
	if r := find("磁盘", "megaraid,0"); r.status != "S.M.A.R.T. 无应答" {
		t.Errorf("disk not answering: %+v", r)
	}
	if r := find("RAID 卡", "/dev/bus/6"); r.status != "超过 1 小时未读到物理盘" {
		t.Errorf("quiet controller: %+v", r)
	}
	hw.Controllers[1].Passthrough = "direct"
	rows = inventoryRows(SystemMetric{Hardware: hw}, true)
	if r := find("RAID 卡", "/dev/bus/6"); r.status != "JBOD 直通，物理盘由系统直接读取" {
		t.Errorf("JBOD controller: %+v", r)
	}
	for _, st := range []string{"ok", "direct", "no-answer", "off", "no-smartctl", "old-smartctl", "timeout", "error", "unsupported"} {
		if passthroughText(st, true) == "" || passthroughText(st, false) == "" {
			t.Errorf("no text for %q", st)
		}
	}
}

// The CSV words a pool's state as the hardware tab does, with a resilver as
// an array's rebuild is put, and its errors; zpool's own word when there is
// no other.
func TestInventoryZFSStatus(t *testing.T) {
	pct := 12.54
	whole := 40.0
	for _, c := range []struct {
		pool   ZFSPool
		zh, en string
	}{
		{ZFSPool{State: "ONLINE"}, "正常", "healthy"},
		{ZFSPool{State: "online"}, "正常", "healthy"},
		{ZFSPool{State: "DEGRADED", RebuildPct: &pct}, "降级，重建中 12.5%", "degraded, resilvering 12.5%"},
		{ZFSPool{State: "ONLINE", RebuildPct: &whole, Errors: 1}, "正常，重建中 40% · 错误 1", "healthy, resilvering 40% · 1 error"},
		{ZFSPool{State: "FAULTED", Errors: 3}, "故障 · 错误 3", "faulted · 3 errors"},
		{ZFSPool{State: "UNAVAIL"}, "不可用", "unavailable"},
		{ZFSPool{State: "OFFLINE"}, "离线", "offline"},
		{ZFSPool{State: "REMOVED"}, "已移除", "removed"},
		{ZFSPool{State: "SUSPENDED"}, "已挂起", "suspended"},
		{ZFSPool{State: "SPLIT"}, "SPLIT", "SPLIT"},
		{ZFSPool{}, "", ""},
	} {
		if got := zfsStatus(c.pool, true); got != c.zh {
			t.Errorf("zfsStatus(%+v, zh) = %q, want %q", c.pool, got, c.zh)
		}
		if got := zfsStatus(c.pool, false); got != c.en {
			t.Errorf("zfsStatus(%+v, en) = %q, want %q", c.pool, got, c.en)
		}
	}
	rows := inventoryRows(SystemMetric{Hardware: &HardwareInfo{ZFS: []ZFSPool{{Name: "tank", State: "DEGRADED", Layout: "raidz2", DevicesTotal: 6, DevicesOnline: 5, RebuildPct: &pct}}}}, true)
	for _, r := range rows {
		if r.item == "tank" {
			if r.status != "降级，重建中 12.5%" || r.spec != "5/6 块盘在线" {
				t.Errorf("tank: %+v", r)
			}
			return
		}
	}
	t.Fatalf("no row for tank in %+v", rows)
}
