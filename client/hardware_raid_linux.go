//go:build linux
// +build linux

package main

import (
	"bufio"
	"encoding/json"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ---------------------------------------------------------------- hardware RAID
//
// A hardware RAID controller shows the system its logical volumes (a PERC's
// "sda") and keeps the disks behind them to itself: lsblk and smartctl see
// only the volume, which has no S.M.A.R.T. of its own. The disks behind a
// MegaRAID controller (LSI / Avago / Broadcom MegaRAID, Dell PERC, and the
// Lenovo, Fujitsu, Cisco, Supermicro and HPE MR cards built on it; driver
// megaraid_sas) are read through the controller the way smartd reads them:
// `smartctl --scan` asks the controller for its list of disks, and each one
// is read with `smartctl -d megaraid,N /dev/bus/H`.
//
// What keeps that safe for the controller and the machine:
//   - smartctl finds the disks itself (one read-only firmware command lists
//     them); the agent never guesses at disk numbers;
//   - each disk is asked what a directly attached one is (-i -H -A, under
//     -n standby): who it is, its verdict, its attributes. No self-test is
//     started, no setting changed, nothing written. A SAS disk the
//     controller has spun down says so and is left asleep. A SATA disk
//     cannot be asked through a MegaRAID (the controller does not hand back
//     the registers the answer comes in), so smartctl reads it regardless;
//     the agent's log says so once per controller;
//   - a disk the controller passes to the system as it is (JBOD) is read
//     directly, as the system sees it, and never through the controller;
//   - one disk at a time, once every raidSmartInterval (smartd's own default
//     is 30 minutes), on a goroutine of its own, so a controller that stops
//     answering delays only these readings, never the rest of the snapshot;
//     a read that runs out of time leaves that controller alone for
//     raidBackoff, and while one is left alone no scan is made (a scan asks
//     every controller); a round never runs longer than raidRoundBudget;
//   - a call that does not come back holds its round, so nothing queues
//     behind it, and no round starts while a smartctl from before (an
//     earlier run of the agent, or another tool) still waits on a
//     controller; the first round waits raidFirstRound after the agent
//     starts, so an agent restarting over and over does not ask each time;
//   - the volumes themselves are not sent smartctl at all;
//   - RAID_PASSTHROUGH=off in the agent's environment turns it off.
//
// And what it reports holds: a disk that stops answering (one the
// controller has failed keeps its place in the list) shows as not answering
// after raidNoAnswerAfter reads instead of with its last readings, and so do
// the disks of a controller that has not answered for raidStaleAfter; a
// controller that suddenly lists none of its disks keeps them as last read.
//
// Other controllers (HPE Smart Array) are named with their volumes, but the
// disks behind them are not read: smartctl cannot list them, and guessing at
// disk numbers is what this design avoids.

var (
	raidSmartInterval = 15 * time.Minute
	raidScanTimeout   = 30 * time.Second
	raidReadTimeout   = 20 * time.Second
	raidRoundBudget   = 3 * time.Minute
	raidBackoff       = 30 * time.Minute
	// raidStuckAfter: a smartctl call on a controller that has not come
	// back by then is stuck in the driver (a wedged controller keeps the
	// ioctl, and the process, from ending even when killed). The round
	// cannot go on, so no other call piles up behind it; the controller
	// shows as not answering until the call returns.
	raidStuckAfter = 2 * time.Minute
	// raidFirstRound: how long after the agent starts the first round waits.
	raidFirstRound = 2 * time.Minute
	// raidNoAnswerAfter: the reads in a row a disk that has answered before
	// may leave unanswered before it shows as not answering.
	raidNoAnswerAfter = 2
	// raidStaleAfter: how long a controller may go without answering a
	// round (it times out again and again, or lists none of its disks)
	// before its disks' readings are no longer shown as current.
	raidStaleAfter = time.Hour
	// raidUptime: seconds since the machine booted, against which a
	// process's start is measured (strandedSmartctl).
	raidUptime = readSysinfoUptime

	sysSCSIHostDir = "/sys/class/scsi_host"
	sysBlockDir    = "/sys/block"
	procDir        = "/proc"
)

// raidDrivers: the kernel drivers of hardware RAID controllers, and whether
// the disks behind them can be read from here.
var raidDrivers = map[string]bool{
	"megaraid_sas": true,  // LSI / Avago / Broadcom MegaRAID, Dell PERC and the cards built on them
	"hpsa":         false, // HPE Smart Array P4xx (Gen8, Gen9)
	"smartpqi":     false, // HPE Smart Array SR (Gen10), Microchip SmartRAID
}

// raidPassthroughEnabled: RAID_PASSTHROUGH=off (or 0, false, no) keeps the
// agent from reading through the controllers.
func raidPassthroughEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("RAID_PASSTHROUGH"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

type raidHost struct {
	no     int // the SCSI host number: smartctl's /dev/bus/<no>
	driver string
	pciDir string // its PCI device in sysfs, "" when it is none
}

var pciAddrRe = regexp.MustCompile(`^[0-9a-f]{4}:[0-9a-f]{2}:[0-9a-f]{2}\.[0-7]$`)

// raidHosts lists the SCSI hosts a hardware RAID driver runs, by number.
func raidHosts() map[int]raidHost {
	entries, err := os.ReadDir(sysSCSIHostDir)
	if err != nil {
		return nil
	}
	hosts := map[int]raidHost{}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "host") {
			continue
		}
		no, err := strconv.Atoi(strings.TrimPrefix(e.Name(), "host"))
		if err != nil || no < 0 {
			continue
		}
		dir := filepath.Join(sysSCSIHostDir, e.Name())
		drv := readFile(filepath.Join(dir, "proc_name"))
		if _, ok := raidDrivers[drv]; !ok {
			continue
		}
		h := raidHost{no: no, driver: drv}
		// .../0000:03:00.0/host6: the host hangs off its PCI function.
		if dev, err := filepath.EvalSymlinks(filepath.Join(dir, "device")); err == nil {
			if p := filepath.Dir(dev); pciAddrRe.MatchString(filepath.Base(p)) {
				h.pciDir = p
			}
		}
		hosts[no] = h
	}
	return hosts
}

