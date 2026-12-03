package main

// Fixes taken over from upstream Pulse (Nov 2026): registration addresses and
// ports, TCPing interval bounds, latency validation, probes a host could not
// attempt, the forwarded chain, the login limit and the setup lock after a
// damaged database.

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func postJSON(t *testing.T, path, remote string, body interface{}) *http.Request {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	if remote != "" {
		req.RemoteAddr = remote
	}
	return req
}

// The port is spliced into the URL the server polls: only a plain number may
// pass ("0" and "" mean no listener, as agents in push mode send).
func TestRegisterRejectsMalformedPort(t *testing.T) {
	store := newTestStore(t)
	registry := NewClientRegistry()
	if err := store.Upsert(SystemMetric{ID: "reg", Name: "Reg"}); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"1@127.0.0.1:8018", "80/x?a=", "70000", "abc", "-1"} {
		rr := httptest.NewRecorder()
		handleClientRegister(store, registry, rr, postJSON(t, "/api/clients/register", "203.0.113.5:4000", map[string]string{"id": "reg", "port": bad, "ip": "203.0.113.5"}))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("port %q must be refused, got %d %s", bad, rr.Code, rr.Body.String())
		}
	}
	for _, none := range []string{"", "0"} {
		rr := httptest.NewRecorder()
		handleClientRegister(store, registry, rr, postJSON(t, "/api/clients/register", "203.0.113.5:4000", map[string]string{"id": "reg", "port": none, "ip": "203.0.113.5"}))
		if rr.Code != http.StatusOK || registry.Get("reg") == nil || registry.Get("reg").URL != "" {
			t.Fatalf("port %q (no listener) must register without a poll URL: %d %+v", none, rr.Code, registry.Get("reg"))
		}
	}
	rr := httptest.NewRecorder()
	handleClientRegister(store, registry, rr, postJSON(t, "/api/clients/register", "203.0.113.5:4000", map[string]string{"id": "reg", "port": "9090", "ip": "203.0.113.5"}))
	if rr.Code != http.StatusOK || registry.Get("reg").URL != "http://203.0.113.5:9090" {
		t.Fatalf("a numeric port must register: %d %+v", rr.Code, registry.Get("reg"))
	}
	if got := buildURL("2001:db8::1", "9090"); got != "http://[2001:db8::1]:9090" {
		t.Fatalf("buildURL v6 = %q", got)
	}
	if got := buildURL("203.0.113.5", ""); got != "" {
		t.Fatalf("no port, no URL: %q", got)
	}
}

// Unspecified, loopback, private and link-local addresses never become a poll
// URL, for IPv6 as well as IPv4 ("::" and "0.0.0.0" reach the server itself).
func TestRegisterIgnoresLocalAddresses(t *testing.T) {
	store := newTestStore(t)
	if err := store.Upsert(SystemMetric{ID: "reg", Name: "Reg"}); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		ip, ipv6     string
		want4, want6 bool
	}{
		{"0.0.0.0", "::", false, false},
		{"0.1.2.3", "::1", false, false},
		{"10.1.2.3", "fd00::1", false, false},
		{"192.168.1.5", "fe80::1", false, false},
		{"203.0.113.9", "2001:db8::9", true, true},
	}
	for _, c := range cases {
		registry := NewClientRegistry()
		rr := httptest.NewRecorder()
		// A private source: nothing is derived from it.
		handleClientRegister(store, registry, rr, postJSON(t, "/api/clients/register", "10.9.9.9:5555", map[string]string{"id": "reg", "port": "9090", "ip": c.ip, "ipv6": c.ipv6}))
		if rr.Code != http.StatusOK {
			t.Fatalf("register %s / %s: HTTP %d %s", c.ip, c.ipv6, rr.Code, rr.Body.String())
		}
		got := registry.Get("reg")
		if got == nil || (got.URL != "") != c.want4 || (got.URL6 != "") != c.want6 {
			t.Errorf("register %s / %s: %+v", c.ip, c.ipv6, got)
		}
	}
	for _, ip := range []string{"0.0.0.0", "0.1.2.3", "::"} {
		if !isPrivateIP(net.ParseIP(ip)) {
			t.Errorf("%s must count as local", ip)
		}
	}
}

