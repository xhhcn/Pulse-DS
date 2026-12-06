package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"
)

var alertT0 = time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC)

func testAlertEngine(t *testing.T, store *Store, started time.Time) *alertEngine {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e := newAlertEngine(ctx, store, started)
	e.retryDelays = []time.Duration{5 * time.Millisecond, 5 * time.Millisecond}
	return e
}

func alertHost(id string, updated time.Time, uptime int64, offline bool) SystemMetric {
	return SystemMetric{ID: id, Name: "srv-" + id, UpdatedAt: updated, UptimeSecs: uptime, Alert: offline}
}

func eventKinds(evs []AlertEvent) string {
	var k []string
	for _, ev := range evs {
		k = append(k, ev.Kind)
	}
	return strings.Join(k, ",")
}

func TestAlertOfflineRecoveredAndReboot(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	step := func(m SystemMetric, now time.Time) []AlertEvent {
		evs, _ := e.step([]SystemMetric{m}, now)
		return evs
	}
	if evs := step(alertHost("a", alertT0, 3600, false), alertT0); len(evs) != 0 {
		t.Fatalf("online host: %v", eventKinds(evs))
	}
	// Silent for 30 s of the 60 s grace: not yet.
	if evs := step(alertHost("a", alertT0, 3600, true), alertT0.Add(30*time.Second)); len(evs) != 0 {
		t.Fatalf("within grace: %v", eventKinds(evs))
	}
	evs := step(alertHost("a", alertT0, 3600, true), alertT0.Add(61*time.Second))
	if eventKinds(evs) != "offline" || evs[0].Since == nil || !evs[0].Since.Equal(alertT0) {
		t.Fatalf("after grace: %+v", evs)
	}
	if evs := step(alertHost("a", alertT0, 3600, true), alertT0.Add(5*time.Minute)); len(evs) != 0 {
		t.Fatalf("offline announced twice: %v", eventKinds(evs))
	}
	// Back ten minutes later with an uptime of two minutes: it rebooted.
	back := alertT0.Add(10 * time.Minute)
	evs = step(alertHost("a", back, 120, false), back)
	if eventKinds(evs) != "recovered" || !evs[0].Rebooted || evs[0].Downtime != 600 || evs[0].Uptime != 120 {
		t.Fatalf("recovery: %+v", evs)
	}
	// Reports that agree with that boot (a few seconds of network delay) say nothing.
	if evs := step(alertHost("a", back.Add(3*time.Second), 124, false), back.Add(3*time.Second)); len(evs) != 0 {
		t.Fatalf("steady uptime: %v", eventKinds(evs))
	}
	// A boot while online (back within the grace period) is a reboot.
	later := alertT0.Add(20 * time.Minute)
	evs = step(alertHost("a", later, 30, false), later)
	if eventKinds(evs) != "reboot" || evs[0].Uptime != 30 {
		t.Fatalf("reboot: %+v", evs)
	}
	// A short outage that ends without a boot is no event at all.
	if evs := step(alertHost("a", later, 30, true), later.Add(40*time.Second)); len(evs) != 0 {
		t.Fatalf("short outage: %v", eventKinds(evs))
	}
	if evs := step(alertHost("a", later.Add(45*time.Second), 75, false), later.Add(45*time.Second)); len(evs) != 0 {
		t.Fatalf("short outage without boot: %v", eventKinds(evs))
	}
}

func TestAlertRecoveryWithoutReboot(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	e.step([]SystemMetric{alertHost("a", alertT0, 86400, false)}, alertT0)
	e.step([]SystemMetric{alertHost("a", alertT0, 86400, true)}, alertT0.Add(2*time.Minute))
	back := alertT0.Add(5 * time.Minute)
	evs, _ := e.step([]SystemMetric{alertHost("a", back, 86400+300, false)}, back)
	if eventKinds(evs) != "recovered" || evs[0].Rebooted || evs[0].Downtime != 300 {
		t.Fatalf("network outage, no boot: %+v", evs)
	}
}

// A host whose uptime stalls while the clock runs on (a VM paused, a
// suspend) did not boot again: its uptime is longer than the time since its
// last report, which a boot after that report could not be.
func TestAlertStalledUptimeIsNoReboot(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	step := func(m SystemMetric, now time.Time) []AlertEvent {
		evs, _ := e.step([]SystemMetric{m}, now)
		return evs
	}
	step(alertHost("a", alertT0, 86400, false), alertT0)
	// Paused for two minutes while reporting stays within the grace: the
	// boot estimate moves forward two minutes, the uptime does not go back.
	next := alertT0.Add(2 * time.Minute)
	if evs := step(alertHost("a", next, 86403, false), next); len(evs) != 0 {
		t.Fatalf("stalled uptime read as a reboot: %+v", evs)
	}
	// Paused for ten minutes: offline, then back where it stopped.
	step(alertHost("a", next, 86403, true), next.Add(2*time.Minute))
	back := next.Add(10 * time.Minute)
	evs := step(alertHost("a", back, 86406, false), back)
	if eventKinds(evs) != "recovered" || evs[0].Rebooted {
		t.Fatalf("resumed VM read as rebooted: %+v", evs)
	}
	// A real boot after that is still one.
	later := back.Add(5 * time.Minute)
	if evs := step(alertHost("a", later, 40, false), later); eventKinds(evs) != "reboot" {
		t.Fatalf("boot after the pause: %+v", evs)
	}
}

func TestAlertStartupQuietAndNeverReported(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0)
	stale := alertHost("a", alertT0.Add(-30*time.Minute), 100, true)
	never := SystemMetric{ID: "n", Name: "new", Alert: true}
	if evs, _ := e.step([]SystemMetric{stale, never}, alertT0.Add(10*time.Second)); len(evs) != 0 {
		t.Fatalf("offline during the startup quiet period: %v", eventKinds(evs))
	}
	evs, _ := e.step([]SystemMetric{stale, never}, alertT0.Add(alertStartupQuiet+time.Second))
	if eventKinds(evs) != "offline" || evs[0].ServerID != "a" {
		t.Fatalf("after the quiet period: %+v", evs)
	}
}

func fsHardware(at time.Time, pct float64) *HardwareInfo {
	return &HardwareInfo{CollectedAt: at, Filesystems: []FilesystemInfo{{Mount: "/data", UsedPct: pct}}}
}

func TestAlertHardwareRaiseEscalateClear(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	at := func(min int, pct float64) []AlertEvent {
		now := alertT0.Add(time.Duration(min) * time.Minute)
		m := alertHost("a", now, 3600+int64(min)*60, false)
		if pct > 0 {
			m.Hardware = fsHardware(now, pct)
		} else {
			m.Hardware = &HardwareInfo{CollectedAt: now}
		}
		evs, _ := e.step([]SystemMetric{m}, now)
		return evs
	}
	if evs := at(0, 92); len(evs) != 0 {
		t.Fatalf("first sight: %v", eventKinds(evs))
	}
	if evs := at(1, 92); len(evs) != 0 {
		t.Fatalf("after 1 min: %v", eventKinds(evs))
	}
	evs := at(2, 92)
	if eventKinds(evs) != "hardware" || len(evs[0].Issues) != 1 || evs[0].Issues[0].Critical || evs[0].Issues[0].Key != "fs:/data:usage" {
		t.Fatalf("after 2 min: %+v", evs)
	}
	// Critical now: announced again only once it has lasted two minutes.
	if evs := at(3, 96); len(evs) != 0 {
		t.Fatalf("escalation at once: %v", eventKinds(evs))
	}
	evs = at(5, 96)
	if eventKinds(evs) != "hardware" || !evs[0].Issues[0].Critical {
		t.Fatalf("escalation: %+v", evs)
	}
	// Back to a warning: nothing (the announced issue stays critical).
	if evs := at(6, 92); len(evs) != 0 {
		t.Fatalf("de-escalation: %v", eventKinds(evs))
	}
	// Gone, back within five minutes, gone again: cleared five minutes after that.
	if evs := at(7, 0); len(evs) != 0 {
		t.Fatalf("gone: %v", eventKinds(evs))
	}
	if evs := at(10, 92); len(evs) != 0 {
		t.Fatalf("back: %v", eventKinds(evs))
	}
	if evs := at(11, 0); len(evs) != 0 {
		t.Fatalf("gone again: %v", eventKinds(evs))
	}
	if evs := at(15, 0); len(evs) != 0 {
		t.Fatalf("cleared early: %v", eventKinds(evs))
	}
	evs = at(16, 0)
	if eventKinds(evs) != "hardware_ok" || !evs[0].Issues[0].Critical || !strings.Contains(evs[0].Issues[0].Zh, "96%") {
		t.Fatalf("cleared: %+v", evs)
	}
}

