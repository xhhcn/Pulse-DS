package main

import (
	"errors"
	"math"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/shirou/gopsutil/v3/disk"
)

// Disk: df's Use% (used / (used + avail)), ZFS pools counted once, a device
// once however often it is mounted, network and pseudo filesystems left out.
func TestParseDfTotals(t *testing.T) {
	full := `Filesystem     Type     1B-blocks        Used Available Use% Mounted on
udev           devtmpfs 1004453888           0 1004453888   0% /dev
tmpfs          tmpfs     203763712      966656  202797056   1% /run
/dev/vda1      ext4     41555521536 39477743616         0 100% /
tmpfs          tmpfs    1018802176           0 1018802176   0% /dev/shm`
	d, ok := parseDfTotals(full)
	if !ok || d.percent() != 100 || d.info() != "36.77 GiB / 38.7 GiB" {
		t.Fatalf("full ext4 disk: %v%% %q (ok %v), want 100%% as df", d.percent(), d.info(), ok)
	}

	zfs := `Filesystem                 Type        1B-blocks         Used      Available Use% Mounted on
tmpfs                      tmpfs      3354611712      2101248     3352510464   1% /run
rpool/ROOT/ubuntu_k3x1az   zfs      943718400000  12884901888   930833498112   2% /
tmpfs                      tmpfs     16773058560            0    16773058560   0% /dev/shm
bpool/BOOT/ubuntu_k3x1az   zfs        1879048192    268435456     1610612736  15% /boot
/dev/nvme0n1p1             vfat        535801856      6291456      529510400   2% /boot/efi
rpool/USERDATA/root_k3x1az zfs      930833498112       524288   930832973824   1% /root
rpool/data                 zfs     1730000000000 799166501888   930833498112  47% /data`
	d, ok = parseDfTotals(zfs)
	wantUsed := uint64(12884901888 + 524288 + 799166501888 + 268435456 + 6291456)
	wantAvail := uint64(930833498112 + 1610612736 + 529510400)
	if !ok || d.used != wantUsed || d.avail != wantAvail {
		t.Fatalf("ZFS root: used %d avail %d, want %d / %d (each pool's free space once)", d.used, d.avail, wantUsed, wantAvail)
	}
	if p := d.percent(); math.Abs(p-46.54) > 0.01 {
		t.Fatalf("ZFS root: %.2f%%, want 46.54%% (was 1.2%%: the EFI partition alone)", p)
	}

	mixed := `Filesystem          Type   1B-blocks       Used  Available Use% Mounted on
/dev/sda2           btrfs  500000000000 200000000000 300000000000 40% /
/dev/sda2           btrfs  500000000000 200000000000 300000000000 40% /home
/dev/sdb1           ext4   100000000000  10000000000  85000000000 11% /data
nas:/export         nfs4   900000000000 800000000000 100000000000 89% /mnt/nas
/dev/loop3          squashfs  50000000   50000000          0 100% /snap/core/1
overlay             overlay 500000000000 200000000000 300000000000 40% /var/lib/docker/overlay2/x/merged`
	d, ok = parseDfTotals(mixed)
	if !ok || d.used != 210000000000 || d.avail != 385000000000 || d.size != 600000000000 {
		t.Fatalf("btrfs twice, NFS, snap, overlay: %+v", d)
	}

	if _, ok := parseDfTotals("Filesystem Type 1B-blocks Used Available Use% Mounted on\noverlay overlay 100 50 50 50% /"); ok {
		t.Fatal("an overlay root alone is not a local disk: the root fallback reads it")
	}
	if _, ok := parseDfTotals(""); ok {
		t.Fatal("empty df output")
	}
}

func TestParseDfRoot(t *testing.T) {
	d, ok := parseDfRoot("Filesystem     1024-blocks    Used Available Capacity Mounted on\noverlay           40581564 9877516  28618304      26% /\n")
	if !ok || d.used != 9877516*1024 || d.avail != 28618304*1024 || d.size != 40581564*1024 {
		t.Fatalf("root: %+v %v", d, ok)
	}
	if p := d.percent(); math.Abs(p-25.66) > 0.01 {
		t.Fatalf("root: %.2f%%, want df's 26%%", p)
	}
	if _, ok := parseDfRoot("df: /: No such file"); ok {
		t.Fatal("garbage")
	}
}