// interval_secs is bounded like the agent's: a huge or tiny value is refused,
// one already stored is read back clamped, so the pollers never panic.
func TestTCPingIntervalIsBounded(t *testing.T) {
	store := newTestStore(t)
	authTokensMu.Lock()
	authTokens["test-admin-token"] = time.Now().Add(time.Hour)
	authTokensMu.Unlock()
	t.Cleanup(func() {
		authTokensMu.Lock()
		delete(authTokens, "test-admin-token")
		authTokensMu.Unlock()
	})
	for _, interval := range []int64{10000000000, 0, 4} {
		rr := httptest.NewRecorder()
		handleSetTCPingConfig(store, nil, NewClientRegistry(), rr, adminRequest(t, http.MethodPost, "/api/tcping/config", map[string]interface{}{
			"targets": []map[string]string{{"name": "cf", "address": "1.1.1.1:443"}}, "interval_secs": interval,
		}))
		if rr.Code != http.StatusBadRequest {
			t.Fatalf("interval_secs %d: HTTP %d, want 400", interval, rr.Code)
		}
	}
	targets := make([]map[string]string, maxTCPingTargets+1)
	for i := range targets {
		targets[i] = map[string]string{"name": "t", "address": net.JoinHostPort("198.51.100."+string(rune('1'+i%9)), "443")}
	}
	rr := httptest.NewRecorder()
	handleSetTCPingConfig(store, nil, NewClientRegistry(), rr, adminRequest(t, http.MethodPost, "/api/tcping/config", map[string]interface{}{"targets": targets, "interval_secs": 60}))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("%d targets: HTTP %d, want 400", len(targets), rr.Code)
	}
	if err := store.SaveTCPingConfig(&TCPingConfig{Targets: []TCPingTargetEntry{{Name: " cf ", Address: " 1.1.1.1:443 "}, {Name: "empty", Address: " "}}, IntervalSecs: 10000000000}); err != nil {
		t.Fatal(err)
	}
	cfg, err := store.GetTCPingConfig()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.IntervalSecs != maxTCPingIntervalSecs || len(cfg.Targets) != 1 || cfg.Targets[0].Address != "1.1.1.1:443" || cfg.Targets[0].Name != "cf" {
		t.Fatalf("stored config read back as %+v", cfg)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	startTCPingPolling(ctx, NewClientRegistry(), store) // panicked with a negative ticker interval
}

