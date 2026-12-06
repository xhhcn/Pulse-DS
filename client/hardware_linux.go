//go:build linux
// +build linux

package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Dedicated-server hardware collection, Linux collectors. The collector
// loop, the S.M.A.R.T. parser and the other OS-independent pieces live in
// hardware_common.go; Windows and macOS have their own collectors.
//
// Everything here is best-effort: a source that is missing, unreadable or
// slow is skipped and the rest of the snapshot is still reported. Expensive
// sources (smartctl, lsblk, zpool, nvidia-smi) run at most once per
// hardwareInterval on a background goroutine; the 3 s push loop only reads
// the cached snapshot.

func collectHardware() *HardwareInfo {
	now := time.Now()
	hw := &HardwareInfo{CollectedAt: now.UTC()}
	// A container (an LXC guest on Proxmox, Docker) sees its host's sysfs and
	// much of its /proc: the host's disks, arrays, pools, sensors, GPUs, board
	// and memory modules are not the guest's, yet every container on a host
	// listed them as its own (and raised the host's alerts again).
	guest := inLinuxContainer()
	hw.CPU = collectCPUHardware()
	hw.Memory = collectMemoryHardware(guest)
	hw.Load = collectLoad()
	hw.Filesystems = collectFilesystems(guest)
	hw.Network = collectNetInterfaces(now)
	hw.System = collectSystemHardware(guest)
	if !guest {
		hw.Disks, hw.Controllers = collectDisks(now)
		hw.RAID = parseMdstat(readFile("/proc/mdstat"))
		hw.ZFS = collectZFS()
		hw.Sensors = append(collectSensors(), collectIPMI(now)...)
		hw.GPUs = collectGPUs()
	}
	hwPrevSample = now
	return hw
}

// ---------------------------------------------------------------- sysfs helpers

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func readInt(path string) (int64, bool) {
	v := readFile(path)
	if v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	return n, err == nil
}

// ---------------------------------------------------------------- CPU / memory / load

func collectCPUHardware() *CPUHardware {
	cpu := &CPUHardware{Model: getCPUModel()}
	dirs, _ := filepath.Glob("/sys/devices/system/cpu/cpu[0-9]*/topology")
	packages := map[string]struct{}{}
	cores := map[string]struct{}{}
	for _, d := range dirs {
		pkg := readFile(filepath.Join(d, "physical_package_id"))
		core := readFile(filepath.Join(d, "core_id"))
		if pkg == "" {
			continue
		}
		packages[pkg] = struct{}{}
		cores[pkg+":"+core] = struct{}{}
		cpu.Threads++
	}
	cpu.Sockets = len(packages)
	cpu.Cores = len(cores)
	// Average current frequency across logical CPUs.
	if info := readFile("/proc/cpuinfo"); info != "" {
		var sum float64
		var n int
		for _, line := range strings.Split(info, "\n") {
			if strings.HasPrefix(line, "cpu MHz") {
				if i := strings.Index(line, ":"); i >= 0 {
					if v, err := strconv.ParseFloat(strings.TrimSpace(line[i+1:]), 64); err == nil {
						sum += v
						n++
					}
				}
			}
		}
		if n > 0 {
			cpu.MHz = sum / float64(n)
		}
	}
	if khz, ok := readInt("/sys/devices/system/cpu/cpu0/cpufreq/cpuinfo_max_freq"); ok && khz > 0 {
		cpu.MaxMHz = float64(khz) / 1000
	}
	// The L3 cache: its size, and on a dedicated server how many there are
	// (one per socket, or one per CCX on AMD). A virtual machine's cache
	// topology is whatever its hypervisor made up.
	var l3n int
	cpu.L3Cache, l3n = l3Caches("/sys/devices/system/cpu")
	if l3n > 1 && getVirtualizationType() == "DS" {
		cpu.L3Instances = l3n
	}
	if cpu.Threads == 0 && cpu.Model == "" {
		return nil
	}
	return cpu
}

// l3Caches reads the L3 caches under root (/sys/devices/system/cpu): the
// size of one as the kernel prints it ("16384K") and how many separate ones
// there are, told apart by the CPUs sharing each. Caches of unequal sizes (a
// Ryzen X3D's stacked die beside a plain one) are given as one, their sum. A
// CPU without an L3 reports none, rather than its L2 under the wrong name.
func l3Caches(root string) (string, int) {
	dirs, _ := filepath.Glob(filepath.Join(root, "cpu[0-9]*", "cache", "index[0-9]*"))
	seen := map[string]bool{}
	var sizes []string
	for _, dir := range dirs {
		if readFile(filepath.Join(dir, "level")) != "3" || readFile(filepath.Join(dir, "type")) == "Instruction" {
			continue
		}
		size := readFile(filepath.Join(dir, "size"))
		if size == "" {
			continue
		}
		shared := readFile(filepath.Join(dir, "shared_cpu_list"))
		if shared == "" {
			return size, 0 // no way to tell one cache from another
		}
		if !seen[shared] {
			seen[shared] = true
			sizes = append(sizes, size)
		}
	}
	if len(sizes) == 0 {
		return "", 0
	}
	for _, sz := range sizes[1:] {
		if sz == sizes[0] {
			continue
		}
		var kib int64
		for _, sz := range sizes {
			v, err := strconv.ParseInt(strings.TrimSuffix(sz, "K"), 10, 64)
			if err != nil {
				return sizes[0], 0
			}
			kib += v
		}
		return strconv.FormatInt(kib, 10) + "K", 1
	}
	return sizes[0], len(sizes)
}