// scsiAddress reads where a block device sits on its SCSI host (host,
// channel, target) from its sysfs device link ("6:2:0:0").
func scsiAddress(name string) (host, channel, target int, ok bool) {
	link, err := os.Readlink(filepath.Join(sysBlockDir, name, "device"))
	if err != nil {
		return 0, 0, 0, false
	}
	hctl := strings.Split(filepath.Base(link), ":")
	if len(hctl) != 4 {
		return 0, 0, 0, false
	}
	h, err1 := strconv.Atoi(hctl[0])
	c, err2 := strconv.Atoi(hctl[1])
	tg, err3 := strconv.Atoi(hctl[2])
	if err1 != nil || err2 != nil || err3 != nil {
		return 0, 0, 0, false
	}
	return h, c, tg, true
}

// raidVolumeHost says whether a block device is a logical volume of one of
// the hosts, and which. A MegaRAID puts its volumes on SCSI channels 2 and 3
// (MEGASAS_IS_LOGICAL; disks it passes through as JBOD sit on 0 and 1 and
// are read directly); a Smart Array calls them "LOGICAL VOLUME".
func raidVolumeHost(name string, hosts map[int]raidHost) (int, bool) {
	if len(hosts) == 0 {
		return 0, false
	}
	no, channel, _, ok := scsiAddress(name)
	if !ok {
		return 0, false
	}
	h, ok := hosts[no]
	if !ok {
		return 0, false
	}
	if h.driver == "megaraid_sas" {
		return no, channel >= 2
	}
	return no, strings.EqualFold(readFile(filepath.Join(sysBlockDir, name, "device", "model")), "LOGICAL VOLUME")
}

// megaraidJBOD says which disk behind a MegaRAID a block device is when the
// controller passes it to the system as it is (JBOD, channel 0 or 1): the
// driver puts disk N at channel N/128, target N%128 (MEGASAS_DEV_INDEX).
func megaraidJBOD(name string, hosts map[int]raidHost) (bus, did int, ok bool) {
	no, channel, target, ok := scsiAddress(name)
	if !ok || hosts[no].driver != "megaraid_sas" || channel < 0 || channel >= 2 || target < 0 || target >= 128 {
		return 0, 0, false
	}
	return no, channel*128 + target, true
}