// A latency that is not a measurement is a failure; a probe the host could
// not attempt is no history row at all, only a marker on the latest entry.
func TestPushLatencyValidationAndSkippedProbes(t *testing.T) {
	store := newTestStore(t)
	registry := NewClientRegistry()
	ipCache := NewIPCountryCache()
	if err := store.SaveTCPingConfig(&TCPingConfig{Targets: []TCPingTargetEntry{{Name: "v4", Address: "1.1.1.1:443"}, {Name: "v6", Address: "[2606:4700::1111]:443"}}, IntervalSecs: 60}); err != nil {
		t.Fatal(err)
	}
	if err := store.Upsert(SystemMetric{ID: "v4only", Name: "IPv4 only"}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Add(-time.Second)
	rr := httptest.NewRecorder()
	handleClientPush(store, registry, ipCache, rr, postJSON(t, "/api/clients/push", "203.0.113.5:4000", map[string]interface{}{
		"id": "v4only", "name": "x", "uptime": 10, "os": "Linux", "cpu": 1.0,
		"tcping_results": []map[string]interface{}{
			{"target": "1.1.1.1:443", "latency": -1.7e308, "success": true, "measured_at": now},
			{"target": "1.1.1.1:443", "latency": 12.5, "success": true, "measured_at": now.Add(100 * time.Millisecond)},
			{"target": "[2606:4700::1111]:443", "latency": 0, "success": false, "skipped": true, "measured_at": now},
		},
	}))
	if rr.Code != http.StatusOK {
		t.Fatalf("push: %d %s", rr.Code, rr.Body.String())
	}
	v4, err := store.GetTCPingResults("v4only", "1.1.1.1:443")
	if err != nil {
		t.Fatal(err)
	}
	failed, ok := 0, 0
	for _, r := range v4 {
		if r.Latency == nil {
			failed++
		} else if !math.IsInf(*r.Latency, 0) && *r.Latency >= 0 {
			ok++
		}
	}
	if failed != 1 || ok != 1 {
		t.Fatalf("v4 history: %d failed, %d ok (a bogus latency is a failure, never stored as a number)", failed, ok)
	}
	v6, _ := store.GetTCPingResults("v4only", "[2606:4700::1111]:443")
	if len(v6) != 0 {
		t.Fatalf("a skipped probe wrote %d history rows (it is not packet loss)", len(v6))
	}
	m, _ := store.Get("v4only")
	if d := m.TCPingData["[2606:4700::1111]:443"]; !d.Skipped {
		t.Fatalf("latest v6 entry: %+v, want a skipped marker", d)
	}
	if d := m.TCPingData["1.1.1.1:443"]; d.Skipped || d.Latency != 12.5 {
		t.Fatalf("latest v4 entry: %+v", d)
	}

	// The legacy endpoint: a skipped probe writes nothing, a bogus latency a failure.
	if err := store.Upsert(SystemMetric{ID: "legacy", Name: "Legacy"}); err != nil {
		t.Fatal(err)
	}
	for _, body := range []map[string]interface{}{
		{"client_id": "legacy", "target": "[2606:4700::1111]:443", "success": false, "skipped": true},
		{"client_id": "legacy", "target": "1.1.1.1:443", "success": true, "latency": math.MaxFloat64},
	} {
		rr := httptest.NewRecorder()
		handleTCPingResult(store, rr, postJSON(t, "/api/tcping", "203.0.113.5:4000", body))
		if rr.Code != http.StatusOK {
			t.Fatalf("legacy %v: %d %s", body, rr.Code, rr.Body.String())
		}
	}
	if res, _ := store.GetTCPingResults("legacy", "[2606:4700::1111]:443"); len(res) != 0 {
		t.Fatalf("legacy skipped probe stored %d rows", len(res))
	}
	if res, _ := store.GetTCPingResults("legacy", "1.1.1.1:443"); len(res) != 1 || res[0].Latency != nil {
		t.Fatalf("legacy bogus latency: %+v", res)
	}
}

// An entry the server cannot parse ends the walk: the client-supplied entry
// to its left must not be taken as the client's address.
func TestForwardedChainStopsAtAnUnparseableEntry(t *testing.T) {
	resetTrustedProxiesForTest(t, "")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:5000" // the bundled nginx
	req.Header.Set("X-Forwarded-For", "198.51.100.66, 203.0.113.5:443")
	if got := getClientIP(req); got == "198.51.100.66" {
		t.Fatalf("took the client-supplied entry past an unparseable one: %q", got)
	}
	req.Header.Set("X-Forwarded-For", "198.51.100.66, 203.0.113.5")
	if got := getClientIP(req); got != "203.0.113.5" {
		t.Fatalf("the hop nginx appended: %q", got)
	}
}

// The login limit counts an IPv6 /64 as one client and keeps answering a
// locked client with 429 and its wait.
func TestLoginLimitGroupsIPv6Prefix(t *testing.T) {
	a, b, c := rateLimitKey("2001:db8:1:2:aaaa::1"), rateLimitKey("2001:db8:1:2:bbbb::9"), rateLimitKey("2001:db8:1:3::1")
	if a != b || a == c {
		t.Fatalf("IPv6 keys: %q %q %q", a, b, c)
	}
	if rateLimitKey("203.0.113.7") != "203.0.113.7" || rateLimitKey("203.0.113.7") == rateLimitKey("203.0.113.8") {
		t.Fatal("IPv4 addresses are counted one by one")
	}
	store := newTestStore(t)
	if err := store.SetPassword("right-password"); err != nil {
		t.Fatal(err)
	}
	login := func(remote, password string) int {
		rr := httptest.NewRecorder()
		handleAuthLogin(store, rr, postJSON(t, "/api/auth/login", remote, map[string]string{"password": password}))
		return rr.Code
	}
	codes := []int{}
	for i := 1; i <= 5; i++ {
		codes = append(codes, login("[2001:db8:77:1::"+string(rune('0'+i))+"]:4000", "wrong-password"))
	}
	if codes[0] != 401 || codes[3] != 401 || codes[4] != http.StatusTooManyRequests {
		t.Fatalf("five wrong passwords from one /64: %v, want 401 ×4 then 429", codes)
	}
	if code := login("[2001:db8:77:1:ffff::1]:4000", "right-password"); code != http.StatusTooManyRequests {
		t.Fatalf("another address in the locked /64 logged in: HTTP %d", code)
	}
	if code := login("[2001:db8:77:2::1]:4000", "right-password"); code != http.StatusOK {
		t.Fatalf("a different /64 must not be locked: HTTP %d", code)
	}
}

// Guesses sent at the same moment each take one of the address's attempts
// before their password is checked; at most two checks run at once, and a
// login that finds both busy is told so without being counted.
func TestLoginReservesAttemptsBeforeChecking(t *testing.T) {
	store := newTestStore(t)
	orig := loginVerify
	t.Cleanup(func() { loginVerify = orig })
	release := make(chan struct{})
	var checks, running, peak int32
	loginVerify = func(*Store, string) (bool, error) {
		atomic.AddInt32(&checks, 1)
		n := atomic.AddInt32(&running, 1)
		for {
			p := atomic.LoadInt32(&peak)
			if n <= p || atomic.CompareAndSwapInt32(&peak, p, n) {
				break
			}
		}
		<-release
		atomic.AddInt32(&running, -1)
		return false, nil
	}
	var wg sync.WaitGroup
	codes := make(chan int, 12)
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			rr := httptest.NewRecorder()
			handleAuthLogin(store, rr, postJSON(t, "/api/auth/login", "203.0.113.77:4000", map[string]string{"password": "wrong-password"}))
			codes <- rr.Code
		}()
	}
	time.Sleep(300 * time.Millisecond)
	close(release)
	wg.Wait()
	close(codes)
	busy := 0
	for c := range codes {
		if c == http.StatusTooManyRequests {
			busy++
		}
	}
	if checks > 5 || peak > loginConcurrentChecks {
		t.Fatalf("%d passwords checked (at most 5), %d at once (at most %d)", checks, peak, loginConcurrentChecks)
	}
	if busy < 12-int(checks) {
		t.Fatalf("%d answered 429 of %d not checked", busy, 12-int(checks))
	}
	loginAttemptsMu.Lock()
	delete(loginAttempts, "203.0.113.77")
	loginAttemptsMu.Unlock()
}