// collectMemoryHardware reads the memory's size, its ECC counters and its
// modules; a guest (container) only its size, the rest being its host's.
func collectMemoryHardware(guest bool) *MemoryHardware {
	m := &MemoryHardware{ECCCorrectable: -1, ECCUncorrectable: -1}
	for _, line := range strings.Split(readFile("/proc/meminfo"), "\n") {
		if strings.HasPrefix(line, "MemTotal:") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				if kb, err := strconv.ParseUint(f[1], 10, 64); err == nil {
					m.TotalBytes = kb * 1024
				}
			}
		}
	}
	if guest {
		return m
	}
	// EDAC exposes one directory per memory controller; sum their counters.
	if mcs, _ := filepath.Glob("/sys/devices/system/edac/mc/mc[0-9]*"); len(mcs) > 0 {
		m.ECCSupported = true
		m.ECCCorrectable, m.ECCUncorrectable = 0, 0
		for _, mc := range mcs {
			if v, ok := readInt(filepath.Join(mc, "ce_count")); ok {
				m.ECCCorrectable += v
			}
			if v, ok := readInt(filepath.Join(mc, "ue_count")); ok {
				m.ECCUncorrectable += v
			}
		}
	}
	m.DIMMs = collectDIMMs()
	if !m.ECCSupported {
		for _, d := range m.DIMMs {
			if d.ECC {
				m.ECCSupported = true // modules are ECC even if EDAC has no driver for this chipset
				break
			}
		}
	}
	return m
}

func collectLoad() []float64 {
	f := strings.Fields(readFile("/proc/loadavg"))
	if len(f) < 3 {
		return nil
	}
	out := make([]float64, 0, 3)
	for _, s := range f[:3] {
		v, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return nil
		}
		out = append(out, v)
	}
	return out
}

// ---------------------------------------------------------------- disks

type lsblkDevice struct {
	Name     string        `json:"name"`
	Type     string        `json:"type"`
	Size     interface{}   `json:"size"` // number with -b, string otherwise
	Model    *string       `json:"model"`
	Serial   *string       `json:"serial"`
	Rota     interface{}   `json:"rota"` // bool or "1"/"0"
	Tran     *string       `json:"tran"`
	Children []lsblkDevice `json:"children"`
}

func lsblkSize(v interface{}) uint64 {
	switch t := v.(type) {
	case float64:
		return uint64(t)
	case string:
		n, _ := strconv.ParseUint(t, 10, 64)
		return n
	}
	return 0
}

func lsblkRota(v interface{}) bool {
	switch t := v.(type) {
	case bool:
		return t
	case string:
		return t == "1" || strings.EqualFold(t, "true")
	case float64:
		return t != 0
	}
	return false
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return strings.TrimSpace(*p)
}

func collectDisks(now time.Time) ([]DiskHardware, []RAIDController) {
	out, ok := runCmd("lsblk", "-J", "-b", "-o", "NAME,TYPE,SIZE,MODEL,SERIAL,ROTA,TRAN")
	if !ok {
		return nil, nil
	}
	var parsed struct {
		Blockdevices []lsblkDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &parsed); err != nil {
		return nil, nil
	}
	hosts := raidHosts()
	volumes := map[int][]string{}
	stats := parseDiskstats(readFile("/proc/diskstats"))
	elapsed := 0.0
	if !hwPrevSample.IsZero() {
		elapsed = now.Sub(hwPrevSample).Seconds()
	}
	refreshSMART := hwSmartAt.IsZero() || now.Sub(hwSmartAt) >= smartInterval
	if refreshSMART {
		hwSmartAt = now
	}
	var disks []DiskHardware
	for _, dev := range parsed.Blockdevices {
		if dev.Type != "disk" {
			continue
		}
		name := dev.Name
		if notThisMachinesDisk(name) {
			continue
		}
		d := DiskHardware{Device: name, Model: derefStr(dev.Model), Serial: derefStr(dev.Serial), SizeBytes: lsblkSize(dev.Size)}
		switch {
		case strings.HasPrefix(name, "nvme") || strings.EqualFold(derefStr(dev.Tran), "nvme"):
			d.Type = "nvme"
		case lsblkRota(dev.Rota):
			d.Type = "hdd"
		default:
			d.Type = "ssd"
		}
		if strings.EqualFold(derefStr(dev.Tran), "mmc") || strings.HasPrefix(name, "mmcblk") {
			fillMMC(&d)
		}
		// IO rates from the previous sample of /proc/diskstats.
		if cur, ok := stats[name]; ok {
			if prev, ok := hwPrevDisk[name]; ok && elapsed > 0 && cur.atLeast(prev) {
				d.ReadIOPS = float64(cur.readIOs-prev.readIOs) / elapsed
				d.WriteIOPS = float64(cur.writeIOs-prev.writeIOs) / elapsed
				d.ReadMBps = float64(cur.readSectors-prev.readSectors) * 512 / 1e6 / elapsed
				d.WriteMBps = float64(cur.writeSectors-prev.writeSectors) * 512 / 1e6 / elapsed
				d.UtilPct = float64(cur.ioMs-prev.ioMs) / 10 / elapsed // ms busy per second -> %
				if d.UtilPct > 100 {
					d.UtilPct = 100
				}
			}
			hwPrevDisk[name] = cur
		}
		// A RAID controller's logical volume has no S.M.A.R.T.: the disks
		// behind it are read through the controller (raidDisks), and the
		// volume is not sent smartctl at all.
		if host, isVolume := raidVolumeHost(name, hosts); isVolume {
			// Its "serial" is the volume's WWN, which an operator would take
			// for a disk's: the disks' serials are read through the controller.
			d.Type = "raid"
			d.Serial = ""
			volumes[host] = append(volumes[host], name)
			disks = append(disks, d)
			continue
		}
		cached, ok := hwSmartCache[name]
		if ok && d.Serial != "" && cached.Serial != "" && d.Serial != cached.Serial {
			ok = false // another drive under the same name: read it now
		}
		if ok && !refreshSMART {
			copySMART(&d, cached)
		} else {
			fresh := d
			if applySMART(&fresh, "/dev/"+d.Device) || !ok {
				d = fresh
			} else {
				copySMART(&d, cached) // asleep, or no answer this time: what it said last
			}
			hwSmartCache[name] = d
		}
		disks = append(disks, d)
	}
	return raidDisks(now, disks, hosts, volumes)
}

// virtualBlockPrefixes name block devices lsblk lists as disks that are not
// one of this machine's: loop images, RAM disks, optical drives, a ZFS pool's
// zvols (on a Proxmox host, each VM's disk: a host with twenty VMs listed
// twenty more "disks", none with S.M.A.R.T.), Ceph RBD and NBD mappings, and
// DRBD's replicas of disks listed already.
var virtualBlockPrefixes = []string{"loop", "ram", "zram", "sr", "zd", "rbd", "nbd", "drbd"}

