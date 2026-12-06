package main

// Hardware collection, OS-independent part: the background collector loop,
// the once-per-collection push handshake, the S.M.A.R.T. parser shared by
// every platform that can run smartctl, and small helpers. The per-OS
// collectors (hardware_linux.go, hardware_windows.go, hardware_darwin.go)
// each provide collectHardware(); platforms without one return nil and the
// server keeps treating them as plain agents.

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	hardwareInterval   = 60 * time.Second
	hardwareCmdTimeout = 8 * time.Second
	// S.M.A.R.T. attributes move slowly; polling smartctl every cycle would
	// be the single most expensive thing the probe does on a box with many
	// spinning disks, so the SMART part of a disk entry is cached.
	smartInterval = 5 * time.Minute
)

var (
	hwMu       sync.RWMutex
	hwLatest   *HardwareInfo
	hwPushedAt time.Time // CollectedAt of the last snapshot the server acknowledged

	hwSmartAt    time.Time
	hwSmartCache = map[string]DiskHardware{}

	hwPrevDisk   = map[string]diskSample{}
	hwPrevNet    = map[string]netSample{}
	hwPrevSample time.Time
)

type diskSample struct {
	readIOs, readSectors, writeIOs, writeSectors, ioMs uint64
}

// atLeast: whether no counter went back since prev. One that did (another
// disk under the same name, a counter the driver reset) would otherwise
// turn into a rate of billions of operations a second.
func (s diskSample) atLeast(prev diskSample) bool {
	return s.readIOs >= prev.readIOs && s.readSectors >= prev.readSectors && s.writeIOs >= prev.writeIOs &&
		s.writeSectors >= prev.writeSectors && s.ioMs >= prev.ioMs
}

type netSample struct {
	rx, tx uint64
}

func startHardwareCollector() {
	go func() {
		// First pass shortly after start so the first pushes already carry
		// hardware; then every hardwareInterval.
		time.Sleep(5 * time.Second)
		first := true
		for {
			snap := collectHardware()
			hwMu.Lock()
			hwLatest = snap
			hwMu.Unlock()
			if first {
				logHardwareSummary(snap)
				first = false
			}
			time.Sleep(hardwareInterval)
		}
	}()
}

// currentHardware returns the latest snapshot only until the server has
// acknowledged it. The server keeps the previous snapshot when a push omits
// the field, so hardware travels once per collection instead of with every
// 3-second metric push.
func currentHardware() *HardwareInfo {
	hwMu.RLock()
	defer hwMu.RUnlock()
	if hwLatest == nil || !hwLatest.CollectedAt.After(hwPushedAt) {
		return nil
	}
	return hwLatest
}

// markHardwarePushed records that the snapshot collected at t reached the server.
func markHardwarePushed(t time.Time) {
	hwMu.Lock()
	if t.After(hwPushedAt) {
		hwPushedAt = t
	}
	hwMu.Unlock()
}

// nameDIMMSlots tells apart slots whose boards give the same locator to
// several of them (AMD AM4: "DIMM 0" and "DIMM 1" on each channel) by
// putting the bank in front ("P0 CHANNEL A / DIMM 0").
func nameDIMMSlots(dimms []DIMMInfo) {
	seen := map[string]int{}
	for _, d := range dimms {
		seen[d.Locator]++
	}
	for i := range dimms {
		d := &dimms[i]
		if d.bank != "" && d.Locator != "" && seen[d.Locator] > 1 {
			d.Locator = d.bank + " / " + d.Locator
		}
	}
}

// ---------------------------------------------------------------- helpers

// darwinToolDirs: where a Mac keeps tools outside launchd's PATH, in the order
// they are tried.
var darwinToolDirs = []string{"/opt/pulse-ds/bin", "/opt/local/sbin", "/opt/local/bin", "/opt/homebrew/sbin", "/opt/homebrew/bin", "/usr/local/sbin", "/usr/local/bin"}

func runCmd(name string, args ...string) ([]byte, bool) {
	return runCmdFor(hardwareCmdTimeout, name, args...)
}

// runCmdFor is runCmd with its own time limit. A command that runs out of
// time has failed, whatever it printed until then: that is only part of
// the picture (the first half of a BMC's sensor list).
func runCmdFor(timeout time.Duration, name string, args ...string) ([]byte, bool) {
	out, ok, _ := runCmdStatus(timeout, name, args...)
	return out, ok
}

