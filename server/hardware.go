package main

import (
	"encoding/json"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Hardware health model for dedicated servers.
//
// Agents attach an optional "hardware" object to every push. It is a latest
// snapshot (collected every ~60 s on the agent), stored verbatim on the
// SystemMetric, and evaluated server-side into a single Health verdict plus a
// human-readable issue list so every viewer sees the same judgement. All
// fields are optional: an agent that cannot read a source simply omits it.

type HardwareInfo struct {
	CollectedAt time.Time        `json:"collected_at"`
	CPU         *CPUHardware     `json:"cpu,omitempty"`
	Memory      *MemoryHardware  `json:"memory,omitempty"`
	Load        []float64        `json:"load,omitempty"` // 1, 5, 15 minute averages
	Disks       []DiskHardware   `json:"disks,omitempty"`
	Filesystems []FilesystemInfo `json:"filesystems,omitempty"`
	RAID        []RAIDArray      `json:"raid,omitempty"`
	ZFS         []ZFSPool        `json:"zfs,omitempty"`
	Sensors     []Sensor         `json:"sensors,omitempty"`
	Network     []NetInterface   `json:"network,omitempty"`
	GPUs        []GPUInfo        `json:"gpus,omitempty"`
	System      *SystemHardware  `json:"system,omitempty"`
	// Hardware RAID controllers (agents 1.1.2+). Their volumes are in Disks
	// with the type "raid"; the disks read through them carry their Via.
	Controllers []RAIDController `json:"controllers,omitempty"`
	// Marks is the server's verdict on single readings: which ones an issue
	// was raised for and how serious it is, by path ("disks/0/temp",
	// "sensors/12", "network/1/link") → "warn" or "crit". It is worked out
	// when a snapshot is served (see handleMetrics), never taken from an
	// agent, so the hardware tab colours a value exactly as the issue list
	// judges it: a disk at 58 °C is amber because the issue about it is a
	// warning, not because the page has thresholds of its own.
	Marks map[string]string `json:"marks,omitempty"`
}

// Agents describe their own hardware, but they must not decide how large
// every viewer's snapshot gets: the snapshot is broadcast to all browsers on
// each push, so one compromised or broken agent could otherwise inflate it
// for everyone (a 1 MB push of sensor rows made the public list 15x larger).
// The list limits sit well above what real machines report (a 90-bay JBOD,
// a 4-socket board, an IPMI sensor table), and the size ceiling catches
// oversized strings that list limits alone would let through.
const (
	maxHWDisks       = 128
	maxHWFilesystems = 128
	maxHWRAID        = 64
	maxHWZFS         = 64
	maxHWSensors     = 384
	maxHWNetwork     = 64
	maxHWGPUs        = 32
	maxHWDIMMs       = 128
	maxHWAdapters    = 16
	maxHWControllers = 16
	maxHWVolumes     = 64
	maxHWLoad        = 3
	maxHardwareBytes = 192 << 10

	// How far a snapshot's collected_at may be from this server's clock
	// before it is taken as the agent's clock being off (see applyHardware).
	hardwareClockSlack = 2 * time.Minute
)

func clampSlice[T any](v []T, n int) []T {
	if len(v) > n {
		return v[:n]
	}
	return v
}

// boundHardware trims every list to its limit and reports whether the result
// is small enough to keep. A snapshot that is still oversized afterwards is
// dropped by the caller, which keeps the previous one.
func boundHardware(hw *HardwareInfo) bool {
	if hw == nil {
		return true
	}
	hw.Load = clampSlice(hw.Load, maxHWLoad)
	hw.Disks = clampSlice(hw.Disks, maxHWDisks)
	hw.Filesystems = clampSlice(hw.Filesystems, maxHWFilesystems)
	hw.RAID = clampSlice(hw.RAID, maxHWRAID)
	hw.ZFS = clampSlice(hw.ZFS, maxHWZFS)
	hw.Sensors = clampSlice(hw.Sensors, maxHWSensors)
	hw.Network = clampSlice(hw.Network, maxHWNetwork)
	hw.GPUs = clampSlice(hw.GPUs, maxHWGPUs)
	if hw.Memory != nil {
		hw.Memory.DIMMs = clampSlice(hw.Memory.DIMMs, maxHWDIMMs)
	}
	if hw.System != nil {
		hw.System.DisplayAdapters = clampSlice(hw.System.DisplayAdapters, maxHWAdapters)
	}
	hw.Controllers = clampSlice(hw.Controllers, maxHWControllers)
	for i := range hw.Controllers {
		hw.Controllers[i].Volumes = clampSlice(hw.Controllers[i].Volumes, maxHWVolumes)
	}
	b, err := json.Marshal(hw)
	return err == nil && len(b) <= maxHardwareBytes
}

type CPUHardware struct {
	Sockets int     `json:"sockets,omitempty"`
	Cores   int     `json:"cores,omitempty"`   // physical cores (all sockets)
	Threads int     `json:"threads,omitempty"` // logical CPUs
	Model   string  `json:"model,omitempty"`
	MHz     float64 `json:"mhz,omitempty"`     // current average frequency
	MaxMHz  float64 `json:"max_mhz,omitempty"` // cpufreq maximum
	L3Cache string  `json:"l3_cache,omitempty"`
	// How many L3 caches of that size the machine has (agents 1.1.1+): one
	// per socket on Intel, one per CCX or CCD on AMD, so an EPYC 7502P is
	// 8 × 16 MiB. 0 from older agents, whose L3Cache is the first one only.
	L3Instances int `json:"l3_instances,omitempty"`
}

type MemoryHardware struct {
	TotalBytes       uint64     `json:"total_bytes,omitempty"`
	ECCSupported     bool       `json:"ecc_supported"`
	ECCCorrectable   int64      `json:"ecc_correctable"`   // -1 = unknown
	ECCUncorrectable int64      `json:"ecc_uncorrectable"` // -1 = unknown
	DIMMs            []DIMMInfo `json:"dimms,omitempty"`   // populated slots (SMBIOS type 17)
	// Growth tracking for the correctable counter, see carryCounters.
	ECCTrack  counterWindow `json:"ecc_track"`
	ECCRecent uint64        `json:"ecc_recent"`
}

// DIMMInfo describes one populated memory slot.
type DIMMInfo struct {
	Locator       string `json:"locator,omitempty"`
	SizeBytes     uint64 `json:"size_bytes"`
	Type          string `json:"type,omitempty"` // DDR4, DDR5, ...
	SpeedMTs      int    `json:"speed_mts,omitempty"`
	ConfiguredMTs int    `json:"configured_mts,omitempty"`
	// SpeedNominal marks a speed taken from the published specification
	// rather than read from the module (Apple silicon exposes none).
	SpeedNominal bool   `json:"speed_nominal,omitempty"`
	Manufacturer string `json:"manufacturer,omitempty"`
	PartNumber   string `json:"part_number,omitempty"`
	ECC          bool   `json:"ecc"`
	Rank         int    `json:"rank,omitempty"`
}

// DiskHardware describes one physical block device. SMART fields are pointers
// so "not available" (no smartctl, virtual disk, no permission) is
// distinguishable from a real zero.
type DiskHardware struct {
	Device        string   `json:"device"` // sda, nvme0n1
	Model         string   `json:"model,omitempty"`
	Serial        string   `json:"serial,omitempty"`   // admin view only
	Firmware      string   `json:"firmware,omitempty"` // admin view only, like the BIOS version
	Type          string   `json:"type,omitempty"`     // hdd, ssd, nvme
	SizeBytes     uint64   `json:"size_bytes,omitempty"`
	SMARTStatus   string   `json:"smart_status,omitempty"` // passed, failed, unknown; no-answer behind a RAID controller
	TempC         *float64 `json:"temp_c,omitempty"`
	PowerOnHours  *int64   `json:"power_on_hours,omitempty"`
	Reallocated   *int64   `json:"reallocated,omitempty"`     // ATA attribute 5
	Pending       *int64   `json:"pending,omitempty"`         // ATA attribute 197
	WearPct       *float64 `json:"wear_pct,omitempty"`        // NVMe percentage used
	SpareAvailPct *float64 `json:"spare_avail_pct,omitempty"` // NVMe available spare
	MediaErrors   *int64   `json:"media_errors,omitempty"`    // NVMe media and data integrity errors
	WrittenBytes  uint64   `json:"written_bytes,omitempty"`   // lifetime host writes (NVMe data units)
	// A physical disk behind a hardware RAID controller (agents 1.1.2+): the
	// controller's path it is read through ("/dev/bus/6"; the disk is
	// "megaraid,8"). It has no IO counters of its own.
	Via       string  `json:"via,omitempty"`
	ReadMBps  float64 `json:"read_mb_s"`
	WriteMBps float64 `json:"write_mb_s"`
	ReadIOPS  float64 `json:"read_iops"`
	WriteIOPS float64 `json:"write_iops"`
	UtilPct   float64 `json:"util_pct"`
}

// RAIDController is a hardware RAID controller an agent found (1.1.2+).
type RAIDController struct {
	Name    string   `json:"name"`              // "PERC H730P Mini"
	Driver  string   `json:"driver"`            // megaraid_sas, hpsa, smartpqi
	Path    string   `json:"path,omitempty"`    // what its disks' via says
	Volumes []string `json:"volumes,omitempty"` // its logical volumes (sda)
	// Reading the disks behind it: ok, direct (JBOD: the system reads
	// them), off, no-smartctl, old-smartctl, timeout, error, no-answer (no
	// round answered for an hour), unsupported; empty until the first read.
	Passthrough string `json:"passthrough,omitempty"`
}

type FilesystemInfo struct {
	Mount      string  `json:"mount"`
	Device     string  `json:"device,omitempty"`
	FSType     string  `json:"fstype,omitempty"`
	TotalBytes uint64  `json:"total_bytes"`
	UsedBytes  uint64  `json:"used_bytes"`
	UsedPct    float64 `json:"used_pct"`
}

type RAIDArray struct {
	Name        string   `json:"name"` // md0
	Level       string   `json:"level,omitempty"`
	State       string   `json:"state,omitempty"` // active, inactive
	DisksTotal  int      `json:"disks_total"`
	DisksActive int      `json:"disks_active"`
	Degraded    bool     `json:"degraded"`
	RebuildPct  *float64 `json:"rebuild_pct,omitempty"`
	// What RebuildPct measures (agents 1.1.1+), as /proc/mdstat names it:
	// "recovery" rebuilds a member, "resync" makes the copies agree after an
	// unclean shutdown or a new array, "check" is the routine scrub (Debian
	// runs one on the first Sunday of every month), "reshape" a change of
	// layout. Only a recovery is a rebuild; empty from older agents.
	Sync string `json:"sync,omitempty"`
}

type ZFSPool struct {
	Name   string `json:"name"`
	State  string `json:"state"`  // ONLINE, DEGRADED, FAULTED, ...
	Errors int64  `json:"errors"` // read, write and checksum errors, and data errors
	// From `zpool status` (agents 1.0.15+): the data vdevs' layout ("mirror",
	// "raidz2 ×2", "stripe"), their disks online and in all, and a resilver's
	// progress.
	Layout        string   `json:"layout,omitempty"`
	DevicesTotal  int      `json:"devices_total,omitempty"`
	DevicesOnline int      `json:"devices_online,omitempty"`
	RebuildPct    *float64 `json:"rebuild_pct,omitempty"`
	// From `zpool list` (agents 1.1.1+): the pool's raw size, what is
	// allocated (parity included on raidz) and the share allocated, as
	// zpool shows it. A dataset's free space is the pool's, so only the
	// pool says how full it is. 0 from older agents.
	SizeBytes  uint64  `json:"size_bytes,omitempty"`
	AllocBytes uint64  `json:"alloc_bytes,omitempty"`
	CapPct     float64 `json:"cap_pct,omitempty"`
}

type Sensor struct {
	Chip  string `json:"chip,omitempty"`
	Label string `json:"label"`
	// temp, fan, volt, power, current, psu, or state: a BMC's discrete
	// sensor other than a power supply (redundancy, a drive slot, a CPU's
	// status), listed when it reports trouble or is a redundancy sensor.
	Kind  string   `json:"kind"`
	Value float64  `json:"value"`
	Unit  string   `json:"unit,omitempty"` // C, RPM, V, W, A
	Max   *float64 `json:"max,omitempty"`
	Crit  *float64 `json:"crit,omitempty"`
	// IPMI sensors carry the BMC's own verdict (ok / nc / cr / nr; agents
	// before 1.1.1 pass on `sdr elist`'s lnc / ucr ... as they are, see
	// bmcLevel) and, for discrete readings such as a PSU state, the text
	// instead of a number.
	Status string `json:"status,omitempty"`
	Text   string `json:"text,omitempty"`
	// Spun: this fan has been seen turning. A board's monitoring chip lists
	// every fan header, and an empty one reads 0 RPM for ever, so a fan
	// counts as stopped only once it has turned (see carryCounters). Set by
	// the server; agents never send it.
	Spun bool `json:"spun,omitempty"`
}

type NetInterface struct {
	Name string `json:"name"`
	// The port's controller ("Intel I210 Gigabit Network Connection") and
	// its hardware address (agents 1.1.1+, Linux). The address is admin-only.
	Model      string  `json:"model,omitempty"`
	MAC        string  `json:"mac,omitempty"`
	SpeedMbps  int     `json:"speed_mbps"` // -1 = unknown (virtual)
	Duplex     string  `json:"duplex,omitempty"`
	OperState  string  `json:"oper_state,omitempty"`
	AdminState string  `json:"admin_state,omitempty"`
	RxBytes    uint64  `json:"rx_bytes"`
	TxBytes    uint64  `json:"tx_bytes"`
	RxErrors   uint64  `json:"rx_errors"`
	TxErrors   uint64  `json:"tx_errors"`
	RxDropped  uint64  `json:"rx_dropped"`
	TxDropped  uint64  `json:"tx_dropped"`
	RxMBps     float64 `json:"rx_mb_s"`
	TxMBps     float64 `json:"tx_mb_s"`
	// The agent's error counters are cumulative since boot, so by themselves
	// they only say that something once happened. The server tracks their
	// growth (see carryCounters) and the health rule looks at ErrRecent, the
	// errors added during the last two tracking windows.
	ErrTrack  counterWindow `json:"err_track"`
	ErrRecent uint64        `json:"err_recent"`
}

// counterWindow tracks the growth of a cumulative counter: the value when
// the current window opened, when that was, and how much the previous
// window accumulated. Recent growth = Prev + (current - Base).
type counterWindow struct {
	Base  uint64 `json:"base"`
	Since int64  `json:"since"` // unix seconds; 0 = not started
	Prev  uint64 `json:"prev"`
}

// advance feeds the latest cumulative value and returns the updated window
// plus the recent growth. A counter that went backwards (reboot, driver
// reload) starts a fresh window instead of producing a bogus burst.
func (w counterWindow) advance(total uint64, now time.Time, window time.Duration) (counterWindow, uint64) {
	if w.Since == 0 || total < w.Base {
		return counterWindow{Base: total, Since: now.Unix()}, 0
	}
	grown := total - w.Base
	if now.Sub(time.Unix(w.Since, 0)) >= window {
		return counterWindow{Base: total, Since: now.Unix(), Prev: grown}, grown
	}
	return w, w.Prev + grown
}

// carryCounters turns cumulative error counters in cur into recent growth,
// using the windows stored in the previous snapshot of the same host.
func carryCounters(cur, prev *HardwareInfo, now time.Time) {
	if cur == nil {
		return
	}
	prevNIC := map[string]NetInterface{}
	if prev != nil {
		for _, n := range prev.Network {
			prevNIC[n.Name] = n
		}
	}
	for i := range cur.Network {
		n := &cur.Network[i]
		n.ErrTrack, n.ErrRecent = prevNIC[n.Name].ErrTrack.advance(n.RxErrors+n.TxErrors, now, healthNICErrWindow)
	}
	if cur.Memory != nil {
		var w counterWindow
		if prev != nil && prev.Memory != nil {
			w = prev.Memory.ECCTrack
		}
		var total uint64
		if cur.Memory.ECCCorrectable > 0 {
			total = uint64(cur.Memory.ECCCorrectable)
		}
		cur.Memory.ECCTrack, cur.Memory.ECCRecent = w.advance(total, now, healthECCWindow)
	}
	// A fan that has turned once stays known as one that turns.
	spun := map[string]bool{}
	if prev != nil {
		for _, s := range prev.Sensors {
			if s.Kind == "fan" && s.Spun {
				spun[sensorKey(s)] = true
			}
		}
	}
	for i := range cur.Sensors {
		s := &cur.Sensors[i]
		s.Spun = s.Kind == "fan" && (s.Value > 0 || spun[sensorKey(*s)])
	}
}

type GPUInfo struct {
	Name       string  `json:"name"`
	UtilPct    float64 `json:"util_pct"`
	MemUsedMB  float64 `json:"mem_used_mb"`
	MemTotalMB float64 `json:"mem_total_mb"`
	TempC      float64 `json:"temp_c"`
}

type SystemHardware struct {
	Kernel         string `json:"kernel,omitempty"`
	RebootRequired bool   `json:"reboot_required"`
	Vendor         string `json:"vendor,omitempty"`  // DMI system vendor
	Product        string `json:"product,omitempty"` // DMI product name
	// Chassis serial / service tag: what a datacentre ticket or an RMA is
	// filed under. Admin-only, like the disk serials.
	Serial string `json:"serial,omitempty"`
	Board  string `json:"board,omitempty"` // DMI board name
	BIOS   string `json:"bios,omitempty"`  // BIOS version (date)
	// Every PCI display controller by name ("ASPEED Graphics Family" on a
	// server board with only the BMC's VGA), so the page can say whether the
	// machine has a GPU at all.
	DisplayAdapters []string `json:"display_adapters,omitempty"`
}

// Health verdicts.
const (
	HealthUnknown  = "unknown"
	HealthOK       = "ok"
	HealthWarn     = "warn"
	HealthCritical = "critical"
)

// Thresholds. Constants for now; an admin-configurable version is planned.
const (
	// Components without limits of their own: a CPU package, a GPU, a board
	// sensor whose chip reports none. A chip that does report limits is held
	// to them (sensorTempLimits); a BMC's sensors to the BMC's verdict.
	healthTempWarnC = 85.0
	// A chip's own limit below this is taken for an unset register rather
	// than a limit: no CPU, drive or board sensor is meant to stay under it.
	healthTempLimitFloor = 50.0
	// Readings outside (0, 125) °C are not temperatures: an unconnected
	// thermistor input on a board's monitoring chip reads +127 or -62 °C,
	// an unimplemented PCH channel 0 °C, for ever.
	healthTempMaxPlausible = 125.0
	healthFSWarnPct        = 90.0
	healthFSCritPct        = 95.0
	// A ZFS pool slows down as it fills and stops taking writes short of
	// full (its slop reserve): TrueNAS warns at 80 % and calls 90 % critical.
	healthZFSWarnPct         = 80.0
	healthZFSCritPct         = 90.0
	healthNVMeSpareCritPct   = 10.0
	healthNVMeWearWarnPct    = 90.0 // also used for SATA SSD life (wear = 100 - life left)
	healthLoadPerCoreWarn    = 2.0
	healthLinkExpectedMbps   = 1000 // a dedicated server is expected to negotiate at least gigabit
	healthHardwareStaleAfter = 10 * time.Minute
	// Error counters alert on growth, never on the lifetime total: a port that
	// logged 47 CRC errors last year is fine, one adding 50 in twenty minutes
	// has a cable or duplex problem. ECC correctable errors are the same
	// story on a slower clock (mcelog's page-offlining threshold is 10/24 h).
	healthNICErrWindow     = 10 * time.Minute
	healthNICErrRecentWarn = 50 // over the last two windows (about 20 min)
	healthECCWindow        = 12 * time.Hour
	healthECCRecentWarn    = 10 // over the last two windows (about 24 h)

	// Bounds on the issue list (see issueList.add and evaluateHealth): it
	// rides in every stream frame and every hardware alert.
	healthMaxIssues     = 40
	healthMaxIssueRunes = 200
	healthMaxKeyRunes   = 160
)

// maskHardwareForPublic strips what an attacker could act on from a snapshot
// before it is handed to unauthenticated viewers: serial numbers, the exact
// kernel, BIOS and disk firmware versions (all map straight to CVE and
// erratum lists), the board model, memory part numbers and the network
// ports' hardware addresses. Capacities, models, temperatures and the health
// verdict stay, so the public page remains useful. The metric is a value
// copy, but Hardware is a pointer with shared slices, so everything touched
// is cloned first.
func maskHardwareForPublic(hw *HardwareInfo) *HardwareInfo {
	if hw == nil {
		return nil
	}
	clone := *hw
	if len(hw.Disks) > 0 {
		clone.Disks = make([]DiskHardware, len(hw.Disks))
		copy(clone.Disks, hw.Disks)
		for i := range clone.Disks {
			clone.Disks[i].Serial = ""
			clone.Disks[i].Firmware = ""
		}
	}
	if len(hw.Network) > 0 {
		clone.Network = make([]NetInterface, len(hw.Network))
		copy(clone.Network, hw.Network)
		for i := range clone.Network {
			clone.Network[i].MAC = ""
		}
	}
	if hw.Memory != nil && len(hw.Memory.DIMMs) > 0 {
		mem := *hw.Memory
		mem.DIMMs = make([]DIMMInfo, len(hw.Memory.DIMMs))
		copy(mem.DIMMs, hw.Memory.DIMMs)
		for i := range mem.DIMMs {
			mem.DIMMs[i].PartNumber = ""
		}
		clone.Memory = &mem
	}
	if hw.System != nil {
		sys := *hw.System
		sys.Kernel = ""
		sys.BIOS = ""
		sys.Board = ""
		sys.Serial = ""
		clone.System = &sys
	}
	return &clone
}

// issueList collects health issues in both UI languages, each with a stable
// key: what is wrong and where ("disk:sda:realloc", "fs:/data:usage"), with
// none of the changing figures in the text. The alert engine tracks issues
// by key, so "温度 86°C" turning into "温度 87°C" is the same issue, while two
// disks with the same problem are two. The slices stay index-aligned so one
// sort order applies to all three.
type issueList struct{ key, zh, en []string }

// Agent-supplied names (a disk model, a mount point, a sensor label) end up
// in the text, so each entry is clipped: the list goes to every viewer in
// every stream frame and into the alert log.
func (l *issueList) add(key, zh, en string) {
	l.key = append(l.key, clipRunes(key, healthMaxKeyRunes))
	l.zh = append(l.zh, clipRunes(zh, healthMaxIssueRunes))
	l.en = append(l.en, clipRunes(en, healthMaxIssueRunes))
}

func (l *issueList) sorted() (key, zh, en []string) {
	idx := make([]int, len(l.zh))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return l.zh[idx[a]] < l.zh[idx[b]] })
	for _, i := range idx {
		key = append(key, l.key[i])
		zh = append(zh, l.zh[i])
		en = append(en, l.en[i])
	}
	return key, zh, en
}