func notThisMachinesDisk(name string) bool {
	for _, p := range virtualBlockPrefixes {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

func parseDiskstats(text string) map[string]diskSample {
	out := map[string]diskSample{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if len(f) < 14 {
			continue
		}
		u := func(i int) uint64 { n, _ := strconv.ParseUint(f[i], 10, 64); return n }
		out[f[2]] = diskSample{readIOs: u(3), readSectors: u(5), writeIOs: u(7), writeSectors: u(9), ioMs: u(12)}
	}
	return out
}

// ---------------------------------------------------------------- filesystems

var realFSTypes = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "zfs": true,
	"f2fs": true, "jfs": true, "reiserfs": true, "vfat": true, "exfat": true, "ntfs": true, "fuseblk": true,
}

// procMountsPath is where the mounts are read (tests point it at a fixture).
var procMountsPath = "/proc/mounts"

// collectFilesystems lists the mounted filesystems. A host leaves out its
// guests' volumes; a guest keeps them, as they are its own: a Proxmox
// container on ZFS storage has its root on rpool/data/subvol-101-disk-0, and
// skipping that left it with no filesystem at all (and no alert when full).
func collectFilesystems(guest bool) []FilesystemInfo {
	var out []FilesystemInfo
	seenDevice := map[string]bool{}
	for _, line := range strings.Split(readFile(procMountsPath), "\n") {
		f := strings.Fields(line)
		if len(f) < 3 || !realFSTypes[f[2]] {
			continue
		}
		device, mount, fstype := f[0], f[1], f[2]
		if strings.HasPrefix(mount, "/snap/") || strings.HasPrefix(mount, "/var/lib/docker/") || (!guest && guestVolume(device, mount)) {
			continue
		}
		// A device mounted several times (bind mounts) is reported once; ZFS
		// datasets are distinct even though they share a pool.
		if fstype != "zfs" {
			if seenDevice[device] {
				continue
			}
			seenDevice[device] = true
		}
		var st syscall.Statfs_t
		if err := syscall.Statfs(mount, &st); err != nil || st.Blocks == 0 {
			continue
		}
		bsize := uint64(st.Bsize)
		total := st.Blocks * bsize
		used := (st.Blocks - st.Bfree) * bsize
		avail := st.Bavail * bsize
		pct := 0.0
		if used+avail > 0 {
			pct = float64(used) / float64(used+avail) * 100 // same basis as df
		}
		out = append(out, FilesystemInfo{Mount: mount, Device: device, FSType: fstype, TotalBytes: total, UsedBytes: used, UsedPct: pct})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Mount < out[j].Mount })
	return out
}

// guestVolumeRe matches a Proxmox guest's ZFS volume: a container's subvolume
// (rpool/data/subvol-101-disk-0) or a template's (basevol-…).
var guestVolumeRe = regexp.MustCompile(`/(?:subvol|basevol)-\d+-disk-\d+$`)

// guestVolume reports a filesystem that holds a guest's storage, not this
// host's: Proxmox mounts each container's ZFS subvolume on the host, and
// LXC's container roots sit under /var/lib/lxc.
func guestVolume(device, mount string) bool {
	return guestVolumeRe.MatchString(device) || strings.HasPrefix(mount, "/var/lib/lxc/")
}

// ---------------------------------------------------------------- RAID / ZFS

var (
	mdHeaderRe   = regexp.MustCompile(`^(md\d+)\s*:\s*(\w+)\s+(?:\((?:auto-)?read-only\)\s+)?(?:(raid\d+|linear|multipath|faulty)\s+)?`)
	mdStatusRe   = regexp.MustCompile(`\[(\d+)/(\d+)\]\s+\[([U_]+)\]`)
	mdProgressRe = regexp.MustCompile(`(recovery|resync|reshape|check)\s*=\s*([\d.]+)%`)
	// "super external:imsm" (or :ddf) heads a container: Intel RST / VROC
	// or DDF metadata holding the member disks. It is inactive by design;
	// its arrays ("super external:/md127/0") are listed on their own.
	mdContainerRe = regexp.MustCompile(`\bsuper external:[^/\s]`)
)

// parseMdstat reads /proc/mdstat, e.g.
//
//	md0 : active raid1 sdb1[1] sda1[0]
//	      1953382464 blocks super 1.2 [2/2] [UU]
//	      [====>................]  recovery = 24.6% (480/1953) finish=12.3min
func parseMdstat(text string) []RAIDArray {
	if text == "" {
		return nil
	}
	var out []RAIDArray
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		m := mdHeaderRe.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		arr := RAIDArray{Name: m[1], State: m[2], Level: m[3]}
		container := false
		// Status and progress live on the following lines until a blank one.
		for j := i + 1; j < len(lines) && strings.TrimSpace(lines[j]) != ""; j++ {
			if mdContainerRe.MatchString(lines[j]) {
				container = true
			}
			if s := mdStatusRe.FindStringSubmatch(lines[j]); s != nil {
				arr.DisksTotal, _ = strconv.Atoi(s[1])
				arr.DisksActive, _ = strconv.Atoi(s[2])
				arr.Degraded = strings.Contains(s[3], "_") || arr.DisksActive < arr.DisksTotal
			}
			// The kernel names what is running: "recovery" rebuilds a member,
			// "resync" and "check" read the array through (a repair shows as
			// a resync), "reshape" changes its layout.
			if p := mdProgressRe.FindStringSubmatch(lines[j]); p != nil {
				if v, err := strconv.ParseFloat(p[2], 64); err == nil {
					arr.RebuildPct = &v
					arr.Sync = p[1]
				}
			}
		}
		if container {
			continue
		}
		if arr.State == "inactive" {
			arr.Degraded = true
		}
		out = append(out, arr)
	}
	return out
}