func TestAlertHardwareFlapNeverRaised(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	for i := 0; i < 12; i++ {
		now := alertT0.Add(time.Duration(i) * time.Minute)
		m := alertHost("a", now, 3600, false)
		m.Hardware = &HardwareInfo{CollectedAt: now}
		if i%2 == 0 { // present one minute in two
			m.Hardware = fsHardware(now, 91)
		}
		if evs, _ := e.step([]SystemMetric{m}, now); len(evs) != 0 {
			t.Fatalf("minute %d: %v", i, eventKinds(evs))
		}
	}
}

func TestAlertStateSurvivesRestart(t *testing.T) {
	store := newTestStore(t)
	e1 := testAlertEngine(t, store, alertT0.Add(-time.Hour))
	e1.observe([]SystemMetric{alertHost("a", alertT0, 3600, false)}, alertT0)
	e1.observe([]SystemMetric{alertHost("a", alertT0, 3600, true)}, alertT0.Add(2*time.Minute))
	// A new process: the outage is not announced again after its quiet period…
	start := alertT0.Add(10 * time.Minute)
	e2 := testAlertEngine(t, store, start)
	e2.observe([]SystemMetric{alertHost("a", alertT0, 3600, true)}, start.Add(3*time.Minute))
	// …and its end is, even during the quiet period of a third start.
	e3 := testAlertEngine(t, store, alertT0.Add(20*time.Minute))
	back := alertT0.Add(20*time.Minute + 5*time.Second)
	e3.observe([]SystemMetric{alertHost("a", alertT0, 3600, true)}, back)
	e3.observe([]SystemMetric{alertHost("a", back, 3600+1205, false)}, back)
	evs, _, err := store.listEvents(0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if got := eventKinds(evs); got != "recovered,offline" {
		t.Fatalf("events after restarts (newest first) = %s", got)
	}
	if evs[0].Delivery != deliveryNone {
		t.Fatalf("no channel configured: delivery = %q", evs[0].Delivery)
	}
}

func TestAlertDeletedHostForgotten(t *testing.T) {
	store := newTestStore(t)
	e := testAlertEngine(t, store, alertT0.Add(-time.Hour))
	e.observe([]SystemMetric{alertHost("a", alertT0, 3600, true)}, alertT0.Add(2*time.Minute))
	e.observe(nil, alertT0.Add(3*time.Minute))
	st, err := store.loadAlertState()
	if err != nil || len(st) != 0 {
		t.Fatalf("state of a deleted host kept: %v %v", st, err)
	}
}

// A channel server that records what it received.
type hookRecorder struct {
	mu     sync.Mutex
	bodies [][]byte
	reqs   []*http.Request
	reply  func(w http.ResponseWriter, r *http.Request)
}

func (h *hookRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	h.mu.Lock()
	h.bodies = append(h.bodies, body)
	h.reqs = append(h.reqs, r)
	h.mu.Unlock()
	if h.reply != nil {
		h.reply(w, r)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (h *hookRecorder) count() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.bodies)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAlertDeliveryStates(t *testing.T) {
	store := newTestStore(t)
	rec := &hookRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	cfg := defaultAlertConfig()
	cfg.NotifyReboot = false
	cfg.Channels = []AlertChannel{{Type: "webhook", URL: srv.URL, Enabled: true}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	e := testAlertEngine(t, store, alertT0.Add(-time.Hour))
	e.setConfig(cfg)
	go e.run()

	a, b, c := alertHost("a", alertT0, 3600, false), alertHost("b", alertT0, 3600, false), alertHost("c", alertT0, 3600, false)
	c.MuteAlerts = true
	e.observe([]SystemMetric{a, b, c}, alertT0)
	// a and b go offline together (one message), c too but it is muted.
	a.Alert, b.Alert, c.Alert = true, true, true
	e.observe([]SystemMetric{a, b, c}, alertT0.Add(2*time.Minute))
	waitFor(t, "the webhook", func() bool { return rec.count() == 1 })
	var got struct {
		Kind   string         `json:"kind"`
		Title  string         `json:"title"`
		Events []webhookEvent `json:"events"`
	}
	if err := json.Unmarshal(rec.bodies[0], &got); err != nil {
		t.Fatal(err)
	}
	if got.Kind != "offline" || len(got.Events) != 2 || got.Title != "【离线】2 台服务器" {
		t.Fatalf("webhook payload: %+v", got)
	}
	waitFor(t, "the delivery to be logged", func() bool {
		evs, _, _ := store.listEvents(0, 10)
		n := 0
		for _, ev := range evs {
			if ev.Delivery == deliverySent {
				n++
			}
		}
		return n == 2
	})
	evs, _, _ := store.listEvents(0, 10)
	for _, ev := range evs {
		if ev.ServerID == "c" && ev.Delivery != deliveryMuted {
			t.Fatalf("muted host: delivery = %q", ev.Delivery)
		}
	}
	// A reboot, with reboot notifications off: logged, not sent.
	a2 := alertHost("a", alertT0.Add(5*time.Minute), 60, false)
	e.observe([]SystemMetric{a2, b, c}, alertT0.Add(5*time.Minute))
	evs, _, _ = store.listEvents(0, 1)
	if len(evs) != 1 || evs[0].Kind != "recovered" {
		t.Fatalf("a came back rebooted: %+v", evs)
	}
	time.Sleep(50 * time.Millisecond)
	if rec.count() != 2 {
		t.Fatalf("recovery messages: %d", rec.count())
	}
	// (More than ten minutes after that recovery, which counts as a reboot page.)
	later := alertT0.Add(16 * time.Minute)
	e.observe([]SystemMetric{alertHost("a", later, 20, false), b, c}, later)
	evs, _, _ = store.listEvents(0, 1)
	if evs[0].Kind != "reboot" || evs[0].Delivery != deliveryOff {
		t.Fatalf("reboot with its notifications off: %+v", evs[0])
	}
}

func TestEventLogTrimAndPages(t *testing.T) {
	store := newTestStore(t)
	evs := make([]AlertEvent, maxEventLog+5)
	for i := range evs {
		evs[i] = AlertEvent{Time: alertT0, Kind: "reboot", ServerID: "a", Server: "a"}
	}
	if err := store.appendEvents(evs); err != nil {
		t.Fatal(err)
	}
	page, more, err := store.listEvents(0, 10)
	if err != nil || !more || len(page) != 10 || page[0].Seq != maxEventLog+5 || page[9].Seq != maxEventLog-4 {
		t.Fatalf("first page: %d events, more=%v, err=%v, first %d", len(page), more, err, page[0].Seq)
	}
	next, _, _ := store.listEvents(page[9].Seq, 10)
	if len(next) != 10 || next[0].Seq != page[9].Seq-1 {
		t.Fatalf("second page starts at %d", next[0].Seq)
	}
	all, more, _ := store.listEvents(0, 5000)
	if len(all) != maxEventLog || more || all[len(all)-1].Seq != 6 {
		t.Fatalf("kept %d events (oldest %d), more=%v", len(all), all[len(all)-1].Seq, more)
	}
	if err := store.setEventDelivery([]uint64{all[0].Seq}, deliveryFailed, []string{"Telegram: HTTP 401"}); err != nil {
		t.Fatal(err)
	}
	one, _, _ := store.listEvents(0, 1)
	if one[0].Delivery != deliveryFailed || one[0].Errors[0] != "Telegram: HTTP 401" {
		t.Fatalf("delivery not recorded: %+v", one[0])
	}
}

func TestRenderNotice(t *testing.T) {
	sh, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		t.Fatal(err)
	}
	since := alertT0
	at := alertT0.Add(90 * time.Second)
	off := AlertEvent{Kind: "offline", Server: "fra-db-01", Since: &since}
	n := renderNotice("offline", []AlertEvent{off}, true, sh, "Pulse-DS", at)
	want := "【离线】fra-db-01\n已离线 1 分钟（最后上报 12-06 08:00:00）\n\n— Pulse-DS · 2026-12-06 08:01:30 (UTC+08:00)"
	if n.Text != want {
		t.Fatalf("zh offline:\n%s\nwant\n%s", n.Text, want)
	}
	off2 := off
	off2.Server = "fra-db-02"
	n = renderNotice("offline", []AlertEvent{off, off2}, false, time.UTC, "Ops", at)
	if !strings.HasPrefix(n.Text, "[DOWN] 2 servers\nfra-db-01: down for 1 min (last report 12-06 00:00:00)\nfra-db-02: down for") {
		t.Fatalf("en offline, two hosts:\n%s", n.Text)
	}
	rec := AlertEvent{Kind: "recovered", Server: "a", Downtime: 7500, Uptime: 200, Rebooted: true}
	if n := renderNotice("recovered", []AlertEvent{rec}, true, time.UTC, "P", at); !strings.Contains(n.Text, "离线 2 小时 5 分钟后恢复，期间已重启（运行 3 分钟）") {
		t.Fatalf("zh recovery:\n%s", n.Text)
	}
	if n := renderNotice("recovered", []AlertEvent{rec}, false, time.UTC, "P", at); !strings.Contains(n.Text, "Back after 2 h 5 min down, rebooted (up 3 min)") {
		t.Fatalf("en recovery:\n%s", n.Text)
	}
	hw := AlertEvent{Kind: "hardware", Server: "a", Issues: []AlertIssue{{Zh: "md0 (raid1) 降级 1/2", En: "md0 (raid1) degraded 1/2", Critical: true}, {Zh: "sda: 温度 86°C", En: "sda: temperature 86°C"}}}
	if n := renderNotice("hardware", []AlertEvent{hw}, true, time.UTC, "P", at); !strings.Contains(n.Text, "【硬件告警】a\n严重：md0 (raid1) 降级 1/2\n注意：sda: 温度 86°C") {
		t.Fatalf("zh hardware:\n%s", n.Text)
	}
	hw2 := hw
	hw2.Server = "b"
	if n := renderNotice("hardware", []AlertEvent{hw, hw2}, false, time.UTC, "P", at); !strings.Contains(n.Text, "[HARDWARE] 2 servers\na\n  Critical: md0 (raid1) degraded 1/2\n  Warning: sda: temperature 86°C\nb\n") {
		t.Fatalf("en hardware, two hosts:\n%s", n.Text)
	}
	if got := alertDuration(59, true); got != "59 秒" {
		t.Fatalf("59 s = %q", got)
	}
	if got := alertDuration(3*86400+60, false); got != "3 d" {
		t.Fatalf("3 d 1 min = %q", got)
	}
}

func TestFitText(t *testing.T) {
	lines := make([]string, 300)
	for i := range lines {
		lines[i] = fmt.Sprintf("服务器-%03d：已离线 1 分钟（最后上报 12-06 08:00:00）", i)
	}
	s := strings.Join(lines, "\n")
	got := fitText(s, 2048, 0)
	if len(got) > 2048 || !strings.HasSuffix(got, "\n…") || !strings.HasPrefix(got, lines[0]) {
		t.Fatalf("byte limit: %d bytes", len(got))
	}
	got = fitText(s, 0, 2000)
	if utf8.RuneCountInString(got) > 2000 || !strings.HasSuffix(got, "\n…") {
		t.Fatalf("rune limit: %d runes", utf8.RuneCountInString(got))
	}
	long := strings.Repeat("警", 5000)
	if got := fitText(long, 2048, 0); len(got) > 2048 || !utf8.ValidString(got) {
		t.Fatalf("one long line: %d bytes, valid %v", len(got), utf8.ValidString(got))
	}
	// Telegram and Discord count UTF-16 units: an emoji outside the basic
	// plane is two.
	fire := strings.Repeat("🔥 盘\n", 1500)
	if got := fitText(fire, 0, 2000); utf16Len(got) > 2000 || !strings.HasSuffix(got, "\n…") {
		t.Fatalf("emoji: %d UTF-16 units", utf16Len(got))
	}
	if fitText("short", 2048, 0) != "short" {
		t.Fatal("a short text was changed")
	}
}

func TestAlertConfigNormalize(t *testing.T) {
	cfg := AlertConfig{Channels: []AlertChannel{
		{Type: " Telegram ", Token: "123456:" + strings.Repeat("A", 35), ChatID: "-1001234", Secret: "unused", Enabled: true},
		{Type: "dingtalk", URL: "https://oapi.dingtalk.com/robot/send?access_token=x", Secret: "SEC123"},
		{Type: "slack", URL: "https://hooks.slack.com/services/x", Secret: "dropped", ID: "zz"},
	}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.OfflineAfterSecs != defaultOfflineAfter || cfg.Language != "zh" {
		t.Fatalf("defaults: %+v", cfg)
	}
	if cfg.Channels[0].Type != "telegram" || cfg.Channels[0].Secret != "" || cfg.Channels[1].Secret != "SEC123" || cfg.Channels[2].Secret != "" {
		t.Fatalf("secrets kept only by the signed kinds: %+v", cfg.Channels)
	}
	ids := map[string]bool{}
	for _, ch := range cfg.Channels {
		if !channelIDRe.MatchString(ch.ID) || ids[ch.ID] {
			t.Fatalf("channel id %q", ch.ID)
		}
		ids[ch.ID] = true
	}
	bad := []struct {
		cfg   AlertConfig
		field string
		ch    int
	}{
		{AlertConfig{OfflineAfterSecs: 10}, "offline_after_secs", 0},
		{AlertConfig{OfflineAfterSecs: 7200}, "offline_after_secs", 0},
		{AlertConfig{TimeZone: "Mars/Olympus"}, "time_zone", 0},
		{AlertConfig{Channels: []AlertChannel{{Type: "pager"}}}, "type", 1},
		{AlertConfig{Channels: []AlertChannel{{Type: "slack", URL: "https://ok"}, {Type: "wecom", URL: "ftp://x"}}}, "url", 2},
		{AlertConfig{Channels: []AlertChannel{{Type: "discord"}}}, "url", 1},
		{AlertConfig{Channels: []AlertChannel{{Type: "webhook", URL: "https://user:pw@host/x"}}}, "url", 1},
		{AlertConfig{Channels: []AlertChannel{{Type: "telegram", Token: "nope", ChatID: "1"}}}, "token", 1},
		{AlertConfig{Channels: []AlertChannel{{Type: "telegram", Token: "123456:" + strings.Repeat("b", 35), ChatID: "a b"}}}, "chat_id", 1},
		{AlertConfig{Channels: make([]AlertChannel, maxAlertChannels+1)}, "channels", 0},
	}
	for i, c := range bad {
		err := c.cfg.normalize()
		ce, ok := err.(*alertConfigError)
		if !ok || ce.Field != c.field || ce.Channel != c.ch {
			t.Fatalf("case %d: err = %v, want field %s channel %d", i, err, c.field, c.ch)
		}
	}
}

func sendTo(t *testing.T, e *alertEngine, ch AlertChannel) (bool, error) {
	t.Helper()
	n := renderNotice("offline", []AlertEvent{{Kind: "offline", Server: "a", Since: &alertT0}}, true, time.UTC, "P", alertT0.Add(time.Minute))
	return e.sendOnce(context.Background(), ch, n)
}

func TestChannelFormatsAndResults(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0)
	rec := &hookRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	reply := func(status int, body string) {
		rec.reply = func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
		}
	}
	last := func() (*http.Request, map[string]any) {
		rec.mu.Lock()
		defer rec.mu.Unlock()
		var m map[string]any
		_ = json.Unmarshal(rec.bodies[len(rec.bodies)-1], &m)
		return rec.reqs[len(rec.reqs)-1], m
	}

	// Generic webhook, signed.
	reply(200, "")
	if _, err := sendTo(t, e, AlertChannel{Type: "webhook", URL: srv.URL + "/hook", Secret: "s3cret"}); err != nil {
		t.Fatal(err)
	}
	r, body := last()
	raw := rec.bodies[len(rec.bodies)-1]
	ts := r.Header.Get("X-Pulse-DS-Timestamp")
	mac := hmac.New(sha256.New, []byte("s3cret"))
	mac.Write([]byte(ts + "."))
	mac.Write(raw)
	if r.Header.Get("X-Pulse-DS-Signature") != "sha256="+hex.EncodeToString(mac.Sum(nil)) || body["source"] != "pulse-ds" || body["kind"] != "offline" {
		t.Fatalf("webhook: %v %v", r.Header, body)
	}

	// Telegram: the bot path, plain text, and its error description.
	tok := "123456:" + strings.Repeat("T", 35)
	reply(200, `{"ok":true}`)
	if _, err := sendTo(t, e, AlertChannel{Type: "telegram", URL: srv.URL, Token: tok, ChatID: "-100"}); err != nil {
		t.Fatal(err)
	}
	r, body = last()
	if r.URL.Path != "/bot"+tok+"/sendMessage" || body["chat_id"] != "-100" || !strings.HasPrefix(body["text"].(string), "【离线】a") {
		t.Fatalf("telegram: %s %v", r.URL.Path, body)
	}
	reply(400, `{"ok":false,"description":"Bad Request: chat not found"}`)
	if retry, err := sendTo(t, e, AlertChannel{Type: "telegram", URL: srv.URL, Token: tok, ChatID: "-100"}); err == nil || retry || !strings.Contains(err.Error(), "chat not found") || strings.Contains(err.Error(), tok) {
		t.Fatalf("telegram error: %v (retry %v)", err, retry)
	}

	// WeCom: errcode decides.
	reply(200, `{"errcode":93000,"errmsg":"invalid webhook url"}`)
	if _, err := sendTo(t, e, AlertChannel{Type: "wecom", URL: srv.URL + "/cgi-bin/webhook/send?key=k"}); err == nil || err.Error() != "error 93000: invalid webhook url" {
		t.Fatalf("wecom error: %v", err)
	}
	reply(200, `{"errcode":0,"errmsg":"ok"}`)
	if _, err := sendTo(t, e, AlertChannel{Type: "wecom", URL: srv.URL + "/cgi-bin/webhook/send?key=k"}); err != nil {
		t.Fatal(err)
	}
	_, body = last()
	if body["msgtype"] != "text" || body["text"].(map[string]any)["content"] == "" {
		t.Fatalf("wecom body: %v", body)
	}

	// DingTalk, signed in the query.
	if _, err := sendTo(t, e, AlertChannel{Type: "dingtalk", URL: srv.URL + "/robot/send?access_token=tk", Secret: "SECabc"}); err != nil {
		t.Fatal(err)
	}
	r, _ = last()
	q := r.URL.Query()
	dmac := hmac.New(sha256.New, []byte("SECabc"))
	dmac.Write([]byte(q.Get("timestamp") + "\nSECabc"))
	if q.Get("access_token") != "tk" || q.Get("sign") != base64.StdEncoding.EncodeToString(dmac.Sum(nil)) {
		t.Fatalf("dingtalk query: %v", q)
	}

	// Feishu, signed in the body; code decides.
	reply(200, `{"code":19021,"msg":"sign match fail or timestamp is not within one hour from current time"}`)
	if _, err := sendTo(t, e, AlertChannel{Type: "feishu", URL: srv.URL + "/open-apis/bot/v2/hook/x", Secret: "fs"}); err == nil || !strings.HasPrefix(err.Error(), "error 19021: sign match fail") {
		t.Fatalf("feishu error: %v", err)
	}
	_, body = last()
	fmac := hmac.New(sha256.New, []byte(body["timestamp"].(string)+"\nfs"))
	if body["msg_type"] != "text" || body["sign"] != base64.StdEncoding.EncodeToString(fmac.Sum(nil)) {
		t.Fatalf("feishu body: %v", body)
	}
	reply(200, `{"StatusCode":0,"StatusMessage":"success"}`)
	if _, err := sendTo(t, e, AlertChannel{Type: "feishu", URL: srv.URL + "/x"}); err != nil {
		t.Fatalf("feishu, older answer: %v", err)
	}

	// Slack's plain-text errors, Discord's 2000 characters.
	reply(403, "invalid_token")
	if _, err := sendTo(t, e, AlertChannel{Type: "slack", URL: srv.URL}); err == nil || err.Error() != "HTTP 403: invalid_token" {
		t.Fatalf("slack error: %v", err)
	}
	reply(204, "")
	if _, err := sendTo(t, e, AlertChannel{Type: "discord", URL: srv.URL}); err != nil {
		t.Fatal(err)
	}
	_, body = last()
	if _, ok := body["content"].(string); !ok {
		t.Fatalf("discord body: %v", body)
	}

	// Redirects are reported, not followed; 5xx and 429 may be retried.
	rec.reply = func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
	}
	n := rec.count()
	if retry, err := sendTo(t, e, AlertChannel{Type: "slack", URL: srv.URL}); err == nil || retry || !strings.Contains(err.Error(), "redirects are not followed") || rec.count() != n+1 {
		t.Fatalf("redirect: %v", err)
	}
	for _, status := range []int{500, 502, 429} {
		reply(status, "")
		if retry, err := sendTo(t, e, AlertChannel{Type: "slack", URL: srv.URL}); err == nil || !retry {
			t.Fatalf("HTTP %d: retry=%v err=%v", status, retry, err)
		}
	}
	reply(404, "<html>not found</html>")
	if retry, err := sendTo(t, e, AlertChannel{Type: "slack", URL: srv.URL}); err == nil || retry || err.Error() != "HTTP 404" {
		t.Fatalf("404: retry=%v err=%v", retry, err)
	}
}