// healthResult is what evaluateHealth derives from a snapshot.
type healthResult struct {
	Level    string
	Issues   []string // Chinese, critical entries first
	IssuesEN []string // English, index-aligned with Issues
	Keys     []string // stable keys, index-aligned with Issues (see issueList)
	Critical int      // how many leading entries of Issues are critical
	// The readings the issues were raised for, see HardwareInfo.Marks; nil
	// when there are none.
	Marks map[string]string
}

// diskTempLimits: the temperatures at which a drive of this type is a
// warning and critical. Hard disks are specified for at most 60 °C (5–60 °C
// is the usual operating range), so one at 55 °C runs hot and one at 65 °C
// is outside its specification. SATA and SAS SSDs are specified for 70 °C.
// An NVMe drive reports its controller's temperature, which runs warmer, and
// begins to throttle itself at around 80 °C.
func diskTempLimits(typ string) (warn, crit float64) {
	switch strings.ToLower(typ) {
	case "hdd":
		return 55, 65
	case "nvme":
		return 75, 85
	}
	return 70, 80 // SATA and SAS SSDs, flash cards, drives of unknown type
}

// sensorTempLimits: a monitoring chip's own limits where it reports believable
// ones — its "high" lowers the warning point, its "crit" adds a critical one —
// else the general warning point. crit is 0 when the chip has none.
func sensorTempLimits(s Sensor) (warn, crit float64) {
	warn = healthTempWarnC
	if s.Max != nil && *s.Max >= healthTempLimitFloor && *s.Max < warn {
		warn = *s.Max
	}
	if s.Crit != nil && *s.Crit >= healthTempLimitFloor {
		crit = *s.Crit
	}
	return warn, crit
}