// collectZFS reads `zpool status` (errors, layout, disks, resilver); where
// that cannot be read, `zpool list` for names and health as before.
func collectZFS() []ZFSPool {
	pools := func() []ZFSPool {
		for _, args := range [][]string{{"status", "-p"}, {"status"}} {
			if out, ok := runCmd("zpool", args...); ok {
				if pools := parseZpoolStatus(string(out)); len(pools) > 0 {
					return pools
				}
			}
		}
		out, ok := runCmd("zpool", "list", "-H", "-o", "name,health")
		if !ok {
			return nil
		}
		var pools []ZFSPool
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.Fields(line)
			if len(f) >= 2 {
				pools = append(pools, ZFSPool{Name: f[0], State: strings.ToUpper(f[1])})
			}
		}
		return pools
	}()
	if len(pools) > 0 {
		if out, ok := runCmd("zpool", "list", "-Hp", "-o", "name,size,allocated,capacity"); ok {
			applyZpoolList(string(out), pools)
		}
	}
	return pools
}

// applyZpoolList adds each pool's size, allocation and fill level from
// `zpool list -Hp -o name,size,allocated,capacity` (tab-separated, exact
// bytes). A dataset's free space is the pool's, so a filesystem on it
// looks nearly empty while its neighbours' volumes fill the pool: only
// the pool says how full it is.
func applyZpoolList(text string, pools []ZFSPool) {
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(strings.TrimSpace(line), "\t")
		if len(f) < 4 {
			continue
		}
		size, err1 := strconv.ParseUint(f[1], 10, 64)
		alloc, err2 := strconv.ParseUint(f[2], 10, 64)
		capPct, err3 := strconv.ParseFloat(strings.TrimSuffix(f[3], "%"), 64)
		if err1 != nil || err2 != nil || err3 != nil || size == 0 {
			continue
		}
		for i := range pools {
			if pools[i].Name == f[0] {
				pools[i].SizeBytes, pools[i].AllocBytes, pools[i].CapPct = size, alloc, capPct
			}
		}
	}
}

// ---------------------------------------------------------------- sensors

func collectSensors() []Sensor {
	var out []Sensor
	hwmons, _ := filepath.Glob("/sys/class/hwmon/hwmon*")
	for _, dir := range hwmons {
		chip := readFile(filepath.Join(dir, "name"))
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			n := e.Name()
			var kind, unit string
			var scale float64
			switch {
			case strings.HasPrefix(n, "temp") && strings.HasSuffix(n, "_input"):
				kind, unit, scale = "temp", "C", 1000
			case strings.HasPrefix(n, "fan") && strings.HasSuffix(n, "_input"):
				kind, unit, scale = "fan", "RPM", 1
			default:
				continue
			}
			raw, ok := readInt(filepath.Join(dir, n))
			if !ok {
				continue
			}
			// A temperature input nothing is wired to reads 0, or a floating
			// register's -128 / +127 °C (a Super I/O chip's spare AUXTIN).
			if kind == "temp" && (raw <= 0 || raw >= 125000) {
				continue
			}
			base := strings.TrimSuffix(n, "_input")
			label := readFile(filepath.Join(dir, base+"_label"))
			if label == "" {
				label = base
			}
			s := Sensor{Chip: chip, Label: label, Kind: kind, Value: float64(raw) / scale, Unit: unit}
			if kind == "temp" {
				if v, ok := readInt(filepath.Join(dir, base+"_max")); ok && v > 0 {
					f := float64(v) / scale
					s.Max = &f
				}
				if v, ok := readInt(filepath.Join(dir, base+"_crit")); ok && v > 0 {
					f := float64(v) / scale
					s.Crit = &f
				}
			}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		// Fall back to the generic thermal zones (ACPI / SoC) when no hwmon
		// chip exposed temperatures.
		zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
		for _, z := range zones {
			if v, ok := readInt(filepath.Join(z, "temp")); ok && v > 0 {
				label := readFile(filepath.Join(z, "type"))
				if label == "" {
					label = filepath.Base(z)
				}
				out = append(out, Sensor{Chip: "thermal", Label: label, Kind: "temp", Value: float64(v) / 1000, Unit: "C"})
			}
		}
	}
	return out
}

// ---------------------------------------------------------------- network

func collectNetInterfaces(now time.Time) []NetInterface {
	entries, err := os.ReadDir("/sys/class/net")
	if err != nil {
		return nil
	}
	elapsed := 0.0
	if !hwPrevSample.IsZero() {
		elapsed = now.Sub(hwPrevSample).Seconds()
	}
	var out []NetInterface
	for _, e := range entries {
		name := e.Name()
		if name == "lo" {
			continue
		}
		base := filepath.Join("/sys/class/net", name)
		_, physical := os.Stat(filepath.Join(base, "device"))
		// A bond, whatever its name, has a bonding directory; the
		// bonding_masters file beside the interfaces is none.
		_, bonding := os.Stat(filepath.Join(base, "bonding"))
		if physical != nil && bonding != nil {
			continue // veth, docker bridges, tunnels
		}
		n := NetInterface{Name: name, SpeedMbps: -1, Duplex: readFile(filepath.Join(base, "duplex")), OperState: readFile(filepath.Join(base, "operstate"))}
		n.AdminState = adminState(readFile(filepath.Join(base, "flags")))
		if mac := strings.ToLower(readFile(filepath.Join(base, "address"))); mac != "" && mac != "00:00:00:00:00:00" {
			n.MAC = mac
		}
		if physical == nil {
			n.Model = nicModel(filepath.Join(base, "device"))
		}
		if v, ok := readInt(filepath.Join(base, "speed")); ok && v > 0 {
			n.SpeedMbps = int(v)
		}
		stat := func(f string) uint64 { v, _ := readInt(filepath.Join(base, "statistics", f)); return uint64(v) }
		n.RxBytes, n.TxBytes = stat("rx_bytes"), stat("tx_bytes")
		n.RxErrors, n.TxErrors = stat("rx_errors"), stat("tx_errors")
		n.RxDropped, n.TxDropped = stat("rx_dropped"), stat("tx_dropped")
		if prev, ok := hwPrevNet[name]; ok && elapsed > 0 && n.RxBytes >= prev.rx && n.TxBytes >= prev.tx {
			n.RxMBps = float64(n.RxBytes-prev.rx) / 1e6 / elapsed
			n.TxMBps = float64(n.TxBytes-prev.tx) / 1e6 / elapsed
		}
		hwPrevNet[name] = netSample{rx: n.RxBytes, tx: n.TxBytes}
		out = append(out, n)
	}
	return out
}