func TestSendRetriesThenRecords(t *testing.T) {
	store := newTestStore(t)
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		c := calls
		mu.Unlock()
		if c < 3 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	e := testAlertEngine(t, store, alertT0)
	if err := e.sendWithRetry(AlertChannel{Type: "slack", URL: srv.URL}, alertNotice{Text: "x"}); err != nil || calls != 3 {
		t.Fatalf("after two 502s: err=%v calls=%d", err, calls)
	}
}

func TestNetErrorHidesTheURL(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0)
	tok := "123456:" + strings.Repeat("S", 35)
	_, err := e.sendOnce(context.Background(), AlertChannel{Type: "telegram", URL: "http://127.0.0.1:1", Token: tok, ChatID: "1"}, alertNotice{Text: "x"})
	if err == nil || strings.Contains(err.Error(), tok) || strings.Contains(err.Error(), "127.0.0.1:1/bot") {
		t.Fatalf("error = %v", err)
	}
}

func withAdminToken(t *testing.T) {
	t.Helper()
	authTokensMu.Lock()
	authTokens["test-admin-token"] = time.Now().Add(time.Hour)
	authTokensMu.Unlock()
	t.Cleanup(func() {
		authTokensMu.Lock()
		delete(authTokens, "test-admin-token")
		authTokensMu.Unlock()
	})
}