// plausibleTemp: whether a monitoring chip's reading can be a temperature at
// all (see healthTempMaxPlausible).
func plausibleTemp(v float64) bool {
	return v > 0 && v < healthTempMaxPlausible
}

// driveTempChip: the kernel drivers that report a drive's own temperature,
// which the disk list already carries when smartctl answers.
func driveTempChip(chip string) bool {
	return chip == "nvme" || chip == "drivetemp"
}

// evaluateHealth derives the health level and the issue list (Chinese and
// English, index-aligned) from a hardware snapshot. Critical issues are listed
// before warnings; each group is sorted so the list is stable between pushes.
// Each issue also marks the reading it is about (healthResult.Marks).
func evaluateHealth(hw *HardwareInfo, now time.Time) healthResult {
	if hw == nil {
		return healthResult{Level: HealthUnknown}
	}
	var crit, warn issueList
	marks := map[string]string{}
	mark := func(path, level string) {
		if marks[path] != "crit" {
			marks[path] = level
		}
	}
	critOn := func(path, key, zh, en string) {
		crit.add(key, zh, en)
		mark(path, "crit")
	}
	warnOn := func(path, key, zh, en string) {
		warn.add(key, zh, en)
		mark(path, "warn")
	}

	if !hw.CollectedAt.IsZero() && now.Sub(hw.CollectedAt) > healthHardwareStaleAfter {
		mins := int(now.Sub(hw.CollectedAt).Minutes())
		warn.add("stale", fmt.Sprintf("硬件数据已 %d 分钟未更新", mins), fmt.Sprintf("Hardware data is %d min old", mins))
	}

	// A controller whose disks have gone unread for an hour is one issue,
	// not one per disk behind it.
	quietCtrl := map[string]bool{}
	for _, c := range hw.Controllers {
		if c.Passthrough == "no-answer" && c.Path != "" {
			quietCtrl[c.Path] = true
		}
	}
	// With more than one controller, "megaraid,0" alone does not say which.
	vias := map[string]bool{}
	for _, d := range hw.Disks {
		if d.Via != "" {
			vias[d.Via] = true
		}
	}

	driveTemps := false
	for i, d := range hw.Disks {
		p := fmt.Sprintf("disks/%d/", i)
		// The model in the language's brackets, the problem after its colon:
		// 「sda（Samsung SSD 870）：重映射扇区 12」, "sda (Samsung SSD 870): 12 …".
		name := d.Device
		if d.Via != "" && len(vias) > 1 {
			name += " · " + d.Via
		}
		zhName, enName := name, name
		if d.Model != "" {
			zhName += "（" + d.Model + "）"
			enName += " (" + d.Model + ")"
		}
		zhName += "："
		enName += ": "
		// Keyed by serial where there is one: sda and sdb can swap names at a
		// reboot, and a standing issue must not look new (and its old name
		// cleared) just because the kernel numbered the disks differently.
		dk := d.Device
		if d.Via != "" {
			dk = d.Via + ":" + d.Device // megaraid,8 on each controller
		}
		if sn := strings.TrimSpace(d.Serial); sn != "" {
			dk = sn
		}
		switch strings.ToLower(d.SMARTStatus) {
		case "failed":
			critOn(p+"smart", "disk:"+dk+":smart", zhName+"S.M.A.R.T. 整体健康检查未通过", enName+"S.M.A.R.T. overall health FAILED")
		case "no-answer":
			// A disk behind a RAID controller that answered before and has
			// stopped (agents 1.1.2+): the controller keeps a disk it has
			// failed on its list.
			if !quietCtrl[d.Via] {
				warnOn(p+"smart", "disk:"+dk+":no-answer", zhName+"经控制器读取 S.M.A.R.T. 无应答", enName+"no S.M.A.R.T. answer through the controller")
			}
		}
		if d.MediaErrors != nil && *d.MediaErrors > 0 {
			critOn(p+"media", "disk:"+dk+":media", fmt.Sprintf("%sNVMe 介质错误 %d", zhName, *d.MediaErrors), enName+countEN(*d.MediaErrors, "NVMe media error", "NVMe media errors"))
		}
		if d.SpareAvailPct != nil && *d.SpareAvailPct < healthNVMeSpareCritPct {
			critOn(p+"spare", "disk:"+dk+":spare", fmt.Sprintf("%sNVMe 可用备用块仅剩 %.0f%%", zhName, *d.SpareAvailPct), fmt.Sprintf("%sNVMe spare capacity only %.0f%%", enName, *d.SpareAvailPct))
		}
		if d.Reallocated != nil && *d.Reallocated > 0 {
			warnOn(p+"realloc", "disk:"+dk+":realloc", fmt.Sprintf("%s重映射扇区 %d", zhName, *d.Reallocated), enName+countEN(*d.Reallocated, "reallocated sector", "reallocated sectors"))
		}
		if d.Pending != nil && *d.Pending > 0 {
			warnOn(p+"pending", "disk:"+dk+":pending", fmt.Sprintf("%s待映射扇区 %d", zhName, *d.Pending), enName+countEN(*d.Pending, "pending sector", "pending sectors"))
		}
		if d.WearPct != nil && *d.WearPct >= healthNVMeWearWarnPct {
			zh, en := fmt.Sprintf("%sSSD 剩余寿命仅 %.0f%%", zhName, 100-*d.WearPct), fmt.Sprintf("%sSSD life remaining only %.0f%%", enName, 100-*d.WearPct)
			if *d.WearPct >= 100 {
				// NVMe and SAS count on past the rated endurance (up to 255 %).
				zh, en = fmt.Sprintf("%sSSD 已超出额定写入寿命（已用 %.0f%%）", zhName, *d.WearPct), fmt.Sprintf("%sSSD past its rated endurance (%.0f%% used)", enName, *d.WearPct)
			}
			warnOn(p+"wear", "disk:"+dk+":wear", zh, en)
		}
		if d.TempC != nil {
			driveTemps = true
			w, c := diskTempLimits(d.Type)
			zh, en := fmt.Sprintf("%s温度 %.0f°C", zhName, *d.TempC), fmt.Sprintf("%stemperature %.0f°C", enName, *d.TempC)
			if *d.TempC >= c {
				critOn(p+"temp", "disk:"+dk+":temp", zh, en)
			} else if *d.TempC >= w {
				warnOn(p+"temp", "disk:"+dk+":temp", zh, en)
			}
		}
	}

	for i, c := range hw.Controllers {
		if c.Passthrough != "no-answer" {
			continue
		}
		zhLabel, enLabel := c.Name, c.Name
		if c.Path != "" {
			zhLabel += "（" + c.Path + "）"
			enLabel += " (" + c.Path + ")"
		}
		warnOn(fmt.Sprintf("controllers/%d/passthrough", i), "raidctl:"+c.Path+":no-answer", zhLabel+"：超过 1 小时未读到其后的物理盘", enLabel+": no readings of the disks behind it for over an hour")
	}

	for i, r := range hw.RAID {
		p := fmt.Sprintf("raid/%d/state", i)
		// 「md1（raid1）降级 1/2」: no space after a full-width bracket,
		// one between a bare name and the Chinese that follows it.
		zhLabel, enLabel := r.Name+" ", r.Name
		if r.Level != "" {
			zhLabel = r.Name + "（" + r.Level + "）"
			enLabel += " (" + r.Level + ")"
		}
		// Only a recovery rebuilds a member; agents before 1.1.1 do not say
		// which operation the progress belongs to.
		rebuild := r.RebuildPct != nil && (r.Sync == "" || r.Sync == "recovery")
		switch {
		case strings.EqualFold(r.State, "inactive"):
			// Not assembled (members missing at boot): nothing on it can be read.
			critOn(p, "raid:"+r.Name+":degraded", zhLabel+"未激活", enLabel+" inactive")
		case r.Degraded || (r.DisksTotal > 0 && r.DisksActive < r.DisksTotal):
			zh, en := zhLabel+"降级", enLabel+" degraded"
			if r.DisksTotal > 0 {
				zh += fmt.Sprintf(" %d/%d", r.DisksActive, r.DisksTotal)
				en += fmt.Sprintf(" %d/%d", r.DisksActive, r.DisksTotal)
			}
			if rebuild {
				zh += fmt.Sprintf("，重建 %.1f%%", *r.RebuildPct)
				en += fmt.Sprintf(", rebuilding %.1f%%", *r.RebuildPct)
			}
			critOn(p, "raid:"+r.Name+":degraded", zh, en)
		case rebuild:
			warnOn(p, "raid:"+r.Name+":rebuild", fmt.Sprintf("%s 正在重建 %.1f%%", r.Name, *r.RebuildPct), fmt.Sprintf("%s rebuilding %.1f%%", r.Name, *r.RebuildPct))
		}
		// A check, a resync or a reshape is routine: the hardware tab shows
		// its progress, and it raises nothing.
	}
	for i, z := range hw.ZFS {
		p := fmt.Sprintf("zfs/%d/", i)
		switch strings.ToUpper(z.State) {
		case "ONLINE", "":
			if z.RebuildPct != nil {
				warnOn(p+"state", "zfs:"+z.Name+":resilver", fmt.Sprintf("ZFS 池 %s 正在重建 %.1f%%", z.Name, *z.RebuildPct), fmt.Sprintf("ZFS pool %s resilvering %.1f%%", z.Name, *z.RebuildPct))
			}
		case "DEGRADED":
			zh, en := fmt.Sprintf("ZFS 池 %s 降级", z.Name), fmt.Sprintf("ZFS pool %s degraded", z.Name)
			if z.DevicesTotal > 0 && z.DevicesOnline < z.DevicesTotal {
				zh += fmt.Sprintf(" %d/%d", z.DevicesOnline, z.DevicesTotal)
				en += fmt.Sprintf(" %d/%d", z.DevicesOnline, z.DevicesTotal)
			}
			if z.RebuildPct != nil {
				zh += fmt.Sprintf("，重建 %.1f%%", *z.RebuildPct)
				en += fmt.Sprintf(", resilvering %.1f%%", *z.RebuildPct)
			}
			critOn(p+"state", "zfs:"+z.Name+":state", zh, en)
		default:
			critOn(p+"state", "zfs:"+z.Name+":state", fmt.Sprintf("ZFS 池 %s 状态 %s", z.Name, z.State), fmt.Sprintf("ZFS pool %s state %s", z.Name, z.State))
		}
		if z.Errors > 0 {
			warnOn(p+"errors", "zfs:"+z.Name+":errors", fmt.Sprintf("ZFS 池 %s 累计错误 %d", z.Name, z.Errors), fmt.Sprintf("ZFS pool %s has %s", z.Name, countEN(z.Errors, "error", "errors")))
		}
		if z.SizeBytes > 0 {
			zh, en := fmt.Sprintf("ZFS 池 %s 已用 %.0f%%", z.Name, z.CapPct), fmt.Sprintf("ZFS pool %s is %.0f%% full", z.Name, z.CapPct)
			if z.CapPct >= healthZFSCritPct {
				critOn(p+"capacity", "zfs:"+z.Name+":capacity", zh, en)
			} else if z.CapPct >= healthZFSWarnPct {
				warnOn(p+"capacity", "zfs:"+z.Name+":capacity", zh, en)
			}
		}
	}

	if hw.Memory != nil {
		if hw.Memory.ECCUncorrectable > 0 {
			critOn("memory/ecc", "ecc:uncorrectable", fmt.Sprintf("内存 ECC 不可纠正错误 %d", hw.Memory.ECCUncorrectable), countEN(hw.Memory.ECCUncorrectable, "uncorrectable ECC memory error", "uncorrectable ECC memory errors"))
		}
		if hw.Memory.ECCRecent >= healthECCRecentWarn {
			warnOn("memory/ecc", "ecc:correctable", fmt.Sprintf("内存 ECC 可纠正错误持续增加：近 24 小时 +%d（累计 %d）", hw.Memory.ECCRecent, hw.Memory.ECCCorrectable),
				fmt.Sprintf("correctable ECC memory errors rising: +%d in 24 h (%d total)", hw.Memory.ECCRecent, hw.Memory.ECCCorrectable))
		}
	}

	for i, fs := range hw.Filesystems {
		p := fmt.Sprintf("filesystems/%d/usage", i)
		if fs.UsedPct >= healthFSCritPct {
			critOn(p, "fs:"+fs.Mount+":usage", fmt.Sprintf("文件系统 %s 已用 %.0f%%", fs.Mount, fs.UsedPct), fmt.Sprintf("Filesystem %s is %.0f%% full", fs.Mount, fs.UsedPct))
		} else if fs.UsedPct >= healthFSWarnPct {
			warnOn(p, "fs:"+fs.Mount+":usage", fmt.Sprintf("文件系统 %s 已用 %.0f%%", fs.Mount, fs.UsedPct), fmt.Sprintf("Filesystem %s is %.0f%% full", fs.Mount, fs.UsedPct))
		}
	}

	for i, s := range hw.Sensors {
		p := fmt.Sprintf("sensors/%d", i)
		// BMC verdicts (IPMI): critical / non-recoverable states are incidents
		// whatever the reading is; non-critical is a warning.
		switch bmcLevel(s.Status) {
		case "cr", "nr":
			critOn(p, "sensor:"+sensorKey(s)+":bmc", fmt.Sprintf("%s %s：%s", ipmiKindZh(s.Kind), sensorName(s), sensorReading(s)), fmt.Sprintf("%s %s: %s", ipmiKindEn(s.Kind), sensorName(s), sensorReading(s)))
			continue
		case "nc":
			warnOn(p, "sensor:"+sensorKey(s)+":bmc", fmt.Sprintf("%s %s：%s", ipmiKindZh(s.Kind), sensorName(s), sensorReading(s)), fmt.Sprintf("%s %s: %s", ipmiKindEn(s.Kind), sensorName(s), sensorReading(s)))
			continue
		}
		switch s.Kind {
		case "fan":
			// A BMC lists the fans it has; a board's monitoring chip lists every
			// header, and an empty one reads 0 RPM for ever: such a fan has
			// stopped only if it was once seen turning (Sensor.Spun).
			if s.Value == 0 && (s.Chip == "ipmi" || s.Spun) {
				warnOn(p, "sensor:"+sensorKey(s)+":fan", fmt.Sprintf("风扇 %s 停转", sensorName(s)), fmt.Sprintf("Fan %s stopped", sensorName(s)))
			}
		case "psu":
			if t := strings.ToLower(s.Text); strings.Contains(t, "failure") || strings.Contains(t, "lost") || strings.Contains(t, "fail") {
				critOn(p, "sensor:"+sensorKey(s)+":psu", fmt.Sprintf("电源 %s：%s", sensorName(s), s.Text), fmt.Sprintf("PSU %s: %s", sensorName(s), s.Text))
			}
		case "temp":
			// A BMC judges its own sensors against the platform's thresholds
			// (above); a drive's temperature is judged in the disk list when
			// smartctl reports it, by the limits for its type.
			if s.Status != "" || !plausibleTemp(s.Value) || (driveTemps && driveTempChip(s.Chip)) {
				continue
			}
			w, c := sensorTempLimits(s)
			zh, en := fmt.Sprintf("%s 温度 %.0f°C", sensorName(s), s.Value), fmt.Sprintf("%s temperature %.0f°C", sensorName(s), s.Value)
			if c > 0 && s.Value >= c {
				critOn(p, "sensor:"+sensorKey(s)+":temp", zh, en)
			} else if s.Value >= w {
				warnOn(p, "sensor:"+sensorKey(s)+":temp", zh, en)
			}
		}
	}

	if hw.CPU != nil && hw.CPU.Threads > 0 && len(hw.Load) > 0 {
		if hw.Load[0] > float64(hw.CPU.Threads)*healthLoadPerCoreWarn {
			warnOn("load", "load", fmt.Sprintf("负载 %.1f 超过 %d 线程的 %.0f 倍", hw.Load[0], hw.CPU.Threads, healthLoadPerCoreWarn),
				fmt.Sprintf("Load %.1f exceeds %.0f× the %s", hw.Load[0], healthLoadPerCoreWarn, countEN(hw.CPU.Threads, "thread", "threads")))
		}
	}

	for i, n := range hw.Network {
		p := fmt.Sprintf("network/%d/", i)
		if n.OperState != "" && n.OperState != "up" && n.OperState != "unknown" {
			// Standard practice (Zabbix / LibreNMS): a port that is
			// administratively up but has no link is an incident; an
			// unconfigured spare port (admin down) is not. Probes that do not
			// report the admin state fall back to "has this port ever carried
			// traffic", which separates the two cases almost as well.
			adminUp := n.AdminState == "up" || (n.AdminState == "" && (n.RxBytes > 0 || n.TxBytes > 0))
			if adminUp {
				warnOn(p+"link", "nic:"+n.Name+":link", nicLinkZh(n.Name, n.OperState), fmt.Sprintf("NIC %s link %s", n.Name, n.OperState))
			}
			continue
		}
		if n.SpeedMbps > 0 && n.SpeedMbps < healthLinkExpectedMbps {
			warnOn(p+"speed", "nic:"+n.Name+":speed", fmt.Sprintf("网卡 %s 协商速率仅 %d Mbps", n.Name, n.SpeedMbps), fmt.Sprintf("NIC %s negotiated only %d Mbps", n.Name, n.SpeedMbps))
		}
		if n.Duplex == "half" {
			warnOn(p+"duplex", "nic:"+n.Name+":duplex", fmt.Sprintf("网卡 %s 半双工", n.Name), fmt.Sprintf("NIC %s is half duplex", n.Name))
		}
		if n.ErrRecent >= healthNICErrRecentWarn {
			warnOn(p+"errors", "nic:"+n.Name+":errors", fmt.Sprintf("网卡 %s 错误持续增加：近 20 分钟 +%d（累计 %d）", n.Name, n.ErrRecent, n.RxErrors+n.TxErrors),
				fmt.Sprintf("NIC %s errors rising: +%d in 20 min (%d total)", n.Name, n.ErrRecent, n.RxErrors+n.TxErrors))
		}
	}

	for gi, g := range hw.GPUs {
		if g.TempC >= healthTempWarnC {
			warnOn(fmt.Sprintf("gpus/%d/temp", gi), fmt.Sprintf("gpu:%d:temp", gi), fmt.Sprintf("GPU %s 温度 %.0f°C", g.Name, g.TempC), fmt.Sprintf("GPU %s temperature %.0f°C", g.Name, g.TempC))
		}
	}

	if hw.System != nil && hw.System.RebootRequired {
		warnOn("system/reboot", "reboot-required", "系统等待重启以完成更新", "Reboot required to finish updates")
	}

	critKey, critZh, critEn := crit.sorted()
	warnKey, warnZh, warnEn := warn.sorted()
	res := healthResult{Issues: append(critZh, warnZh...), IssuesEN: append(critEn, warnEn...), Keys: append(critKey, warnKey...), Critical: len(critZh)}
	if len(marks) > 0 {
		res.Marks = marks
	}
	// A failing backplane can report hundreds of issues: the list stops at
	// healthMaxIssues, its last line saying how many more there are.
	if len(res.Issues) > healthMaxIssues {
		keep := healthMaxIssues - 1
		more := len(res.Issues) - keep
		res.Keys = append(res.Keys[:keep:keep], "more")
		res.Issues = append(res.Issues[:keep:keep], fmt.Sprintf("另有 %d 项问题未列出", more))
		res.IssuesEN = append(res.IssuesEN[:keep:keep], fmt.Sprintf("%d more issues not listed", more))
		res.Critical = min(res.Critical, keep)
	}
	switch {
	case len(critZh) > 0:
		res.Level = HealthCritical
	case len(warnZh) > 0:
		res.Level = HealthWarn
	default:
		res = healthResult{Level: HealthOK}
	}
	return res
}

