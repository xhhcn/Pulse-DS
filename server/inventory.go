package main

import (
	"encoding/csv"
	"fmt"
	"net/http"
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
			bios = "BIOS " + s.BIOS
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
			parts = append(parts, "L3 "+c.L3Cache)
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
			if kind == "NVME" {
				kind = "NVMe"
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
			}
			if d.WearPct != nil {
				status = joinParts(status, pick(zh, "剩余寿命 ", "life left ")+strconv.FormatFloat(100-*d.WearPct, 'f', 0, 64)+"%")
			}
			rows = append(rows, invRow{cat: pick(zh, "磁盘", "Disk"), item: d.Device, model: d.Model, serial: d.Serial, spec: joinParts(size, kind, hours), status: status})
		}
		for _, a := range hw.RAID {
			status := a.State
			if a.Degraded || (a.DisksTotal > 0 && a.DisksActive < a.DisksTotal) {
				status = pick(zh, "降级", "degraded")
			}
			spec := ""
			if a.DisksTotal > 0 {
				spec = pick(zh, fmt.Sprintf("%d/%d 块盘在线", a.DisksActive, a.DisksTotal), fmt.Sprintf("%d/%d disks active", a.DisksActive, a.DisksTotal))
			}
			rows = append(rows, invRow{cat: pick(zh, "阵列", "RAID"), item: a.Name, model: a.Level, spec: spec, status: status})
		}
		for _, z := range hw.ZFS {
			spec := ""
			if z.DevicesTotal > 0 {
				spec = pick(zh, fmt.Sprintf("%d/%d 块盘在线", z.DevicesOnline, z.DevicesTotal), fmt.Sprintf("%d/%d disks online", z.DevicesOnline, z.DevicesTotal))
			}
			rows = append(rows, invRow{cat: pick(zh, "ZFS 池", "ZFS pool"), item: z.Name, model: z.Layout, spec: spec, status: z.State})
		}
		for _, n := range hw.Network {
			speed := ""
			if n.SpeedMbps > 0 {
				speed = strconv.Itoa(n.SpeedMbps) + " Mbps"
			}
			duplex := ""
			switch n.Duplex {
			case "full":
				duplex = pick(zh, "全双工", "full duplex")
			case "half":
				duplex = pick(zh, "半双工", "half duplex")
			}
			rows = append(rows, invRow{cat: pick(zh, "网卡", "NIC"), item: n.Name, spec: joinParts(speed, duplex), status: n.OperState})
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
