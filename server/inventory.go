package main

import (
	"encoding/csv"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// The hardware inventory as a spreadsheet: one row per component of every
// server (chassis, system, CPU, memory and each module, disks with their
// serial numbers, arrays, pools, network ports, GPUs), for an asset register,
// a warranty claim or an RMA ticket. Admin-only: it carries the serials the
// public view never shows.

var inventoryHeader = [2][]string{
	{"服务器", "ID", "位置", "类别", "项目", "型号", "序列号", "规格", "状态"},
	{"Server", "ID", "Location", "Category", "Item", "Model", "Serial", "Specification", "Status"},
}

type invRow struct{ cat, item, model, serial, spec, status string }

func pick(zh bool, a, b string) string {
	if zh {
		return a
	}
	return b
}

// joinParts joins the non-empty parts with " · ".
func joinParts(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

func trimZero(s string) string {
	if strings.Contains(s, ".") {
		s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	}
	return s
}

// binarySize writes memory sizes (GiB, as the operating system counts).
func binarySize(b uint64) string {
	f := float64(b)
	switch {
	case b >= 1<<40:
		return trimZero(strconv.FormatFloat(f/(1<<40), 'f', 1, 64)) + " TiB"
	case b >= 1<<30:
		return trimZero(strconv.FormatFloat(f/(1<<30), 'f', 1, 64)) + " GiB"
	case b >= 1<<20:
		return trimZero(strconv.FormatFloat(f/(1<<20), 'f', 0, 64)) + " MiB"
	}
	return strconv.FormatUint(b, 10) + " B"
}

// decimalSize writes disk sizes as they are sold (1 TB = 10^12 bytes).
func decimalSize(b uint64) string {
	f := float64(b)
	switch {
	case b >= 1e12:
		return trimZero(strconv.FormatFloat(f/1e12, 'f', 2, 64)) + " TB"
	case b >= 1e9:
		return trimZero(strconv.FormatFloat(f/1e9, 'f', 0, 64)) + " GB"
	case b >= 1e6:
		return trimZero(strconv.FormatFloat(f/1e6, 'f', 0, 64)) + " MB"
	}
	return strconv.FormatUint(b, 10) + " B"
}

func inventoryRows(m SystemMetric, zh bool) []invRow {
	var rows []invRow
	hw := m.Hardware
	if hw != nil && hw.System != nil {
		s := hw.System
		board := ""
		if s.Board != "" {
			board = pick(zh, "主板 ", "Board ") + s.Board
		}
		bios := ""
		if s.BIOS != "" {
			bios = "BIOS " + biosText(s.BIOS, zh)
		}
		if s.Vendor != "" || s.Product != "" || s.Serial != "" || board != "" || bios != "" {
			rows = append(rows, invRow{cat: pick(zh, "整机", "System"), model: joinWords(s.Vendor, s.Product), serial: s.Serial, spec: joinParts(board, bios)})
		}
	}
	typ := m.VirtualizationType
	switch typ {
	case "DS":
		typ = pick(zh, "独立服务器", "Dedicated")
	case "VPS":
		typ = "VPS"
	}
	kernel, reboot := "", ""
	if hw != nil && hw.System != nil {
		kernel = hw.System.Kernel
		if hw.System.RebootRequired {
			reboot = pick(zh, "等待重启", "Reboot required")
		}
	}
	if m.OS != "" || kernel != "" || typ != "" {
		rows = append(rows, invRow{cat: pick(zh, "操作系统", "OS"), model: m.OS, spec: joinParts(kernel, typ), status: reboot})
	}
	if m.AgentVersion != "" {
		rows = append(rows, invRow{cat: pick(zh, "探针", "Agent"), model: "Pulse-DS", spec: m.AgentVersion})
	}

	cpuModel := m.CPUModel
	var cpuSpec string
	if hw != nil && hw.CPU != nil {
		c := hw.CPU
		if c.Model != "" {
			cpuModel = c.Model
		}
		var parts []string
		if c.Sockets > 0 {
			parts = append(parts, pick(zh, fmt.Sprintf("%d 路", c.Sockets), countEN(c.Sockets, "socket", "sockets")))
		}
		if c.Cores > 0 {
			parts = append(parts, pick(zh, fmt.Sprintf("%d 核", c.Cores), countEN(c.Cores, "core", "cores")))
		}
		if c.Threads > 0 {
			parts = append(parts, pick(zh, fmt.Sprintf("%d 线程", c.Threads), countEN(c.Threads, "thread", "threads")))
		}
		if c.MaxMHz > 0 {
			ghz := trimZero(strconv.FormatFloat(c.MaxMHz/1000, 'f', 2, 64))
			parts = append(parts, pick(zh, "最高 ", "max ")+ghz+" GHz")
		}
		if c.L3Cache != "" {
			parts = append(parts, "L3 "+cacheText(c.L3Cache, c.L3Instances, zh))
		}
		cpuSpec = joinParts(parts...)
	}
	if cpuModel != "" || cpuSpec != "" {
		rows = append(rows, invRow{cat: "CPU", model: cpuModel, spec: cpuSpec})
	}

	if hw != nil && hw.Memory != nil {
		mem := hw.Memory
		spec := ""
		if mem.TotalBytes > 0 {
			spec = binarySize(mem.TotalBytes)
		}
		status := ""
		if mem.ECCSupported {
			spec = joinParts(spec, "ECC")
			var counts []string
			if mem.ECCCorrectable >= 0 {
				counts = append(counts, pick(zh, "可纠正错误 ", "correctable ")+strconv.FormatInt(mem.ECCCorrectable, 10))
			}
			if mem.ECCUncorrectable >= 0 {
				counts = append(counts, pick(zh, "不可纠正错误 ", "uncorrectable ")+strconv.FormatInt(mem.ECCUncorrectable, 10))
			}
			status = joinParts(counts...)
		}
		if spec != "" || status != "" {
			rows = append(rows, invRow{cat: pick(zh, "内存", "Memory"), item: pick(zh, "合计", "Total"), spec: spec, status: status})
		}
		for _, d := range mem.DIMMs {
			speed := ""
			if d.SpeedMTs > 0 {
				speed = strconv.Itoa(d.SpeedMTs) + " MT/s"
				if d.ConfiguredMTs > 0 && d.ConfiguredMTs != d.SpeedMTs {
					speed += pick(zh, "（运行于 ", " (running at ") + strconv.Itoa(d.ConfiguredMTs) + pick(zh, "）", ")")
				}
			}
			ecc, rank := "", ""
			if d.ECC {
				ecc = "ECC"
			}
			if d.Rank > 0 {
				rank = strconv.Itoa(d.Rank) + "R"
			}
			size := ""
			if d.SizeBytes > 0 {
				size = binarySize(d.SizeBytes)
			}
			rows = append(rows, invRow{cat: pick(zh, "内存条", "DIMM"), item: d.Locator, model: joinWords(d.Manufacturer, d.PartNumber), spec: joinParts(size, d.Type, speed, ecc, rank)})
		}
	} else if m.MemoryInfo != "" {
		if i := strings.LastIndex(m.MemoryInfo, "/"); i >= 0 {
			rows = append(rows, invRow{cat: pick(zh, "内存", "Memory"), item: pick(zh, "合计", "Total"), spec: strings.TrimSpace(m.MemoryInfo[i+1:])})
		}
	}

	if hw != nil {
		for _, d := range hw.Disks {
			kind := strings.ToUpper(d.Type)
			switch kind {
			case "NVME":
				kind = "NVMe"
			case "RAID":
				kind = pick(zh, "RAID 卷", "RAID volume")
			}
			size := ""
			if d.SizeBytes > 0 {
				size = decimalSize(d.SizeBytes)
			}
			hours := ""
			if d.PowerOnHours != nil && *d.PowerOnHours > 0 {
				hours = pick(zh, "通电 ", "power-on ") + strconv.FormatInt(*d.PowerOnHours, 10) + pick(zh, " 小时", " h")
			}
			status := ""
			switch strings.ToLower(d.SMARTStatus) {
			case "passed":
				status = "S.M.A.R.T. " + pick(zh, "通过", "passed")
			case "failed":
				status = "S.M.A.R.T. " + pick(zh, "未通过", "FAILED")
			case "no-answer":
				status = "S.M.A.R.T. " + pick(zh, "无应答", "no answer")
			}
			if d.WearPct != nil {
				status = joinParts(status, pick(zh, "剩余寿命 ", "life left ")+strconv.FormatFloat(100-*d.WearPct, 'f', 0, 64)+"%")
			}
			firmware := ""
			if d.Firmware != "" {
				firmware = pick(zh, "固件 ", "firmware ") + d.Firmware
			}
			via := ""
			if d.Via != "" {
				via = pick(zh, "经 ", "via ") + controllerName(hw, d.Via)
			}
			rows = append(rows, invRow{cat: pick(zh, "磁盘", "Disk"), item: d.Device, model: d.Model, serial: d.Serial, spec: joinParts(size, kind, firmware, hours, via), status: status})
		}
		for _, c := range hw.Controllers {
			disks := 0
			for _, d := range hw.Disks {
				if c.Path != "" && d.Via == c.Path {
					disks++
				}
			}
			item, driver := c.Path, c.Driver
			if item == "" {
				item, driver = c.Driver, ""
			}
			volumes, behind := "", ""
			if len(c.Volumes) > 0 {
				volumes = pick(zh, "卷 ", "volumes ") + strings.Join(c.Volumes, ", ")
			}
			if disks > 0 {
				behind = pick(zh, fmt.Sprintf("%d 块物理盘", disks), countEN(disks, "physical disk", "physical disks"))
			}
			rows = append(rows, invRow{cat: pick(zh, "RAID 卡", "RAID controller"), item: item, model: c.Name, spec: joinParts(driver, volumes, behind), status: passthroughText(c.Passthrough, zh)})
		}
		for _, a := range hw.RAID {
			status := raidStatus(a, zh)
			spec := ""
			if a.DisksTotal > 0 {
				spec = pick(zh, fmt.Sprintf("%d/%d 块盘在线", a.DisksActive, a.DisksTotal), fmt.Sprintf("%d/%d disks active", a.DisksActive, a.DisksTotal))
			}
			rows = append(rows, invRow{cat: pick(zh, "阵列", "RAID"), item: a.Name, model: a.Level, spec: spec, status: status})
		}
		for _, z := range hw.ZFS {
			members, size := "", ""
			if z.DevicesTotal > 0 {
				members = pick(zh, fmt.Sprintf("%d/%d 块盘在线", z.DevicesOnline, z.DevicesTotal), fmt.Sprintf("%d/%d disks online", z.DevicesOnline, z.DevicesTotal))
			}
			if z.SizeBytes > 0 {
				// zpool counts in powers of two (1.81T), and so does this.
				size = pick(zh, fmt.Sprintf("%s，已用 %.0f%%", binarySize(z.SizeBytes), z.CapPct), fmt.Sprintf("%s, %.0f%% used", binarySize(z.SizeBytes), z.CapPct))
			}
			rows = append(rows, invRow{cat: pick(zh, "ZFS 池", "ZFS pool"), item: z.Name, model: z.Layout, spec: joinParts(members, size), status: zfsStatus(z, zh)})
		}
		for _, n := range hw.Network {
			speed := ""
			if n.SpeedMbps > 0 && n.OperState == "up" {
				speed = linkSpeedText(n.SpeedMbps)
			}
			duplex := ""
			switch n.Duplex {
			case "full":
				duplex = pick(zh, "全双工", "full duplex")
			case "half":
				duplex = pick(zh, "半双工", "half duplex")
			}
			if speed == "" {
				duplex = ""
			}
			mac := ""
			if n.MAC != "" {
				mac = "MAC " + n.MAC
			}
			rows = append(rows, invRow{cat: pick(zh, "网卡", "NIC"), item: n.Name, model: n.Model, spec: joinParts(speed, duplex, mac), status: linkStateText(n, zh)})
		}
		for i, g := range hw.GPUs {
			spec := ""
			if g.MemTotalMB > 0 {
				spec = pick(zh, "显存 ", "memory ") + binarySize(uint64(g.MemTotalMB*(1<<20)))
			}
			rows = append(rows, invRow{cat: "GPU", item: "#" + strconv.Itoa(i+1), model: g.Name, spec: spec})
		}
		if hw.System != nil {
			for _, a := range hw.System.DisplayAdapters {
				rows = append(rows, invRow{cat: pick(zh, "显示适配器", "Display adapter"), model: a})
			}
		}
	}
	return rows
}

// controllerName names the RAID controller a disk is read through, by the
// path the disk's via gives.
func controllerName(hw *HardwareInfo, path string) string {
	for _, c := range hw.Controllers {
		if c.Path == path && c.Name != "" {
			return c.Name
		}
	}
	return path
}

// passthroughText says in words whether the disks behind a RAID controller
// are read, as the hardware tab does.
func passthroughText(state string, zh bool) string {
	switch state {
	case "ok":
		return pick(zh, "物理盘经控制器读取", "disks read through it")
	case "direct":
		return pick(zh, "JBOD 直通，物理盘由系统直接读取", "JBOD: its disks are read directly by the system")
	case "no-answer":
		return pick(zh, "超过 1 小时未读到物理盘", "no disk readings for over an hour")
	case "off":
		return pick(zh, "已关闭读取（RAID_PASSTHROUGH=off）", "reading turned off (RAID_PASSTHROUGH=off)")
	case "no-smartctl":
		return pick(zh, "未安装 smartmontools", "smartmontools not installed")
	case "old-smartctl":
		return pick(zh, "smartctl 版本过旧（需 7.0 以上）", "smartctl too old (7.0 or later needed)")
	case "timeout":
		return pick(zh, "控制器未及时响应", "the controller did not answer in time")
	case "error":
		return pick(zh, "未能列出物理盘", "could not list its disks")
	case "unsupported":
		return pick(zh, "不读取此类控制器的物理盘", "its disks are not read")
	}
	return ""
}

// cacheText writes an L3 cache the way the hardware tab does: "8 MiB",
// "27.5 MiB", or the total with its parts when there are several, in the
// language's brackets ("128 MiB (8 × 16 MiB)", 「128 MiB（8 × 16 MiB）」).
// Agents report the size of one as "8192K".
func cacheText(size string, instances int, zh bool) string {
	m := cacheSizeRe.FindStringSubmatch(strings.TrimSpace(size))
	if m == nil {
		return size
	}
	kib, err := strconv.ParseFloat(m[1], 64)
	if err != nil || kib <= 0 {
		return size
	}
	switch strings.ToUpper(m[2]) {
	case "M":
		kib *= 1024
	case "G":
		kib *= 1024 * 1024
	}
	each := kibText(kib)
	if instances > 1 {
		parts := strconv.Itoa(instances) + " × " + each
		return kibText(kib*float64(instances)) + pick(zh, "（"+parts+"）", " ("+parts+")")
	}
	return each
}

var cacheSizeRe = regexp.MustCompile(`^([\d.]+)\s*([KMG])?`)

// biosText writes an agent's "version (date)" with the date year first, in
// the language's brackets, as the hardware tab does: SMBIOS writes the date
// month first ("04/12/2022"), which most of the world reads as 4 December;
// Windows agents already send "2022-04-12". Anything else, a two-digit year
// included, is kept as reported.
func biosText(s string, zh bool) string {
	m := biosDateRe.FindStringSubmatch(s)
	if m == nil {
		return s
	}
	date := m[5]
	if date == "" {
		mo, _ := strconv.Atoi(m[2])
		day, _ := strconv.Atoi(m[3])
		if mo < 1 || mo > 12 || day < 1 || day > 31 {
			return s
		}
		date = fmt.Sprintf("%s-%02d-%02d", m[4], mo, day)
	}
	return m[1] + pick(zh, "（"+date+"）", " ("+date+")")
}

var biosDateRe = regexp.MustCompile(`^(.*\S)\s+\((?:(\d{1,2})/(\d{1,2})/(\d{4})|(\d{4}-\d{2}-\d{2}))\)$`)

func kibText(kib float64) string {
	v, unit := kib, "KiB"
	if v >= 1024 {
		v, unit = v/1024, "MiB"
	}
	if v >= 1024 {
		v, unit = v/1024, "GiB"
	}
	return trimZero(strconv.FormatFloat(v, 'f', 1, 64)) + " " + unit
}

// linkSpeedText writes a negotiated speed as the hardware tab does
// ("100 Mbps", "1 Gbps", "2.5 Gbps", "25 Gbps").
func linkSpeedText(mbps int) string {
	if mbps >= 1000 {
		return trimZero(strconv.FormatFloat(float64(mbps)/1000, 'f', 1, 64)) + " Gbps"
	}
	return strconv.Itoa(mbps) + " Mbps"
}

// linkStateText names a port's state in the words of the hardware tab.
func linkStateText(n NetInterface, zh bool) string {
	switch {
	case n.OperState == "up":
		return pick(zh, "已连接", "up")
	case n.AdminState == "down":
		return pick(zh, "未启用", "disabled")
	case n.OperState == "" || n.OperState == "unknown":
		return pick(zh, "未知", "unknown")
	}
	return pick(zh, "已断开", "down")
}

// raidStatus: an array's state and any operation in progress, as the
// hardware tab shows them ("降级，重建中 12.5%", "正常，校验中 40%").
func raidStatus(a RAIDArray, zh bool) string {
	var status string
	switch {
	case strings.EqualFold(a.State, "inactive"):
		return pick(zh, "未激活", "inactive")
	case a.Degraded || (a.DisksTotal > 0 && a.DisksActive < a.DisksTotal):
		status = pick(zh, "降级", "degraded")
	default:
		status = pick(zh, "正常", "healthy")
	}
	if a.RebuildPct == nil {
		return status
	}
	pct := trimZero(strconv.FormatFloat(*a.RebuildPct, 'f', 1, 64)) + "%"
	var op string
	switch a.Sync {
	case "check":
		op = pick(zh, "校验中 ", "checking ")
	case "resync":
		op = pick(zh, "同步中 ", "resyncing ")
	case "reshape":
		op = pick(zh, "重塑中 ", "reshaping ")
	default:
		op = pick(zh, "重建中 ", "rebuilding ")
	}
	return status + pick(zh, "，", ", ") + op + pct
}

// zfsStatus: a pool's state in the hardware tab's words, any resilver as
// raidStatus puts an array's rebuild, and any errors ("降级，重建中 12.5% ·
// 错误 3"). A state the tab has no word for stays zpool's own.
func zfsStatus(z ZFSPool, zh bool) string {
	var status string
	switch strings.ToUpper(strings.TrimSpace(z.State)) {
	case "ONLINE":
		status = pick(zh, "正常", "healthy")
	case "DEGRADED":
		status = pick(zh, "降级", "degraded")
	case "FAULTED":
		status = pick(zh, "故障", "faulted")
	case "OFFLINE":
		status = pick(zh, "离线", "offline")
	case "UNAVAIL":
		status = pick(zh, "不可用", "unavailable")
	case "REMOVED":
		status = pick(zh, "已移除", "removed")
	case "SUSPENDED":
		status = pick(zh, "已挂起", "suspended")
	default:
		status = strings.TrimSpace(z.State)
	}
	if z.RebuildPct != nil {
		op := pick(zh, "重建中 ", "resilvering ") + trimZero(strconv.FormatFloat(*z.RebuildPct, 'f', 1, 64)) + "%"
		if status == "" {
			status = op
		} else {
			status += pick(zh, "，", ", ") + op
		}
	}
	errText := ""
	if z.Errors > 0 {
		errText = pick(zh, "错误 "+strconv.FormatInt(z.Errors, 10), countEN(z.Errors, "error", "errors"))
	}
	return joinParts(status, errText)
}

func joinWords(a, b string) string {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	switch {
	case a == "":
		return b
	case b == "" || strings.HasPrefix(strings.ToLower(b), strings.ToLower(a)):
		if b != "" {
			return b
		}
		return a
	}
	return a + " " + b
}

// csvCell keeps a spreadsheet from running agent-reported text as a formula
// ("=HYPERLINK(…)" as a disk model): such a cell gets a leading apostrophe.
func csvCell(s string) string {
	s = strings.TrimSpace(s)
	if s != "" && strings.ContainsRune("=+-@\t\r", rune(s[0])) {
		return "'" + s
	}
	return s
}

// GET /api/admin/inventory?lang=zh|en
func handleAdminInventory(store *Store, w http.ResponseWriter, r *http.Request) {
	if !isAuthenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	zh := r.URL.Query().Get("lang") != "en"
	metrics, err := store.List()
	if err != nil {
		http.Error(w, "failed to read servers", http.StatusInternalServerError)
		return
	}
	header := inventoryHeader[1]
	if zh {
		header = inventoryHeader[0]
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="pulse-ds-inventory-%s.csv"`, time.Now().Format("20060102")))
	w.Header().Set("Cache-Control", "no-store")
	// The byte order mark makes Excel read the file as UTF-8.
	_, _ = w.Write([]byte{0xEF, 0xBB, 0xBF})
	cw := csv.NewWriter(w)
	cw.UseCRLF = true
	_ = cw.Write(header)
	for _, m := range metrics {
		for _, row := range inventoryRows(m, zh) {
			_ = cw.Write([]string{
				csvCell(m.Name), csvCell(m.ID), csvCell(m.Location), csvCell(row.cat), csvCell(row.item),
				csvCell(row.model), csvCell(row.serial), csvCell(row.spec), csvCell(row.status),
			})
		}
	}
	cw.Flush()
}