// pciSubsystemName looks a card up in pci.ids by its subsystem ids (under
// the 3108 chip, "1028 1f47  PERC H730P Mini"): the name it is sold under.
// The file is read on demand, as only a RAID controller asks, and the answer
// is kept (raidNames).
func pciSubsystemName(vendor, device, subVendor, subDevice string) string {
	norm := func(s string) string { return strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x") }
	v, d, sv, sd := norm(vendor), norm(device), norm(subVendor), norm(subDevice)
	if v == "" || d == "" || sv == "" || sd == "" {
		return ""
	}
	for _, p := range pciIDsPaths {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		name := findPCISubsystem(f, v, d, sv+" "+sd)
		f.Close()
		return name
	}
	return ""
}

func findPCISubsystem(r io.Reader, vendor, device, sub string) string {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	inVendor, inDevice := false, false
	for sc.Scan() {
		line := sc.Text()
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		switch {
		case strings.HasPrefix(line, "\t\t"):
			if inDevice {
				if f := strings.SplitN(strings.TrimSpace(line), "  ", 2); len(f) == 2 && strings.EqualFold(strings.Join(strings.Fields(f[0]), " "), sub) {
					return strings.TrimSpace(f[1])
				}
			}
		case strings.HasPrefix(line, "\t"):
			if inVendor {
				if inDevice {
					return "" // past the device's subsystems
				}
				inDevice = strings.EqualFold(strings.Fields(line)[0], device)
			}
		default:
			if inVendor {
				return "" // past the vendor
			}
			inVendor = strings.HasPrefix(strings.ToLower(line), vendor+"  ")
		}
	}
	return ""
}

var (
	raidNamesMu sync.Mutex
	raidNames   = map[string]string{}
)

// raidControllerName names a controller as its maker sells it: the PCI
// subsystem ("PERC H730P Mini", "MegaRAID SAS 9361-8i"), else the model its
// volumes carry, else the chip ("Broadcom / LSI MegaRAID SAS-3 3108
// [Invader]"), else its driver.
func raidControllerName(h raidHost, volumeModel string) string {
	key := h.pciDir + "|" + volumeModel + "|" + h.driver
	raidNamesMu.Lock()
	defer raidNamesMu.Unlock()
	if name, ok := raidNames[key]; ok {
		return name
	}
	name := ""
	var vendor, device string
	if h.pciDir != "" {
		vendor, device = readFile(filepath.Join(h.pciDir, "vendor")), readFile(filepath.Join(h.pciDir, "device"))
		name = pciSubsystemName(vendor, device, readFile(filepath.Join(h.pciDir, "subsystem_vendor")), readFile(filepath.Join(h.pciDir, "subsystem_device")))
	}
	if name == "" && volumeModel != "" && !strings.EqualFold(volumeModel, "LOGICAL VOLUME") {
		name = volumeModel
	}
	if name == "" && vendor != "" && device != "" {
		if n := pciName(vendor, device); !pciRawIDRe.MatchString(n) {
			name = n
		}
	}
	if name == "" {
		name = h.driver
	}
	raidNames[key] = name
	return name
}

// megaraidScanRe: a disk `smartctl --scan` found behind a MegaRAID, as
// "/dev/bus/6 -d megaraid,8 # /dev/bus/6 [megaraid_disk_08], SCSI device".
var megaraidScanRe = regexp.MustCompile(`^/dev/bus/(\d{1,4})\s+-d\s+(?:sat\+)?megaraid,(\d{1,4})(?:\s|$)`)

// parseMegaraidScan reads `smartctl --scan` into each controller's disk
// numbers, in the order the controller lists them. Anything else the scan
// lists (directly attached disks, NVMe) is not this reader's.
func parseMegaraidScan(text string) map[int][]int {
	out := map[int][]int{}
	seen := map[[2]int]bool{}
	for _, line := range strings.Split(text, "\n") {
		m := megaraidScanRe.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			continue
		}
		bus, _ := strconv.Atoi(m[1])
		did, _ := strconv.Atoi(m[2])
		if did > 255 || seen[[2]int{bus, did}] {
			continue
		}
		seen[[2]int{bus, did}] = true
		out[bus] = append(out[bus], did)
	}
	return out
}