// sensorReading is a sensor's reading as an issue quotes it: the BMC's text
// for a discrete sensor, else the value with its unit ("92°C", "10.9 V"), the
// same in both languages (the page writes °C in both too).
func sensorReading(s Sensor) string {
	if s.Text != "" {
		return s.Text
	}
	v := strconv.FormatFloat(math.Round(s.Value*1000)/1000, 'f', -1, 64) // 12000 RPM, not 1.2e+04
	switch s.Unit {
	case "C":
		return v + "°C"
	case "":
		return v
	}
	return v + " " + s.Unit
}

// bmcLevel: `ipmitool sdr elist` names the side of the threshold crossed
// (lnr / unr, lcr / ucr, lnc / unc); agents before 1.1.1 pass that on.
func bmcLevel(status string) string {
	if len(status) == 3 && (status[0] == 'l' || status[0] == 'u') {
		switch status[1:] {
		case "nr", "cr", "nc":
			return status[1:]
		}
	}
	return status
}

func ipmiKindZh(kind string) string {
	switch kind {
	case "fan":
		return "风扇"
	case "temp":
		return "温度"
	case "volt":
		return "电压"
	case "power":
		return "功率"
	case "current":
		return "电流"
	case "psu":
		return "电源"
	case "state":
		return "部件"
	}
	return "传感器"
}

