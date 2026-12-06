//go:build linux
// +build linux

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestParseMegaraidScan(t *testing.T) {
	scan := `/dev/sda -d scsi # /dev/sda, SCSI device
/dev/bus/6 -d megaraid,8 # /dev/bus/6 [megaraid_disk_08], SCSI device
/dev/bus/6 -d megaraid,9 # /dev/bus/6 [megaraid_disk_09], SCSI device
/dev/bus/6 -d sat+megaraid,10 # /dev/bus/6 [megaraid_disk_10] [SAT], ATA device
/dev/bus/6 -d megaraid,8 # listed twice
/dev/bus/12 -d megaraid,0 # /dev/bus/12 [megaraid_disk_00], SCSI device
/dev/bus/0 -d megaraid,300 # out of range
/dev/bus/0 -d megaraid,x # not a number
/dev/bus/0 -d cciss,1 # another kind of controller
/dev/nvme0 -d nvme # /dev/nvme0, NVMe device
# /dev/bus/1 -d megaraid,1 commented out`
	got := parseMegaraidScan(scan)
	want := map[int][]int{6: {8, 9, 10}, 12: {0}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestFindPCISubsystem(t *testing.T) {
	ids := "# comment\n1000  Broadcom / LSI\n\t005b  MegaRAID SAS 2208 [Thunderbolt]\n\t\t1028 1f38  PERC H710 Adapter\n\t005d  MegaRAID SAS-3 3108 [Invader]\n\t\t1000 9361  MegaRAID SAS 9361-8i\n\t\t1028 1f47  PERC H730P Mini\n\t005f  MegaRAID SAS-3 3008 [Fury]\n1002  Advanced Micro Devices, Inc. [AMD/ATI]\n\t\t1028 1f47  not this one\n"
	cases := []struct{ v, d, sub, want string }{
		{"1000", "005d", "1028 1f47", "PERC H730P Mini"},
		{"1000", "005d", "1000 9361", "MegaRAID SAS 9361-8i"},
		{"1000", "005b", "1028 1f38", "PERC H710 Adapter"},
		{"1000", "005d", "1028 1fff", ""},
		{"1000", "005f", "1028 1f47", ""},
		{"1002", "005d", "1028 1f47", ""},
	}
	for _, c := range cases {
		if got := findPCISubsystem(strings.NewReader(ids), c.v, c.d, c.sub); got != c.want {
			t.Errorf("%s:%s %s: got %q, want %q", c.v, c.d, c.sub, got, c.want)
		}
	}
}

// raidFixture lays out a fake sysfs with a PERC (host 6, volume sda, JBOD
// disk sdb), an HPE Smart Array (host 3, volume sdc), an AHCI host and an
// NVMe drive, and fake lsblk and smartctl that log how they were called.
type raidFixture struct {
	dir, log string
}

const (
	fakeSASDisk = `{"smartctl":{"version":[7,3],"exit_status":0},"device":{"name":"/dev/bus/6","info_name":"/dev/bus/6 [megaraid_disk_00]","type":"megaraid,0","protocol":"SCSI"},
"scsi_vendor":"SEAGATE","scsi_product":"ST4000NM0295","scsi_model_name":"SEAGATE ST4000NM0295","scsi_revision":"E004",
"user_capacity":{"blocks":7814037168,"bytes":4000787030016},"rotation_rate":7200,"serial_number":"ZC1A2B3C",
"smart_status":{"passed":true},"temperature":{"current":34,"drive_trip":60},"power_on_time":{"hours":28123,"minutes":5},"scsi_grown_defect_list":3}`
	fakeSATASSD = `{"smartctl":{"version":[7,3],"exit_status":0,"messages":[{"string":"CHECK POWER MODE not implemented, ignoring -n option","severity":"information"}]},"device":{"name":"/dev/bus/6","info_name":"/dev/bus/6 [megaraid_disk_01] [SAT]","type":"sat+megaraid,1","protocol":"ATA"},
"model_name":"SAMSUNG MZ7LH960HAJR-00005","serial_number":"S45NNE0M123456","firmware_version":"HXT7404Q",
"user_capacity":{"blocks":1875385008,"bytes":960197124096},"rotation_rate":0,"smart_status":{"passed":true},
"ata_smart_attributes":{"table":[{"id":5,"name":"Reallocated_Sector_Ct","value":100,"raw":{"value":0}},{"id":177,"name":"Wear_Leveling_Count","value":97,"raw":{"value":42}},{"id":197,"name":"Current_Pending_Sector","value":100,"raw":{"value":0}}]},
"temperature":{"current":29},"power_on_time":{"hours":15000}}`
	fakeJBODDisk = `{"smartctl":{"version":[7,3],"exit_status":0},"model_name":"WDC WD40EFRX-68N32N0","serial_number":"WD-WCC4E1234567","firmware_version":"82.00A82","rotation_rate":5400,"smart_status":{"passed":true},"temperature":{"current":31}}`
	fakeAsleep   = `{"smartctl":{"version":[7,3],"exit_status":2,"messages":[{"string":"Device is in STANDBY mode, exit(2)","severity":"information"}]},"device":{"name":"/dev/bus/6","info_name":"/dev/bus/6 [megaraid_disk_03]","type":"megaraid,3","protocol":"SCSI"}}`
	fakeNVMe     = `{"smartctl":{"version":[7,3],"exit_status":0},"model_name":"SAMSUNG MZQL2960HCJR-00A07","serial_number":"S64FNE0R000001","firmware_version":"GDC5502Q","smart_status":{"passed":true},"nvme_smart_health_information_log":{"percentage_used":2,"available_spare":100,"media_errors":0,"temperature":38,"power_on_hours":9000,"data_units_written":1000000}}`
)

func newRAIDFixture(t *testing.T) *raidFixture {
	t.Helper()
	root := t.TempDir()
	f := &raidFixture{dir: root, log: filepath.Join(root, "calls.log")}
	mk := func(p string) string {
		p = filepath.Join(root, p)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write := func(p, s string) {
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	link := func(target, p string) {
		if err := os.Symlink(target, filepath.Join(root, p)); err != nil {
			t.Fatal(err)
		}
	}
	// The PERC: PCI function 0000:03:00.0, SCSI host 6.
	pci := mk("devices/pci0000:00/0000:00:02.0/0000:03:00.0")
	write("devices/pci0000:00/0000:00:02.0/0000:03:00.0/vendor", "0x1000\n")
	write("devices/pci0000:00/0000:00:02.0/0000:03:00.0/device", "0x005d\n")
	write("devices/pci0000:00/0000:00:02.0/0000:03:00.0/subsystem_vendor", "0x1028\n")
	write("devices/pci0000:00/0000:00:02.0/0000:03:00.0/subsystem_device", "0x1f47\n")
	host6 := mk("devices/pci0000:00/0000:00:02.0/0000:03:00.0/host6")
	mk("class/scsi_host/host6")
	write("class/scsi_host/host6/proc_name", "megaraid_sas\n")
	link(host6, "class/scsi_host/host6/device")
	vd := mk("devices/pci0000:00/0000:00:02.0/0000:03:00.0/host6/target6:2:0/6:2:0:0")
	write("devices/pci0000:00/0000:00:02.0/0000:03:00.0/host6/target6:2:0/6:2:0:0/model", "PERC H730P Mini\n")
	jbod := mk("devices/pci0000:00/0000:00:02.0/0000:03:00.0/host6/target6:0:2/6:0:2:0") // megaraid,2: N = channel*128 + target
	// The Smart Array: host 3, no PCI parent in this fixture.
	mk("class/scsi_host/host3")
	write("class/scsi_host/host3/proc_name", "hpsa\n")
	hpVol := mk("devices/host3/target3:1:0/3:1:0:0")
	write("devices/host3/target3:1:0/3:1:0:0/model", "LOGICAL VOLUME  \n")
	// An AHCI port is no RAID controller.
	mk("class/scsi_host/host0")
	write("class/scsi_host/host0/proc_name", "ahci\n")
	for name, target := range map[string]string{"sda": vd, "sdb": jbod, "sdc": hpVol, "nvme0n1": mk("devices/nvme/nvme0")} {
		mk("block/" + name)
		link(target, "block/"+name+"/device")
	}
	write("pci.ids", "1000  Broadcom / LSI\n\t005d  MegaRAID SAS-3 3108 [Invader]\n\t\t1028 1f47  PERC H730P Mini\n")
	for name, body := range map[string]string{"pd0.json": fakeSASDisk, "pd1.json": fakeSATASSD, "pd2.json": fakeJBODDisk, "pd3.json": fakeAsleep, "sdb.json": fakeJBODDisk, "nvme.json": fakeNVMe} {
		write(name, body)
	}
	bin := mk("bin")
	write("bin/lsblk", `#!/bin/sh
cat <<'X'
{"blockdevices":[
 {"name":"sda","type":"disk","size":3999688294400,"model":"PERC H730P Mini","serial":"6d0946606c5a7a002b9e4a1f0c3d1e2f","rota":true,"tran":null},
 {"name":"sdb","type":"disk","size":4000787030016,"model":"WDC WD40EFRX-68N","serial":"WD-WCC4E1234567","rota":true,"tran":"sas"},
 {"name":"sdc","type":"disk","size":599519568896,"model":"LOGICAL VOLUME","serial":"600508b1001c4d5e","rota":true,"tran":null},
 {"name":"nvme0n1","type":"disk","size":960197124096,"model":"SAMSUNG MZQL2960HCJR-00A07","serial":"S64FNE0R000001","rota":false,"tran":"nvme"}
]}
X
`)
	write("bin/smartctl", `#!/bin/sh
echo "$*" >> "$FAKE_LOG"
if [ -n "$FAKE_OLD" ]; then
  case "$*" in *-j*) echo "=======> UNRECOGNIZED OPTION: j"; exit 1;; esac
fi
case "$*" in
--scan)
  if [ -n "$FAKE_SCAN_EMPTY" ]; then
    printf '/dev/sda -d scsi # /dev/sda, SCSI device\n/dev/nvme0 -d nvme # /dev/nvme0, NVMe device\n'
    exit 0
  fi
  cat <<'X'
/dev/sda -d scsi # /dev/sda, SCSI device
/dev/sdb -d scsi # /dev/sdb, SCSI device
/dev/bus/6 -d megaraid,0 # /dev/bus/6 [megaraid_disk_00], SCSI device
/dev/bus/6 -d megaraid,1 # /dev/bus/6 [megaraid_disk_01], SCSI device
/dev/bus/6 -d megaraid,2 # /dev/bus/6 [megaraid_disk_02], SCSI device
/dev/bus/6 -d megaraid,3 # /dev/bus/6 [megaraid_disk_03], SCSI device
/dev/nvme0 -d nvme # /dev/nvme0, NVMe device
X
  ;;
*"-d megaraid,1 /dev/bus/6")
  [ -n "$FAKE_HANG" ] && sleep 5
  cat "$FAKE_DIR/pd1.json" ;;
*"-d megaraid,"[0-9]" /dev/bus/6")
  n=$(echo "$*" | sed 's/.*megaraid,\([0-9]*\) .*/\1/')
  cat "$FAKE_DIR/pd$n.json" ;;
*/dev/sda|*/dev/sdc) touch "$FAKE_DIR/volume-asked"; echo '{}' ;;
*/dev/sdb) cat "$FAKE_DIR/sdb.json" ;;
*/dev/nvme0n1) cat "$FAKE_DIR/nvme.json" ;;
esac
`)
	for _, b := range []string{"lsblk", "smartctl"} {
		if err := os.Chmod(filepath.Join(bin, b), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	t.Setenv("FAKE_LOG", f.log)
	t.Setenv("FAKE_DIR", root)
	t.Setenv("RAID_PASSTHROUGH", "")

	saved := []interface{}{sysSCSIHostDir, sysBlockDir, pciIDsPaths, raidSt, hwSmartAt, hwSmartCache, hwPrevDisk, raidReadTimeout, procDir, raidUptime, raidRoundBudget}
	t.Cleanup(func() {
		procDir, raidUptime = saved[8].(string), saved[9].(func() (int64, bool))
		raidRoundBudget = saved[10].(time.Duration)
		sysSCSIHostDir, sysBlockDir = saved[0].(string), saved[1].(string)
		pciIDsPaths = saved[2].([]string)
		raidSt = saved[3].(*raidState)
		hwSmartAt = saved[4].(time.Time)
		hwSmartCache = saved[5].(map[string]DiskHardware)
		hwPrevDisk = saved[6].(map[string]diskSample)
		raidReadTimeout = saved[7].(time.Duration)
	})
	sysSCSIHostDir = filepath.Join(root, "class/scsi_host")
	sysBlockDir = filepath.Join(root, "block")
	pciIDsPaths = []string{filepath.Join(root, "pci.ids")}
	procDir = mk("proc")
	raidUptime = func() (int64, bool) { return 100000, true }
	raidSt = newRAIDState()
	raidSt.due = time.Time{} // the agent has been up for a while
	hwSmartAt = time.Time{}
	hwSmartCache = map[string]DiskHardware{}
	hwPrevDisk = map[string]diskSample{}
	raidNamesMu.Lock()
	raidNames = map[string]string{}
	raidNamesMu.Unlock()
	_ = pci
	return f
}

// collect runs the collector, lets the round it starts finish, and runs it
// again: the second snapshot carries what the round read.
func (f *raidFixture) collect(t *testing.T) ([]DiskHardware, []RAIDController) {
	t.Helper()
	collectDisks(time.Now())
	deadline := time.Now().Add(15 * time.Second)
	for {
		raidSt.mu.Lock()
		running := raidSt.running
		raidSt.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the round did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return collectDisks(time.Now())
}

func (f *raidFixture) calls(t *testing.T) []string {
	b, err := os.ReadFile(f.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func TestRAIDPassthroughReadsTheDisksBehindAPERC(t *testing.T) {
	f := newRAIDFixture(t)
	disks, ctrls := f.collect(t)

	var names []string
	byName := map[string]DiskHardware{}
	for _, d := range disks {
		names = append(names, d.Device)
		byName[d.Device] = d
	}
	// The PERC's disks follow its volume; the JBOD disk the system sees as
	// sdb (megaraid,2) is listed once, as sdb.
	if want := []string{"sda", "megaraid,0", "megaraid,1", "megaraid,3", "sdb", "sdc", "nvme0n1"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("disks %v, want %v", names, want)
	}
	if byName["sda"].Type != "raid" || byName["sdc"].Type != "raid" || byName["sdb"].Type != "hdd" {
		t.Fatalf("volumes: sda %q, sdc %q, sdb %q", byName["sda"].Type, byName["sdc"].Type, byName["sdb"].Type)
	}
	if byName["sda"].SMARTStatus != "" || byName["sda"].Via != "" || byName["sda"].Serial != "" || byName["sda"].Model != "PERC H730P Mini" {
		t.Fatalf("a volume has no S.M.A.R.T. of its own: %+v", byName["sda"])
	}
	sas := byName["megaraid,0"]
	if sas.Via != "/dev/bus/6" || sas.Model != "SEAGATE ST4000NM0295" || sas.Serial != "ZC1A2B3C" || sas.Firmware != "E004" ||
		sas.Type != "hdd" || sas.SizeBytes != 4000787030016 || sas.SMARTStatus != "passed" ||
		sas.TempC == nil || *sas.TempC != 34 || sas.PowerOnHours == nil || *sas.PowerOnHours != 28123 || sas.Reallocated == nil || *sas.Reallocated != 3 {
		t.Fatalf("SAS disk: %+v", sas)
	}
	if sas.ReadMBps != 0 || sas.UtilPct != 0 {
		t.Fatalf("a disk behind a controller has no IO counters of its own: %+v", sas)
	}
	ssd := byName["megaraid,1"]
	if ssd.Type != "ssd" || ssd.Model != "SAMSUNG MZ7LH960HAJR-00005" || ssd.Firmware != "HXT7404Q" || ssd.WearPct == nil || *ssd.WearPct != 3 || ssd.Reallocated == nil || *ssd.Reallocated != 0 {
		t.Fatalf("SATA SSD: %+v", ssd)
	}
	if asleep := byName["megaraid,3"]; asleep.Via != "/dev/bus/6" || asleep.SMARTStatus != "" || asleep.Model != "" {
		t.Fatalf("a disk asleep at its first read is listed by its number only: %+v", asleep)
	}
	if byName["sdb"].Serial != "WD-WCC4E1234567" || byName["sdb"].SMARTStatus != "passed" {
		t.Fatalf("the JBOD disk is read directly: %+v", byName["sdb"])
	}

	want := []RAIDController{
		{Name: "hpsa", Driver: "hpsa", Volumes: []string{"sdc"}, Passthrough: "unsupported"},
		{Name: "PERC H730P Mini", Driver: "megaraid_sas", Path: "/dev/bus/6", Volumes: []string{"sda"}, Passthrough: "ok"},
	}
	if !reflect.DeepEqual(ctrls, want) {
		t.Fatalf("controllers %+v, want %+v", ctrls, want)
	}

	// Only the read-only questions, and never to a volume.
	if _, err := os.Stat(filepath.Join(f.dir, "volume-asked")); err == nil {
		t.Fatal("smartctl was pointed at a RAID volume")
	}
	allowed := map[string]bool{"--scan": true, "-j": true, "-n": true, "standby": true, "-i": true, "-H": true, "-A": true, "-d": true}
	megaraid := 0
	for _, c := range f.calls(t) {
		for _, a := range strings.Fields(c) {
			if !allowed[a] && !strings.HasPrefix(a, "/dev/") && !strings.HasPrefix(a, "megaraid,") {
				t.Fatalf("smartctl was given %q in %q", a, c)
			}
		}
		if strings.Contains(c, "megaraid,") {
			megaraid++
			if c != "-j -n standby -i -H -A -d "+strings.Fields(c)[7]+" /dev/bus/6" {
				t.Fatalf("unexpected read %q", c)
			}
		}
	}
	if megaraid != 3 {
		t.Fatalf("%d reads through the controller, want 3 (one per disk the system does not see itself)", megaraid)
	}
	for _, c := range f.calls(t) {
		if strings.Contains(c, "megaraid,2 ") {
			t.Fatalf("the JBOD disk was read through the controller as well: %q", c)
		}
	}

	// The next snapshots within raidSmartInterval do not touch the controller.
	n := len(f.calls(t))
	collectDisks(time.Now())
	collectDisks(time.Now())
	for _, c := range f.calls(t)[n:] {
		if strings.Contains(c, "megaraid") || c == "--scan" {
			t.Fatalf("read the controller again before the interval: %q", c)
		}
	}
}

func TestRAIDPassthroughOff(t *testing.T) {
	f := newRAIDFixture(t)
	t.Setenv("RAID_PASSTHROUGH", "off")
	disks, ctrls := f.collect(t)
	for _, d := range disks {
		if d.Via != "" {
			t.Fatalf("read %s through the controller although it is off", d.Device)
		}
	}
	for _, c := range f.calls(t) {
		if strings.Contains(c, "megaraid") || c == "--scan" {
			t.Fatalf("smartctl was asked %q although passthrough is off", c)
		}
	}
	if len(ctrls) != 2 || ctrls[1].Passthrough != "off" || ctrls[1].Volumes[0] != "sda" {
		t.Fatalf("controllers %+v", ctrls)
	}
}

func TestRAIDPassthroughBacksOffAControllerThatHangs(t *testing.T) {
	f := newRAIDFixture(t)
	t.Setenv("FAKE_HANG", "1")
	raidReadTimeout = 300 * time.Millisecond
	start := time.Now()
	disks, ctrls := f.collect(t)
	if time.Since(start) > 8*time.Second {
		t.Fatalf("the hung read was waited for: %s", time.Since(start))
	}
	var pds []string
	for _, d := range disks {
		if d.Via != "" {
			pds = append(pds, d.Device)
		}
	}
	// megaraid,0 answered; megaraid,1 hung and the round stopped there.
	if !reflect.DeepEqual(pds, []string{"megaraid,0"}) {
		t.Fatalf("read through the controller: %v", pds)
	}
	if ctrls[1].Passthrough != "timeout" {
		t.Fatalf("controller: %+v", ctrls[1])
	}
	raidSt.mu.Lock()
	until := raidSt.backoff[6]
	raidSt.due = time.Time{} // a round is due again
	raidSt.mu.Unlock()
	if time.Until(until) < 25*time.Minute {
		t.Fatalf("left alone until %s", until)
	}
	n := len(f.calls(t))
	f.collect(t)
	for _, c := range f.calls(t)[n:] {
		if strings.Contains(c, "megaraid") || c == "--scan" {
			t.Fatalf("a controller that hung was asked again within its back-off: %q", c)
		}
	}
}

func TestRAIDPassthroughNeedsJSON(t *testing.T) {
	f := newRAIDFixture(t)
	t.Setenv("FAKE_OLD", "1")
	disks, ctrls := f.collect(t)
	for _, d := range disks {
		if d.Via != "" {
			t.Fatalf("listed %s from an answer without JSON", d.Device)
		}
	}
	if ctrls[1].Passthrough != "old-smartctl" {
		t.Fatalf("controller: %+v", ctrls[1])
	}
	reads := 0
	for _, c := range f.calls(t) {
		if strings.Contains(c, "megaraid") {
			reads++
		}
	}
	if reads != 1 {
		t.Fatalf("%d reads: the first answer without JSON should end the round", reads)
	}
}

func TestRAIDPassthroughWithoutSmartctl(t *testing.T) {
	f := newRAIDFixture(t)
	if err := os.Remove(filepath.Join(f.dir, "bin", "smartctl")); err != nil {
		t.Fatal(err)
	}
	_, ctrls := f.collect(t)
	if ctrls[1].Passthrough != "no-smartctl" {
		t.Fatalf("controller: %+v", ctrls[1])
	}
}

// A call stuck in the driver (a wedged controller keeps even a killed
// smartctl from ending) holds its round, so nothing else is asked; the
// controller shows as not answering until the call comes back, and its last
// readings stay.
func TestRAIDPassthroughShowsACallThatDoesNotComeBack(t *testing.T) {
	f := newRAIDFixture(t)
	if _, ctrls := f.collect(t); ctrls[1].Passthrough != "ok" {
		t.Fatalf("controller: %+v", ctrls[1])
	}
	n := len(f.calls(t))
	raidSt.mu.Lock()
	raidSt.running = true // the round waits for the call
	raidSt.due = time.Time{}
	raidSt.busy[6] = time.Now().Add(-30 * time.Second)
	raidSt.mu.Unlock()
	if _, ctrls := collectDisks(time.Now()); ctrls[1].Passthrough != "ok" {
		t.Fatalf("a call within its time limit: %+v", ctrls[1])
	}
	raidSt.mu.Lock()
	raidSt.busy[6] = time.Now().Add(-raidStuckAfter - time.Second)
	raidSt.mu.Unlock()
	disks, ctrls := collectDisks(time.Now())
	if ctrls[1].Passthrough != "timeout" {
		t.Fatalf("a stuck call: %+v", ctrls[1])
	}
	behind := 0
	for _, d := range disks {
		if d.Via != "" {
			behind++
		}
	}
	if behind != 3 {
		t.Fatalf("%d disks behind the controller: the last readings should stay", behind)
	}
	if got := f.calls(t)[n:]; len(got) != 0 {
		t.Fatalf("asked while a call was stuck: %q", got)
	}
	raidSt.calling([]int{6}, false)
	raidSt.mu.Lock()
	raidSt.running = false
	raidSt.due = time.Now().Add(time.Hour)
	raidSt.mu.Unlock()
	if _, ctrls := collectDisks(time.Now()); ctrls[1].Passthrough != "ok" {
		t.Fatalf("after the call came back: %+v", ctrls[1])
	}
}

// put writes a file of the fixture (a disk's answer, a process in /proc).
func (f *raidFixture) put(t *testing.T, rel, body string) {
	t.Helper()
	p := filepath.Join(f.dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// again makes a round due and collects, as collect does.
func (f *raidFixture) again(t *testing.T) ([]DiskHardware, []RAIDController) {
	t.Helper()
	raidSt.mu.Lock()
	raidSt.due = time.Time{}
	raidSt.mu.Unlock()
	return f.collect(t)
}

// behindPERC: the disks read through the controller, by name (it takes a
// collection's two results as they come).
func behindPERC(disks []DiskHardware, _ []RAIDController) map[string]DiskHardware {
	out := map[string]DiskHardware{}
	for _, d := range disks {
		if d.Via != "" {
			out[d.Device] = d
		}
	}
	return out
}

// What a failed disk the controller still lists answers: an error, and no
// S.M.A.R.T. data.
const fakeUnreachable = `{"smartctl":{"version":[7,3],"exit_status":2,"messages":[{"string":"Smartctl open device: /dev/bus/6 [megaraid_disk_00] failed: INQUIRY failed","severity":"error"}]}}`

func TestMegaraidJBODAddress(t *testing.T) {
	root := t.TempDir()
	saved := sysBlockDir
	t.Cleanup(func() { sysBlockDir = saved })
	sysBlockDir = root
	for name, addr := range map[string]string{"sdb": "6:0:2:0", "sdd": "6:1:3:0", "sda": "6:2:0:0", "sde": "3:0:1:0"} {
		if err := os.MkdirAll(filepath.Join(root, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../../devices/host/target/"+addr, filepath.Join(root, name, "device")); err != nil {
			t.Fatal(err)
		}
	}
	hosts := map[int]raidHost{6: {no: 6, driver: "megaraid_sas"}, 3: {no: 3, driver: "hpsa"}}
	for name, want := range map[string][3]int{"sdb": {6, 2, 1}, "sdd": {6, 131, 1}, "sda": {0, 0, 0}, "sde": {0, 0, 0}, "nvme0n1": {0, 0, 0}} {
		bus, did, ok := megaraidJBOD(name, hosts)
		if got := [3]int{bus, did, map[bool]int{true: 1}[ok]}; got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
	if no, vol := raidVolumeHost("sda", hosts); no != 6 || !vol {
		t.Errorf("sda is a volume of host 6: %d %v", no, vol)
	}
}

func TestSmartctlPowerNotes(t *testing.T) {
	for _, c := range []struct {
		out               string
		asleep, unchecked bool
	}{
		{fakeAsleep, true, false},
		{fakeSATASSD, false, true},
		{fakeSASDisk, false, false},
		{`{"smartctl":{"messages":[{"string":"Device is in SLEEP mode, exit(2)"}]}}`, true, false},
		{`not json`, false, false},
	} {
		if a, u := smartctlPowerNotes([]byte(c.out)); a != c.asleep || u != c.unchecked {
			t.Errorf("%.60s: asleep %v unchecked %v", c.out, a, u)
		}
	}
}

// A disk that stops answering (one the controller has failed keeps its place
// in the controller's list) shows as not answering after raidNoAnswerAfter
// reads, not with its last readings; it shows as itself again once it
// answers.
func TestRAIDPassthroughDiskThatStopsAnswering(t *testing.T) {
	f := newRAIDFixture(t)
	f.collect(t)
	f.put(t, "pd0.json", fakeUnreachable)
	if d := behindPERC(f.again(t))["megaraid,0"]; d.SMARTStatus != "passed" || d.TempC == nil {
		t.Fatalf("after one unanswered read: %+v", d)
	}
	d := behindPERC(f.again(t))["megaraid,0"]
	if d.SMARTStatus != "no-answer" || d.TempC != nil {
		t.Fatalf("after two unanswered reads: %+v", d)
	}
	// What it is stays, and so do the counters that only grow.
	if d.Serial != "ZC1A2B3C" || d.Model != "SEAGATE ST4000NM0295" || d.Reallocated == nil || *d.Reallocated != 3 {
		t.Fatalf("what the disk is was lost: %+v", d)
	}
	// A disk that does not answer at all (no output) is the same.
	if err := os.Remove(filepath.Join(f.dir, "pd0.json")); err != nil {
		t.Fatal(err)
	}
	if d := behindPERC(f.again(t))["megaraid,0"]; d.SMARTStatus != "no-answer" {
		t.Fatalf("no output at all: %+v", d)
	}
	f.put(t, "pd0.json", fakeSASDisk)
	if d := behindPERC(f.again(t))["megaraid,0"]; d.SMARTStatus != "passed" || d.TempC == nil {
		t.Fatalf("answering again: %+v", d)
	}
}

// A failing verdict holds: an answer without one does not clear it, and a
// failed disk that then goes quiet is still failed.
func TestRAIDPassthroughKeepsAFailingVerdict(t *testing.T) {
	f := newRAIDFixture(t)
	f.put(t, "pd1.json", strings.Replace(fakeSATASSD, `"smart_status":{"passed":true}`, `"smart_status":{"passed":false}`, 1))
	if d := behindPERC(f.collect(t))["megaraid,1"]; d.SMARTStatus != "failed" {
		t.Fatalf("failing: %+v", d)
	}
	f.put(t, "pd1.json", strings.Replace(fakeSATASSD, `"smart_status":{"passed":true},`, "", 1))
	if d := behindPERC(f.again(t))["megaraid,1"]; d.SMARTStatus != "failed" || d.TempC == nil {
		t.Fatalf("an answer without a verdict: %+v", d)
	}
	f.put(t, "pd1.json", fakeUnreachable)
	f.again(t)
	if d := behindPERC(f.again(t))["megaraid,1"]; d.SMARTStatus != "failed" {
		t.Fatalf("failed, then quiet: %+v", d)
	}
}

// A disk that has never answered is not one that stopped: nothing to show
// as not answering, no verdict.
func TestRAIDPassthroughDiskThatNeverAnswered(t *testing.T) {
	f := newRAIDFixture(t)
	f.put(t, "pd0.json", fakeUnreachable)
	f.collect(t)
	f.again(t)
	if d, ok := behindPERC(f.again(t))["megaraid,0"]; !ok || d.SMARTStatus != "" {
		t.Fatalf("never answered: %+v (listed %v)", d, ok)
	}
}

// A controller that had disks and lists none (a list it could not make,
// which smartctl passes over in silence) keeps them as last read, and they
// are not asked; a controller that never listed any has none.
func TestRAIDPassthroughControllerThatListsNone(t *testing.T) {
	f := newRAIDFixture(t)
	f.collect(t)
	t.Setenv("FAKE_SCAN_EMPTY", "1")
	n := len(f.calls(t))
	disks, ctrls := f.again(t)
	if ctrls[1].Passthrough != "error" || len(behindPERC(disks, nil)) != 3 {
		t.Fatalf("controller %+v, %d disks behind it", ctrls[1], len(behindPERC(disks, nil)))
	}
	for _, c := range f.calls(t)[n:] {
		if strings.Contains(c, "megaraid") {
			t.Fatalf("read a disk the controller did not list: %q", c)
		}
	}
	t.Setenv("FAKE_SCAN_EMPTY", "")
	if _, ctrls := f.again(t); ctrls[1].Passthrough != "ok" {
		t.Fatalf("listing again: %+v", ctrls[1])
	}

	g := newRAIDFixture(t)
	t.Setenv("FAKE_SCAN_EMPTY", "1")
	disks, ctrls = g.collect(t)
	if ctrls[1].Passthrough != "ok" || len(behindPERC(disks, nil)) != 0 {
		t.Fatalf("a controller with no disks: %+v", ctrls[1])
	}
}

// A controller that has not answered a round for raidStaleAfter: its disks'
// readings are not shown as current. Within the hour they are.
func TestRAIDPassthroughControllerQuietForAnHour(t *testing.T) {
	f := newRAIDFixture(t)
	f.collect(t)
	for _, c := range []struct {
		ago   time.Duration
		state string
	}{{30 * time.Minute, "timeout"}, {2 * time.Hour, "no-answer"}} {
		raidSt.mu.Lock()
		raidSt.state[6] = "timeout"
		raidSt.okAt[6] = time.Now().Add(-c.ago)
		raidSt.due = time.Now().Add(time.Hour)
		raidSt.mu.Unlock()
		disks, ctrls := collectDisks(time.Now())
		if ctrls[1].Passthrough != c.state {
			t.Fatalf("%s without an answer: %+v", c.ago, ctrls[1])
		}
		for name, d := range behindPERC(disks, nil) {
			if quiet := d.SMARTStatus == "no-answer" && d.TempC == nil; quiet != (c.state == "no-answer") {
				t.Fatalf("%s without an answer: %s %+v", c.ago, name, d)
			}
		}
	}
	// An agent that has just started gives its controllers the hour too.
	raidSt.mu.Lock()
	raidSt.state[6] = "error"
	delete(raidSt.okAt, 6)
	raidSt.born = time.Now().Add(-90 * time.Minute)
	raidSt.mu.Unlock()
	if _, ctrls := collectDisks(time.Now()); ctrls[1].Passthrough != "no-answer" {
		t.Fatalf("no answer since the agent started 90 min ago: %+v", ctrls[1])
	}
}

// While one controller is left alone, no scan is made (a scan asks every
// controller for its list); the others are read from their last list.
func TestRAIDPassthroughNoScanWhileAControllerIsLeftAlone(t *testing.T) {
	f := newRAIDFixture(t)
	f.put(t, "class/scsi_host/host7/proc_name", "megaraid_sas\n")
	f.collect(t)
	raidSt.mu.Lock()
	raidSt.backoff[7] = time.Now().Add(raidBackoff)
	raidSt.mu.Unlock()
	n := len(f.calls(t))
	disks, _ := f.again(t)
	reads := 0
	for _, c := range f.calls(t)[n:] {
		if c == "--scan" || strings.Contains(c, "/dev/bus/7") {
			t.Fatalf("asked while controller 7 is left alone: %q", c)
		}
		if strings.Contains(c, "/dev/bus/6") {
			reads++
		}
	}
	if reads != 3 || len(behindPERC(disks, nil)) != 3 {
		t.Fatalf("%d reads, %d disks behind controller 6", reads, len(behindPERC(disks, nil)))
	}
}

// A round that runs out of time before a controller leaves its state as it
// was, rather than calling it fine.
func TestRAIDPassthroughControllerNotReached(t *testing.T) {
	f := newRAIDFixture(t)
	f.collect(t)
	raidSt.mu.Lock()
	raidSt.state[6] = "error"
	raidSt.mu.Unlock()
	raidRoundBudget = 0
	if _, ctrls := f.again(t); ctrls[1].Passthrough != "error" {
		t.Fatalf("a controller the round did not reach: %+v", ctrls[1])
	}
}

// The first round waits raidFirstRound after the agent starts: an agent
// restarting over and over does not ask the controllers each time.
func TestRAIDPassthroughWaitsAfterTheAgentStarts(t *testing.T) {
	f := newRAIDFixture(t)
	raidSt = newRAIDState()
	collectDisks(time.Now())
	raidSt.mu.Lock()
	running := raidSt.running
	raidSt.mu.Unlock()
	if running || len(f.calls(t)) != 0 && strings.Contains(strings.Join(f.calls(t), "|"), "--scan") {
		t.Fatalf("asked the controllers as the agent started: %q", f.calls(t))
	}
	collectDisks(time.Now().Add(raidFirstRound + time.Second))
	deadline := time.Now().Add(10 * time.Second)
	for {
		raidSt.mu.Lock()
		running = raidSt.running
		raidSt.mu.Unlock()
		if !running {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the round did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !strings.Contains(strings.Join(f.calls(t), "|"), "--scan") {
		t.Fatal("no round after raidFirstRound")
	}
}

func procStat(pid int, comm, state string, ppid int, startTicks int64) string {
	return strconv.Itoa(pid) + " (" + comm + ") " + state + " " + strconv.Itoa(ppid) +
		" 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 " + strconv.FormatInt(startTicks, 10) + " 0 0\n"
}

// No round starts while a smartctl from before (an earlier run of the
// agent, or another tool) has been waiting on a controller for
// raidStuckAfter: another call would only queue behind it.
func TestRAIDPassthroughWaitsForAStrandedSmartctl(t *testing.T) {
	f := newRAIDFixture(t)
	// uptime 100000 s; started 10 minutes ago, its parent long gone.
	f.put(t, "proc/4242/stat", procStat(4242, "smartctl", "D", 1, (100000-600)*100))
	f.put(t, "proc/4242/cmdline", "smartctl\x00-j\x00-d\x00megaraid,0\x00/dev/bus/6\x00")
	_, ctrls := f.collect(t)
	if ctrls[1].Passthrough != "timeout" {
		t.Fatalf("controller: %+v", ctrls[1])
	}
	for _, c := range f.calls(t) {
		if c == "--scan" || strings.Contains(c, "megaraid") {
			t.Fatalf("asked while a call from before waits: %q", c)
		}
	}
	if strandedSmartctl(os.Getpid()) != 4242 {
		t.Fatal("not found")
	}
	for name, stat := range map[string]string{
		"this agent's own call": procStat(4242, "smartctl", "D", os.Getpid(), (100000-600)*100),
		"a call under way":      procStat(4242, "smartctl", "D", 1, (100000-30)*100),
		"one not waiting":       procStat(4242, "smartctl", "S", 1, (100000-600)*100),
		"another program":       procStat(4242, "smartd", "D", 1, (100000-600)*100),
	} {
		f.put(t, "proc/4242/stat", stat)
		if pid := strandedSmartctl(os.Getpid()); pid != 0 {
			t.Errorf("%s counted as stranded", name)
		}
	}
	f.put(t, "proc/4242/stat", procStat(4242, "smartctl", "D", 1, (100000-600)*100))
	f.put(t, "proc/4242/cmdline", "smartctl\x00-a\x00/dev/sda\x00")
	if pid := strandedSmartctl(os.Getpid()); pid != 0 {
		t.Error("a call on a directly attached disk counted as one on a controller")
	}
	// Gone: the controllers are asked again.
	if err := os.RemoveAll(filepath.Join(f.dir, "proc/4242")); err != nil {
		t.Fatal(err)
	}
	if _, ctrls := f.again(t); ctrls[1].Passthrough != "ok" {
		t.Fatalf("after it is gone: %+v", ctrls[1])
	}
}