func alertAdminRequest(method, target string, body []byte, admin bool) *http.Request {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if admin {
		req.Header.Set("Authorization", "Bearer test-admin-token")
	}
	return req
}

func TestAdminAlertEndpoints(t *testing.T) {
	store := newTestStore(t)
	withAdminToken(t)
	prev := alerts
	alerts = testAlertEngine(t, store, alertT0)
	t.Cleanup(func() { alerts = prev })

	for _, c := range []struct {
		method, path string
		h            func(http.ResponseWriter, *http.Request)
	}{
		{http.MethodGet, "/api/admin/alerts", func(w http.ResponseWriter, r *http.Request) { handleAdminAlerts(store, w, r) }},
		{http.MethodPost, "/api/admin/alerts/test", handleAdminAlertTest},
		{http.MethodGet, "/api/admin/events", func(w http.ResponseWriter, r *http.Request) { handleAdminEvents(store, w, r) }},
		{http.MethodGet, "/api/admin/inventory", func(w http.ResponseWriter, r *http.Request) { handleAdminInventory(store, w, r) }},
	} {
		rr := httptest.NewRecorder()
		c.h(rr, alertAdminRequest(c.method, c.path, []byte("{}"), false))
		if rr.Code != http.StatusUnauthorized {
			t.Fatalf("%s without a session: %d", c.path, rr.Code)
		}
	}

	rr := httptest.NewRecorder()
	handleAdminAlerts(store, rr, alertAdminRequest(http.MethodPost, "/api/admin/alerts", []byte(`{"offline_after_secs":60,"channels":[{"type":"slack","url":"https://ok.example/x"},{"type":"wecom","url":"mailto:x"}]}`), true))
	var ce alertConfigError
	if rr.Code != http.StatusBadRequest || json.Unmarshal(rr.Body.Bytes(), &ce) != nil || ce.Field != "url" || ce.Channel != 2 {
		t.Fatalf("invalid settings: %d %s", rr.Code, rr.Body.String())
	}
	rr = httptest.NewRecorder()
	handleAdminAlerts(store, rr, alertAdminRequest(http.MethodPost, "/api/admin/alerts", []byte(`{"offline_after_secs":120,"notify_offline":true,"language":"en","time_zone":"Europe/Berlin","channels":[{"type":"slack","url":"https://ok.example/x","enabled":true}]}`), true))
	var saved AlertConfig
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &saved) != nil || saved.Channels[0].ID == "" || saved.OfflineAfterSecs != 120 {
		t.Fatalf("save: %d %s", rr.Code, rr.Body.String())
	}
	if alerts.cfg.OfflineAfterSecs != 120 || alerts.cfg.Language != "en" {
		t.Fatalf("running engine not updated: %+v", alerts.cfg)
	}
	rr = httptest.NewRecorder()
	handleAdminAlerts(store, rr, alertAdminRequest(http.MethodGet, "/api/admin/alerts", nil, true))
	var read AlertConfig
	if json.Unmarshal(rr.Body.Bytes(), &read) != nil || read.Channels[0].ID != saved.Channels[0].ID || read.TimeZone != "Europe/Berlin" || read.NotifyReboot {
		t.Fatalf("read back: %s", rr.Body.String())
	}

	// A test message reports the provider's answer.
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, "no_service")
	}))
	defer hook.Close()
	rr = httptest.NewRecorder()
	handleAdminAlertTest(rr, alertAdminRequest(http.MethodPost, "/api/admin/alerts/test", []byte(`{"channel":{"type":"slack","url":"`+hook.URL+`"},"language":"zh"}`), true))
	var res struct {
		OK    bool   `json:"ok"`
		Error string `json:"error"`
	}
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &res) != nil || res.OK || res.Error != "HTTP 403: no_service" {
		t.Fatalf("test message: %d %s", rr.Code, rr.Body.String())
	}

	if err := store.appendEvents([]AlertEvent{{Time: alertT0, Kind: "reboot", ServerID: "a", Server: "a", Uptime: 30}}); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	handleAdminEvents(store, rr, alertAdminRequest(http.MethodGet, "/api/admin/events?limit=5", nil, true))
	var list struct {
		Events []AlertEvent `json:"events"`
		More   bool         `json:"more"`
	}
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &list) != nil || len(list.Events) != 1 || list.Events[0].Uptime != 30 || list.More {
		t.Fatalf("events: %d %s", rr.Code, rr.Body.String())
	}
}