// ---------------------------------------------------------------- GPU / system

// adminState maps /sys/class/net/<if>/flags ("0x1003") to "up" / "down"
// by testing IFF_UP; an unparsable value yields "".
func adminState(flags string) string {
	v, err := strconv.ParseUint(strings.TrimPrefix(strings.TrimSpace(flags), "0x"), 16, 64)
	if err != nil {
		return ""
	}
	if v&1 == 1 {
		return "up"
	}
	return "down"
}

// collectGPUs: NVIDIA through nvidia-smi (shared), AMD through amdgpu sysfs.
func collectGPUs() []GPUInfo {
	return append(collectNvidiaGPUs(), collectAMDGPUs()...)
}

func collectAMDGPUs() []GPUInfo {
	cards, _ := filepath.Glob("/sys/class/drm/card[0-9]*/device")
	var out []GPUInfo
	for _, dev := range cards {
		if readFile(filepath.Join(dev, "vendor")) != "0x1002" {
			continue
		}
		busy, ok := readInt(filepath.Join(dev, "gpu_busy_percent"))
		if !ok {
			continue // legacy radeon driver: no counters
		}
		g := GPUInfo{Name: pciName("0x1002", readFile(filepath.Join(dev, "device"))), UtilPct: float64(busy)}
		if v, ok := readInt(filepath.Join(dev, "mem_info_vram_total")); ok {
			g.MemTotalMB = float64(v) / 1048576
		}
		if v, ok := readInt(filepath.Join(dev, "mem_info_vram_used")); ok {
			g.MemUsedMB = float64(v) / 1048576
		}
		if temps, _ := filepath.Glob(filepath.Join(dev, "hwmon/hwmon*/temp1_input")); len(temps) > 0 {
			if v, ok := readInt(temps[0]); ok {
				g.TempC = float64(v) / 1000
			}
		}
		out = append(out, g)
	}
	return out
}

// collectDisplayAdapters lists every PCI display controller (class 03xx),
// including the BMC's onboard VGA that every server board has, so "no GPU"
// is a positive statement rather than an absence of data.
func collectDisplayAdapters() []string {
	devs, _ := filepath.Glob("/sys/bus/pci/devices/*")
	var out []string
	for _, d := range devs {
		if !strings.HasPrefix(readFile(filepath.Join(d, "class")), "0x03") {
			continue
		}
		out = append(out, pciName(readFile(filepath.Join(d, "vendor")), readFile(filepath.Join(d, "device"))))
	}
	sort.Strings(out)
	return out
}

var (
	pciIDsOnce sync.Once
	pciVendors = map[string]string{} // "1a03" -> "ASPEED Technology, Inc."
	pciDevices = map[string]string{} // "1a03:2000" -> "ASPEED Graphics Family"
)

// loadPCIIDs parses the pci.ids database shipped by pciutils (vendor lines,
// tab-indented device lines; double-tab subsystem lines and the trailing
// class table are skipped).
// pciIDsPaths: where pciutils keeps pci.ids on the distributions we know.
var pciIDsPaths = []string{"/usr/share/misc/pci.ids", "/usr/share/hwdata/pci.ids", "/usr/share/pci.ids"}

func loadPCIIDs() {
	for _, p := range pciIDsPaths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		parsePCIIDs(f)
		f.Close()
		return
	}
}

func parsePCIIDs(r interface{ Read([]byte) (int, error) }) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	vendor := ""
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, "\t\t"):
			continue
		case strings.HasPrefix(line, "C "):
			vendor = "" // class table: nothing below is a vendor
		case strings.HasPrefix(line, "\t"):
			if vendor == "" {
				continue
			}
			if parts := strings.SplitN(strings.TrimSpace(line), "  ", 2); len(parts) == 2 {
				pciDevices[vendor+":"+strings.ToLower(parts[0])] = strings.TrimSpace(parts[1])
			}
		default:
			parts := strings.SplitN(line, "  ", 2)
			if len(parts) == 2 && len(parts[0]) == 4 {
				vendor = strings.ToLower(parts[0])
				pciVendors[vendor] = strings.TrimSpace(parts[1])
			} else {
				vendor = ""
			}
		}
	}
}

// nicModel names a port's controller: by its PCI ids ("Intel I210 Gigabit
// Network Connection"), or by its driver ("igb", "virtio_net", "r8152")
// where those say nothing (no pci.ids on the machine) or it is no PCI
// device (virtio, USB).
func nicModel(dev string) string {
	if sub, err := os.Readlink(filepath.Join(dev, "subsystem")); err == nil && filepath.Base(sub) == "pci" {
		vendor, device := readFile(filepath.Join(dev, "vendor")), readFile(filepath.Join(dev, "device"))
		if vendor != "" && device != "" {
			if name := pciName(vendor, device); !pciRawIDRe.MatchString(name) {
				return name
			}
		}
	}
	if drv, err := os.Readlink(filepath.Join(dev, "driver")); err == nil {
		return filepath.Base(drv)
	}
	return ""
}