// runCmdStatus is runCmdFor that also says whether the command ran out of
// time, which for a RAID controller means leaving it alone for a while.
func runCmdStatus(timeout time.Duration, name string, args ...string) ([]byte, bool, bool) {
	if _, err := exec.LookPath(name); err != nil {
		// launchd's PATH holds only the system's directories. Look in the
		// agent's own (install.sh keeps a root-owned copy of Homebrew's
		// smartctl there), MacPorts' and Homebrew's too, but run a tool only
		// from a path nobody but root can change: Homebrew's belongs to the
		// Mac's user, and the agent runs as root.
		found, refused := "", ""
		if runtime.GOOS == "darwin" {
			for _, dir := range darwinToolDirs {
				p := dir + "/" + name
				if rootOnlyPath(p) {
					found = p
					break
				}
				if refused == "" {
					if _, err := os.Stat(p); err == nil {
						refused = p
					}
				}
			}
		}
		if found == "" {
			if refused != "" {
				logRefusedTool(name, refused)
			}
			return nil, false, false
		}
		name = found
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	// On a timeout the whole process group goes (see runCommandOutput).
	killProcessGroupOnCancel(cmd)
	cmd.WaitDelay = commandWaitDelay
	out, err := cmd.Output()
	if err != nil && ctx.Err() != nil {
		return nil, false, true
	}
	// smartctl returns non-zero exit codes for informational bits while
	// still printing a full report; keep the output whenever there is any.
	if len(out) == 0 && err != nil {
		return nil, false, false
	}
	return out, true, false
}

var refusedTools sync.Map

// logRefusedTool says once per tool why a tool that is there is not run: an
// agent updated in place still points at Homebrew's copy until install.sh
// copies it to /opt/pulse-ds/bin.
func logRefusedTool(name, path string) {
	if _, seen := refusedTools.LoadOrStore(name, true); seen {
		return
	}
	log.Printf("⚠️  %s at %s is not run: someone other than root can change it, and the agent runs as root. Run the install command again to copy it to /opt/pulse-ds/bin.", name, path)
}

// logHardwareSummary prints, once, what the first snapshot contained so an
// operator can see at a glance which sources work on this host.
func logHardwareSummary(hw *HardwareInfo) {
	if hw == nil {
		log.Printf("🧩 hardware: no collector for this platform")
		return
	}
	cpu := "-"
	if hw.CPU != nil {
		cpu = hw.CPU.Model
	}
	dimms := 0
	if hw.Memory != nil {
		dimms = len(hw.Memory.DIMMs)
	}
	adapters := 0
	if hw.System != nil {
		adapters = len(hw.System.DisplayAdapters)
	}
	log.Printf("🧩 hardware: cpu=%q dimms=%d disks=%d filesystems=%d nics=%d sensors=%d gpus=%d display-adapters=%d raid-controllers=%d", cpu, dimms, len(hw.Disks), len(hw.Filesystems), len(hw.Network), len(hw.Sensors), len(hw.GPUs), adapters, len(hw.Controllers))
}

// collectNvidiaGPUs reads live counters through nvidia-smi (Linux and
// Windows ship it with the driver).
func collectNvidiaGPUs() []GPUInfo {
	out, ok := runCmd("nvidia-smi", "--query-gpu=name,utilization.gpu,memory.used,memory.total,temperature.gpu", "--format=csv,noheader,nounits")
	if !ok {
		return nil
	}
	var gpus []GPUInfo
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		f := strings.Split(line, ",")
		if len(f) < 5 {
			continue
		}
		num := func(s string) float64 { v, _ := strconv.ParseFloat(strings.TrimSpace(s), 64); return v }
		gpus = append(gpus, GPUInfo{Name: strings.TrimSpace(f[0]), UtilPct: num(f[1]), MemUsedMB: num(f[2]), MemTotalMB: num(f[3]), TempC: num(f[4])})
	}
	return gpus
}

// ---------------------------------------------------------------- S.M.A.R.T.