// Network: device-backed interfaces only; without any (containers), names.
func TestCountedInterfaces(t *testing.T) {
	dir := t.TempDir()
	orig := sysClassNetDir
	sysClassNetDir = dir
	t.Cleanup(func() { sysClassNetDir = orig })
	mk := func(name string, device bool) {
		if err := os.MkdirAll(filepath.Join(dir, name), 0o755); err != nil {
			t.Fatal(err)
		}
		if device {
			if err := os.MkdirAll(filepath.Join(dir, name, "device"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, n := range []string{"eno1", "eno2", "wlan0"} {
		mk(n, true)
	}
	for _, n := range []string{"lo", "bond0", "vmbr0", "fwbr100i0", "fwpr100p0", "fwln100i0", "tap100i0", "eno1.100", "ppp0", "wg0", "docker0", "veth1a2b"} {
		mk(n, false)
	}
	names := []string{"lo", "eno1", "eno2", "wlan0", "bond0", "vmbr0", "fwbr100i0", "fwpr100p0", "fwln100i0", "tap100i0", "eno1.100", "ppp0", "wg0", "docker0", "veth1a2b"}
	got := countedInterfaces(names)
	if len(got) != 3 || !got["eno1"] || !got["eno2"] || !got["wlan0"] {
		t.Fatalf("a Proxmox host with a bond, a VLAN and PPPoE counts its NICs only: %v", got)
	}

	// A container: no device anywhere, so the names decide.
	empty := t.TempDir()
	sysClassNetDir = empty
	got = countedInterfaces([]string{"lo", "eth0", "venet0", "docker0", "bond0"})
	if len(got) != 2 || !got["eth0"] || !got["venet0"] {
		t.Fatalf("container: %v", got)
	}
}

func TestNetRatesPerInterface(t *testing.T) {
	const mib = 1024 * 1024
	prev := map[string]netInterfaceStats{"eth0": {RxBytes: 1000, TxBytes: 2000}, "ppp0": {RxBytes: 50 * mib, TxBytes: 50 * mib}, "eth1": {RxBytes: 10 * mib, TxBytes: 0}}
	cur := map[string]netInterfaceStats{
		"eth0": {RxBytes: 1000 + 6*mib, TxBytes: 2000 + 3*mib}, // 2 MiB/s down, 1 up over 3 s
		"eth1": {RxBytes: 3 * mib, TxBytes: 0},                 // reset: counted from 0 → 1 MiB/s
		"new0": {RxBytes: 900 * mib, TxBytes: 900 * mib},       // appeared: from its next reading
		// ppp0 went away: its counters drop out, the others still count
	}
	in, out := netRates(prev, cur, 3)
	if math.Abs(in-3) > 1e-9 || math.Abs(out-1) > 1e-9 {
		t.Fatalf("rates %v / %v MiB/s, want 3 / 1", in, out)
	}
	if in, out := netRates(nil, cur, 3); in != 0 || out != 0 {
		t.Fatal("no previous reading: 0")
	}
}

func TestReadLinuxInterfaces(t *testing.T) {
	f := filepath.Join(t.TempDir(), "dev")
	data := `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1234567     100    0    0    0     0          0         0  1234567     100    0    0    0     0       0          0
  eth0: 98765432100 5000    0    0    0     0          0         0 12345678901 4000    0    0    0     0       0          0
`
	if err := os.WriteFile(f, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := procNetDevPath
	procNetDevPath = f
	t.Cleanup(func() { procNetDevPath = orig })
	all, ok := readLinuxInterfaces()
	if !ok || len(all) != 2 || all["eth0"].RxBytes != 98765432100 || all["eth0"].TxBytes != 12345678901 {
		t.Fatalf("parsed %+v", all)
	}
}

func TestIsOtherVirtualInterface(t *testing.T) {
	for _, n := range []string{"lo0", "lo", "utun3", "awdl0", "llw0", "bridge0", "gif0", "stf0", "anpi1", "Loopback Pseudo-Interface 1", "vEthernet (WSL)", "isatap.{1234}", "Teredo Tunneling Pseudo-Interface"} {
		if !isOtherVirtualInterface(n) {
			t.Errorf("%q should not be counted", n)
		}
	}
	for _, n := range []string{"en0", "en1", "Ethernet", "Ethernet 2", "Wi-Fi", "Local Area Connection", "Local Area Connection* 2"} {
		if isOtherVirtualInterface(n) {
			t.Errorf("%q should be counted", n)
		}
	}
}

// Memory in a container: the whole page cache less shmem is reclaimable.
func TestMemoryStatReclaimable(t *testing.T) {
	v2 := "anon 20971520\nfile 262144000\nshmem 10485760\nslab_reclaimable 4194304\nactive_file 209715200\ninactive_file 52428800\n"
	if got := memoryStatReclaimable(v2); got != 262144000-10485760+4194304 {
		t.Fatalf("v2: %d", got)
	}
	v1 := "cache 300000000\nshmem 1000000\ninactive_file 1000\nslab_reclaimable 0\ntotal_cache 300000000\ntotal_shmem 1000000\ntotal_inactive_file 1000\ntotal_slab_reclaimable 5000\n"
	if got := memoryStatReclaimable(v1); got != 300000000-1000000+5000 {
		t.Fatalf("v1 hierarchical (total_ values, never both): %d", got)
	}
	v1plain := "cache 300000000\nshmem 1000000\ninactive_file 1000\nslab_reclaimable 7000\n"
	if got := memoryStatReclaimable(v1plain); got != 300000000-1000000+7000 {
		t.Fatalf("v1: %d", got)
	}
	old := "inactive_file 4096\nslab_reclaimable 1024\n"
	if got := memoryStatReclaimable(old); got != 4096+1024 {
		t.Fatalf("no cache key: inactive_file as before: %d", got)
	}
	if got := memoryStatReclaimable("file 100\nshmem 500\n"); got != 0 {
		t.Fatalf("shmem above the cache: %d", got)
	}
}

// Memory on a ZFS host: the ARC is not counted as used; in a container it is
// the host's and stays.
func TestProcMeminfoZFSARC(t *testing.T) {
	dir := t.TempDir()
	meminfo := filepath.Join(dir, "meminfo")
	arc := filepath.Join(dir, "arcstats")
	if err := os.WriteFile(meminfo, []byte("MemTotal:       16777216 kB\nMemFree:          524288 kB\nMemAvailable:    2097152 kB\nBuffers:           10240 kB\nCached:          1048576 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(arc, []byte("13 1 0x01 123 33456 1234 5678\nname                            type data\nhits                            4    123456\nsize                            4    10737418240\nc_max                           4    16000000000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	origM, origA, origC := procMeminfoPath, zfsARCStatsPath, inLinuxContainer
	t.Cleanup(func() { procMeminfoPath, zfsARCStatsPath, inLinuxContainer = origM, origA, origC })
	procMeminfoPath, zfsARCStatsPath = meminfo, arc

	inLinuxContainer = func() bool { return false }
	used, total, ok := procMeminfo()
	if !ok || total != 16777216 || used != 16777216-2097152-10485760 {
		t.Fatalf("host: used %d of %d (%v), want 14 GiB less the 10 GiB ARC", used, total, ok)
	}
	inLinuxContainer = func() bool { return true }
	if used, _, _ := procMeminfo(); used != 16777216-2097152 {
		t.Fatalf("container: used %d, the host's ARC must stay", used)
	}
	zfsARCStatsPath = filepath.Join(dir, "none")
	inLinuxContainer = func() bool { return false }
	if used, _, _ := procMeminfo(); used != 16777216-2097152 {
		t.Fatalf("no ZFS: used %d", used)
	}
	if err := os.WriteFile(meminfo, []byte("MemTotal: 0 kB\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, total, ok := procMeminfo(); !ok || total != 0 {
		t.Fatal("zeroed meminfo: readable, total 0")
	}
	procMeminfoPath = filepath.Join(dir, "missing")
	if _, _, ok := procMeminfo(); ok {
		t.Fatal("unreadable meminfo")
	}
}

func TestWindowsDriveTotals(t *testing.T) {
	parts := []disk.PartitionStat{{Mountpoint: "C:"}, {Mountpoint: "D:"}, {Mountpoint: "E:"}, {Mountpoint: "Z:"}, {Mountpoint: "c:"}, {Mountpoint: `\\?\Volume{x}\`}}
	usage := map[string]*disk.UsageStat{
		"C:": {Total: 100, Used: 60, Free: 40},
		"E:": {Total: 50, Used: 50, Free: 0}, // a mounted ISO: always full
		"Z:": {Total: 1000, Used: 10, Free: 990},
	}
	usageOf := func(mp string) (*disk.UsageStat, error) {
		if u, ok := usage[mp]; ok {
			return u, nil
		}
		return nil, errors.New("the device is not ready") // D: a locked BitLocker volume
	}
	fixed := func(mp string) bool { return mp == "C:" || mp == "D:" } // E: CD-ROM, Z: network
	got := windowsDriveTotals(parts, usageOf, fixed)
	if got != (diskTotals{used: 60, avail: 40, size: 100}) {
		t.Fatalf("got %+v: only C: counts (D: unreadable, E: an ISO, Z: a share; c: is C: again)", got)
	}
	if got := windowsDriveTotals(parts, usageOf, func(string) bool { return true }); got.size != 1150 {
		t.Fatalf("an unreadable drive must not zero the others: %+v", got)
	}
}

// Proxmox with ZFS: the pool counts whole (its zvols hold the VMs' disks and
// no df row shows them); where zfs list cannot be read, its df rows count.
func TestMergeDiskTotalsZFSPools(t *testing.T) {
	df := `Filesystem           Type        1B-blocks        Used     Available Use% Mounted on
udev                 devtmpfs  33650495488           0   33650495488   0% /dev
rpool/ROOT/pve-1     zfs      913330434048  11811160064  901519273984   2% /
rpool                zfs      901519405056      131072  901519273984   1% /rpool
rpool/var-lib-vz     zfs      901519536128      262144  901519273984   1% /var/lib/vz
rpool/data           zfs      901519405056      131072  901519273984   1% /rpool/data
rpool/data/subvol-101-disk-0 zfs 8589934592  2147483648    6442450944  25% /rpool/data/subvol-101-disk-0
/dev/sdc1            ext4     1966736678912 983368339456 883367587840 53% /mnt/backup`
	devices, pools := parseDfRows(df, nil, false)
	if devices.size != 1966736678912 || len(pools) != 1 {
		t.Fatalf("devices %+v pools %v", devices, pools)
	}
	zfs := parseZFSList("rpool\t1012000000000\t901519273984\n")
	got := mergeDiskTotals(devices, pools, zfs, diskTotals{})
	if got.used != 1012000000000+983368339456 || got.avail != 901519273984+883367587840 {
		t.Fatalf("whole pool: %+v", got)
	}
	if p := got.percent(); math.Abs(p-52.78) > 0.01 {
		t.Fatalf("whole pool: %.2f%%, want 52.78%%", p)
	}
	// zfs list unreadable (a container): the df rows.
	got = mergeDiskTotals(devices, pools, nil, diskTotals{})
	if got.used != 11811160064+131072+262144+131072+2147483648+983368339456 {
		t.Fatalf("df rows: %+v", got)
	}
	if p := got.percent(); math.Abs(p-35.85) > 0.01 {
		t.Fatalf("df rows: %.2f%%, want 35.85%% (the VMs' zvols left out)", p)
	}
	// A pool df does not show (mountpoint=none, only zvols) still counts.
	zfs = parseZFSList("rpool\t1012000000000\t901519273984\nvmdata\t3000000000000\t1000000000000\n")
	if got = mergeDiskTotals(devices, pools, zfs, diskTotals{}); got.size != 1012000000000+901519273984+4000000000000+1966736678912 {
		t.Fatalf("unmounted pool: %+v", got)
	}
	// A zvol formatted and mounted on the host: its pool's USED holds it.
	withZvol := df + "\n/dev/zd16            ext4       52710469632 10737418240 39268466688  22% /srv/scratch"
	if d, _ := parseDfRows(withZvol, nil, true); d.size != 1966736678912 {
		t.Fatalf("zvol counted again beside its pool: %+v", d)
	}
	if d, _ := parseDfRows(withZvol, nil, false); d.size != 1966736678912+52710469632 {
		t.Fatalf("zvol without zfs list: %+v", d)
	}
	if parseZFSList("") != nil || parseZFSList("cannot open 'x': dataset does not exist\n") != nil {
		t.Fatal("no pools")
	}
	if z := parseZFSList("rpool/data\t1\t2\n"); z != nil {
		t.Fatalf("only pools' root datasets: %v", z)
	}
}

// Proxmox with LVM: the thin pool counts by its data, a thin volume mounted
// here is not counted again, the root volume counts through df.
func TestParseLVMThin(t *testing.T) {
	lvs := `  pve|data|twi-aotz--|1585388404736|62.50
  pve|root|-wi-ao----|103079215104|
  pve|swap|-wi-ao----|8589934592|
  pve|vm-100-disk-0|Vwi-aotz--|34359738368|45.67
  pve|vm-101-disk-0|Vwi-a-tz--|8589934592|12,5
  my-vg|thin-store|twi-aotz--|1000000000000|0,00
  my-vg|ct-200|Vwi-aotz--|4294967296|10.00`
	thin, volumes := parseLVMThin(lvs)
	if thin.size != 1585388404736+1000000000000 || thin.used != 990867752960 || thin.avail != thin.size-thin.used {
		t.Fatalf("thin pools: %+v", thin)
	}
	for _, v := range []string{"/dev/mapper/pve-vm--100--disk--0", "/dev/pve/vm-101-disk-0", "/dev/mapper/my--vg-ct--200"} {
		if !volumes[v] {
			t.Errorf("%s is a thin volume", v)
		}
	}
	if volumes["/dev/mapper/pve-root"] || volumes["/dev/mapper/pve-data"] {
		t.Fatalf("root and the pool are not thin volumes: %v", volumes)
	}
	df := `Filesystem                         Type 1B-blocks       Used   Available Use% Mounted on
/dev/mapper/pve-root               ext4 100861726720 9395240960 86307151872  10% /
/dev/sda2                          vfat   535805952     360448   535445504   1% /boot/efi
/dev/mapper/my--vg-ct--200         ext4  4160421888  413306880  3531329536  11% /var/lib/lxc/200/rootfs`
	devices, _ := parseDfRows(df, volumes, false)
	got := mergeDiskTotals(devices, nil, nil, thin)
	if got.used != 9395240960+360448+990867752960 || got.size != 100861726720+535805952+2585388404736 {
		t.Fatalf("root + EFI + thin pools: %+v", got)
	}
	if p := got.percent(); math.Abs(p-37.30) > 0.01 {
		t.Fatalf("%.2f%%, want 37.30%% (the root volume alone read 10%%)", p)
	}
	if thin, volumes := parseLVMThin("  WARNING: Not using device /dev/sdb\n"); thin != (diskTotals{}) || len(volumes) != 0 {
		t.Fatal("no thin pools")
	}
}

func TestParseZpoolStatus(t *testing.T) {
	healthy := `  pool: rpool
 state: ONLINE
  scan: scrub repaired 0B in 00:00:42 with 0 errors on Sun Nov  9 00:24:43 2026
config:

	NAME                                 STATE     READ WRITE CKSUM
	rpool                                ONLINE       0     0     0
	  mirror-0                           ONLINE       0     0     0
	    nvme-eui.0025385a81b0b4a5-part3  ONLINE       0     0     0
	    nvme-eui.0025385a81b0b4a6-part3  ONLINE       0     0     0

errors: No known data errors

  pool: tank
 state: DEGRADED
status: One or more devices is currently being resilvered.  The pool will
	continue to function, possibly in a degraded state.
action: Wait for the resilver to complete.
  scan: resilver in progress since Mon Dec  1 10:00:00 2026
	1.23T / 4.56T scanned at 500M/s, 600G / 4.56T issued at 250M/s
	300G resilvered, 13.16% done, 04:20:00 to go
config:

	NAME              STATE     READ WRITE CKSUM
	tank              DEGRADED     0     0     0
	  raidz2-0        DEGRADED     0     0     0
	    sda           ONLINE       0     0     2
	    replacing-1   DEGRADED     0     0     0
	      sdb         FAULTED      3   100     0  too many errors
	      sdc         ONLINE       0     0     0  (resilvering)
	    sdd           ONLINE       0     0     0
	    sde           ONLINE       0     0     0
	  raidz2-1        ONLINE       0     0     0
	    sdf           ONLINE       0     0     0
	    sdg           ONLINE       0     0     0
	    sdh           ONLINE       0     0     0
	    sdi           ONLINE       0     0     0
	logs
	  nvme0n1p1       ONLINE       0     0     0
	cache
	  nvme0n1p2       ONLINE       0     0     0
	spares
	  sdj             AVAIL

errors: 2 data errors, use '-v' for a list

  pool: scratch
 state: ONLINE
config:

	NAME        STATE     READ WRITE CKSUM
	scratch     ONLINE       0     0     0
	  sdk       ONLINE       0     0  1.2K
	  sdl       ONLINE       0     0     0

errors: No known data errors
`
	pools := parseZpoolStatus(healthy)
	if len(pools) != 3 {
		t.Fatalf("pools: %+v", pools)
	}
	r := pools[0]
	if r.Name != "rpool" || r.State != "ONLINE" || r.Errors != 0 || r.Layout != "mirror" || r.DevicesTotal != 2 || r.DevicesOnline != 2 || r.RebuildPct != nil {
		t.Fatalf("rpool: %+v", r)
	}
	tk := pools[1]
	if tk.Name != "tank" || tk.State != "DEGRADED" || tk.Layout != "raidz2 ×2" || tk.DevicesTotal != 9 || tk.DevicesOnline != 8 {
		t.Fatalf("tank: %+v", tk)
	}
	if tk.Errors != 2+3+100+2 || tk.RebuildPct == nil || *tk.RebuildPct != 13.16 {
		t.Fatalf("tank errors %d resilver %v, want 107 and 13.16 %%", tk.Errors, tk.RebuildPct)
	}
	s := pools[2]
	if s.Layout != "stripe" || s.Errors != 1200 || s.DevicesTotal != 2 || s.DevicesOnline != 2 {
		t.Fatalf("scratch: %+v", s)
	}
	if got := parseZpoolStatus("no pools available\n"); len(got) != 0 {
		t.Fatalf("no pools: %+v", got)
	}
	unavail := "  pool: gone\n state: UNAVAIL\nstatus: One or more devices could not be opened.\n"
	if got := parseZpoolStatus(unavail); len(got) != 1 || got[0].State != "UNAVAIL" || got[0].Layout != "" {
		t.Fatalf("unavailable pool: %+v", got)
	}
	draid := "  pool: big\n state: ONLINE\nconfig:\n\n\tNAME                  STATE     READ WRITE CKSUM\n\tbig                   ONLINE       0     0     0\n\t  draid2:4d:1s:7c-0   ONLINE       0     0     0\n\t    sda               ONLINE       0     0     0\n\t    sdb               ONLINE       0     0     0\n\tspares\n\t  draid2-0-0          AVAIL\n"
	if got := parseZpoolStatus(draid); len(got) != 1 || got[0].Layout != "draid2" || got[0].DevicesTotal != 2 {
		t.Fatalf("draid: %+v", got)
	}
	// A dRAID sequential rebuild names its vdev in the scan line.
	rebuild := "  pool: big\n state: DEGRADED\n  scan: resilver (draid2:4d:1s:7c-0) in progress since Tue Dec  2 09:00:00 2026\n\t2.10T / 8.00T scanned at 1.2G/s, 2.10T / 8.00T issued at 1.2G/s\n\t180G resilvered, 26.25% done, 01:22:00 to go\nconfig:\n\n\tNAME                  STATE     READ WRITE CKSUM\n\tbig                   DEGRADED     0     0     0\n\t  draid2:4d:1s:7c-0   DEGRADED     0     0     0\n\t    sda               ONLINE       0     0     0\n\t    sdb               FAULTED      0     0     0\n"
	if got := parseZpoolStatus(rebuild); len(got) != 1 || got[0].RebuildPct == nil || *got[0].RebuildPct != 26.25 {
		t.Fatalf("draid rebuild: %+v", got)
	}
	done := "  pool: big\n state: ONLINE\n  scan: resilvered 180G in 01:22:00 with 0 errors on Tue Dec  2 10:22:00 2026\nconfig:\n\n\tNAME        STATE     READ WRITE CKSUM\n\tbig         ONLINE       0     0     0\n\t  sda       ONLINE       0     0     0\n"
	if got := parseZpoolStatus(done); len(got) != 1 || got[0].RebuildPct != nil {
		t.Fatalf("finished resilver: %+v", got)
	}
}

// A Proxmox host is named as the product it runs, not as Debian.
func TestProxmoxProduct(t *testing.T) {
	dir := t.TempDir()
	orig := proxmoxMarkers
	t.Cleanup(func() { proxmoxMarkers = orig })
	pve, pbs := filepath.Join(dir, "pveversion"), filepath.Join(dir, "proxmox-backup-manager")
	proxmoxMarkers = []struct{ path, name string }{{pve, "Proxmox VE"}, {pbs, "Proxmox Backup Server"}}
	if got := proxmoxProduct(); got != "" {
		t.Fatalf("plain Debian: %q", got)
	}
	if err := os.WriteFile(pbs, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := proxmoxProduct(); got != "Proxmox Backup Server" {
		t.Fatalf("PBS: %q", got)
	}
	if err := os.WriteFile(pve, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := proxmoxProduct(); got != "Proxmox VE" {
		t.Fatalf("PVE with PBS beside it: %q", got)
	}
}

// An LXC guest on Proxmox 7+: cgroup v2 in a namespace of its own shows no
// container path, but systemd records the container it runs in.
func TestDetectLinuxContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	if os.Getenv("container") != "" {
		t.Skip("running in a container")
	}
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	o1, o2, o3, o4 := dockerEnvPath, systemdContainerPath, pid1EnvironPath, cgroupPaths
	t.Cleanup(func() { dockerEnvPath, systemdContainerPath, pid1EnvironPath, cgroupPaths = o1, o2, o3, o4 })
	dockerEnvPath = filepath.Join(dir, "none")
	systemdContainerPath = filepath.Join(dir, "none")
	pid1EnvironPath = write("host-environ", "HOME=/\x00TERM=linux\x00")
	cgroupPaths = []string{write("host-cgroup", "0::/init.scope\n")}
	if detectLinuxContainer() {
		t.Fatal("a host with cgroup v2")
	}
	pid1EnvironPath = write("lxc-environ", "container=lxc\x00TERM=linux\x00")
	if !detectLinuxContainer() {
		t.Fatal("LXC: container=lxc in PID 1's environment")
	}
	pid1EnvironPath = filepath.Join(dir, "none")
	systemdContainerPath = write("container", "lxc\n")
	if !detectLinuxContainer() {
		t.Fatal("LXC: systemd's /run/systemd/container")
	}
	systemdContainerPath = filepath.Join(dir, "none")
	cgroupPaths = []string{write("v1-cgroup", "12:memory:/lxc/101\n")}
	if !detectLinuxContainer() {
		t.Fatal("LXC on cgroup v1")
	}
}

// A container lists none of its host's disks, sensors, GPUs, board or memory
// modules; its CPU, memory size, load and filesystems stay.
func TestCollectHardwareInAContainer(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	orig := inLinuxContainer
	t.Cleanup(func() { inLinuxContainer = orig })
	inLinuxContainer = func() bool { return true }
	hw := collectHardware()
	if hw.Disks != nil || hw.RAID != nil || hw.ZFS != nil || hw.Sensors != nil || hw.GPUs != nil {
		t.Fatalf("host hardware in a container: disks %v raid %v zfs %v sensors %d gpus %v", hw.Disks, hw.RAID, hw.ZFS, len(hw.Sensors), hw.GPUs)
	}
	if hw.System == nil || hw.System.Kernel == "" || hw.System.Vendor != "" || hw.System.Product != "" || hw.System.Board != "" || hw.System.BIOS != "" || hw.System.Serial != "" || hw.System.DisplayAdapters != nil {
		t.Fatalf("system: %+v", hw.System)
	}
	if hw.Memory == nil || hw.Memory.TotalBytes == 0 || hw.Memory.DIMMs != nil || hw.Memory.ECCSupported {
		t.Fatalf("memory: %+v", hw.Memory)
	}
	if hw.CPU == nil || hw.Load == nil {
		t.Fatalf("cpu %v load %v", hw.CPU, hw.Load)
	}
}

// TCPing: every probe of a round is stamped when its dial starts, so a lost
// probe lands with the rest of its round, not when its timeout ran out.
func TestMeasureTCPingOnceStampsDialStart(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	pendingTCPingResultsMu.Lock()
	saved := pendingTCPingResults
	pendingTCPingResults = nil
	pendingTCPingResultsMu.Unlock()
	t.Cleanup(func() {
		pendingTCPingResultsMu.Lock()
		pendingTCPingResults = saved
		pendingTCPingResultsMu.Unlock()
	})

	lost := "192.0.2.1:9" // TEST-NET-1: no answer, the dial times out
	before := time.Now()
	measureTCPingOnce([]string{ln.Addr().String(), lost})
	took := time.Since(before)
	pendingTCPingResultsMu.Lock()
	res := append([]ClientTCPingResult(nil), pendingTCPingResults...)
	pendingTCPingResultsMu.Unlock()
	if len(res) != 2 {
		t.Fatalf("%d results", len(res))
	}
	var okAt, lostAt time.Time
	var lostResult ClientTCPingResult
	for _, r := range res {
		if strings.HasPrefix(r.Target, "127.0.0.1") {
			okAt = r.MeasuredAt
		} else {
			lostAt, lostResult = r.MeasuredAt, r
		}
	}
	if took < 2*time.Second && !lostResult.Skipped {
		t.Skipf("the lost target did not time out here (%v, %+v)", took, lostResult)
	}
	if d := lostAt.Sub(okAt); d > 200*time.Millisecond || d < -200*time.Millisecond {
		t.Fatalf("lost probe stamped %v after the answered one (the round took %v); want both at the dial start", d, took)
	}
}

// A tool run as root must be one only root can change: not Homebrew's, which
// belongs to the Mac's user.
func TestRootOnlyPath(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() != 0 {
		t.Skip("needs root on a Unix")
	}
	dir := t.TempDir() // under a sticky, world-writable temp dir
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	tool := filepath.Join(dir, "smartctl")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if rootOnlyPath(tool) {
		t.Fatal("a tool under /tmp (writable by all) must not run as root")
	}
	if !rootOnlyPath("/bin/sh") {
		t.Fatal("/bin/sh belongs to root")
	}
	// A root-owned tree on its own: a user-owned directory or a writable
	// file in it is refused.
	if fi, err := os.Stat("/root"); err != nil || fi.Mode().Perm()&0o022 != 0 {
		t.Skip("no /root, or it is writable by others here")
	}
	base := "/root/.pulse-ds-toolpath-test"
	t.Cleanup(func() { os.RemoveAll(base) })
	os.RemoveAll(base)
	bin := filepath.Join(base, "bin")
	if err := os.MkdirAll(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(base, 0o755); err != nil {
		t.Fatal(err)
	}
	tool = filepath.Join(bin, "smartctl")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !rootOnlyPath(tool) {
		t.Fatal("root's own copy")
	}
	link := filepath.Join(bin, "link")
	if err := os.Symlink(tool, link); err != nil {
		t.Fatal(err)
	}
	if !rootOnlyPath(link) {
		t.Fatal("a symlink to root's copy")
	}
	if err := os.Chmod(tool, 0o775); err != nil {
		t.Fatal(err)
	}
	if rootOnlyPath(tool) {
		t.Fatal("group-writable tool")
	}
	if err := os.Chmod(tool, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(bin, 65534, 65534); err != nil {
		t.Fatal(err)
	}
	if rootOnlyPath(tool) {
		t.Fatal("a tool in a directory another user owns (Homebrew's)")
	}
}