// pciRawIDRe matches what pciName gives back for an adapter it cannot name.
var pciRawIDRe = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{4}$`)

// pciName renders "0x1a03"/"0x2000" as "ASPEED Technology ASPEED Graphics Family".
func pciName(vendor, device string) string {
	pciIDsOnce.Do(loadPCIIDs)
	v := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(vendor)), "0x")
	d := strings.TrimPrefix(strings.ToLower(strings.TrimSpace(device)), "0x")
	vendorName, haveVendor := pciVendors[v]
	if name, ok := pciDevices[v+":"+d]; ok {
		// "ASPEED Graphics Family" already names its maker; only prefix the
		// vendor when the device string does not start with it.
		if sv := shortVendor(vendorName); haveVendor && !strings.HasPrefix(strings.ToLower(name), strings.ToLower(strings.Fields(sv)[0])) {
			return sv + " " + name
		}
		return name
	}
	if haveVendor {
		return shortVendor(vendorName) + " " + d
	}
	// Minimal cloud images and stripped server installs ship no pci.ids at
	// all, and "1234:1111" tells an operator nothing. The adapters that turn
	// up on exactly those machines are a short, stable list: the virtual GPUs
	// of the common hypervisors and the VGA cores built into server BMCs.
	if name, ok := pciWellKnown[v+":"+d]; ok {
		return name
	}
	return v + ":" + d
}

var pciWellKnown = map[string]string{
	"1234:1111": "QEMU Standard VGA",
	"1af4:1050": "Red Hat Virtio GPU",
	"15ad:0405": "VMware SVGA II",
	"80ee:beef": "VirtualBox Graphics Adapter",
	"1414:5353": "Microsoft Hyper-V Video",
	"1a03:2000": "ASPEED Graphics Family",
	"102b:0522": "Matrox G200e",
	"102b:0534": "Matrox G200eW",
	"102b:0536": "Matrox G200eH3",
	"102b:0538": "Matrox G200eH",
	"1002:515e": "ATI ES1000",
	"1002:4752": "ATI Rage XL",
}

// shortVendor trims the legal boilerplate pci.ids carries:
// "Advanced Micro Devices, Inc. [AMD/ATI]" -> "AMD/ATI", "NVIDIA Corporation" -> "NVIDIA".
func shortVendor(v string) string {
	if i := strings.Index(v, "["); i >= 0 {
		if j := strings.Index(v[i:], "]"); j > 0 {
			return v[i+1 : i+j]
		}
	}
	for _, suffix := range []string{", Inc.", " Inc.", ", Ltd.", " Corporation", " Corp.", " Co., Ltd."} {
		v = strings.TrimSuffix(v, suffix)
	}
	return strings.TrimSpace(v)
}

// ---------------------------------------------------------------- IPMI (optional)
//
// Fans, power supplies and mainboard voltages of a server sit behind the BMC
// and are only reachable through ipmitool. When it is installed and the
// kernel exposes /dev/ipmi0, the sensor data record is read every
// ipmiInterval and folded into the sensor list; otherwise nothing happens.

const (
	ipmiInterval = 5 * time.Minute
	// Reading the whole sensor repository through the BMC's system
	// interface takes a big server's BMC well over the 8 s other tools get.
	ipmiCmdTimeout = 45 * time.Second
)

var (
	ipmiAt    time.Time // last attempt
	ipmiOKAt  time.Time // last complete read
	ipmiCache []Sensor
)

func collectIPMI(now time.Time) []Sensor {
	if !ipmiAt.IsZero() && now.Sub(ipmiAt) < ipmiInterval {
		return ipmiCache
	}
	ipmiAt = now
	present := false
	for _, dev := range []string{"/dev/ipmi0", "/dev/ipmi/0", "/dev/ipmidev/0"} {
		if _, err := os.Stat(dev); err == nil {
			present = true
			break
		}
	}
	if !present {
		ipmiCache = nil
		return nil
	}
	if out, ok := runCmdFor(ipmiCmdTimeout, "ipmitool", "-c", "sdr", "elist"); ok {
		ipmiCache, ipmiOKAt = parseIPMISDR(string(out)), now
	} else if now.Sub(ipmiOKAt) > 2*ipmiInterval {
		// One read that fails (a BMC busy or resetting) keeps the last
		// readings rather than dropping them and every alert on them; a BMC
		// that stays silent has nothing current to say.
		ipmiCache = nil
	}
	return ipmiCache
}

// parseIPMISDR reads `ipmitool -c sdr elist` CSV. Threshold sensors come as
// four fields (name, reading, unit, the threshold crossed), discrete ones
// as five or more (name, sensor number, "ok", entity, the states
// asserted):
//
//	CPU Temp,29,degrees C,ok
//	FAN1,4800,RPM,ok
//	FAN2,300,RPM,lcr
//	12V,12.448,Volts,ok
//	FAN4,,,ns
//	PS1 Status,c8h,ok,10.1,Presence detected
//	PS2 Status,c9h,ok,10.2,Presence detected, Power Supply AC lost
//	Chassis Intru,AAh,ok,23.1,
//
// A discrete sensor has no thresholds, so ipmitool calls each one "ok";
// its states say how it is (ipmiStateLevel). A power supply is listed
// always, a redundancy sensor too, anything else only when in trouble.
// HP's BMCs put an analog reading in some discrete sensors, which ipmitool
// prints in place of the sensor number (name, reading, unit, "ok", entity,
// the states asserted):
//
//	Power Supply 1,75,Watts,ok,10.1,Presence detected
//
// Names the BMC gives to more than one sensor (Dell's "Temp" for each CPU)
// are numbered in the order the BMC lists them.
func parseIPMISDR(text string) []Sensor {
	// Some BMCs give one name to many sensors: Dell's "Temp" for each CPU,
	// "Status" for each CPU and power supply. A discrete row carries its
	// entity, which tells them apart ("Status (PSU 2)"); a threshold row
	// does not, so those are numbered in the BMC's order, counting the ones
	// without a reading too, so a number stays with its sensor.
	var rows [][]string
	names, thresholdNames := map[string]int{}, map[string]int{}
	for _, line := range strings.Split(text, "\n") {
		f := strings.Split(strings.TrimSpace(line), ",")
		if len(f) < 4 {
			continue
		}
		name := strings.TrimSpace(f[0])
		names[name]++
		if len(f) == 4 {
			thresholdNames[name]++
		}
		rows = append(rows, f)
	}
	nth := map[string]int{}
	var out []Sensor
	for _, f := range rows {
		name := strings.TrimSpace(f[0])
		label := name
		if len(f) == 4 && thresholdNames[name] > 1 {
			nth[name]++
			label = name + " " + strconv.Itoa(nth[name])
		} else if len(f) > 4 && names[name] > 1 {
			label = name + " (" + ipmiEntityLabel(strings.TrimSpace(f[ipmiEntityAt(f)])) + ")"
		}
		if s, ok := ipmiSensor(f, name, label); ok {
			out = append(out, s)
		}
	}
	return out
}

// ipmiPSUNameRe: a power supply named as one, for a BMC that does not file
// it under entity 10 (power supply).
var ipmiPSUNameRe = regexp.MustCompile(`(?i)^(ps|psu|pws)[ _-]?\d|power ?supply`)

// ipmiEntities: short names for the IPMI entity ids sensors are filed under.
var ipmiEntities = map[string]string{
	"3": "CPU", "4": "Disk", "7": "Board", "8": "DIMM", "10": "PSU", "11": "Card", "15": "Backplane",
	"19": "Power unit", "23": "Chassis", "26": "Drive bay", "29": "Fan", "30": "Cooling", "32": "DIMM",
	"40": "Battery", "55": "Inlet",
}

// ipmiEntityRe: an entity id and instance as `sdr elist` prints them.
var ipmiEntityRe = regexp.MustCompile(`^\d+\.\d+$`)

// ipmiEntityAt: the field of a discrete row that holds its entity, one
// further on when the row carries an analog reading (HP).
func ipmiEntityAt(f []string) int {
	if len(f) > 5 && !ipmiEntityRe.MatchString(strings.TrimSpace(f[3])) && ipmiEntityRe.MatchString(strings.TrimSpace(f[4])) {
		return 4
	}
	return 3
}

// ipmiEntityLabel renders an entity ("10.2") as "PSU 2", or as it is.
func ipmiEntityLabel(entity string) string {
	id, inst, ok := strings.Cut(entity, ".")
	if name, known := ipmiEntities[id]; ok && known {
		return name + " " + inst
	}
	return entity
}

func ipmiKindOf(unit string) (string, string) {
	switch u := strings.ToLower(strings.TrimSpace(unit)); {
	case strings.Contains(u, "degrees c"):
		return "temp", "C"
	case u == "rpm":
		return "fan", "RPM"
	case u == "volts":
		return "volt", "V"
	case u == "watts":
		return "power", "W"
	case u == "amps":
		return "current", "A"
	}
	return "", ""
}

// ipmiSensor turns one CSV row into a sensor, or reports there is none to
// list: no reading, a unit that is no measurement, a discrete sensor with
// nothing wrong (other than a power supply or a redundancy sensor).
func ipmiSensor(f []string, name, label string) (Sensor, bool) {
	if len(f) == 4 { // threshold: name, value, unit, status
		status := ipmiThresholdStatus(strings.ToLower(strings.TrimSpace(f[3])))
		if status == "ns" || strings.TrimSpace(f[1]) == "" {
			return Sensor{}, false
		}
		kind, unit := ipmiKindOf(f[2])
		if kind == "" {
			return Sensor{}, false
		}
		v, err := strconv.ParseFloat(strings.TrimSpace(f[1]), 64)
		if err != nil {
			return Sensor{}, false
		}
		return Sensor{Chip: "ipmi", Label: label, Kind: kind, Value: v, Unit: unit, Status: status}, true
	}
	if ipmiEntityAt(f) == 4 { // discrete with an analog reading (HP): a measurement
		status := strings.ToLower(strings.TrimSpace(f[3]))
		if level := ipmiStateLevel(strings.Join(f[5:], ",")); level != "" {
			status = level
		}
		kind, unit := ipmiKindOf(f[2])
		v, err := strconv.ParseFloat(strings.TrimSpace(f[1]), 64)
		if kind == "" || err != nil {
			return Sensor{}, false
		}
		return Sensor{Chip: "ipmi", Label: label, Kind: kind, Value: v, Unit: unit, Status: status}, true
	}
	// discrete: name, sensor number, status, entity, the states asserted
	status := strings.ToLower(strings.TrimSpace(f[2]))
	reading := strings.TrimSpace(strings.Join(f[4:], ","))
	lower := strings.ToLower(reading)
	if status == "ns" || reading == "" || lower == "no reading" || lower == "disabled" {
		return Sensor{}, false
	}
	if level := ipmiStateLevel(reading); level != "" {
		status = level
	}
	if entity := strings.TrimSpace(f[3]); strings.HasPrefix(entity, "10.") || ipmiPSUNameRe.MatchString(name) {
		return Sensor{Chip: "ipmi", Label: label, Kind: "psu", Text: reading, Status: status}, true
	}
	if status == "cr" || status == "nc" || strings.Contains(lower, "redundan") {
		return Sensor{Chip: "ipmi", Label: label, Kind: "state", Text: reading, Status: status}, true
	}
	// Older ipmitool builds put "3500 RPM" style readings here too.
	if fields := strings.Fields(reading); len(fields) >= 2 {
		if kind, unit := ipmiKindOf(strings.Join(fields[1:], " ")); kind != "" {
			if v, err := strconv.ParseFloat(fields[0], 64); err == nil {
				return Sensor{Chip: "ipmi", Label: label, Kind: kind, Value: v, Unit: unit, Status: status}, true
			}
		}
	}
	return Sensor{}, false
}

// ipmiThresholdStatus: `sdr elist` names the side of the threshold crossed
// (lnr/unr non-recoverable, lcr/ucr critical, lnc/unc non-critical, below or
// above); the reading beside it says which side, so only the level is kept.
func ipmiThresholdStatus(s string) string {
	switch s {
	case "lnr", "unr":
		return "nr"
	case "lcr", "ucr":
		return "cr"
	case "lnc", "unc":
		return "nc"
	}
	return s
}

// ipmiStateGrades grades the states a discrete sensor can assert, as
// ipmitool names them (IPMI 2.0 sensor-specific and generic offsets):
// "cr" a failure, "nc" a warning. Anything else (Presence detected, Drive
// Present, Fully Redundant, Transition to OK ...) says nothing is wrong.
var ipmiStateGrades = map[string]string{
	// power supply, power unit
	"failure detected": "cr", "power supply ac lost": "cr", "ac lost or out-of-range": "cr", "ac lost": "cr",
	"predictive failure": "nc", "ac out-of-range but present": "nc", "config error": "nc",
	"config error: vendor mismatch": "nc", "config error: revision mismatch": "nc", "config error: processor missing": "nc",
	"config error: power supply rating mismatch": "nc", "config error: voltage rating mismatch": "nc",
	"soft-power control failure": "nc", "soft power control failure": "nc",
	// redundancy (power supplies, fans)
	"redundancy lost": "cr", "non-redundant: insufficient resources": "cr",
	"redundancy degraded": "nc", "redundancy degraded from fully redundant": "nc", "redundancy degraded from non-redundant": "nc",
	"non-redundant: sufficient from redundant": "nc", "non-redundant: sufficient from insufficient": "nc",
	// processor
	"ierr": "cr", "thermal trip": "cr", "frb1/bist failure": "cr", "frb2/hang in post failure": "cr",
	"frb3/processor startup/init failure": "cr", "sm bios uncorrectable cpu-complex error": "cr",
	"uncorrectable machine check exception": "cr", "configuration error": "nc", "throttled": "nc",
	"correctable machine check error": "nc",
	// memory
	"uncorrectable ecc": "cr", "parity": "cr", "memory scrub failed": "cr", "memory device disabled": "cr",
	"critical overtemperature": "cr", "correctable ecc": "nc", "correctable ecc logging limit reached": "nc",
	// drive slot
	"drive fault": "cr", "in failed array": "cr", "rebuild aborted": "cr",
	"in critical array": "nc", "rebuild in progress": "nc",
	// physical security, event log, buses
	"general chassis intrusion": "nc", "drive bay intrusion": "nc", "i/o card area intrusion": "nc",
	"processor area intrusion": "nc", "fan area intrusion": "nc", "system unplugged from lan": "nc",
	"log full": "nc", "bus uncorrectable error": "cr", "bus fatal error": "cr", "fatal nmi": "cr",
	"undetermined system hardware failure": "cr",
	// generic severity, availability and digital states
	"transition to critical from less severe": "cr", "transition to critical from non-recoverable": "cr",
	"transition to non-recoverable from less severe": "cr", "transition to non-recoverable": "cr",
	"transition to non-critical from ok": "nc", "transition to non-critical from more severe": "nc",
	"transition to degraded": "nc", "install error": "nc", "predictive failure asserted": "nc",
	"limit exceeded": "nc", "performance lags": "nc",
}

// ipmiStateLevel grades the states a discrete sensor asserts ("Presence
// detected, Power Supply AC lost"): "cr", "nc" or "" when none is a fault.
func ipmiStateLevel(states string) string {
	// The one state with a comma of its own.
	states = strings.ReplaceAll(strings.ToLower(states), "out-of-range, but present", "out-of-range but present")
	level := ""
	for _, st := range strings.Split(states, ",") {
		switch ipmiStateGrades[strings.TrimSpace(st)] {
		case "cr":
			return "cr"
		case "nc":
			level = "nc"
		}
	}
	return level
}

// collectSystemHardware reads the kernel, a pending reboot and the machine's
// identity (DMI or device tree) and display adapters; a guest (container) the
// first two only, the rest being its host's.
func collectSystemHardware(guest bool) *SystemHardware {
	s := &SystemHardware{Kernel: readFile("/proc/sys/kernel/osrelease")}
	if _, err := os.Stat("/var/run/reboot-required"); err == nil {
		s.RebootRequired = true
	}
	if guest {
		return s
	}
	s.DisplayAdapters = collectDisplayAdapters()
	s.Vendor = dmiID("sys_vendor")
	s.Product = dmiID("product_name")
	if s.Vendor == "" && s.Product == "" {
		// Device-tree platforms (Raspberry Pi and other ARM boards) have no
		// SMBIOS at all, so /sys/class/dmi/id does not exist and the machine
		// names itself in the device tree instead. The model string already
		// carries the brand ("Raspberry Pi 4 Model B Rev 1.1"), so it becomes
		// the product on its own rather than being split into vendor + model.
		s.Product = deviceTreeModel()
		s.Serial = strings.Trim(readFile("/proc/device-tree/serial-number"), "\x00 ")
	} else {
		s.Serial = dmiID("product_serial")
	}
	if bv, bn := dmiID("board_vendor"), dmiID("board_name"); bn != "" {
		if bv != "" && !strings.HasPrefix(strings.ToLower(bn), strings.ToLower(bv)) && bv != s.Vendor {
			s.Board = bv + " " + bn
		} else {
			s.Board = bn
		}
	}
	if bios := dmiID("bios_version"); bios != "" {
		if date := dmiID("bios_date"); date != "" {
			bios += " (" + date + ")"
		}
		s.BIOS = bios
	}
	return s
}

// deviceTreeModel returns the board name a device-tree platform publishes,
// e.g. "Raspberry Pi 4 Model B Rev 1.1". The kernel NUL-terminates these
// properties, which TrimSpace does not strip.
func deviceTreeModel() string {
	return strings.Trim(readFile("/proc/device-tree/model"), "\x00 ")
}

// fillMMC adds what lsblk cannot report for an SD card or eMMC chip. Their
// identity lives in the card's CID register (exposed as "name" and "serial",
// not the "model" attribute lsblk reads), and calling an SD card an SSD is
// wrong in an inventory: it is the part most likely to wear out.
func fillMMC(d *DiskHardware) {
	base := "/sys/block/" + d.Device + "/device/"
	if d.Model == "" {
		d.Model = readFile(base + "name")
	}
	if d.Serial == "" {
		d.Serial = readFile(base + "serial")
	}
	switch strings.ToUpper(readFile(base + "type")) {
	case "SD":
		d.Type = "sd"
	case "MMC":
		d.Type = "emmc"
	}
	if w, ok := parseMMCLifeTime(readFile(base + "life_time")); ok {
		d.WearPct = &w
	}
}

// parseMMCLifeTime reads the eMMC 5.0 health registers ("0x02 0x01"): each
// area reports its wear in tenths, 0x01 meaning 0-10% consumed and 0x0B
// meaning the reserve is exhausted. The worst area's lower bound is returned
// as a used-percentage, the same quantity the SSD wear rules expect. SD cards
// do not implement this and return no value.
func parseMMCLifeTime(raw string) (float64, bool) {
	var worst uint64
	for _, f := range strings.Fields(raw) {
		v, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(f), "0x"), 16, 8)
		if err != nil || v < 1 || v > 0x0B {
			continue
		}
		if v > worst {
			worst = v
		}
	}
	if worst == 0 {
		return 0, false
	}
	return float64(worst-1) * 10, true
}