// A push that lands after the admin deleted its system writes nothing: no
// record and no history rows (it used to bring the system back).
func TestPushForDeletedSystemWritesNothing(t *testing.T) {
	store := newTestStore(t)
	now := time.Now().UTC()
	latency := 10.0
	err := store.SaveClientPushBatch(SystemMetric{ID: "gone", Name: "Gone", UpdatedAt: now}, []TCPingResult{
		{ClientID: "gone", Target: "1.1.1.1:443", Latency: &latency, Timestamp: now},
	})
	if err == nil {
		t.Fatal("a push for a missing system must fail")
	}
	if sys, _ := store.Get("gone"); sys != nil {
		t.Fatal("a push must not create a system")
	}
	if res, _ := store.GetTCPingResults("gone"); len(res) != 0 {
		t.Fatalf("a deleted system's push stored %d history rows", len(res))
	}
	if err := store.UpsertFromAgent(SystemMetric{ID: "gone", Name: "Gone"}); err == nil {
		t.Fatal("a pull for a missing system must not create it either")
	}
}

// History is read only for systems and targets that exist: anyone may ask,
// and each read walks a day of keys.
func TestTCPingHistoryAnswersUnknownsFirst(t *testing.T) {
	store := newTestStore(t)
	if err := store.Upsert(SystemMetric{ID: "h", Name: "H"}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTCPingConfig(&TCPingConfig{Targets: []TCPingTargetEntry{{Name: "cf", Address: "1.1.1.1:443"}}, IntervalSecs: 60}); err != nil {
		t.Fatal(err)
	}
	for query, want := range map[string]int{
		"client_id=nobody":               http.StatusNotFound,
		"client_id=h&target=9.9.9.9:53":  http.StatusBadRequest,
		"client_id=h&target=1.1.1.1:443": http.StatusOK,
		"client_id=h":                    http.StatusOK,
	} {
		rr := httptest.NewRecorder()
		handleGetTCPingHistory(store, rr, httptest.NewRequest(http.MethodGet, "/api/tcping/history?"+query, nil))
		if rr.Code != want {
			t.Errorf("%s: HTTP %d, want %d", query, rr.Code, want)
		}
	}
}

// A damaged database is set aside and the server comes up on an empty one.
// Its first-run setup then needs the one-time code from the server's log (and
// the 0600 file beside the database): no address stands in for it, since
// behind the image's nginx every visitor is 127.0.0.1.
func TestSetupAfterADamagedDatabaseNeedsTheSetupCode(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/metrics.db"
	s, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetPassword("owner-password"); err != nil {
		t.Fatal(err)
	}
	s.Close()
	// Both meta pages bad, as a truncated copy or a torn write leaves them.
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	junk := bytes.Repeat([]byte{0xA5}, 256)
	for _, off := range []int64{16, 4096 + 16} {
		if _, err := f.WriteAt(junk, off); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	store, err := NewStore(path)
	if err != nil {
		t.Fatalf("a damaged database must not keep the server down: %v", err)
	}
	status := httptest.NewRecorder()
	handleAuthStatus(store, status, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	if !strings.Contains(status.Body.String(), `"locked":true`) || !strings.Contains(status.Body.String(), `"set":false`) {
		t.Fatalf("status: %s", status.Body.String())
	}
	codeFile := dir + "/" + setupCodeFile
	readCode := func() string {
		t.Helper()
		b, err := os.ReadFile(codeFile)
		if err != nil {
			t.Fatalf("the setup code file: %v", err)
		}
		if fi, _ := os.Stat(codeFile); fi == nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("the setup code file must be 0600: %v", fi.Mode())
		}
		return strings.TrimSpace(string(b))
	}
	first := readCode()
	if len(normalizeSetupCode(first)) != 12 {
		t.Fatalf("a 12-character code: %q", first)
	}
	setup := func(st *Store, remote, xff, code string) (int, string) {
		body, _ := json.Marshal(map[string]string{"password": "attacker-pw-123", "setup_code": code})
		req := httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewReader(body))
		req.RemoteAddr = remote
		if xff != "" {
			req.Header.Set("X-Forwarded-For", xff)
		}
		rr := httptest.NewRecorder()
		handleAuthSetup(st, rr, req)
		return rr.Code, rr.Body.String()
	}
	for _, c := range []struct{ remote, xff, code, why string }{
		{"203.0.113.9:5555", "", "", "a visitor without the code"},
		{"203.0.113.9:5555", "127.0.0.1", "", "a forwarded header claiming loopback"},
		{"127.0.0.1:5555", "", "", "the server's own address (every visitor behind nginx)"},
		{"127.0.0.1:5555", "", "ABCD-EFGH-JKLM", "a wrong code"},
	} {
		if code, body := setup(store, c.remote, c.xff, c.code); code != http.StatusForbidden || strings.Contains(body, first) {
			t.Fatalf("%s: %d %q", c.why, code, body)
		}
	}
	if set, _ := store.CheckPasswordSet(); set {
		t.Fatal("no password may have been set")
	}
	// A restart while still locked issues a new code; the old one stops working.
	store.Close()
	store, err = NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	second := readCode()
	if second == first {
		t.Fatal("a restart must issue a new code")
	}
	if code, _ := setup(store, "203.0.113.9:5555", "", first); code != http.StatusForbidden {
		t.Fatalf("the code of an earlier start: %d", code)
	}
	// The current code, typed loosely, from anywhere.
	loose := strings.ToLower(strings.ReplaceAll(second, "-", " "))
	if code, body := setup(store, "203.0.113.9:5555", "", loose); code != http.StatusOK {
		t.Fatalf("with the setup code: %d %s", code, body)
	}
	if store.SetupLocked() || store.SetupCodeMatches(second) {
		t.Fatal("the lock and its code go once a password is set")
	}
	if _, err := os.Stat(codeFile); !os.IsNotExist(err) {
		t.Fatalf("the code file goes too: %v", err)
	}
	// A genuinely new install still has its normal first run, with no code.
	freshDir := t.TempDir()
	fresh, err := NewStore(freshDir + "/new.db")
	if err != nil {
		t.Fatal(err)
	}
	defer fresh.Close()
	if fresh.SetupLocked() {
		t.Fatal("a new install is not locked")
	}
	if _, err := os.Stat(freshDir + "/" + setupCodeFile); !os.IsNotExist(err) {
		t.Fatal("a new install has no setup code file")
	}
	if code, body := setup(fresh, "203.0.113.9:5555", "", ""); code != http.StatusOK {
		t.Fatalf("a new install's first run: %d %s", code, body)
	}
}

// Two first-run setups at once: exactly one sets the password.
func TestConcurrentFirstSetupsOnlyOneWins(t *testing.T) {
	store := newTestStore(t)
	var wg sync.WaitGroup
	var won atomic.Int32
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			body, _ := json.Marshal(map[string]string{"password": "password-" + string(rune('a'+i))})
			rr := httptest.NewRecorder()
			handleAuthSetup(store, rr, httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewReader(body)))
			if rr.Code == http.StatusOK {
				won.Add(1)
			}
		}(i)
	}
	wg.Wait()
	if won.Load() != 1 {
		t.Fatalf("%d setups reported success, want exactly 1", won.Load())
	}
}

