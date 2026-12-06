//go:build linux
// +build linux

package main

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestParseMdstatSyncKindsAndContainers(t *testing.T) {
	sample := `Personalities : [raid1] [raid6] [raid5] [raid4]
md126 : active raid1 sda[1] sdb[0]
      976759808 blocks super external:/md127/0 [2/2] [UU]
      [=======>.............]  check = 40.0% (390703923/976759808) finish=50.1min speed=194904K/sec

md127 : inactive sdb[1](S) sda[0](S)
      5288 blocks super external:imsm

md3 : active (read-only) raid1 sdc1[0] sdd1[1]
      1046528 blocks super 1.2 [2/2] [UU]
      	resync=PENDING

md4 : active raid6 sde[0] sdf[1] sdg[2] sdh[3] sdi[4]
      5860147200 blocks super 1.2 level 6, 512k chunk, algorithm 2 [5/5] [UUUUU]
      [=>...................]  reshape =  5.5% (107421/1953382) finish=80.0min speed=100000K/sec

md5 : active raid1 sdj1[1] sdk1[0]
      1953382464 blocks super 1.2 [2/2] [UU]
      [==>..................]  resync = 12.0% (234405/1953382) finish=60.0min speed=100000K/sec

md6 : active raid1 sdl1[2] sdm1[0]
      1953382464 blocks super 1.2 [2/1] [U_]
      [====>................]  recovery = 24.6% (480/1953) finish=12.3min speed=100000K/sec

unused devices: <none>`
	got := map[string]RAIDArray{}
	for _, a := range parseMdstat(sample) {
		got[a.Name] = a
	}
	if _, ok := got["md127"]; ok || len(got) != 5 {
		t.Fatalf("the IMSM container is no array of its own: %+v", got)
	}
	want := map[string]struct {
		sync     string
		pct      float64
		degraded bool
	}{"md126": {"check", 40, false}, "md4": {"reshape", 5.5, false}, "md5": {"resync", 12, false}, "md6": {"recovery", 24.6, true}}
	for name, w := range want {
		a := got[name]
		if a.Sync != w.sync || a.RebuildPct == nil || *a.RebuildPct != w.pct || a.Degraded != w.degraded {
			t.Fatalf("%s: %+v", name, a)
		}
	}
	if a := got["md3"]; a.Level != "raid1" || a.State != "active" || a.RebuildPct != nil || a.Sync != "" {
		t.Fatalf("a read-only array keeps its level, and a pending resync has no progress: %+v", a)
	}
}

// What `ipmitool -c sdr elist` prints: the side of the threshold crossed,
// and "ok" beside every discrete sensor whatever its states.
func TestParseIPMIElist(t *testing.T) {
	in := `CPU Temp,92,degrees C,ucr
FAN2,300,RPM,lcr
12V,10.682,Volts,lnr
VBAT,2.8,Volts,lnc
Inlet Temp,45,degrees C,unc
Temp,40,degrees C,ok
Temp,95,degrees C,unr
Drive 0,80h,ok,26.0,Drive Present, Drive Fault
Drive 1,81h,ok,26.1,Drive Present
Fan Redundancy,75h,ok,30.1,Fully Redundant
PS Redundancy,74h,ok,7.1,Redundancy Lost
CPU1 Status,60h,ok,3.1,Presence detected
CPU2 Status,61h,ok,3.2,Presence detected, IERR
Intrusion,73h,ok,7.1,General Chassis intrusion
PS1 Status,c8h,ok,10.1,Presence detected
PS2 Status,c9h,ok,10.2,Presence detected, Power Supply AC lost
PSU3,cah,ok,19.3,Presence detected, AC out-of-range, but present
SEL,72h,ok,7.1,Log area reset/cleared
`
	got := map[string]Sensor{}
	for _, s := range parseIPMISDR(in) {
		got[s.Label] = s
	}
	for label, want := range map[string][2]string{
		"CPU Temp": {"temp", "cr"}, "FAN2": {"fan", "cr"}, "12V": {"volt", "nr"}, "VBAT": {"volt", "nc"}, "Inlet Temp": {"temp", "nc"},
		"Temp 1": {"temp", "ok"}, "Temp 2": {"temp", "nr"},
		"Drive 0": {"state", "cr"}, "Fan Redundancy": {"state", "ok"}, "PS Redundancy": {"state", "cr"},
		"CPU2 Status": {"state", "cr"}, "Intrusion": {"state", "nc"},
		"PS1 Status": {"psu", "ok"}, "PS2 Status": {"psu", "cr"}, "PSU3": {"psu", "nc"},
	} {
		s, ok := got[label]
		if !ok || s.Kind != want[0] || s.Status != want[1] {
			t.Fatalf("%s: %+v (present %v), want kind %s status %s", label, s, ok, want[0], want[1])
		}
	}
	for _, label := range []string{"Drive 1", "CPU1 Status", "SEL", "Temp"} {
		if s, ok := got[label]; ok {
			t.Fatalf("%s should not be listed: %+v", label, s)
		}
	}
	if got["Drive 0"].Text != "Drive Present, Drive Fault" || got["Temp 2"].Value != 95 {
		t.Fatalf("text and values: %+v %+v", got["Drive 0"], got["Temp 2"])
	}
	if len(got) != 15 {
		t.Fatalf("want 15 sensors, got %d: %+v", len(got), got)
	}
}