func TestAdminInventoryCSV(t *testing.T) {
	store := newTestStore(t)
	withAdminToken(t)
	hours := int64(12000)
	checkPct := 40.0
	m := SystemMetric{ID: "1", Name: "fra-db-01", Location: "DE", OS: "Debian 13", AgentVersion: "1.1.0", VirtualizationType: "DS", UpdatedAt: alertT0,
		Hardware: &HardwareInfo{
			System: &SystemHardware{Vendor: "Supermicro", Product: "SYS-5019S", Serial: "S123", Board: "X11SSL-F", BIOS: "2.4"},
			CPU:    &CPUHardware{Sockets: 1, Cores: 4, Threads: 8, Model: "Intel Xeon E3-1230 v6", MaxMHz: 3900, L3Cache: "8192K"},
			Memory: &MemoryHardware{TotalBytes: 32 << 30, ECCSupported: true, DIMMs: []DIMMInfo{{Locator: "DIMMA1", SizeBytes: 16 << 30, Type: "DDR4", SpeedMTs: 2400, Manufacturer: "Samsung", PartNumber: "M391A2K43BB1", ECC: true, Rank: 2}}},
			Disks:  []DiskHardware{{Device: "sda", Model: "=HYPERLINK(\"x\")", Serial: "WD-123", Firmware: "81.00A81", Type: "hdd", SizeBytes: 4e12, SMARTStatus: "passed", PowerOnHours: &hours}},
			RAID:   []RAIDArray{{Name: "md0", Level: "raid1", State: "active", DisksTotal: 2, DisksActive: 2, RebuildPct: &checkPct, Sync: "check"}},
			ZFS:    []ZFSPool{{Name: "rpool", State: "ONLINE", Layout: "mirror", DevicesTotal: 2, DevicesOnline: 2, SizeBytes: 1992864825344, AllocBytes: 1593123456789, CapPct: 79}},
			Network: []NetInterface{
				{Name: "eno1", Model: "Intel I210 Gigabit Network Connection", MAC: "0c:c4:7a:00:00:01", SpeedMbps: 2500, Duplex: "full", OperState: "up", AdminState: "up"},
				{Name: "eno2", SpeedMbps: -1, Duplex: "unknown", OperState: "down", AdminState: "down"},
			},
		}}
	if err := store.Upsert(m); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	handleAdminInventory(store, rr, alertAdminRequest(http.MethodGet, "/api/admin/inventory?lang=zh", nil, true))
	out := rr.Body.String()
	if rr.Code != http.StatusOK || !strings.HasPrefix(out, "\xef\xbb\xbf服务器,ID,位置,类别,项目,型号,序列号,规格,状态\r\n") {
		t.Fatalf("header: %d %q", rr.Code, out[:min(len(out), 80)])
	}
	for _, want := range []string{
		"fra-db-01,1,DE,整机,,Supermicro SYS-5019S,S123,主板 X11SSL-F · BIOS 2.4,",
		"fra-db-01,1,DE,CPU,,Intel Xeon E3-1230 v6,,1 路 · 4 核 · 8 线程 · 最高 3.9 GHz · L3 8 MiB,",
		"fra-db-01,1,DE,内存条,DIMMA1,Samsung M391A2K43BB1,,16 GiB · DDR4 · 2400 MT/s · ECC · 2R,",
		`fra-db-01,1,DE,磁盘,sda,"'=HYPERLINK(""x"")",WD-123,4 TB · HDD · 固件 81.00A81 · 通电 12000 小时,S.M.A.R.T. 通过`,
		"fra-db-01,1,DE,阵列,md0,raid1,,2/2 块盘在线,正常，校验中 40%",
		"fra-db-01,1,DE,ZFS 池,rpool,mirror,,2/2 块盘在线 · 1.8 TiB，已用 79%,正常",
		"fra-db-01,1,DE,网卡,eno1,Intel I210 Gigabit Network Connection,,2.5 Gbps · 全双工 · MAC 0c:c4:7a:00:00:01,已连接",
		"fra-db-01,1,DE,网卡,eno2,,,,未启用",
		"fra-db-01,1,DE,探针,,Pulse-DS,,1.1.0,",
	} {
		if !strings.Contains(out, want+"\r\n") {
			t.Fatalf("missing row %q in:\n%s", want, out)
		}
	}
	if !strings.Contains(rr.Header().Get("Content-Disposition"), "pulse-ds-inventory-") {
		t.Fatalf("disposition: %q", rr.Header().Get("Content-Disposition"))
	}
}