func ipmiKindEn(kind string) string {
	switch kind {
	case "fan":
		return "Fan"
	case "temp":
		return "Temperature"
	case "volt":
		return "Voltage"
	case "power":
		return "Power"
	case "current":
		return "Current"
	case "psu":
		return "PSU"
	case "state":
		return "Component"
	}
	return "Sensor"
}

// countEN writes an English count with the noun in the right number
// ("1 pending sector", "3 pending sectors").
func countEN[T int | int64 | uint64](n T, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}

// nicLinkZh says in Chinese what the kernel's operstate of a port that should
// have a link means; the English list keeps the kernel's own word.
func nicLinkZh(name, state string) string {
	switch state {
	case "down":
		return "网卡 " + name + " 链路断开"
	case "lowerlayerdown":
		return "网卡 " + name + " 链路断开（下层接口未就绪）"
	case "dormant":
		return "网卡 " + name + " 链路休眠"
	case "notpresent":
		return "网卡 " + name + " 设备不存在"
	case "testing":
		return "网卡 " + name + " 链路测试中"
	}
	return "网卡 " + name + " 链路状态 " + state
}

// sensorKey names a sensor in an issue key: its chip and label as reported,
// which stay the same while the reading changes.
func sensorKey(s Sensor) string {
	return s.Chip + "/" + s.Label
}

func sensorName(s Sensor) string {
	if s.Chip == "ipmi" && s.Label != "" {
		return s.Label
	}
	if s.Chip != "" && s.Label != "" {
		return s.Chip + " " + s.Label
	}
	if s.Label != "" {
		return s.Label
	}
	return s.Chip
}