// A push the disk refuses does not count: the row is not kept online by it,
// the failure is logged, and /healthz answers 503 until a save works again.
func TestPushThatCannotBeStoredDoesNotCount(t *testing.T) {
	t.Cleanup(func() { storeHealth.stored(time.Now()) })
	dir := t.TempDir()
	path := dir + "/metrics.db"
	rw, err := NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := rw.Upsert(SystemMetric{ID: "full", Name: "Full disk"}); err != nil {
		t.Fatal(err)
	}
	rw.Close()
	// A read-only database: reads work, every write fails, as on a full disk.
	roDB, err := bolt.Open(path, 0600, &bolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ro := &Store{db: roDB, path: path}
	registry := NewClientRegistry()
	ipCache := NewIPCountryCache()
	push := func(st *Store) int {
		rr := httptest.NewRecorder()
		handleClientPush(st, registry, ipCache, rr, postJSON(t, "/api/clients/push", "203.0.113.5:4000", map[string]interface{}{
			"id": "full", "name": "x", "uptime": 10, "os": "Linux", "cpu": 1.0,
		}))
		return rr.Code
	}
	health := func() int {
		rr := httptest.NewRecorder()
		handleHealth(rr, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rr.Code
	}
	if code := push(ro); code != http.StatusInternalServerError {
		t.Fatalf("a push that cannot be stored: HTTP %d", code)
	}
	if c := registry.Get("full"); c == nil || !c.PushMode || !c.LastPushAt.IsZero() {
		t.Fatalf("the client is in push mode but its push must not count: %+v", c)
	}
	if code := health(); code != http.StatusServiceUnavailable {
		t.Fatalf("/healthz while saves fail: %d", code)
	}
	roDB.Close()
	rw, err = NewStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer rw.Close()
	if code := push(rw); code != http.StatusOK {
		t.Fatalf("a push once storage works: HTTP %d", code)
	}
	if c := registry.Get("full"); c == nil || c.LastPushAt.IsZero() {
		t.Fatal("a stored push counts")
	}
	if code := health(); code != http.StatusOK {
		t.Fatalf("/healthz once saves work: %d", code)
	}
}

func postNavbar(t *testing.T, store *Store, cfg NavbarConfig) {
	t.Helper()
	authTokensMu.Lock()
	authTokens["test-admin-token"] = time.Now().Add(time.Hour)
	authTokensMu.Unlock()
	t.Cleanup(func() { authTokensMu.Lock(); delete(authTokens, "test-admin-token"); authTokensMu.Unlock() })
	rr := httptest.NewRecorder()
	handleSetNavbarConfig(store, rr, adminRequest(t, http.MethodPost, "/api/navbar/config", cfg))
	if rr.Code != http.StatusOK {
		t.Fatalf("save navbar: %d %s", rr.Code, rr.Body.String())
	}
}

// A changed shared secret reaches every system in the transaction that saves
// the config, and only their Secret changes: a push stored after the admin
// page read the list keeps its numbers.
func TestSharedSecretChangeIsOneTransactionThatOnlyTouchesSecrets(t *testing.T) {
	store := newTestStore(t)
	for i := 0; i < 40; i++ {
		id := string(rune('a'+i%26)) + string(rune('0'+i/26))
		if err := store.Upsert(SystemMetric{ID: id, Name: "S " + id, Secret: "old", Order: i, Tags: []string{"t"}, CPU: float64(i)}); err != nil {
			t.Fatal(err)
		}
	}
	postNavbar(t, store, NavbarConfig{Text: "x", SharedSecret: "old"})
	m, _ := store.Get("c0")
	m.CPU = 99.5
	if err := store.Upsert(*m); err != nil {
		t.Fatal(err)
	}
	postNavbar(t, store, NavbarConfig{Text: "x", SharedSecret: "new"})
	list, _ := store.List()
	if len(list) != 40 {
		t.Fatalf("systems %d", len(list))
	}
	for _, s := range list {
		if s.Secret != "new" || s.Name != "S "+s.ID || len(s.Tags) != 1 {
			t.Fatalf("%s: %+v", s.ID, s)
		}
	}
	if m, _ := store.Get("c0"); m.CPU != 99.5 {
		t.Fatalf("the change wrote back a stale record: cpu %v", m.CPU)
	}
	if cfg, _ := store.GetNavbarConfig(); cfg.SharedSecret != "new" {
		t.Fatalf("config %+v", cfg)
	}
}

// Saving the settings without changing the shared secret leaves a system's
// own secret alone.
func TestSavingWithTheSameSharedSecretKeepsEachSystemsOwn(t *testing.T) {
	store := newTestStore(t)
	cfg, _ := store.GetNavbarConfig() // a shared secret is generated when there is none
	if err := store.Upsert(SystemMetric{ID: "own", Name: "own", Secret: "its-own"}); err != nil {
		t.Fatal(err)
	}
	postNavbar(t, store, NavbarConfig{Text: "renamed", SharedSecret: cfg.SharedSecret})
	if m, _ := store.Get("own"); m.Secret != "its-own" {
		t.Fatalf("a save that does not change the shared secret must leave a system's own alone: %q", m.Secret)
	}
	postNavbar(t, store, NavbarConfig{Text: "renamed", SharedSecret: "rotated"})
	if m, _ := store.Get("own"); m.Secret != "rotated" {
		t.Fatalf("a changed shared secret goes to every system: %q", m.Secret)
	}
}

// A newly registered agent with a listening port is not pulled (a pull sends
// its secret over plain HTTP) until it has had time to push; re-registering
// does not restart the wait, and a pushing agent is never pulled.
func TestNewlyRegisteredAgentIsNotPulledBeforeItCanPush(t *testing.T) {
	registry := NewClientRegistry()
	registry.Register("p", "P", "9090", "203.0.113.7", "")
	c := registry.Get("p")
	if c == nil || c.URL == "" {
		t.Fatalf("a pull-capable registration: %+v", c)
	}
	now := time.Now()
	if !pollWaits(*c, now) {
		t.Fatal("a client that has just registered must not be pulled")
	}
	if pollWaits(*c, now.Add(registerPollGrace+time.Second)) {
		t.Fatal("a pull-only agent is pulled once the grace is over")
	}
	first := c.RegisteredAt
	registry.Register("p", "P", "9090", "203.0.113.7", "")
	if got := registry.Get("p").RegisteredAt; !got.Equal(first) {
		t.Fatalf("a re-registration restarted the wait: %v -> %v", first, got)
	}
	registry.MarkPushMode("p")
	if pollWaits(*registry.Get("p"), now) {
		t.Fatal("a push client is not held by the grace (it is never pulled at all)")
	}
}