// Dell names sensors after what they measure, not what they belong to: the
// discrete ones are told apart by their entity, which stays with each one
// whichever others are listed; the threshold ones are numbered in order,
// counting those without a reading.
func TestParseIPMIElistSharedNames(t *testing.T) {
	in := `Temp,40,degrees C,ok
Temp,,,ns
Temp,44,degrees C,ok
Voltage,230,Volts,ok
Voltage,228,Volts,ok
Status,60h,ok,3.1,Presence detected
Status,61h,ok,3.2,Presence detected, IERR
Status,64h,ok,10.1,Presence detected
Status,65h,ok,10.2,Presence detected, Failure detected
Status,70h,ok,99.1,Presence detected, Thermal Trip
`
	got := map[string]Sensor{}
	for _, s := range parseIPMISDR(in) {
		got[s.Label] = s
	}
	for label, want := range map[string][2]string{
		"Temp 1": {"temp", "ok"}, "Temp 3": {"temp", "ok"}, "Voltage 1": {"volt", "ok"}, "Voltage 2": {"volt", "ok"},
		"Status (CPU 2)": {"state", "cr"}, "Status (PSU 1)": {"psu", "ok"}, "Status (PSU 2)": {"psu", "cr"}, "Status (99.1)": {"state", "cr"},
	} {
		if s, ok := got[label]; !ok || s.Kind != want[0] || s.Status != want[1] {
			t.Fatalf("%s: %+v (present %v)", label, s, ok)
		}
	}
	if len(got) != 8 {
		t.Fatalf("want 8 sensors: %+v", got)
	}
}

func TestParseIPMIElistHPAnalog(t *testing.T) {
	// HP's discrete sensors with an analog reading: name, reading, unit,
	// "ok", entity, the states asserted.
	in := `Power Supply 1,75,Watts,ok,10.1,Presence detected
Power Supply 2,0,Watts,ok,10.2,Presence detected, Power Supply AC lost
Fan Block 1,34.50,percent,ok,29.1,
Power Supplies,00h,ok,19.1,Fully Redundant
`
	got := map[string]Sensor{}
	for _, s := range parseIPMISDR(in) {
		got[s.Label] = s
	}
	if s := got["Power Supply 1"]; s.Kind != "power" || s.Value != 75 || s.Unit != "W" || s.Status != "ok" || s.Text != "" {
		t.Fatalf("Power Supply 1: %+v", s)
	}
	if s := got["Power Supply 2"]; s.Kind != "power" || s.Status != "cr" {
		t.Fatalf("Power Supply 2: %+v", s)
	}
	if s, ok := got["Fan Block 1"]; ok {
		t.Fatalf("a duty cycle is no fan speed: %+v", s)
	}
	if s := got["Power Supplies"]; s.Kind != "state" || s.Text != "Fully Redundant" || s.Status != "ok" {
		t.Fatalf("Power Supplies: %+v", s)
	}
	if len(got) != 3 {
		t.Fatalf("want 3 sensors: %+v", got)
	}
}