// raidDisk is what the reader knows of one disk behind a controller.
type raidDisk struct {
	d       DiskHardware // its last answer: who it is, and its readings
	contact time.Time    // when it last answered, or said it was asleep
	misses  int          // the reads in a row it has left unanswered since
}

// raidState is what the reader goroutine leaves for the collector.
type raidState struct {
	mu      sync.Mutex
	running bool
	born    time.Time            // when the reader started
	due     time.Time            // when the next round may start
	backoff map[int]time.Time    // controller -> left alone until
	listed  map[int][]int        // controller -> the disks its last good scan listed
	jbod    map[int]map[int]bool // controller -> its disks the system sees directly
	disks   map[string]*raidDisk
	state   map[int]string    // controller -> its Passthrough
	okAt    map[int]time.Time // controller -> when it last answered a round
	next    map[int]int       // controller -> where a round cut short goes on
	busy    map[int]time.Time // controller -> since when a smartctl call on it runs
	stuck   map[int]bool      // controller -> said in the log that its call is stuck
	noted   map[string]bool   // what else has been said once in the log
}

var raidSt = newRAIDState()

func newRAIDState() *raidState {
	now := time.Now()
	return &raidState{
		born:    now,
		due:     now.Add(raidFirstRound),
		backoff: map[int]time.Time{},
		listed:  map[int][]int{},
		jbod:    map[int]map[int]bool{},
		disks:   map[string]*raidDisk{},
		state:   map[int]string{},
		okAt:    map[int]time.Time{},
		next:    map[int]int{},
		busy:    map[int]time.Time{},
		stuck:   map[int]bool{},
		noted:   map[string]bool{},
	}
}

// calling marks the controllers a smartctl call is about to ask (on) or has
// asked (off), for the collector to tell a call that is stuck.
func (st *raidState) calling(buses []int, on bool) {
	now := time.Now()
	st.mu.Lock()
	for _, b := range buses {
		if on {
			st.busy[b] = now
		} else {
			delete(st.busy, b)
			delete(st.stuck, b)
		}
	}
	st.mu.Unlock()
}

// firstTime says whether something is to be said in the log: once, until
// it is forgotten (delete(st.noted, key)). The caller holds st.mu.
func (st *raidState) firstTime(key string) bool {
	if st.noted[key] {
		return false
	}
	st.noted[key] = true
	return true
}

func raidDiskKey(bus, did int) string { return strconv.Itoa(bus) + "/" + strconv.Itoa(did) }

// setState records a controller's Passthrough and says, once per change,
// what it means for an operator reading the agent's log.
func (st *raidState) setState(bus int, state string) {
	st.mu.Lock()
	prev := st.state[bus]
	st.state[bus] = state
	n := 0
	for _, did := range st.listed[bus] {
		if _, ok := st.disks[raidDiskKey(bus, did)]; ok {
			n++
		}
	}
	st.mu.Unlock()
	if prev == state {
		return
	}
	switch state {
	case "ok":
		log.Printf("🧩 RAID /dev/bus/%d: %d disk(s) read through the controller", bus, n)
	case "direct":
		log.Printf("🧩 RAID /dev/bus/%d: the controller passes its disks to the system as they are (JBOD); they are read directly", bus)
	case "timeout":
		log.Printf("⚠️  RAID /dev/bus/%d: the controller did not answer smartctl in time; it is left alone for %d minutes", bus, int(raidBackoff/time.Minute))
	case "old-smartctl":
		log.Printf("⚠️  RAID /dev/bus/%d: smartctl answered without JSON; smartmontools 7.0 or later is needed to read the disks behind the controller", bus)
	case "error":
		log.Printf("⚠️  RAID /dev/bus/%d: smartctl --scan listed none of the controller's disks; they are kept as last read", bus)
	}
}