func TestPlainTagsAndMigration(t *testing.T) {
	got, changed := plainTags([]string{"Python", "traffic:in", "SPR:VIP", "spb: pro ", "Speed:Out", "VIP", " ", "db"})
	if !changed || strings.Join(got, "|") != "Python|VIP|pro|db" {
		t.Fatalf("plainTags = %q changed=%v", got, changed)
	}
	if _, changed := plainTags([]string{"a", "b"}); changed {
		t.Fatal("plain tags reported as changed")
	}
	store := newTestStore(t)
	// NewStore already ran the migration on the empty database; run it on
	// legacy data as an upgrade would, once.
	if err := store.Upsert(SystemMetric{ID: "x", Name: "x", Tags: []string{"spy:Gold", "traffic:out", "web"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.db.Update(func(tx *bolt.Tx) error { return tx.Bucket([]byte(configBucket)).Delete([]byte(legacyTagsMigratedKey)) }); err != nil {
		t.Fatal(err)
	}
	if n, err := store.migrateLegacyTags(); n != 1 || err != nil {
		t.Fatalf("migrated %d, %v", n, err)
	}
	m, _ := store.Get("x")
	if strings.Join(m.Tags, "|") != "Gold|web" {
		t.Fatalf("tags after migration: %q", m.Tags)
	}
	_ = store.Upsert(SystemMetric{ID: "x", Name: "x", Tags: []string{"spr:typed-later"}})
	if n, _ := store.migrateLegacyTags(); n != 0 {
		t.Fatal("the migration ran twice")
	}
}

func TestMuteAlertsKeptAndMasked(t *testing.T) {
	store := newTestStore(t)
	if err := store.Upsert(SystemMetric{ID: "m", Name: "m", MuteAlerts: true, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	// An agent write composed from an older read does not unmute the host.
	if err := store.UpsertFromAgent(SystemMetric{ID: "m", Name: "m", UptimeSecs: 99, UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	got, _ := store.Get("m")
	if !got.MuteAlerts || got.UptimeSecs != 99 {
		t.Fatalf("after an agent write: %+v", got)
	}
	pub, _ := buildMetricsSnapshot(store, nil, false)
	adm, _ := buildMetricsSnapshot(store, nil, true)
	if pub[0].MuteAlerts || !adm[0].MuteAlerts {
		t.Fatalf("public %v, admin %v", pub[0].MuteAlerts, adm[0].MuteAlerts)
	}
}

func TestHealthKeysStable(t *testing.T) {
	temp := func(c float64) *HardwareInfo {
		return &HardwareInfo{Disks: []DiskHardware{{Device: "sda", Model: "M", TempC: &c}, {Device: "sdb", Model: "M", TempC: &c}}}
	}
	a := evaluateHealth(temp(86), time.Now())
	b := evaluateHealth(temp(91), time.Now())
	if len(a.Keys) != 2 || strings.Join(a.Keys, "|") != strings.Join(b.Keys, "|") || a.Keys[0] == a.Keys[1] || a.Issues[0] == b.Issues[0] {
		t.Fatalf("keys %v / %v, issues %v / %v", a.Keys, b.Keys, a.Issues, b.Issues)
	}
	if len(a.Keys) != len(a.Issues) || len(a.Keys) != len(a.IssuesEN) {
		t.Fatal("keys not index-aligned with the issues")
	}
}

func TestHealthKeysFollowSerials(t *testing.T) {
	hot := 90.0
	// sda and sdb swap names at a reboot: the hot disk is the same disk.
	a := evaluateHealth(&HardwareInfo{Disks: []DiskHardware{{Device: "sda", Serial: "WD-1", TempC: &hot}, {Device: "sdb", Serial: "WD-2"}}}, time.Now())
	b := evaluateHealth(&HardwareInfo{Disks: []DiskHardware{{Device: "sda", Serial: "WD-2"}, {Device: "sdb", Serial: "WD-1", TempC: &hot}}}, time.Now())
	if len(a.Keys) != 1 || len(b.Keys) != 1 || a.Keys[0] != "disk:WD-1:temp" || b.Keys[0] != a.Keys[0] {
		t.Fatalf("keys %v / %v", a.Keys, b.Keys)
	}
}

func TestHealthKeysOfDisksBehindAController(t *testing.T) {
	hot := 70.0
	// Two controllers each have a megaraid,0; without a serial the key
	// carries the controller's path, with one it is the serial.
	r := evaluateHealth(&HardwareInfo{Disks: []DiskHardware{
		{Device: "megaraid,0", Via: "/dev/bus/6", Type: "hdd", TempC: &hot},
		{Device: "megaraid,0", Via: "/dev/bus/7", Type: "hdd", TempC: &hot},
		{Device: "megaraid,1", Via: "/dev/bus/6", Serial: "ZC1", Type: "hdd", TempC: &hot},
	}}, time.Now())
	want := map[string]bool{"disk:/dev/bus/6:megaraid,0:temp": true, "disk:/dev/bus/7:megaraid,0:temp": true, "disk:ZC1:temp": true}
	if len(r.Keys) != 3 {
		t.Fatalf("keys %v", r.Keys)
	}
	for _, k := range r.Keys {
		if !want[k] {
			t.Fatalf("keys %v", r.Keys)
		}
	}
	// Two controllers: the text says which one each disk is behind.
	joined := strings.Join(r.Issues, "|")
	for _, s := range []string{"megaraid,0 · /dev/bus/6: 温度 70°C", "megaraid,0 · /dev/bus/7: 温度 70°C", "megaraid,1 · /dev/bus/6: 温度 70°C"} {
		if !strings.Contains(joined, s) {
			t.Fatalf("no %q in %v", s, r.Issues)
		}
	}
}

func TestHealthIssuesCapped(t *testing.T) {
	// An agent reporting a hundred failing disks with absurd model names.
	hw := &HardwareInfo{}
	for i := 0; i < 100; i++ {
		hw.Disks = append(hw.Disks, DiskHardware{Device: fmt.Sprintf("sd%03d", i), Serial: fmt.Sprintf("SN%03d", i), Model: strings.Repeat("M", 1000), SMARTStatus: "failed"})
	}
	h := evaluateHealth(hw, time.Now())
	n := len(h.Issues)
	if n != healthMaxIssues || len(h.Keys) != n || len(h.IssuesEN) != n || h.Keys[n-1] != "more" || h.IssuesEN[n-1] != "61 more issues not listed" || h.Critical != n-1 {
		t.Fatalf("%d issues (%d keys), last %q, %d critical", n, len(h.Keys), h.IssuesEN[n-1], h.Critical)
	}
	for i := range h.Issues {
		if utf8.RuneCountInString(h.Issues[i]) > healthMaxIssueRunes || utf8.RuneCountInString(h.IssuesEN[i]) > healthMaxIssueRunes || utf8.RuneCountInString(h.Keys[i]) > healthMaxKeyRunes {
			t.Fatalf("issue %d not clipped: %d runes", i, utf8.RuneCountInString(h.Issues[i]))
		}
	}
}

func TestHardwareStampOnThisClock(t *testing.T) {
	m := &SystemMetric{ID: "x"}
	for _, off := range []time.Duration{-3 * time.Hour, time.Hour} {
		applyHardware(m, &HardwareInfo{CollectedAt: time.Now().Add(off)}, nil)
		if d := time.Since(m.Hardware.CollectedAt); d < 0 || d > time.Minute {
			t.Fatalf("a stamp %v off kept: %v", off, m.Hardware.CollectedAt)
		}
	}
	ok := time.Now().Add(-30 * time.Second).UTC().Truncate(time.Second)
	applyHardware(m, &HardwareInfo{CollectedAt: ok}, nil)
	if !m.Hardware.CollectedAt.Equal(ok) {
		t.Fatalf("a stamp 30 s old moved: %v", m.Hardware.CollectedAt)
	}
}

func TestLegacyIngestHidesMute(t *testing.T) {
	store := newTestStore(t)
	if err := store.Upsert(SystemMetric{ID: "m", Name: "m", MuteAlerts: true, Secret: "agent-secret-1", UpdatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/metrics", strings.NewReader(`{"id":"m","name":"m","uptime":100,"os":"Debian 13"}`))
	req.Header.Set("Authorization", "Bearer agent-secret-1")
	rr := httptest.NewRecorder()
	handleIngestMetric(store, nil, rr, req)
	var got map[string]any
	if rr.Code != http.StatusAccepted || json.Unmarshal(rr.Body.Bytes(), &got) != nil || got["mute_alerts"] != nil || got["secret"] != nil {
		t.Fatalf("the agent's answer: %d %s", rr.Code, rr.Body.String())
	}
	if m, _ := store.Get("m"); m == nil || !m.MuteAlerts {
		t.Fatal("the agent's report unmuted the host")
	}
}

func TestMarkOfflineKeepsReportTimes(t *testing.T) {
	store := newTestStore(t)
	broker := NewSSEBroker()
	old := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for _, m := range []SystemMetric{
		{ID: "never", Name: "never"},
		{ID: "recent", Name: "recent", UptimeSecs: 9, UpdatedAt: time.Now().UTC().Add(-6 * time.Second)},
		{ID: "old", Name: "old", UptimeSecs: 9, UpdatedAt: old},
	} {
		if err := store.Upsert(m); err != nil {
			t.Fatal(err)
		}
		markSystemAsOffline(store, broker, m.ID)
	}
	never, _ := store.Get("never")
	recent, _ := store.Get("recent")
	o, _ := store.Get("old")
	if !never.Alert || !never.UpdatedAt.IsZero() {
		t.Fatalf("a host that never reported got a report time: %v", never.UpdatedAt)
	}
	if d := time.Since(recent.UpdatedAt); !recent.Alert || d < 12*time.Second || d > 30*time.Second {
		t.Fatalf("a recent report moved back by %v", d)
	}
	if !o.Alert || !o.UpdatedAt.Equal(old) {
		t.Fatalf("an old report moved: %v", o.UpdatedAt)
	}
}

func eventTags(evs []AlertEvent) string {
	var k []string
	for _, ev := range evs {
		k = append(k, ev.Kind+":"+ev.ServerID)
	}
	return strings.Join(k, ",")
}

func TestAlertRebootDamped(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	at := func(min int, uptime int64) string {
		now := alertT0.Add(time.Duration(min) * time.Minute)
		evs, _ := e.step([]SystemMetric{alertHost("a", now, uptime, false)}, now)
		return eventKinds(evs)
	}
	at(0, 3600)
	if got := at(1, 30); got != "reboot" {
		t.Fatalf("first boot: %q", got)
	}
	// A boot loop: booted again 3 and 6 minutes later, paged once…
	if got := at(4, 20) + at(7, 20); got != "" {
		t.Fatalf("boot loop paged again: %q", got)
	}
	// …until ten minutes after the page.
	if got := at(11, 20); got != "reboot" {
		t.Fatalf("ten minutes later: %q", got)
	}
	// A recovery that says the host rebooted counts as the page.
	e2 := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	e2.step([]SystemMetric{alertHost("b", alertT0, 3600, false)}, alertT0)
	e2.step([]SystemMetric{alertHost("b", alertT0, 3600, true)}, alertT0.Add(2*time.Minute))
	back := alertT0.Add(5 * time.Minute)
	if evs, _ := e2.step([]SystemMetric{alertHost("b", back, 60, false)}, back); eventKinds(evs) != "recovered" || !evs[0].Rebooted {
		t.Fatalf("recovery: %+v", evs)
	}
	if evs, _ := e2.step([]SystemMetric{alertHost("b", back.Add(3*time.Minute), 30, false)}, back.Add(3*time.Minute)); len(evs) != 0 {
		t.Fatalf("a reboot right after a rebooted recovery: %v", eventKinds(evs))
	}
}

func TestAlertClockStep(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0.Add(-time.Hour))
	// Reports carry wall times, uptimes count real seconds: a step of this
	// server's clock moves the first and not the second. In production
	// observe sees the step (wall and monotonic time part); here it is
	// handed to shiftClock.
	type rep struct {
		id      string
		at      time.Time
		uptime  int64
		offline bool
	}
	snap := func(now time.Time, reps ...rep) []AlertEvent {
		var ms []SystemMetric
		for _, r := range reps {
			ms = append(ms, alertHost(r.id, r.at, r.uptime, r.offline))
		}
		evs, _ := e.step(ms, now)
		return evs
	}
	sec := func(s int) time.Time { return alertT0.Add(time.Duration(s) * time.Second) }
	t0, t1 := sec(0), sec(120)
	snap(t0, rep{"a", t0, 3600, false}, rep{"b", t0, 3600, false}, rep{"c", t0, 7200, false}, rep{"d", t0, 1000, false})
	if evs := snap(t1, rep{"a", t1, 3720, false}, rep{"b", t1, 3720, false}, rep{"c", t0, 7200, true}, rep{"d", t1, 1120, false}); eventTags(evs) != "offline:c" {
		t.Fatalf("c down: %v", eventTags(evs))
	}
	// NTP steps the clock an hour forward, 3 s later (123 s real). d's
	// report from before the step is still the latest.
	t2 := sec(123 + 3600)
	e.shiftClock(time.Hour, t2)
	if evs := snap(t2, rep{"a", t2, 3723, false}, rep{"b", t2, 3723, false}, rep{"c", t0, 7200, true}, rep{"d", t1, 1120, false}); len(evs) != 0 {
		t.Fatalf("right after the step: %v", eventTags(evs))
	}
	// After the settle minute: d's first report on the new clock agrees with
	// its moved boot time.
	t3 := sec(186 + 3600)
	if evs := snap(t3, rep{"a", t3, 3786, false}, rep{"b", t3, 3786, false}, rep{"c", t0, 7200, true}, rep{"d", t3, 1186, false}); len(evs) != 0 {
		t.Fatalf("after the settle minute: %v", eventTags(evs))
	}
	// c is back: its downtime is the real one, and it did not reboot.
	t4 := sec(246 + 3600)
	evs := snap(t4, rep{"a", t4, 3846, false}, rep{"b", t4, 3846, false}, rep{"c", t4, 7446, false}, rep{"d", t4, 1246, false})
	if eventTags(evs) != "recovered:c" || evs[0].Downtime != 246 || evs[0].Rebooted || !evs[0].Since.Equal(sec(3600)) {
		t.Fatalf("c back: %+v", evs)
	}
	// Half an hour back, 3 s later: a's report from before this step is seen
	// after it, b really rebooted. In the settle minute the uptime decides.
	t5 := sec(249 + 3600 - 1800)
	e.shiftClock(-30*time.Minute, t5)
	evs = snap(t5, rep{"a", sec(248 + 3600), 3848, false}, rep{"b", t5, 15, false}, rep{"c", t5, 7449, false}, rep{"d", t5, 1249, false})
	if eventTags(evs) != "reboot:b" {
		t.Fatalf("in the second settle minute: %v", eventTags(evs))
	}
	t6 := sec(310 + 3600 - 1800)
	if evs := snap(t6, rep{"a", t6, 3910, false}, rep{"b", t6, 76, false}, rep{"c", t6, 7510, false}, rep{"d", t6, 1310, false}); len(evs) != 0 {
		t.Fatalf("after the second settle minute: %v", eventTags(evs))
	}
}

func TestAlertStaleSnapshotAndUnreportedHost(t *testing.T) {
	store := newTestStore(t)
	e := testAlertEngine(t, store, alertT0.Add(-time.Hour))
	e.observe([]SystemMetric{alertHost("a", alertT0, 3600, false)}, alertT0)
	e.observe([]SystemMetric{alertHost("a", alertT0.Add(90*time.Second), 3690, false)}, alertT0.Add(90*time.Second))
	// Built before the snapshot judged last, judged after it: in it, a has
	// not reported for 80 s. Skipped, not read as an outage.
	e.observe([]SystemMetric{alertHost("a", alertT0, 3600, true)}, alertT0.Add(80*time.Second))
	// A host with a time but no report from an agent: nothing to watch.
	ghost := SystemMetric{ID: "g", Name: "g", UpdatedAt: alertT0, Alert: true}
	later := alertT0.Add(10 * time.Minute)
	e.observe([]SystemMetric{alertHost("a", later, 4200, false), ghost}, later)
	if evs, _, _ := store.listEvents(0, 10); len(evs) != 0 {
		t.Fatalf("events: %v", eventTags(evs))
	}
}

func TestAlertResendAfterRestart(t *testing.T) {
	store := newTestStore(t)
	rec := &hookRecorder{}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	cfg := defaultAlertConfig()
	cfg.Language = "en"
	cfg.Channels = []AlertChannel{{Type: "webhook", URL: srv.URL, Enabled: true}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAlertConfig(cfg); err != nil {
		t.Fatal(err)
	}
	// What a crash left behind: a reboot two hours ago and two outages
	// judged in one pass ten minutes ago, never sent; a muted event.
	now := time.Now().UTC()
	young, old := now.Add(-10*time.Minute), now.Add(-2*time.Hour)
	since := young.Add(-time.Minute)
	if err := store.appendEvents([]AlertEvent{
		{Time: old, Kind: "reboot", ServerID: "a", Server: "a", Uptime: 30, Delivery: deliveryPending},
		{Time: young, Kind: "offline", ServerID: "b", Server: "b", Since: &since, Delivery: deliveryPending},
		{Time: young, Kind: "offline", ServerID: "c", Server: "c", Since: &since, Delivery: deliveryPending},
		{Time: young, Kind: "reboot", ServerID: "d", Server: "d", Uptime: 40, Delivery: deliveryMuted},
	}); err != nil {
		t.Fatal(err)
	}
	e := testAlertEngine(t, store, time.Now())
	go e.run()
	waitFor(t, "the late message", func() bool { return rec.count() == 1 })
	var got struct {
		Kind   string         `json:"kind"`
		Late   bool           `json:"late"`
		Text   string         `json:"text"`
		Events []webhookEvent `json:"events"`
	}
	rec.mu.Lock()
	err := json.Unmarshal(rec.bodies[0], &got)
	rec.mu.Unlock()
	if err != nil || got.Kind != "offline" || !got.Late || len(got.Events) != 2 || got.Events[0].Seq != 2 || got.Events[1].Seq != 3 ||
		!strings.HasPrefix(got.Text, "[DOWN] 2 servers\nb: down for 1 min") || !strings.Contains(got.Text, "\n(Sent late: the server restarted before it went out.)\n\n— ") {
		t.Fatalf("late message: %v %+v", err, got)
	}
	want := map[uint64]string{1: deliveryStopped, 2: deliverySent, 3: deliverySent, 4: deliveryMuted}
	waitFor(t, "the outcomes", func() bool {
		evs, _, _ := store.listEvents(0, 10)
		for _, ev := range evs {
			if ev.Delivery != want[ev.Seq] {
				return false
			}
		}
		return len(evs) == 4
	})
	time.Sleep(50 * time.Millisecond)
	if rec.count() != 1 {
		t.Fatalf("%d messages", rec.count())
	}
}

func TestAlertSlowChannelDoesNotBlock(t *testing.T) {
	store := newTestStore(t)
	release := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(release) }) }
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer slow.Close()
	defer free()
	fast := &hookRecorder{}
	fastSrv := httptest.NewServer(fast)
	defer fastSrv.Close()
	cfg := defaultAlertConfig()
	cfg.Channels = []AlertChannel{{Type: "slack", URL: slow.URL, Enabled: true}, {Type: "discord", URL: fastSrv.URL, Enabled: true}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	e := testAlertEngine(t, store, alertT0.Add(-time.Hour))
	e.setConfig(cfg)
	go e.run()
	a, b := alertHost("a", alertT0, 3600, false), alertHost("b", alertT0, 3600, false)
	e.observe([]SystemMetric{a, b}, alertT0)
	a.Alert = true
	e.observe([]SystemMetric{a, b}, alertT0.Add(2*time.Minute))
	b.Alert = true
	e.observe([]SystemMetric{a, b}, alertT0.Add(4*time.Minute))
	// Slack hangs on the first message; Discord has had both.
	waitFor(t, "both messages on the fast channel", func() bool { return fast.count() == 2 })
	evs, _, _ := store.listEvents(0, 10)
	for _, ev := range evs {
		if ev.Delivery != deliveryPending {
			t.Fatalf("recorded before every channel answered: %+v", ev)
		}
	}
	free()
	waitFor(t, "both outcomes", func() bool {
		evs, _, _ := store.listEvents(0, 10)
		return len(evs) == 2 && evs[0].Delivery == deliverySent && evs[1].Delivery == deliverySent
	})
}

func TestAlertShutdownLeavesPending(t *testing.T) {
	store := newTestStore(t)
	begun := make(chan struct{}, 1)
	hang := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// (Read to the end: only then does the server watch the connection
		// and cancel the request's context when the client gives up.)
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case begun <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer hang.Close()
	cfg := defaultAlertConfig()
	cfg.Channels = []AlertChannel{{Type: "slack", URL: hang.URL, Enabled: true}}
	if err := cfg.normalize(); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveAlertConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	base := time.Now().UTC().Truncate(time.Second)
	e := newAlertEngine(ctx, store, base.Add(-time.Hour))
	go e.run()
	a := alertHost("a", base, 3600, false)
	e.observe([]SystemMetric{a}, base)
	a.Alert = true
	e.observe([]SystemMetric{a}, base.Add(2*time.Minute))
	select {
	case <-begun:
	case <-time.After(5 * time.Second):
		t.Fatal("the send did not start")
	}
	cancel()
	select {
	case <-e.done:
	case <-time.After(3 * time.Second):
		t.Fatal("the engine did not stop")
	}
	evs, _, _ := store.listEvents(0, 1)
	if len(evs) != 1 || evs[0].Delivery != deliveryPending || len(evs[0].Errors) != 0 {
		t.Fatalf("after a shutdown in the middle of a send: %+v", evs)
	}
	// The next start sends it, marked as late.
	rec := &hookRecorder{}
	ok := httptest.NewServer(rec)
	defer ok.Close()
	cfg.Channels[0].URL = ok.URL
	if err := store.SaveAlertConfig(cfg); err != nil {
		t.Fatal(err)
	}
	e2 := testAlertEngine(t, store, time.Now())
	go e2.run()
	waitFor(t, "the late message", func() bool { return rec.count() == 1 })
	rec.mu.Lock()
	text := string(rec.bodies[0])
	rec.mu.Unlock()
	if !strings.Contains(text, "现补发") || !strings.Contains(text, "srv-a") {
		t.Fatalf("late message: %s", text)
	}
	waitFor(t, "the outcome", func() bool {
		evs, _, _ := store.listEvents(0, 1)
		return len(evs) == 1 && evs[0].Delivery == deliverySent
	})
}

func TestChannelEscapes(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0)
	rec := &hookRecorder{reply: func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, `{"code":0}`) }}
	srv := httptest.NewServer(rec)
	defer srv.Close()
	ev := AlertEvent{Kind: "hardware", Server: "<!channel> **db**", Issues: []AlertIssue{{
		Zh: `sda: 型号 <at user_id="all">所有人</at>`, En: "@everyone [x](https://evil.example)", Critical: true,
	}}}
	sent := func(ch AlertChannel, zh bool) map[string]any {
		t.Helper()
		n := renderNotice("hardware", []AlertEvent{ev}, zh, time.UTC, "P", alertT0)
		if _, err := e.sendOnce(context.Background(), ch, n); err != nil {
			t.Fatal(err)
		}
		rec.mu.Lock()
		defer rec.mu.Unlock()
		var m map[string]any
		_ = json.Unmarshal(rec.bodies[len(rec.bodies)-1], &m)
		return m
	}
	s := sent(AlertChannel{Type: "slack", URL: srv.URL}, false)
	if text, _ := s["text"].(string); strings.Contains(text, "<!channel>") || !strings.Contains(text, "&lt;!channel&gt;") || s["unfurl_links"] != false {
		t.Fatalf("slack: %v", s)
	}
	d := sent(AlertChannel{Type: "discord", URL: srv.URL}, false)
	content, _ := d["content"].(string)
	am, _ := d["allowed_mentions"].(map[string]any)
	if parse, ok := am["parse"].([]any); !ok || len(parse) != 0 || d["flags"] != float64(4) ||
		!strings.Contains(content, `\*\*db\*\*`) || !strings.Contains(content, `\[x\](https://evil.example)`) {
		t.Fatalf("discord: %v", d)
	}
	if got := discordEscape("# big\n  - item\nok - fine"); got != "\\# big\n  \\- item\nok - fine" {
		t.Fatalf("discord line starts: %q", got)
	}
	f := sent(AlertChannel{Type: "feishu", URL: srv.URL}, true)
	content2, _ := f["content"].(map[string]any)
	if text, _ := content2["text"].(string); strings.Contains(text, "<at") || !strings.Contains(text, `＜at user_id="all"＞`) {
		t.Fatalf("feishu: %v", f)
	}
}

func TestSendRedactsAndRetries(t *testing.T) {
	e := testAlertEngine(t, newTestStore(t), alertT0)
	var mu sync.Mutex
	var reply func(w http.ResponseWriter, r *http.Request)
	set := func(f func(w http.ResponseWriter, r *http.Request)) { mu.Lock(); reply = f; mu.Unlock() }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := reply
		mu.Unlock()
		f(w, r)
	}))
	defer srv.Close()
	n := alertNotice{Text: "x"}
	ctx := context.Background()

	// Providers that quote the credentials they were sent.
	tok := "123456:" + strings.Repeat("R", 35)
	set(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"ok":false,"description":"Unauthorized: `+r.URL.Path+`"}`)
	})
	if _, err := e.sendOnce(ctx, AlertChannel{Type: "telegram", URL: srv.URL, Token: tok, ChatID: "1"}, n); err == nil || err.Error() != "HTTP 401: Unauthorized: /bot***/sendMessage" {
		t.Fatalf("telegram: %v", err)
	}
	key := "693a91f6-7a1b-4bc4-97a0-0ec2b1fa5aaa"
	set(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"errcode":93000,"errmsg":"invalid webhook url, key `+r.URL.Query().Get("key")+`"}`)
	})
	if _, err := e.sendOnce(ctx, AlertChannel{Type: "wecom", URL: srv.URL + "/cgi-bin/webhook/send?key=" + key}, n); err == nil || err.Error() != "error 93000: invalid webhook url, key ***" {
		t.Fatalf("wecom: %v", err)
	}
	set(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"error":"no hook at `+r.URL.Path+`"}`)
	})
	if _, err := e.sendOnce(ctx, AlertChannel{Type: "slack", URL: srv.URL + "/services/T0123ABCD/B0123ABCD/abcdefghijklmnop12345678"}, n); err == nil || err.Error() != "HTTP 404: no hook at /services/***/***/***" {
		t.Fatalf("slack: %v", err)
	}

	// A provider's rate limit is retried; its other errors are not.
	for _, c := range []struct {
		typ, body string
		retry     bool
	}{
		{"wecom", `{"errcode":45009,"errmsg":"api freq out of limit"}`, true},
		{"dingtalk", `{"errcode":130101,"errmsg":"send too fast"}`, true},
		{"feishu", `{"code":9499,"msg":"too many request"}`, true},
		{"dingtalk", `{"errcode":310000,"errmsg":"keywords not in content"}`, false},
	} {
		set(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, c.body) })
		if retry, err := e.sendOnce(ctx, AlertChannel{Type: c.typ, URL: srv.URL + "/x"}, n); err == nil || retry != c.retry {
			t.Fatalf("%s %s: retry=%v err=%v", c.typ, c.body, retry, err)
		}
	}

	// A certificate nobody vouches for: not retried.
	tlsSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	tlsSrv.Config.ErrorLog = log.New(io.Discard, "", 0)
	tlsSrv.StartTLS()
	defer tlsSrv.Close()
	if retry, err := e.sendOnce(ctx, AlertChannel{Type: "slack", URL: tlsSrv.URL}, n); err == nil || retry || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("untrusted certificate: retry=%v err=%v", retry, err)
	}
}