func writeSys(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestL3Caches(t *testing.T) {
	cache := func(root string, cpu int, idx int, level, typ, size, shared string) {
		d := filepath.Join(root, "cpu"+strconv.Itoa(cpu), "cache", "index"+strconv.Itoa(idx))
		writeSys(t, filepath.Join(d, "level"), level)
		writeSys(t, filepath.Join(d, "type"), typ)
		writeSys(t, filepath.Join(d, "size"), size)
		if shared != "" {
			writeSys(t, filepath.Join(d, "shared_cpu_list"), shared)
		}
	}
	// Two sockets, an L3 each; the L1 and L2 caches around them are no L3.
	intel := t.TempDir()
	for cpu := 0; cpu < 4; cpu++ {
		cache(intel, cpu, 0, "1", "Data", "32K", strconv.Itoa(cpu))
		cache(intel, cpu, 1, "1", "Instruction", "32K", strconv.Itoa(cpu))
		cache(intel, cpu, 2, "2", "Unified", "1024K", strconv.Itoa(cpu))
		shared := "0-1"
		if cpu >= 2 {
			shared = "2-3"
		}
		cache(intel, cpu, 3, "3", "Unified", "30720K", shared)
	}
	if size, n := l3Caches(intel); size != "30720K" || n != 2 {
		t.Fatalf("intel: %q × %d", size, n)
	}
	// A Ryzen X3D: a stacked 96 MiB die beside a plain 32 MiB one.
	x3d := t.TempDir()
	cache(x3d, 0, 3, "3", "Unified", "98304K", "0-7")
	cache(x3d, 8, 3, "3", "Unified", "32768K", "8-15")
	if size, n := l3Caches(x3d); size != "131072K" || n != 1 {
		t.Fatalf("x3d: %q × %d", size, n)
	}
	// A board without an L3 reports none, not its L2.
	arm := t.TempDir()
	cache(arm, 0, 0, "1", "Data", "32K", "0")
	cache(arm, 0, 2, "2", "Unified", "1024K", "0-3")
	if size, n := l3Caches(arm); size != "" || n != 0 {
		t.Fatalf("no l3: %q × %d", size, n)
	}
	// Without shared_cpu_list the caches cannot be told apart: a size, no count.
	old := t.TempDir()
	cache(old, 0, 3, "3", "Unified", "8192K", "")
	cache(old, 1, 3, "3", "Unified", "8192K", "")
	if size, n := l3Caches(old); size != "8192K" || n != 0 {
		t.Fatalf("old kernel: %q × %d", size, n)
	}
}

func TestNICModel(t *testing.T) {
	root := t.TempDir()
	mk := func(name, subsystem, driver, vendor, device string) string {
		dev := filepath.Join(root, name)
		if err := os.MkdirAll(dev, 0o755); err != nil {
			t.Fatal(err)
		}
		if subsystem != "" {
			if err := os.Symlink("../../bus/"+subsystem, filepath.Join(dev, "subsystem")); err != nil {
				t.Fatal(err)
			}
		}
		if driver != "" {
			if err := os.Symlink("../../bus/"+subsystem+"/drivers/"+driver, filepath.Join(dev, "driver")); err != nil {
				t.Fatal(err)
			}
		}
		if vendor != "" {
			writeSys(t, filepath.Join(dev, "vendor"), vendor)
			writeSys(t, filepath.Join(dev, "device"), device)
		}
		return dev
	}
	// PCI ids nobody knows: the driver names the controller instead.
	if got := nicModel(mk("pci", "pci", "igb", "0xfff1", "0xbee1")); got != "igb" {
		t.Fatalf("unknown pci: %q", got)
	}
	// A virtio device's ids are no PCI ids.
	if got := nicModel(mk("virtio0", "virtio", "virtio_net", "0x1af4", "0x0001")); got != "virtio_net" {
		t.Fatalf("virtio: %q", got)
	}
	if got := nicModel(mk("bare", "", "", "", "")); got != "" {
		t.Fatalf("nothing to go by: %q", got)
	}
}

func TestApplyZpoolList(t *testing.T) {
	pools := []ZFSPool{{Name: "rpool", State: "ONLINE"}, {Name: "tank", State: "ONLINE"}, {Name: "gone", State: "UNAVAIL"}}
	applyZpoolList("rpool\t1992864825344\t1593123456789\t79\ntank\t47961433325568\t5758935236608\t12\ngone\t-\t-\t-\n", pools)
	if p := pools[0]; p.SizeBytes != 1992864825344 || p.AllocBytes != 1593123456789 || p.CapPct != 79 {
		t.Fatalf("rpool: %+v", p)
	}
	if p := pools[1]; p.CapPct != 12 || p.SizeBytes == 0 {
		t.Fatalf("tank: %+v", p)
	}
	if p := pools[2]; p.SizeBytes != 0 || p.CapPct != 0 {
		t.Fatalf("an unavailable pool has no size: %+v", p)
	}
}

func TestParseDMIMemoryDeviceBank(t *testing.T) {
	raw := []byte{
		0x11, 0x28, 0x2f, 0x00, 0x2e, 0x00, 0xfe, 0xff, 0x48, 0x00, 0x40, 0x00, 0x00, 0x40, 0x09, 0x00,
		0x01, 0x02, 0x1a, 0x80, 0x00, 0x6b, 0x0a, 0x03, 0x04, 0x05, 0x06, 0x02, 0x00, 0x00, 0x00, 0x00,
		0x55, 0x08, 0xb0, 0x04, 0xb0, 0x04, 0xb0, 0x04,
	}
	raw = append(raw, []byte("DIMM 0\x00P0 CHANNEL A\x00Micron\x002A4E56B2\x00Tag\x0018ASF2G72AZ-2G6E1\x00\x00")...)
	d, ok := parseDMIMemoryDevice(raw)
	if !ok || d.Locator != "DIMM 0" || d.bank != "P0 CHANNEL A" {
		t.Fatalf("bank locator: %+v", d)
	}
}

// A tool that stalls past its time limit has failed, whatever it printed
// first (the first rows of a BMC's sensor list).
func TestRunCmdForTimeoutIsAFailure(t *testing.T) {
	if out, ok := runCmdFor(300*time.Millisecond, "sh", "-c", "echo CPU Temp,29,degrees C,ok; sleep 5"); ok {
		t.Fatalf("a command that timed out counted as done: %q", out)
	}
	if out, ok := runCmdFor(5*time.Second, "sh", "-c", "echo done; exit 4"); !ok || string(out) != "done\n" {
		t.Fatalf("a non-zero exit with output is still a report: %q %v", out, ok)
	}
}