// startRAIDRound starts reading the disks behind the MegaRAID controllers
// when a round is due and none is running. It never waits for the round.
func startRAIDRound(now time.Time, hosts map[int]raidHost) {
	var buses []int
	for no, h := range hosts {
		if raidDrivers[h.driver] {
			buses = append(buses, no)
		}
	}
	if len(buses) == 0 || !raidPassthroughEnabled() {
		return
	}
	st := raidSt
	st.mu.Lock()
	if st.running || now.Before(st.due) {
		st.mu.Unlock()
		return
	}
	st.running = true
	st.due = now.Add(raidSmartInterval)
	st.mu.Unlock()
	sort.Ints(buses)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Printf("⚠️  RAID: reading the disks behind the controller failed: %v", r)
			}
			st.mu.Lock()
			st.running = false
			st.mu.Unlock()
		}()
		st.round(buses)
	}()
}

// round reads every disk behind the given controllers once, one at a time.
func (st *raidState) round(buses []int) {
	start := time.Now()
	var due []int
	held := false // a controller is being left alone
	st.mu.Lock()
	for _, b := range buses {
		if start.Before(st.backoff[b]) {
			held = true
		} else {
			due = append(due, b)
		}
	}
	st.mu.Unlock()
	if len(due) == 0 {
		return
	}
	if _, err := exec.LookPath("smartctl"); err != nil {
		for _, b := range due {
			st.setState(b, "no-smartctl")
		}
		return
	}
	// A call from before still waiting on a controller has not been
	// answered: another one would only queue behind it.
	if pid := strandedSmartctl(os.Getpid()); pid > 0 {
		st.mu.Lock()
		say := st.firstTime("stranded")
		st.mu.Unlock()
		if say {
			log.Printf("⚠️  RAID: smartctl (pid %d) has been waiting on a controller for over %s; the controllers are not asked until it is gone", pid, raidStuckAfter)
		}
		for _, b := range due {
			st.setState(b, "timeout")
		}
		return
	}
	st.mu.Lock()
	delete(st.noted, "stranded")
	st.mu.Unlock()

	var listed map[int][]int
	if held {
		// `smartctl --scan` asks every MegaRAID for its list, the one being
		// left alone too: the others are read from their last list.
		listed = map[int][]int{}
		st.mu.Lock()
		for _, b := range due {
			listed[b] = st.listed[b]
		}
		st.mu.Unlock()
	} else {
		st.calling(due, true)
		out, ok, timedOut := runCmdStatus(raidScanTimeout, "smartctl", "--scan")
		st.calling(due, false)
		if timedOut || !ok {
			state := "error"
			if timedOut {
				state = "timeout"
				st.mu.Lock()
				for _, b := range due {
					st.backoff[b] = time.Now().Add(raidBackoff)
				}
				st.mu.Unlock()
			}
			for _, b := range due {
				st.setState(b, state)
			}
			return
		}
		listed = parseMegaraidScan(string(out))
	}
	deadline := start.Add(raidRoundBudget)
	for _, bus := range due {
		st.readController(bus, listed[bus], held, deadline)
	}
}