// copySMART carries the cached S.M.A.R.T. fields over to a fresh disk entry
// (the IO rates are recomputed every cycle from /proc/diskstats).
func copySMART(dst *DiskHardware, src DiskHardware) {
	dst.Firmware = src.Firmware
	if src.Model != "" && (dst.Model == "" || strings.HasPrefix(src.Model, dst.Model)) {
		dst.Model = src.Model
	}
	if dst.Serial == "" {
		dst.Serial = src.Serial
	}
	if src.Type != "" && (dst.Type == "hdd" || dst.Type == "ssd") {
		dst.Type = src.Type
	}
	dst.SMARTStatus = src.SMARTStatus
	dst.TempC = src.TempC
	dst.PowerOnHours = src.PowerOnHours
	dst.Reallocated = src.Reallocated
	dst.Pending = src.Pending
	dst.WearPct = src.WearPct
	dst.SpareAvailPct = src.SpareAvailPct
	dst.MediaErrors = src.MediaErrors
	dst.WrittenBytes = src.WrittenBytes
}

// applySMART fills the S.M.A.R.T. fields, and what the drive says of itself
// (its full model name, serial, firmware and whether it spins), from
// `smartctl -j` when smartctl is installed and the device answers (virtual
// disks usually do not). A drive that has spun down is left asleep
// (-n standby): reading it would wake it every few minutes, and it never
// could spin down. It reports whether the drive answered.
func applySMART(d *DiskHardware, devicePath string) bool {
	out, ok := runCmd("smartctl", "-j", "-n", "standby", "-i", "-H", "-A", devicePath)
	if !ok {
		return false
	}
	return parseSmartctlJSON(out, d)
}