// readController reads the disks one controller listed, as many as the
// round's time allows.
func (st *raidState) readController(bus int, all []int, held bool, deadline time.Time) {
	st.mu.Lock()
	if len(all) == 0 && (held || len(st.listed[bus]) > 0) {
		st.mu.Unlock()
		if !held {
			// A controller that had disks lists none: a list it could not
			// make (busy, or resetting), which smartctl passes over in
			// silence. The disks have not gone anywhere.
			st.setState(bus, "error")
		}
		return
	}
	st.listed[bus] = all
	// A disk the controller no longer lists is gone from it: forget its
	// readings, so a disk put in its place starts afresh.
	keep := map[string]bool{}
	for _, did := range all {
		keep[raidDiskKey(bus, did)] = true
	}
	prefix := strconv.Itoa(bus) + "/"
	for k := range st.disks {
		if strings.HasPrefix(k, prefix) && !keep[k] {
			delete(st.disks, k)
		}
	}
	var dids []int
	for _, did := range all {
		if st.jbod[bus][did] {
			delete(st.disks, raidDiskKey(bus, did)) // read directly, as the system sees it
			continue
		}
		dids = append(dids, did)
	}
	first := st.next[bus]
	st.mu.Unlock()
	if len(dids) == 0 {
		state := "ok"
		if len(all) > 0 {
			state = "direct"
		}
		st.mu.Lock()
		st.okAt[bus] = time.Now()
		st.mu.Unlock()
		st.setState(bus, state)
		return
	}
	state, tried := "ok", false
	for i := 0; i < len(dids); i++ {
		k := (first + i) % len(dids)
		if time.Now().After(deadline) {
			// Out of time this round: the next one starts here.
			st.mu.Lock()
			st.next[bus] = k
			st.mu.Unlock()
			break
		}
		tried = true
		st.calling([]int{bus}, true)
		fresh, how, unchecked := readMegaraidDisk(bus, dids[k])
		st.calling([]int{bus}, false)
		if how == "timeout" {
			state = "timeout"
			st.mu.Lock()
			st.backoff[bus] = time.Now().Add(raidBackoff)
			st.next[bus] = (k + 1) % len(dids) // the one that hung goes last next time
			st.mu.Unlock()
			break
		}
		if how == "old-smartctl" {
			state = how
			break
		}
		st.record(bus, dids[k], fresh, how, time.Now())
		st.mu.Lock()
		say := unchecked && st.firstTime("unchecked/"+strconv.Itoa(bus))
		if i == len(dids)-1 {
			st.next[bus] = 0
		}
		st.mu.Unlock()
		if say {
			log.Printf("ℹ️  RAID /dev/bus/%d: smartctl cannot ask a SATA disk behind this controller whether it is asleep, so it reads the disk regardless; a spare the controller has spun down is woken every %d minutes. RAID_PASSTHROUGH=off stops the reads.", bus, int(raidSmartInterval/time.Minute))
		}
	}
	if !tried {
		return // out of time before this controller: it stays as it was
	}
	if state == "ok" {
		st.mu.Lock()
		st.okAt[bus] = time.Now()
		st.mu.Unlock()
	}
	st.setState(bus, state)
}

// record keeps what a read of one disk said. An answer replaces what was
// known of the disk, but keeps its verdict when this answer has none (a
// failing disk must not pass for one read and fail again with the next). A
// disk asleep keeps its last readings. One that gives no answer keeps them
// too, and counts the reads it has left unanswered.
func (st *raidState) record(bus, did int, fresh DiskHardware, how string, now time.Time) {
	key := raidDiskKey(bus, did)
	st.mu.Lock()
	defer st.mu.Unlock()
	prev := st.disks[key]
	if prev != nil && fresh.Serial != "" && prev.d.Serial != "" && !strings.EqualFold(fresh.Serial, prev.d.Serial) {
		prev = nil // another disk under the same number
	}
	switch how {
	case "answered":
		if fresh.SMARTStatus == "" && prev != nil {
			fresh.SMARTStatus = prev.d.SMARTStatus
		}
		st.disks[key] = &raidDisk{d: fresh, contact: now}
		delete(st.noted, "quiet/"+key)
	case "asleep":
		if prev == nil {
			st.disks[key] = &raidDisk{d: fresh, contact: now}
			return
		}
		prev.contact, prev.misses = now, 0
		delete(st.noted, "quiet/"+key)
	default: // no answer
		if prev == nil {
			st.disks[key] = &raidDisk{d: fresh, misses: 1}
			return
		}
		prev.misses++
		if prev.misses >= raidNoAnswerAfter && !prev.contact.IsZero() && st.firstTime("quiet/"+key) {
			who := strings.TrimSpace(prev.d.Model + " " + prev.d.Serial)
			if who != "" {
				who = " (" + who + ")"
			}
			log.Printf("⚠️  RAID /dev/bus/%d: megaraid,%d%s has left %d reads in a row unanswered; the controller still lists it", bus, did, who, prev.misses)
		}
	}
}

// readMegaraidDisk reads one disk behind a MegaRAID with the questions any
// disk is asked (applySMART). How it went: "answered" (S.M.A.R.T. data),
// "asleep" (the disk said it was in standby, and was left so), "unanswered"
// (nothing, or nothing of S.M.A.R.T.), "timeout", or "old-smartctl" (no
// JSON). unchecked: smartctl could not ask the disk whether it was asleep,
// and read it regardless.
func readMegaraidDisk(bus, did int) (d DiskHardware, how string, unchecked bool) {
	d = DiskHardware{Device: "megaraid," + strconv.Itoa(did), Via: "/dev/bus/" + strconv.Itoa(bus)}
	out, ok, timedOut := runCmdStatus(raidReadTimeout, "smartctl", "-j", "-n", "standby", "-i", "-H", "-A", "-d", d.Device, d.Via)
	if timedOut {
		return d, "timeout", false
	}
	if !ok {
		return d, "unanswered", false
	}
	if !json.Valid(out) {
		return d, "old-smartctl", false
	}
	asleep, unchecked := smartctlPowerNotes(out)
	if parseSmartctlJSON(out, &d) {
		return d, "answered", unchecked
	}
	if asleep {
		return d, "asleep", false
	}
	return d, "unanswered", unchecked
}

// smartctlPowerNotes reads what smartctl said of the drive's power mode:
// that it found the drive asleep and left it so ("Device is in STANDBY
// mode, exit(2)"), or that it could not ask ("CHECK POWER MODE not
// implemented, ignoring -n option": a SATA disk behind a MegaRAID, whose
// controller does not return the registers the answer comes in).
func smartctlPowerNotes(out []byte) (asleep, unchecked bool) {
	var r struct {
		Smartctl struct {
			Messages []struct {
				String string `json:"string"`
			} `json:"messages"`
		} `json:"smartctl"`
	}
	if json.Unmarshal(out, &r) != nil {
		return false, false
	}
	for _, m := range r.Smartctl.Messages {
		if strings.HasPrefix(m.String, "Device is in ") && strings.Contains(m.String, " mode, exit(") {
			asleep = true
		}
		if strings.Contains(m.String, "CHECK POWER MODE not implemented") {
			unchecked = true
		}
	}
	return asleep, unchecked
}

// strandedSmartctl finds a smartctl that is not this agent's own call and has
// been waiting in the kernel (state D) on a MegaRAID for raidStuckAfter: one
// an earlier run of the agent left behind (a call stuck in a wedged
// controller cannot be killed, so it outlives the agent that made it), or
// another tool's. It returns its pid, or 0.
func strandedSmartctl(self int) int {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return 0
	}
	up, ok := raidUptime()
	if !ok {
		return 0
	}
	const userHZ = 100 // /proc counts in USER_HZ, 100 on every Linux (see readContainerUptime)
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 || pid == self {
			continue
		}
		stat, err := os.ReadFile(filepath.Join(procDir, e.Name(), "stat"))
		if err != nil {
			continue
		}
		s := string(stat)
		open, end := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
		if open < 0 || end < open || s[open+1:end] != "smartctl" {
			continue
		}
		f := strings.Fields(s[end+1:])
		if len(f) < 20 || f[0] != "D" {
			continue
		}
		if ppid, err := strconv.Atoi(f[1]); err != nil || ppid == self {
			continue // this agent's own call: the round's watchdog sees to it
		}
		started, err := strconv.ParseInt(f[19], 10, 64)
		if err != nil || up-started/userHZ < int64(raidStuckAfter/time.Second) {
			continue // a call under way, not yet a stuck one
		}
		cmd, _ := os.ReadFile(filepath.Join(procDir, e.Name(), "cmdline"))
		if strings.Contains(string(cmd), "megaraid") || strings.Contains(string(cmd), "--scan") {
			return pid
		}
	}
	return 0
}

// noAnswer is a disk that no longer answers. What it is stays (model, serial,
// firmware, kind, size), and so do the counters that only grow, as what it
// had at least; its temperature and a passing verdict go, as nothing says
// they still hold. A failing verdict stays: a disk that failed and then went
// quiet has not got better.
func noAnswer(d DiskHardware) DiskHardware {
	d.TempC = nil
	if d.SMARTStatus != "failed" {
		d.SMARTStatus = "no-answer"
	}
	return d
}