// parseSmartctlJSON reads smartctl's JSON report (ATA, NVMe or SCSI/SAS) into
// d and reports whether it held any S.M.A.R.T. data: a drive asleep, or one
// that cannot do S.M.A.R.T., answers with its identity at most.
func parseSmartctlJSON(out []byte, d *DiskHardware) bool {
	var r struct {
		ModelName       string `json:"model_name"`
		SerialNumber    string `json:"serial_number"`
		FirmwareVersion string `json:"firmware_version"` // ATA, NVMe
		SCSIRevision    string `json:"scsi_revision"`    // SCSI / SAS
		// A SAS drive names itself as vendor and product ("SEAGATE",
		// "ST4000NM0295"); smartctl 7.2+ also joins them.
		SCSIVendor    string `json:"scsi_vendor"`
		SCSIProduct   string `json:"scsi_product"`
		SCSIModelName string `json:"scsi_model_name"`
		UserCapacity  *struct {
			Bytes uint64 `json:"bytes"`
		} `json:"user_capacity"`
		// Revolutions per minute; 0 for a solid-state drive.
		RotationRate *int `json:"rotation_rate"`
		SmartStatus  *struct {
			Passed bool `json:"passed"`
		} `json:"smart_status"`
		Temperature *struct {
			Current float64 `json:"current"`
		} `json:"temperature"`
		PowerOnTime *struct {
			Hours int64 `json:"hours"`
		} `json:"power_on_time"`
		ATA *struct {
			Table []struct {
				ID    int    `json:"id"`
				Name  string `json:"name"`
				Value int64  `json:"value"` // normalised (100 = new)
				Raw   struct {
					Value int64 `json:"value"`
				} `json:"raw"`
			} `json:"table"`
		} `json:"ata_smart_attributes"`
		NVMe *struct {
			PercentageUsed   *float64 `json:"percentage_used"`
			AvailableSpare   *float64 `json:"available_spare"`
			MediaErrors      *int64   `json:"media_errors"`
			Temperature      *float64 `json:"temperature"`
			PowerOnHours     *int64   `json:"power_on_hours"`
			DataUnitsWritten *uint64  `json:"data_units_written"`
		} `json:"nvme_smart_health_information_log"`
		// SCSI / SAS: the grown defect list is a SAS drive's reallocated
		// sectors; an SSD's endurance used comes from its Solid State Media
		// page, as the SCSI field or (smartctl 7.4+) the generic one.
		SCSIGrownDefects  *int64   `json:"scsi_grown_defect_list"`
		SCSIEnduranceUsed *float64 `json:"scsi_percentage_used_endurance_indicator"`
		EnduranceUsed     *struct {
			CurrentPercent *float64 `json:"current_percent"`
		} `json:"endurance_used"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		return false
	}
	if m := strings.Join(strings.Fields(r.ModelName), " "); m != "" && (d.Model == "" || strings.HasPrefix(m, d.Model)) {
		// lsblk without udev reads the SCSI inquiry, which cuts a SATA
		// drive's model to 16 characters ("WDC WD40EFRX-68N").
		d.Model = m
	} else if d.Model == "" {
		// A SAS drive behind a RAID controller has no lsblk entry to name it.
		m := strings.Join(strings.Fields(r.SCSIModelName), " ")
		if m == "" {
			m = strings.Join(strings.Fields(r.SCSIVendor+" "+r.SCSIProduct), " ")
		}
		d.Model = m
	}
	if d.SizeBytes == 0 && r.UserCapacity != nil {
		d.SizeBytes = r.UserCapacity.Bytes
	}
	if d.Serial == "" {
		d.Serial = strings.TrimSpace(r.SerialNumber)
	}
	if fw := strings.TrimSpace(r.FirmwareVersion); fw != "" {
		d.Firmware = fw
	} else if fw := strings.TrimSpace(r.SCSIRevision); fw != "" {
		d.Firmware = fw
	}
	// The drive knows whether it spins; lsblk guesses from the kernel's
	// rotational flag, which a RAID controller or a USB bridge often gets
	// wrong (the disk's temperature limits depend on it).
	if r.RotationRate != nil && (d.Type == "hdd" || d.Type == "ssd" || d.Type == "") {
		if *r.RotationRate == 0 {
			d.Type = "ssd"
		} else if *r.RotationRate > 0 {
			d.Type = "hdd"
		}
	}
	if r.SmartStatus != nil {
		if r.SmartStatus.Passed {
			d.SMARTStatus = "passed"
		} else {
			d.SMARTStatus = "failed"
		}
	}
	if r.Temperature != nil && r.Temperature.Current > 0 {
		t := r.Temperature.Current
		d.TempC = &t
	}
	if r.PowerOnTime != nil && r.PowerOnTime.Hours > 0 {
		h := r.PowerOnTime.Hours
		d.PowerOnHours = &h
	}
	if r.ATA != nil {
		for _, a := range r.ATA.Table {
			// Raw values of some attributes pack several counters; the low 16
			// bits hold the count for 5/197 on every vendor we care about.
			v := a.Raw.Value & 0xffff
			switch a.ID {
			case 5:
				d.Reallocated = &v
			case 197:
				d.Pending = &v
			}
			if d.WearPct == nil {
				if life, ok := ssdLifeLeft(a.Name, a.Value, a.Raw.Value); ok {
					wear := 100 - life
					d.WearPct = &wear
				}
			}
		}
	}
	if r.NVMe != nil {
		d.WearPct = r.NVMe.PercentageUsed
		d.SpareAvailPct = r.NVMe.AvailableSpare
		d.MediaErrors = r.NVMe.MediaErrors
		if d.TempC == nil && r.NVMe.Temperature != nil && *r.NVMe.Temperature > 0 {
			d.TempC = r.NVMe.Temperature
		}
		if d.PowerOnHours == nil && r.NVMe.PowerOnHours != nil {
			d.PowerOnHours = r.NVMe.PowerOnHours
		}
		if r.NVMe.DataUnitsWritten != nil {
			d.WrittenBytes = *r.NVMe.DataUnitsWritten * 512000 // spec: units of 1000 × 512 bytes
		}
	}
	if r.SCSIGrownDefects != nil && *r.SCSIGrownDefects >= 0 {
		v := *r.SCSIGrownDefects
		d.Reallocated = &v
	}
	if r.ATA == nil && r.NVMe == nil && d.WearPct == nil {
		used := r.SCSIEnduranceUsed
		if used == nil && r.EnduranceUsed != nil {
			used = r.EnduranceUsed.CurrentPercent
		}
		if used != nil && *used >= 0 && *used <= 255 { // the indicator may pass 100
			v := *used
			d.WearPct = &v
		}
	}
	return r.SmartStatus != nil || r.ATA != nil || r.NVMe != nil || r.Temperature != nil || r.PowerOnTime != nil || r.SCSIGrownDefects != nil
}

// ssdLifeLeft interprets the vendor-specific ATA attributes that express SSD
// endurance and returns the remaining life in percent. Attribute names are
// the ones smartctl prints, so this is independent of numeric ids that
// vendors reuse for unrelated counters.
func ssdLifeLeft(name string, normalised, raw int64) (float64, bool) {
	n := strings.ToLower(name)
	pct := func(v int64) (float64, bool) {
		if v >= 0 && v <= 100 {
			return float64(v), true
		}
		return 0, false
	}
	switch {
	case strings.Contains(n, "ssd_lifeleft(0.01%)"):
		if raw >= 0 && raw <= 10000 {
			return float64(raw) / 100, true
		}
	case strings.Contains(n, "drive_life_remaining"), strings.Contains(n, "percent_lifetime_remain"),
		strings.Contains(n, "remaining_lifetime_perc"), strings.Contains(n, "perc_rated_life_remain"),
		strings.Contains(n, "ssd_life_left"), strings.Contains(n, "remaining_life"):
		// The normalised value is the life left. Most vendors repeat it in
		// the raw value; Crucial and Micron count the life used there
		// instead (drivedb.h: "norm = max(100-raw,0); raw =
		// percent_lifetime_used"), so an MX500 at 97 / raw 3 has 97 % left.
		if raw > 0 && raw < 100 && normalised+raw == 100 {
			return pct(normalised)
		}
		if v, ok := pct(raw); ok && raw > 0 {
			return v, true
		}
		return pct(normalised)
	case strings.Contains(n, "percent_lifetime_used"), strings.Contains(n, "percentage_used"), strings.Contains(n, "perc_rated_life_used"):
		if v, ok := pct(raw); ok {
			return 100 - v, true
		}
	case strings.Contains(n, "media_wearout_indicator"), strings.Contains(n, "wear_leveling_count"),
		strings.Contains(n, "ssd_wear_indicator"), strings.Contains(n, "wear_indicator"):
		return pct(normalised)
	}
	return 0, false
}

// ---------------------------------------------------------------- ZFS

var (
	zpoolNameRe    = regexp.MustCompile(`^\s*pool:\s*(\S+)`)
	zpoolStateRe   = regexp.MustCompile(`^\s*state:\s*(\S+)`)
	zpoolPctDoneRe = regexp.MustCompile(`([\d.]+)%\s+done`)
	// "resilver in progress", or for a dRAID sequential rebuild
	// "resilver (draid2:5d:24c:2s-0) in progress"; not "resilvered" (done).
	zpoolResilverRe = regexp.MustCompile(`^scan:\s+resilver\b.*\bin progress\b`)
	zpoolDataErrRe  = regexp.MustCompile(`^\s*errors:\s*(\d+)\s+data errors`)
	zpoolVdevTypeRe = regexp.MustCompile(`^(mirror|raidz[123]?|draid[123]?)(?:[:-]|$)`)
)

// zpoolSections head the vdevs that hold no pool data (logs, caches, spares,
// special and dedup vdevs do, but they are not the layout).
var zpoolSections = map[string]bool{"logs": true, "cache": true, "spares": true, "special": true, "dedup": true}

// parseZpoolStatus reads `zpool status` (-p or not): per pool its state, its
// errors (each device's read, write and checksum errors since they were last
// cleared, plus data errors), the layout of its data vdevs, their disks
// online and in all, and a resilver's progress. For example
//
//	  pool: tank
//	 state: DEGRADED
//	  scan: resilver in progress since Mon Dec  1 10:00:00 2026
//		300G resilvered, 13.16% done, 04:20:00 to go
//	config:
//
//		NAME          STATE     READ WRITE CKSUM
//		tank          DEGRADED     0     0     0
//		  raidz2-0    DEGRADED     0     0     0
//		    sda       ONLINE       0     0     0
//		    sdb       FAULTED      3   100     0  too many errors
//		logs
//		  nvme0n1p1   ONLINE       0     0     0
//
//	errors: No known data errors
func parseZpoolStatus(text string) []ZFSPool {
	var pools []ZFSPool
	var cur *ZFSPool
	var inScan, inConfig, inData bool
	poolIndent, vdevIndent := -1, -1
	var rows []zpoolRow
	finish := func() {
		if cur == nil {
			return
		}
		cur.Layout, cur.DevicesTotal, cur.DevicesOnline = zpoolLayout(rows, vdevIndent)
		pools = append(pools, *cur)
		cur, rows = nil, nil
	}
	for _, line := range strings.Split(text, "\n") {
		if m := zpoolNameRe.FindStringSubmatch(line); m != nil {
			finish()
			cur = &ZFSPool{Name: m[1]}
			inScan, inConfig, inData = false, false, false
			poolIndent, vdevIndent = -1, -1
			continue
		}
		if cur == nil {
			continue
		}
		trimmed := strings.TrimSpace(line)
		if m := zpoolStateRe.FindStringSubmatch(line); m != nil && !inConfig {
			cur.State = strings.ToUpper(m[1])
			continue
		}
		if strings.HasPrefix(trimmed, "scan:") {
			inScan = zpoolResilverRe.MatchString(trimmed)
		}
		if inScan {
			if m := zpoolPctDoneRe.FindStringSubmatch(trimmed); m != nil {
				if v, err := strconv.ParseFloat(m[1], 64); err == nil {
					cur.RebuildPct = &v
				}
				inScan = false
			}
		}
		if trimmed == "config:" {
			inConfig, inScan = true, false
			continue
		}
		if m := zpoolDataErrRe.FindStringSubmatch(line); m != nil {
			n, _ := strconv.ParseInt(m[1], 10, 64)
			cur.Errors += n
			inConfig = false
			continue
		}
		if !inConfig || trimmed == "" || strings.HasPrefix(trimmed, "errors:") {
			if strings.HasPrefix(trimmed, "errors:") {
				inConfig = false
			}
			continue
		}
		f := strings.Fields(trimmed)
		if f[0] == "NAME" {
			continue // the header
		}
		indent := len(line) - len(strings.TrimLeft(line, " \t"))
		if poolIndent < 0 {
			poolIndent, inData = indent, true // the pool's own row
		} else if indent <= poolIndent {
			inData = !zpoolSections[f[0]] && f[0] != cur.Name
		} else if inData && vdevIndent < 0 {
			vdevIndent = indent
		}
		if len(f) >= 5 { // a section's heading ("logs") and a spare ("sdf AVAIL") have no counts
			for _, v := range f[2:5] {
				cur.Errors += zpoolCount(v)
			}
		}
		if inData && indent > poolIndent && len(f) >= 2 {
			rows = append(rows, zpoolRow{name: f[0], state: strings.ToUpper(f[1]), indent: indent})
		}
	}
	finish()
	return pools
}

type zpoolRow struct {
	name, state string
	indent      int
}

// zpoolLayout reads a pool's data vdevs: their layout ("mirror", "raidz2 ×2",
// "stripe" for plain disks) and their disks, online and in all.
func zpoolLayout(rows []zpoolRow, vdevIndent int) (layout string, total, online int) {
	var kinds []string
	count := map[string]int{}
	for i, r := range rows {
		hasChildren := i+1 < len(rows) && rows[i+1].indent > r.indent
		if r.indent == vdevIndent {
			kind := "stripe"
			if m := zpoolVdevTypeRe.FindStringSubmatch(r.name); m != nil {
				kind = m[1]
				if kind == "raidz" {
					kind = "raidz1"
				}
			}
			if count[kind] == 0 {
				kinds = append(kinds, kind)
			}
			count[kind]++
		}
		if !hasChildren {
			total++
			if r.state == "ONLINE" {
				online++
			}
		}
	}
	parts := make([]string, 0, len(kinds))
	for _, k := range kinds {
		if n := count[k]; n > 1 && k != "stripe" {
			parts = append(parts, fmt.Sprintf("%s ×%d", k, n))
		} else {
			parts = append(parts, k)
		}
	}
	return strings.Join(parts, " + "), total, online
}

// zpoolCount reads an error count: exact with -p, else perhaps "1.2K".
func zpoolCount(s string) int64 {
	if n, err := strconv.ParseInt(s, 10, 64); err == nil {
		return n
	}
	mult := map[byte]float64{'K': 1e3, 'M': 1e6, 'G': 1e9, 'T': 1e12}
	if len(s) > 1 {
		if m, ok := mult[s[len(s)-1]]; ok {
			if v, err := strconv.ParseFloat(s[:len(s)-1], 64); err == nil {
				return int64(v * m)
			}
		}
	}
	return 0
}