// raidDisks puts the controllers and the disks read through them into a
// snapshot: each controller's disks right after its last volume, in the
// order the controller lists them. A disk the system sees directly as well
// (a MegaRAID's JBOD disk) is listed once, as the system sees it.
func raidDisks(now time.Time, disks []DiskHardware, hosts map[int]raidHost, volumes map[int][]string) ([]DiskHardware, []RAIDController) {
	if len(hosts) == 0 {
		return disks, nil
	}
	st := raidSt
	jbod := map[int]map[int]bool{}
	for _, d := range disks {
		if bus, did, ok := megaraidJBOD(d.Device, hosts); ok {
			if jbod[bus] == nil {
				jbod[bus] = map[int]bool{}
			}
			jbod[bus][did] = true
		}
	}
	st.mu.Lock()
	st.jbod = jbod
	st.mu.Unlock()
	startRAIDRound(now, hosts)
	enabled := raidPassthroughEnabled()
	seen := map[string]bool{}
	models := map[string]string{}
	for _, d := range disks {
		if sn := strings.ToUpper(strings.TrimSpace(d.Serial)); sn != "" {
			seen[sn] = true
		}
		models[d.Device] = d.Model
	}
	nos := make([]int, 0, len(hosts))
	for no := range hosts {
		nos = append(nos, no)
	}
	sort.Ints(nos)
	var ctrls []RAIDController
	for _, no := range nos {
		h := hosts[no]
		vols := volumes[no]
		if !raidDrivers[h.driver] && len(vols) == 0 {
			continue // a Smart Array in HBA mode: its disks are listed as they are
		}
		model := ""
		if len(vols) > 0 {
			model = models[vols[0]]
		}
		c := RAIDController{Name: raidControllerName(h, model), Driver: h.driver, Volumes: vols}
		if !raidDrivers[h.driver] {
			c.Passthrough = "unsupported"
			ctrls = append(ctrls, c)
			continue
		}
		c.Path = "/dev/bus/" + strconv.Itoa(no)
		if !enabled {
			c.Passthrough = "off"
			ctrls = append(ctrls, c)
			continue
		}
		var pds []DiskHardware
		st.mu.Lock()
		c.Passthrough = st.state[no]
		if since, ok := st.busy[no]; ok && now.Sub(since) > raidStuckAfter {
			c.Passthrough = "timeout"
			if !st.stuck[no] {
				st.stuck[no] = true
				log.Printf("⚠️  RAID /dev/bus/%d: smartctl has not come back for %s; the controller is not answering, and nothing more is asked of it until it does", no, now.Sub(since).Round(time.Second))
			}
		}
		// A controller that has not answered a round for raidStaleAfter:
		// what its disks said last is too old to be shown as current.
		okAt := st.okAt[no]
		if okAt.IsZero() {
			okAt = st.born
		}
		quiet := (c.Passthrough == "timeout" || c.Passthrough == "error") && now.Sub(okAt) > raidStaleAfter
		if quiet {
			c.Passthrough = "no-answer"
			if st.firstTime("quiet/" + c.Path) {
				log.Printf("⚠️  RAID %s: no round has been answered for %s; its disks show as not answering", c.Path, now.Sub(okAt).Round(time.Minute))
			}
		} else {
			delete(st.noted, "quiet/"+c.Path)
		}
		for _, did := range st.listed[no] {
			if st.jbod[no][did] {
				continue
			}
			rd, ok := st.disks[raidDiskKey(no, did)]
			if !ok {
				continue
			}
			pd := rd.d
			if quiet || (rd.misses >= raidNoAnswerAfter && !rd.contact.IsZero()) {
				pd = noAnswer(pd)
			}
			if sn := strings.ToUpper(strings.TrimSpace(pd.Serial)); sn != "" {
				if seen[sn] {
					continue
				}
				seen[sn] = true
			}
			pds = append(pds, pd)
		}
		st.mu.Unlock()
		ctrls = append(ctrls, c)
		if len(pds) == 0 {
			continue
		}
		at := len(disks)
		for i := range disks {
			for _, v := range vols {
				if disks[i].Device == v {
					at = i + 1
				}
			}
		}
		merged := make([]DiskHardware, 0, len(disks)+len(pds))
		merged = append(merged, disks[:at]...)
		merged = append(merged, pds...)
		disks = append(merged, disks[at:]...)
	}
	return disks, ctrls
}
