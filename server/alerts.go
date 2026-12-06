package main

// Alerts: what professional operation of dedicated servers needs beyond a
// dashboard someone has to be looking at.
//
// The engine runs on the authoritative admin snapshot the broadcast loop
// builds every 3 s (observe), so it judges exactly what the dashboard shows
// and needs no hooks in the push, poll and ingest paths. It turns state into
// events:
//
//	offline      a host that has reported before has been silent for the
//	             grace period (30 s – 1 h, default 60 s)
//	recovered    a host whose outage was recorded reports again: how long it
//	             was down, and whether it booted meanwhile
//	reboot       a host booted again without a recorded outage (it came back
//	             within the grace period); once per host in 10 minutes
//	hardware     health issues present for 2 minutes, or a warning that
//	             turned critical for 2 minutes
//	hardware_ok  recorded issues gone for 5 minutes
//
// Every event goes to the event log (bucket "events", the newest 1000).
// Enabled channels receive it unless the host is muted (planned work) or the
// kind is switched off; events that occur in the same pass are sent as one
// message per kind, so a rack that loses power produces one page, not forty.
// Each channel has its own queue and sender, so a channel that is slow or
// down delays no other.
//
// What has been announced (an outage, the open hardware issues) is stored
// (config key "alert_state") in the same transaction as the events, so a
// restart neither repeats an alert nor forgets to send the recovery. An
// event whose message a shutdown or crash cut short stays "pending" and is
// sent at the next start, marked as late, if it is under an hour old. After
// a start the engine waits two minutes before calling anything offline:
// every host looks offline until its agent reaches the new process. A step
// of this server's clock (NTP fixing it after a boot) moves what the engine
// remembers along with it and holds the verdicts that compare times for a
// minute, instead of reading every host as rebooted.

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	_ "time/tzdata" // notification times in the admin's zone, also on images without zoneinfo
	"unicode"
	"unicode/utf8"

	bolt "go.etcd.io/bbolt"
)

const (
	alertConfigKey = "alerts"
	alertStateKey  = "alert_state"
	eventsBucket   = "events"

	maxAlertChannels    = 10
	maxEventLog         = 1000
	defaultOfflineAfter = 60
	minOfflineAfter     = 30
	maxOfflineAfter     = 3600

	// A hardware issue is announced once it has lasted hwRaiseAfter and its
	// end once it has been gone for hwClearAfter: a disk hovering at the
	// temperature threshold must not page anyone every minute.
	hwRaiseAfter = 2 * time.Minute
	hwClearAfter = 5 * time.Minute
	// Agents back off up to 24 s after failed pushes; two minutes covers a
	// restart of this server and the slowest agent's way back.
	alertStartupQuiet = 2 * time.Minute
	// The boot time estimate (report time − uptime) moves only by network
	// delay between reports; a boot later than the last one by more than
	// this is a reboot.
	rebootSlack = 60 * time.Second
	// A host in a boot loop pages once in this long.
	alertRebootEvery = 10 * time.Minute
	// A wall clock step larger than this (between two snapshots 3 s apart)
	// is a step, and the verdicts that compare times wait this long after it.
	alertClockJump   = 10 * time.Second
	alertClockSettle = time.Minute
	// A message a shutdown cut short is sent at the next start while its
	// events are younger than this.
	alertResendWithin = time.Hour
	// Messages waiting per channel; a channel's sender ends when idle this long.
	alertChannelQueue = 64
	alertWorkerIdle   = 10 * time.Minute

	// Hosts and issues one message lists before it says "and N more".
	alertMaxHosts  = 30
	alertMaxIssues = 10
)

// Event kinds, in the order their messages go out.
var alertKinds = []string{"offline", "recovered", "reboot", "hardware", "hardware_ok"}

// Delivery states of a logged event.
const (
	deliveryPending = "pending" // queued
	deliverySent    = "sent"    // every channel accepted it
	deliveryPartial = "partial" // some channels failed
	deliveryFailed  = "failed"  // every channel failed
	deliveryNone    = "none"    // no channel enabled
	deliveryOff     = "off"     // notifications of this kind are switched off
	deliveryMuted   = "muted"   // the host's notifications are muted
	deliveryDropped = "dropped" // every channel's queue was full
	deliveryStopped = "stopped" // a shutdown cut it short, and it was over an hour old at the next start
)

var alertChannelTypes = map[string]bool{
	"webhook": true, "telegram": true, "wecom": true, "dingtalk": true, "feishu": true, "slack": true, "discord": true,
}

// AlertChannel is one place notifications go. Which fields matter depends on
// the type: URL for every webhook kind (for Telegram an optional Bot API
// server or relay), Token and ChatID for Telegram, Secret for the signed
// kinds (a generic webhook's HMAC, DingTalk's and Feishu's signing secrets).
type AlertChannel struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name,omitempty"`
	Enabled bool   `json:"enabled"`
	URL     string `json:"url,omitempty"`
	Token   string `json:"token,omitempty"`
	ChatID  string `json:"chat_id,omitempty"`
	Secret  string `json:"secret,omitempty"`
}

// AlertConfig is the admin's notification settings. It holds credentials
// (bot tokens, webhook keys), so it is only ever read by an admin session.
type AlertConfig struct {
	OfflineAfterSecs int    `json:"offline_after_secs"`
	NotifyOffline    bool   `json:"notify_offline"` // offline and recovered
	NotifyReboot     bool   `json:"notify_reboot"`
	NotifyHardware   bool   `json:"notify_hardware"` // hardware and hardware_ok
	Language         string `json:"language"`        // zh | en
	// The zone notification times are written in: the admin page sends its
	// browser's, so a server running in UTC still writes local times.
	TimeZone string         `json:"time_zone,omitempty"`
	Channels []AlertChannel `json:"channels"`
}

func defaultAlertConfig() AlertConfig {
	return AlertConfig{
		OfflineAfterSecs: defaultOfflineAfter,
		NotifyOffline:    true,
		NotifyReboot:     true,
		NotifyHardware:   true,
		Language:         "zh",
		Channels:         []AlertChannel{},
	}
}

func (c AlertConfig) notifies(kind string) bool {
	switch kind {
	case "offline", "recovered":
		return c.NotifyOffline
	case "reboot":
		return c.NotifyReboot
	case "hardware", "hardware_ok":
		return c.NotifyHardware
	}
	return false
}

func (c AlertConfig) enabledChannels() []AlertChannel {
	var out []AlertChannel
	for _, ch := range c.Channels {
		if ch.Enabled {
			out = append(out, ch)
		}
	}
	return out
}

func (c AlertConfig) location() *time.Location {
	if c.TimeZone != "" {
		if loc, err := time.LoadLocation(c.TimeZone); err == nil {
			return loc
		}
	}
	return time.Local
}

// alertConfigError is a validation failure the admin page can point at:
// Field names the input ("offline_after_secs", "url", "token", "chat_id",
// "secret", "type", "channels", "time_zone"), Channel the channel's position
// from 1 (0: not a channel's field).
type alertConfigError struct {
	Field   string `json:"field"`
	Channel int    `json:"channel,omitempty"`
	Msg     string `json:"error"`
}

func (e *alertConfigError) Error() string {
	if e.Channel > 0 {
		return fmt.Sprintf("channel %d: %s", e.Channel, e.Msg)
	}
	return e.Msg
}

var (
	channelIDRe     = regexp.MustCompile(`^[a-f0-9]{8,32}$`)
	telegramTokenRe = regexp.MustCompile(`^[0-9]{3,16}:[A-Za-z0-9_-]{20,80}$`)
)

func newChannelID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(b)
}

// normalize checks the settings, fills defaults and gives every channel an id.
func (c *AlertConfig) normalize() error {
	if c.OfflineAfterSecs == 0 {
		c.OfflineAfterSecs = defaultOfflineAfter
	}
	if c.OfflineAfterSecs < minOfflineAfter || c.OfflineAfterSecs > maxOfflineAfter {
		return &alertConfigError{Field: "offline_after_secs", Msg: fmt.Sprintf("offline_after_secs must be between %d and %d", minOfflineAfter, maxOfflineAfter)}
	}
	if c.Language != "en" {
		c.Language = "zh"
	}
	c.TimeZone = strings.TrimSpace(c.TimeZone)
	if c.TimeZone != "" {
		if _, err := time.LoadLocation(c.TimeZone); err != nil || len(c.TimeZone) > 64 || c.TimeZone == "Local" {
			return &alertConfigError{Field: "time_zone", Msg: "unknown time zone"}
		}
	}
	if len(c.Channels) > maxAlertChannels {
		return &alertConfigError{Field: "channels", Msg: fmt.Sprintf("at most %d channels", maxAlertChannels)}
	}
	if c.Channels == nil {
		c.Channels = []AlertChannel{}
	}
	seen := map[string]bool{}
	for i := range c.Channels {
		ch := &c.Channels[i]
		if err := ch.normalize(); err != nil {
			var ce *alertConfigError
			if errors.As(err, &ce) {
				ce.Channel = i + 1
			}
			return err
		}
		if ch.ID == "" || seen[ch.ID] {
			ch.ID = newChannelID()
		}
		seen[ch.ID] = true
	}
	return nil
}

func (ch *AlertChannel) normalize() error {
	ch.Type = strings.ToLower(strings.TrimSpace(ch.Type))
	if !alertChannelTypes[ch.Type] {
		return &alertConfigError{Field: "type", Msg: "unknown channel type"}
	}
	if !channelIDRe.MatchString(ch.ID) {
		ch.ID = ""
	}
	ch.Name = clipRunes(strings.TrimSpace(ch.Name), 64)
	ch.URL = strings.TrimSpace(ch.URL)
	ch.Token = strings.TrimSpace(ch.Token)
	ch.ChatID = strings.TrimSpace(ch.ChatID)
	ch.Secret = strings.TrimSpace(ch.Secret)
	if len(ch.Secret) > 256 {
		return &alertConfigError{Field: "secret", Msg: "secret is too long"}
	}
	if ch.Type == "telegram" {
		if !telegramTokenRe.MatchString(ch.Token) {
			return &alertConfigError{Field: "token", Msg: "invalid bot token"}
		}
		if ch.ChatID == "" || len(ch.ChatID) > 64 || strings.ContainsAny(ch.ChatID, " /?#&") {
			return &alertConfigError{Field: "chat_id", Msg: "invalid chat id"}
		}
		if ch.URL != "" {
			if err := checkHookURL(ch.URL); err != nil {
				return err
			}
		}
	} else {
		if ch.URL == "" {
			return &alertConfigError{Field: "url", Msg: "url is required"}
		}
		if err := checkHookURL(ch.URL); err != nil {
			return err
		}
		ch.Token, ch.ChatID = "", ""
	}
	// Only the signed kinds keep a secret, so changing a channel's type
	// leaves no credential behind that nothing uses.
	if ch.Type != "webhook" && ch.Type != "dingtalk" && ch.Type != "feishu" {
		ch.Secret = ""
	}
	return nil
}

// checkHookURL accepts an absolute http(s) address. Private addresses are
// allowed on purpose: a relay inside the operator's network is a normal
// setup, only an admin can configure one, and nothing of a response but its
// status and a short provider message ever reaches the admin page.
func checkHookURL(raw string) error {
	if len(raw) > 2048 {
		return &alertConfigError{Field: "url", Msg: "url is too long"}
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil {
		return &alertConfigError{Field: "url", Msg: "url must be an http(s) address"}
	}
	return nil
}

// AlertIssue is one hardware issue as an event carries it.
type AlertIssue struct {
	Key      string `json:"key"`
	Zh       string `json:"zh"`
	En       string `json:"en"`
	Critical bool   `json:"critical,omitempty"`
}

// AlertEvent is one logged event. The admin page writes its text in the
// viewer's language and time zone from these fields.
type AlertEvent struct {
	Seq      uint64       `json:"seq"`
	Time     time.Time    `json:"time"`
	Kind     string       `json:"kind"`
	ServerID string       `json:"server_id"`
	Server   string       `json:"server"`
	Since    *time.Time   `json:"since,omitempty"`    // offline, recovered: the last report before the outage
	Downtime int64        `json:"downtime,omitempty"` // recovered: seconds
	Uptime   int64        `json:"uptime,omitempty"`   // recovered, reboot: seconds since the boot
	Rebooted bool         `json:"rebooted,omitempty"` // recovered: the host booted during the outage
	Issues   []AlertIssue `json:"issues,omitempty"`   // hardware, hardware_ok
	Delivery string       `json:"delivery,omitempty"`
	Errors   []string     `json:"errors,omitempty"` // "Telegram: HTTP 401: Unauthorized", per failed channel
}

// alertHostState is what has been announced for one host.
type alertHostState struct {
	OfflineSince time.Time             `json:"offline_since,omitempty"` // last report before the recorded outage
	Issues       map[string]AlertIssue `json:"issues,omitempty"`        // announced hardware issues, by key
}

/* ---------------- storage ---------------- */

func (s *Store) GetAlertConfig() (AlertConfig, error) {
	cfg := defaultAlertConfig()
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(configBucket))
		if b == nil {
			return nil
		}
		data := b.Get([]byte(alertConfigKey))
		if data == nil {
			return nil
		}
		return json.Unmarshal(data, &cfg)
	})
	if cfg.Channels == nil {
		cfg.Channels = []AlertChannel{}
	}
	if cfg.OfflineAfterSecs < minOfflineAfter || cfg.OfflineAfterSecs > maxOfflineAfter {
		cfg.OfflineAfterSecs = defaultOfflineAfter
	}
	return cfg, err
}

func (s *Store) SaveAlertConfig(cfg AlertConfig) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(configBucket))
		if b == nil {
			return fmt.Errorf("config bucket not found")
		}
		return b.Put([]byte(alertConfigKey), data)
	})
}

func (s *Store) loadAlertState() (map[string]*alertHostState, error) {
	st := map[string]*alertHostState{}
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(configBucket))
		if b == nil {
			return nil
		}
		if data := b.Get([]byte(alertStateKey)); data != nil {
			return json.Unmarshal(data, &st)
		}
		return nil
	})
	if st == nil {
		st = map[string]*alertHostState{}
	}
	for id, h := range st {
		if h == nil {
			delete(st, id)
		}
	}
	return st, err
}

func alertStateJSON(st map[string]*alertHostState) ([]byte, error) {
	// Hosts with nothing announced are not worth a line.
	keep := make(map[string]*alertHostState, len(st))
	for id, h := range st {
		if h != nil && (!h.OfflineSince.IsZero() || len(h.Issues) > 0) {
			keep[id] = h
		}
	}
	return json.Marshal(keep)
}

func eventKey(seq uint64) []byte {
	k := make([]byte, 8)
	binary.BigEndian.PutUint64(k, seq)
	return k
}

// recordAlerts logs new events, numbering them and keeping the newest
// maxEventLog, and stores the alert state (when saveState) in the same
// transaction: an outage stored as announced always has its event. When the
// write fails the events keep no number, so a later delivery cannot mark an
// event that reused it.
func (s *Store) recordAlerts(evs []AlertEvent, st map[string]*alertHostState, saveState bool) error {
	var state []byte
	if saveState {
		var err error
		if state, err = alertStateJSON(st); err != nil {
			return err
		}
	}
	err := s.db.Update(func(tx *bolt.Tx) error {
		if len(evs) > 0 {
			b, err := tx.CreateBucketIfNotExists([]byte(eventsBucket))
			if err != nil {
				return err
			}
			for i := range evs {
				seq, err := b.NextSequence()
				if err != nil {
					return err
				}
				evs[i].Seq = seq
				data, err := json.Marshal(evs[i])
				if err != nil {
					return err
				}
				if err := b.Put(eventKey(seq), data); err != nil {
					return err
				}
			}
			if err := trimEvents(b, maxEventLog); err != nil {
				return err
			}
		}
		if state != nil {
			b := tx.Bucket([]byte(configBucket))
			if b == nil {
				return fmt.Errorf("config bucket not found")
			}
			return b.Put([]byte(alertStateKey), state)
		}
		return nil
	})
	if err != nil {
		for i := range evs {
			evs[i].Seq = 0
		}
	}
	return err
}

// appendEvents logs events on their own.
func (s *Store) appendEvents(evs []AlertEvent) error {
	return s.recordAlerts(evs, nil, false)
}

// pendingEvents returns the logged events whose message never went out (a
// shutdown or crash cut the delivery short), oldest first.
func (s *Store) pendingEvents() ([]AlertEvent, error) {
	var out []AlertEvent
	needle := []byte(`"delivery":"` + deliveryPending + `"`)
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(eventsBucket))
		if b == nil {
			return nil
		}
		return b.ForEach(func(_, v []byte) error {
			if !bytes.Contains(v, needle) {
				return nil
			}
			var ev AlertEvent
			if json.Unmarshal(v, &ev) == nil && ev.Delivery == deliveryPending {
				out = append(out, ev)
			}
			return nil
		})
	})
	return out, err
}

func trimEvents(b *bolt.Bucket, keep int) error {
	c := b.Cursor()
	n := 0
	var cut []byte
	for k, _ := c.Last(); k != nil; k, _ = c.Prev() {
		if n++; n > keep {
			cut = append([]byte(nil), k...)
			break
		}
	}
	if cut == nil {
		return nil
	}
	var old [][]byte
	for k, _ := c.First(); k != nil && bytes.Compare(k, cut) <= 0; k, _ = c.Next() {
		old = append(old, append([]byte(nil), k...))
	}
	for _, k := range old {
		if err := b.Delete(k); err != nil {
			return err
		}
	}
	return nil
}

// listEvents returns up to limit events older than before (all when 0),
// newest first, and whether older ones remain.
func (s *Store) listEvents(before uint64, limit int) ([]AlertEvent, bool, error) {
	out := []AlertEvent{}
	more := false
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(eventsBucket))
		if b == nil {
			return nil
		}
		c := b.Cursor()
		var k, v []byte
		if before > 0 {
			if k, _ = c.Seek(eventKey(before)); k == nil {
				k, v = c.Last()
			} else {
				k, v = c.Prev()
			}
		} else {
			k, v = c.Last()
		}
		for ; k != nil; k, v = c.Prev() {
			if len(out) == limit {
				more = true
				break
			}
			var ev AlertEvent
			if json.Unmarshal(v, &ev) == nil {
				out = append(out, ev)
			}
		}
		return nil
	})
	return out, more, err
}

func (s *Store) setEventDelivery(seqs []uint64, delivery string, errs []string) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket([]byte(eventsBucket))
		if b == nil {
			return nil
		}
		for _, seq := range seqs {
			v := b.Get(eventKey(seq))
			if v == nil {
				continue // trimmed meanwhile
			}
			var ev AlertEvent
			if json.Unmarshal(v, &ev) != nil {
				continue
			}
			ev.Delivery, ev.Errors = delivery, errs
			data, err := json.Marshal(ev)
			if err != nil {
				return err
			}
			if err := b.Put(eventKey(seq), data); err != nil {
				return err
			}
		}
		return nil
	})
}

/* ---------------- the engine ---------------- */

type alertNotice struct {
	Kind     string
	Title    string
	Text     string
	At       time.Time
	Events   []AlertEvent
	Channels []AlertChannel
	Zh       bool
	Late     bool // sent after a restart: a shutdown or crash cut its delivery short
}

// markLate says in a message that it comes late.
func (n *alertNotice) markLate() {
	n.Late = true
	note := "(Sent late: the server restarted before it went out.)"
	if n.Zh {
		note = "（服务端重启前未能发出，现补发。）"
	}
	if i := strings.LastIndex(n.Text, "\n\n— "); i >= 0 {
		n.Text = n.Text[:i] + "\n" + note + n.Text[i:]
		return
	}
	n.Text += "\n" + note
}

// alertHostTrack is what the engine remembers about a host between
// snapshots (in memory: a restart starts it over).
type alertHostTrack struct {
	report time.Time // the last report's UpdatedAt as stored, to tell a new one
	at     time.Time // the same moment on the current clock (moved by clock steps)
	uptime int64     // the uptime it carried
	boot   time.Time // the boot time it implies, on the current clock
	reboot time.Time // when a reboot was last announced (engine time)
}

// alertWorker sends one channel's messages in order, one at a time: a
// channel that is slow or down holds up only itself.
type alertWorker struct {
	jobs chan alertJob
}

type alertJob struct {
	d  *alertDelivery
	ch int // index into d.n.Channels
}

// alertDelivery gathers one message's results from its channels; the last
// one in records the outcome on the message's events.
type alertDelivery struct {
	n    alertNotice
	mu   sync.Mutex
	errs []string // by channel; "" accepted
	left int
	full int  // channels whose queue was full
	cut  bool // a send was cut short by a shutdown
}

type alertEngine struct {
	store *Store
	ctx   context.Context

	mu          sync.Mutex
	cfg         AlertConfig
	state       map[string]*alertHostState
	hosts       map[string]*alertHostTrack
	seenAt      map[string]map[string]time.Time // issue key ("^"+key: a warning turned critical) -> first seen, not yet announced
	goneAt      map[string]map[string]time.Time // announced issue key -> first seen missing
	started     time.Time
	lastObs     time.Time    // the snapshot judged last
	settleUntil time.Time    // after a clock step, the verdicts that compare times wait until then
	backlog     []AlertEvent // logged before this start and never sent

	wmu     sync.Mutex
	workers map[string]*alertWorker // by channel id
	closed  bool
	wg      sync.WaitGroup

	done        chan struct{}
	client      *http.Client
	retryDelays []time.Duration
	testMu      sync.Mutex
}

// alerts is the running engine (nil until main starts it, and in tests that
// do not need one).
var alerts *alertEngine

func newAlertHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		// A redirect is reported, never followed: a webhook answering with
		// one is misconfigured, and following it would carry the message
		// (and a signed URL's credentials) somewhere nobody configured.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Transport: &http.Transport{
			// HTTPS_PROXY and friends: Telegram is unreachable without one
			// from some networks.
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 10 * time.Second,
			MaxIdleConns:          8,
			IdleConnTimeout:       90 * time.Second,
			ForceAttemptHTTP2:     true,
		},
	}
}

func newAlertEngine(ctx context.Context, store *Store, now time.Time) *alertEngine {
	cfg, err := store.GetAlertConfig()
	if err != nil {
		log.Printf("⚠️  Alert settings could not be read, using defaults: %v", err)
		cfg = defaultAlertConfig()
	}
	st, err := store.loadAlertState()
	if err != nil {
		log.Printf("⚠️  Alert state could not be read; announced alerts start over: %v", err)
		st = map[string]*alertHostState{}
	}
	backlog, err := store.pendingEvents()
	if err != nil {
		log.Printf("⚠️  Unsent alerts could not be read: %v", err)
	}
	return &alertEngine{
		store:       store,
		ctx:         ctx,
		cfg:         cfg,
		state:       st,
		hosts:       map[string]*alertHostTrack{},
		seenAt:      map[string]map[string]time.Time{},
		goneAt:      map[string]map[string]time.Time{},
		started:     now,
		backlog:     backlog,
		workers:     map[string]*alertWorker{},
		done:        make(chan struct{}),
		client:      newAlertHTTPClient(),
		retryDelays: []time.Duration{5 * time.Second, 30 * time.Second},
	}
}

func (e *alertEngine) setConfig(cfg AlertConfig) {
	e.mu.Lock()
	e.cfg = cfg
	e.mu.Unlock()
}

// run sends what the last process logged and never sent, then waits for the
// context to end and for the channel workers to stop, so that a send that
// finished has its outcome recorded before the store closes.
func (e *alertEngine) run() {
	defer close(e.done)
	e.resume(time.Now())
	<-e.ctx.Done()
	e.wmu.Lock()
	e.closed = true
	e.wmu.Unlock()
	e.wg.Wait()
}

// wait lets deliveries record their outcome before the store is closed.
func (e *alertEngine) wait(timeout time.Duration) {
	select {
	case <-e.done:
	case <-time.After(timeout):
	}
}

// resume deals with the events a shutdown or crash left unsent: sent now,
// marked as late, while they are under alertResendWithin old; older ones are
// marked "stopped" (a page about an outage long over helps no one).
func (e *alertEngine) resume(now time.Time) {
	e.mu.Lock()
	backlog, cfg := e.backlog, e.cfg
	e.backlog = nil
	e.mu.Unlock()
	if len(backlog) == 0 {
		return
	}
	channels := cfg.enabledChannels()
	mark := map[string][]uint64{}
	var send []AlertEvent
	for _, ev := range backlog {
		switch {
		case now.Sub(ev.Time) > alertResendWithin:
			mark[deliveryStopped] = append(mark[deliveryStopped], ev.Seq)
		case !cfg.notifies(ev.Kind):
			mark[deliveryOff] = append(mark[deliveryOff], ev.Seq)
		case len(channels) == 0:
			mark[deliveryNone] = append(mark[deliveryNone], ev.Seq)
		default:
			send = append(send, ev)
		}
	}
	for delivery, seqs := range mark {
		if err := e.store.setEventDelivery(seqs, delivery, nil); err != nil {
			logThrottled("alert-log", "⚠️  Event delivery not logged: %v", err)
		}
	}
	log.Printf("🔔 %d alert(s) left unsent by the last run: %d sent now, %d older than %s not sent", len(backlog), len(send), len(mark[deliveryStopped]), alertResendWithin)
	// Events of one kind judged in the same pass went out as one message,
	// and go out as one again.
	site := siteName(e.store)
	for len(send) > 0 {
		first := send[0]
		var group, rest []AlertEvent
		for _, ev := range send {
			if ev.Kind == first.Kind && ev.Time.Equal(first.Time) {
				group = append(group, ev)
			} else {
				rest = append(rest, ev)
			}
		}
		send = rest
		n := renderNotice(first.Kind, group, cfg.Language == "zh", cfg.location(), site, first.Time)
		n.markLate()
		n.Channels = channels
		e.dispatch(n)
	}
}

// observe judges one snapshot: records the events it finds and hands their
// messages to the channels. Calls are serialised. A snapshot older than the
// last one judged (two broadcasts racing) is skipped; an extra call (an
// admin edit broadcasts at once) changes nothing, since every rule is about
// elapsed time.
func (e *alertEngine) observe(metrics []SystemMetric, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.lastObs.IsZero() && now.Before(e.lastObs) {
		return
	}
	evs, changed := e.step(metrics, now)
	if len(evs) == 0 && !changed {
		return
	}
	muted := map[string]bool{}
	for i := range metrics {
		if metrics[i].MuteAlerts {
			muted[metrics[i].ID] = true
		}
	}
	channels := e.cfg.enabledChannels()
	for i := range evs {
		switch {
		case muted[evs[i].ServerID]:
			evs[i].Delivery = deliveryMuted
		case !e.cfg.notifies(evs[i].Kind):
			evs[i].Delivery = deliveryOff
		case len(channels) == 0:
			evs[i].Delivery = deliveryNone
		default:
			evs[i].Delivery = deliveryPending
		}
		log.Printf("🔔 %s: %s (%s)", evs[i].Kind, evs[i].Server, evs[i].Delivery)
	}
	// The events and the state that says they were announced are written
	// together: a crash leaves both or neither, and an event whose message
	// had not gone out yet is still pending for the next start.
	if err := e.store.recordAlerts(evs, e.state, changed); err != nil {
		logThrottled("alert-log", "⚠️  Alert state and events not saved: %v", err)
	}
	site := siteName(e.store)
	for _, kind := range alertKinds {
		var group []AlertEvent
		for _, ev := range evs {
			if ev.Kind == kind && ev.Delivery == deliveryPending {
				group = append(group, ev)
			}
		}
		if len(group) == 0 {
			continue
		}
		n := renderNotice(kind, group, e.cfg.Language == "zh", e.cfg.location(), site, now)
		n.Channels = channels
		e.dispatch(n)
	}
}

func eventSeqs(evs []AlertEvent) []uint64 {
	out := make([]uint64, 0, len(evs))
	for _, ev := range evs {
		if ev.Seq > 0 {
			out = append(out, ev.Seq)
		}
	}
	return out
}

func siteName(store *Store) string {
	if cfg, err := store.GetNavbarConfig(); err == nil && strings.TrimSpace(cfg.Text) != "" {
		return strings.TrimSpace(cfg.Text)
	}
	return "Pulse-DS"
}

// hasReported says an agent has reported the host at least once: a host the
// admin added and no agent reached yet has nothing to watch.
func hasReported(m *SystemMetric) bool {
	return !m.UpdatedAt.IsZero() && (m.UptimeSecs > 0 || m.OS != "" || m.AgentVersion != "" || m.CPUModel != "")
}

// clockStep is how far the wall clock was stepped since the last snapshot
// (NTP correcting a wrong clock after a boot, a VM resumed): the wall time
// moved by more than the monotonic time did. 0 when it was not, or when the
// times carry no monotonic reading.
func (e *alertEngine) clockStep(now time.Time) time.Duration {
	if e.lastObs.IsZero() {
		return 0
	}
	d := now.Round(0).Sub(e.lastObs.Round(0)) - now.Sub(e.lastObs)
	if d > alertClockJump || d < -alertClockJump {
		return d
	}
	return 0
}

// shiftClock moves what is remembered onto the stepped clock, and holds the
// verdicts that compare times for alertClockSettle, while reports from
// before and after the step still mix. Without it every host's boot time
// would move by the step: one reboot alert per server.
func (e *alertEngine) shiftClock(d time.Duration, now time.Time) (changed bool) {
	for _, h := range e.hosts {
		if !h.at.IsZero() {
			h.at = h.at.Add(d)
		}
		if !h.boot.IsZero() {
			h.boot = h.boot.Add(d)
		}
	}
	for _, st := range e.state {
		if !st.OfflineSince.IsZero() {
			st.OfflineSince = st.OfflineSince.Add(d)
			changed = true
		}
	}
	e.settleUntil = now.Add(alertClockSettle)
	log.Printf("⏱️  The clock was stepped by %s: reboot, outage and hardware verdicts wait %s", d.Round(time.Second), alertClockSettle)
	return changed
}

// step is the state machine: one snapshot in, the events it implies out, and
// whether the stored part of the state changed.
func (e *alertEngine) step(metrics []SystemMetric, now time.Time) (evs []AlertEvent, changed bool) {
	if d := e.clockStep(now); d != 0 {
		changed = e.shiftClock(d, now)
	}
	e.lastObs = now
	grace := time.Duration(e.cfg.OfflineAfterSecs) * time.Second
	quiet := now.Before(e.started.Add(alertStartupQuiet))
	settling := now.Before(e.settleUntil)
	present := make(map[string]bool, len(metrics))
	for i := range metrics {
		m := &metrics[i]
		present[m.ID] = true
		if !hasReported(m) {
			continue
		}
		st := e.state[m.ID]
		if st == nil {
			st = &alertHostState{}
			e.state[m.ID] = st
		}
		h := e.hosts[m.ID]
		if h == nil {
			h = &alertHostTrack{}
			e.hosts[m.ID] = h
		}
		// A new report: where does it put the boot?
		known := !h.boot.IsZero() // a boot time from an earlier report
		rebooted := false
		if !m.UpdatedAt.Equal(h.report) {
			var boot time.Time
			if m.UptimeSecs > 0 {
				boot = m.UpdatedAt.Add(-time.Duration(m.UptimeSecs) * time.Second)
			}
			switch {
			case !known || boot.IsZero():
			case settling:
				// Reports from before and after the step mix: only the
				// host's own uptime going back says it booted.
				rebooted = h.uptime-m.UptimeSecs > int64(rebootSlack/time.Second)
			default:
				// The estimate moves only by network delay between reports.
				// It also moves when the uptime stalls (a VM paused, a
				// suspend), so the new boot must also fall after the last
				// report: an uptime no longer than the time since then.
				gap := int64(m.UpdatedAt.Sub(h.report) / time.Second)
				rebooted = boot.Sub(h.boot) > rebootSlack && m.UptimeSecs < gap+int64(rebootSlack/time.Second)
			}
			h.report, h.at, h.uptime = m.UpdatedAt, m.UpdatedAt, m.UptimeSecs
			if !boot.IsZero() {
				h.boot = boot
			}
		}

		if m.Alert {
			if st.OfflineSince.IsZero() && !quiet && !settling && now.Sub(h.at) >= grace {
				since := h.at
				st.OfflineSince = since
				changed = true
				evs = append(evs, AlertEvent{Time: now, Kind: "offline", ServerID: m.ID, Server: m.Name, Since: &since})
			}
			// An offline host's hardware is its last report: nothing new to judge.
			continue
		}
		if !st.OfflineSince.IsZero() {
			since := st.OfflineSince
			down := max(h.at.Sub(since), 0)
			// Without an earlier boot time to compare with (the host's first
			// report since this server started), a boot after the outage
			// began says it.
			booted := rebooted || (!known && !h.boot.IsZero() && h.boot.After(since))
			evs = append(evs, AlertEvent{
				Time: now, Kind: "recovered", ServerID: m.ID, Server: m.Name, Since: &since,
				Downtime: int64(down / time.Second), Uptime: m.UptimeSecs, Rebooted: booted,
			})
			if booted {
				h.reboot = now
			}
			st.OfflineSince = time.Time{}
			changed = true
		} else if rebooted {
			// A host in a boot loop pages once per alertRebootEvery, not on
			// every boot.
			if h.reboot.IsZero() || now.Sub(h.reboot) >= alertRebootEvery {
				evs = append(evs, AlertEvent{Time: now, Kind: "reboot", ServerID: m.ID, Server: m.Name, Uptime: m.UptimeSecs})
				h.reboot = now
			} else {
				log.Printf("🔔 reboot: %s (not announced: it rebooted less than %s ago)", m.Name, alertRebootEvery)
			}
		}
		if settling {
			continue
		}
		raised, cleared, hwChanged := e.stepHardware(m, st, now)
		changed = changed || hwChanged
		if len(raised) > 0 {
			evs = append(evs, AlertEvent{Time: now, Kind: "hardware", ServerID: m.ID, Server: m.Name, Issues: raised})
		}
		if len(cleared) > 0 {
			evs = append(evs, AlertEvent{Time: now, Kind: "hardware_ok", ServerID: m.ID, Server: m.Name, Issues: cleared})
		}
	}
	for id := range e.state {
		if !present[id] {
			delete(e.state, id)
			changed = true
		}
	}
	for _, mm := range []map[string]map[string]time.Time{e.seenAt, e.goneAt} {
		for id := range mm {
			if !present[id] {
				delete(mm, id)
			}
		}
	}
	for id := range e.hosts {
		if !present[id] {
			delete(e.hosts, id)
		}
	}
	return evs, changed
}

// stepHardware compares a host's current issues with what has been
// announced: issues that have lasted hwRaiseAfter (or a warning that has
// been critical that long) are raised, announced issues gone for
// hwClearAfter are cleared. The verdict is computed as of the host's last
// report, so it is the one the dashboard shows.
func (e *alertEngine) stepHardware(m *SystemMetric, st *alertHostState, now time.Time) (raised, cleared []AlertIssue, changed bool) {
	cur := map[string]AlertIssue{}
	if m.Hardware != nil {
		h := evaluateHealth(m.Hardware, m.UpdatedAt)
		for i, k := range h.Keys {
			if _, dup := cur[k]; dup || i >= len(h.Issues) || i >= len(h.IssuesEN) {
				continue
			}
			cur[k] = AlertIssue{Key: k, Zh: h.Issues[i], En: h.IssuesEN[i], Critical: i < h.Critical}
		}
	}
	seen := e.seenAt[m.ID]
	if seen == nil {
		seen = map[string]time.Time{}
		e.seenAt[m.ID] = seen
	}
	gone := e.goneAt[m.ID]
	if gone == nil {
		gone = map[string]time.Time{}
		e.goneAt[m.ID] = gone
	}
	if st.Issues == nil {
		st.Issues = map[string]AlertIssue{}
	}
	for k, iss := range cur {
		if rec, ok := st.Issues[k]; ok {
			delete(gone, k)
			if !iss.Critical || rec.Critical {
				delete(seen, "^"+k)
				continue
			}
			k = "^" + k // announced as a warning, critical now
		}
		t, ok := seen[k]
		if !ok {
			seen[k] = now
			continue
		}
		if now.Sub(t) < hwRaiseAfter {
			continue
		}
		delete(seen, k)
		st.Issues[iss.Key] = iss
		raised = append(raised, iss)
		changed = true
	}
	for k := range seen {
		iss, ok := cur[strings.TrimPrefix(k, "^")]
		if !ok || (strings.HasPrefix(k, "^") && !iss.Critical) {
			delete(seen, k)
		}
	}
	for k, rec := range st.Issues {
		if _, ok := cur[k]; ok {
			continue
		}
		t, ok := gone[k]
		if !ok {
			gone[k] = now
			continue
		}
		if now.Sub(t) < hwClearAfter {
			continue
		}
		delete(gone, k)
		delete(st.Issues, k)
		cleared = append(cleared, rec)
		changed = true
	}
	sortIssues(raised)
	sortIssues(cleared)
	return raised, cleared, changed
}

func sortIssues(v []AlertIssue) {
	sort.SliceStable(v, func(a, b int) bool {
		if v[a].Critical != v[b].Critical {
			return v[a].Critical
		}
		return v[a].Zh < v[b].Zh
	})
}

/* ---------------- messages ---------------- */

var alertKindTitle = map[string][2]string{
	"offline":     {"离线", "DOWN"},
	"recovered":   {"恢复", "UP"},
	"reboot":      {"重启", "REBOOT"},
	"hardware":    {"硬件告警", "HARDWARE"},
	"hardware_ok": {"硬件恢复", "HARDWARE OK"},
	"test":        {"测试", "TEST"},
}

func alertTitle(kind, subject string, zh bool) string {
	t := alertKindTitle[kind]
	if zh {
		return "【" + t[0] + "】" + subject
	}
	return "[" + t[1] + "] " + subject
}

// alertDuration writes a duration the way a person would say it: the two
// largest units ("2 小时 5 分钟", "3 d 4 h"), seconds only under a minute.
func alertDuration(secs int64, zh bool) string {
	if secs < 0 {
		secs = 0
	}
	d, h, m, s := secs/86400, secs%86400/3600, secs%3600/60, secs%60
	type unit struct {
		n      int64
		zh, en string
	}
	var parts []unit
	switch {
	case d > 0:
		parts = []unit{{d, "天", "d"}, {h, "小时", "h"}}
	case h > 0:
		parts = []unit{{h, "小时", "h"}, {m, "分钟", "min"}}
	case m > 0:
		parts = []unit{{m, "分钟", "min"}}
	default:
		parts = []unit{{s, "秒", "s"}}
	}
	var out []string
	for i, p := range parts {
		if i > 0 && p.n == 0 {
			continue
		}
		if zh {
			out = append(out, fmt.Sprintf("%d %s", p.n, p.zh))
		} else {
			out = append(out, fmt.Sprintf("%d %s", p.n, p.en))
		}
	}
	return strings.Join(out, " ")
}

func capitalize(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	if n == 0 {
		return s
	}
	return string(unicode.ToUpper(r)) + s[n:]
}

// eventLine says what happened to one host, for the non-hardware kinds.
func eventLine(ev AlertEvent, zh bool, loc *time.Location, at time.Time) string {
	switch ev.Kind {
	case "offline":
		var since time.Time
		if ev.Since != nil {
			since = *ev.Since
		}
		down := int64(at.Sub(since) / time.Second)
		when := since.In(loc).Format("01-02 15:04:05")
		if zh {
			return fmt.Sprintf("已离线 %s（最后上报 %s）", alertDuration(down, true), when)
		}
		return fmt.Sprintf("down for %s (last report %s)", alertDuration(down, false), when)
	case "recovered":
		if zh {
			s := fmt.Sprintf("离线 %s后恢复", alertDuration(ev.Downtime, true))
			if ev.Rebooted {
				s += fmt.Sprintf("，期间已重启（运行 %s）", alertDuration(ev.Uptime, true))
			}
			return s
		}
		s := fmt.Sprintf("back after %s down", alertDuration(ev.Downtime, false))
		if ev.Rebooted {
			s += fmt.Sprintf(", rebooted (up %s)", alertDuration(ev.Uptime, false))
		}
		return s
	case "reboot":
		if zh {
			return fmt.Sprintf("已重启，运行 %s", alertDuration(ev.Uptime, true))
		}
		return fmt.Sprintf("rebooted, up %s", alertDuration(ev.Uptime, false))
	}
	return ""
}

func issueLines(ev AlertEvent, zh bool) []string {
	var out []string
	for i, iss := range ev.Issues {
		if i == alertMaxIssues {
			if zh {
				out = append(out, fmt.Sprintf("……另有 %d 项", len(ev.Issues)-i))
			} else {
				out = append(out, fmt.Sprintf("…and %d more", len(ev.Issues)-i))
			}
			break
		}
		text := iss.En
		if zh {
			text = iss.Zh
		}
		switch {
		case ev.Kind == "hardware_ok" && zh:
			out = append(out, "已解除："+text)
		case ev.Kind == "hardware_ok":
			out = append(out, "Cleared: "+text)
		case iss.Critical && zh:
			out = append(out, "严重："+text)
		case iss.Critical:
			out = append(out, "Critical: "+text)
		case zh:
			out = append(out, "注意："+text)
		default:
			out = append(out, "Warning: "+text)
		}
	}
	return out
}

func alertFooter(site string, at time.Time, loc *time.Location) string {
	t := at.In(loc)
	return "— " + site + " · " + t.Format("2006-01-02 15:04:05") + " (UTC" + t.Format("-07:00") + ")"
}

// renderNotice writes one message for events of one kind.
func renderNotice(kind string, evs []AlertEvent, zh bool, loc *time.Location, site string, at time.Time) alertNotice {
	subject := ""
	if len(evs) == 1 {
		subject = evs[0].Server
	} else if zh {
		subject = fmt.Sprintf("%d 台服务器", len(evs))
	} else {
		subject = fmt.Sprintf("%d servers", len(evs))
	}
	title := alertTitle(kind, subject, zh)
	var body []string
	hardware := kind == "hardware" || kind == "hardware_ok"
	for i, ev := range evs {
		if i == alertMaxHosts {
			if zh {
				body = append(body, fmt.Sprintf("……另有 %d 台", len(evs)-i))
			} else {
				body = append(body, fmt.Sprintf("…and %d more", len(evs)-i))
			}
			break
		}
		switch {
		case hardware && len(evs) == 1:
			body = append(body, issueLines(ev, zh)...)
		case hardware:
			body = append(body, ev.Server)
			for _, l := range issueLines(ev, zh) {
				body = append(body, "  "+l)
			}
		case len(evs) == 1:
			body = append(body, capitalize(eventLine(ev, zh, loc, at)))
		case zh:
			body = append(body, ev.Server+"："+eventLine(ev, zh, loc, at))
		default:
			body = append(body, ev.Server+": "+eventLine(ev, zh, loc, at))
		}
	}
	text := title + "\n" + strings.Join(body, "\n") + "\n\n" + alertFooter(site, at, loc)
	return alertNotice{Kind: kind, Title: title, Text: text, At: at, Events: evs, Zh: zh}
}

func channelTypeLabel(typ string, zh bool) string {
	switch typ {
	case "webhook":
		return "Webhook"
	case "telegram":
		return "Telegram"
	case "wecom":
		if zh {
			return "企业微信"
		}
		return "WeCom"
	case "dingtalk":
		if zh {
			return "钉钉"
		}
		return "DingTalk"
	case "feishu":
		if zh {
			return "飞书"
		}
		return "Feishu"
	case "slack":
		return "Slack"
	case "discord":
		return "Discord"
	}
	return typ
}

func channelLabel(ch AlertChannel, zh bool) string {
	if ch.Name != "" {
		return ch.Name
	}
	return channelTypeLabel(ch.Type, zh)
}

func testNotice(ch AlertChannel, zh bool, loc *time.Location, site string, at time.Time) alertNotice {
	var title, line string
	if zh {
		title = alertTitle("test", site+" 告警通知", true)
		line = "这是一条测试消息：通道「" + channelLabel(ch, true) + "」可以收到告警。"
	} else {
		title = alertTitle("test", site+" alerts", false)
		line = "This is a test message: channel “" + channelLabel(ch, false) + "” receives alerts."
	}
	return alertNotice{Kind: "test", Title: title, Text: title + "\n" + line + "\n\n" + alertFooter(site, at, loc), At: at, Events: []AlertEvent{}, Zh: zh}
}

// utf16Len is a text's length as Telegram, Slack and Discord count it: in
// UTF-16 units, so an emoji outside the basic plane counts two.
func utf16Len(s string) int {
	n := 0
	for _, r := range s {
		if r >= 0x10000 {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// fitText shortens a message to a channel's limit (bytes and/or UTF-16
// units; 0 = none), at a line break where it can, marking the cut.
func fitText(s string, maxBytes, maxUnits int) string {
	fits := func(x string) bool {
		return (maxBytes == 0 || len(x) <= maxBytes) && (maxUnits == 0 || utf16Len(x) <= maxUnits)
	}
	if fits(s) {
		return s
	}
	const mark = "\n…"
	cut := s
	for !fits(cut + mark) {
		// Drop the last line; a single line too long is cut by characters.
		if i := strings.LastIndexByte(cut, '\n'); i > 0 {
			cut = cut[:i]
			continue
		}
		r := []rune(cut)
		cut = string(r[:len(r)*3/4])
	}
	return cut + mark
}

/* ---------------- delivery ---------------- */

var errQueueFull = errors.New("not sent: too many messages waiting for this channel")

// dispatch hands a message to each of its channels' workers.
func (e *alertEngine) dispatch(n alertNotice) {
	d := &alertDelivery{n: n, errs: make([]string, len(n.Channels)), left: len(n.Channels)}
	for i := range n.Channels {
		e.enqueue(alertJob{d: d, ch: i})
	}
}

// enqueue queues a job with its channel's worker, starting one when the
// channel has none (a worker ends after alertWorkerIdle without work).
func (e *alertEngine) enqueue(j alertJob) {
	ch := j.d.n.Channels[j.ch]
	e.wmu.Lock()
	if e.closed || e.ctx.Err() != nil {
		e.wmu.Unlock()
		e.result(j, context.Canceled, true)
		return
	}
	w := e.workers[ch.ID]
	if w == nil {
		w = &alertWorker{jobs: make(chan alertJob, alertChannelQueue)}
		e.workers[ch.ID] = w
		e.wg.Add(1)
		go e.work(ch.ID, w)
	}
	select {
	case w.jobs <- j:
		e.wmu.Unlock()
	default:
		e.wmu.Unlock()
		log.Printf("⚠️  Channel %s has %d messages waiting: a %s alert not sent", channelLabel(ch, false), alertChannelQueue, j.d.n.Kind)
		e.result(j, errQueueFull, false)
	}
}

func (e *alertEngine) work(id string, w *alertWorker) {
	defer e.wg.Done()
	idle := time.NewTimer(alertWorkerIdle)
	defer idle.Stop()
	for {
		select {
		case <-e.ctx.Done():
			return // jobs still queued stay pending: the next start sends them
		case j := <-w.jobs:
			err := e.sendWithRetry(j.d.n.Channels[j.ch], j.d.n)
			e.result(j, err, err != nil && e.ctx.Err() != nil)
			idle.Reset(alertWorkerIdle)
		case <-idle.C:
			e.wmu.Lock()
			if len(w.jobs) == 0 {
				delete(e.workers, id)
				e.wmu.Unlock()
				return
			}
			e.wmu.Unlock()
			idle.Reset(alertWorkerIdle)
		}
	}
}

// result takes one channel's outcome; the last one in records the message's.
func (e *alertEngine) result(j alertJob, err error, cut bool) {
	d := j.d
	d.mu.Lock()
	if err != nil {
		d.errs[j.ch] = channelLabel(d.n.Channels[j.ch], d.n.Zh) + ": " + err.Error()
		if errors.Is(err, errQueueFull) {
			d.full++
		}
	}
	d.cut = d.cut || cut
	d.left--
	last := d.left == 0
	d.mu.Unlock()
	if last {
		e.finish(d)
	}
}

func (e *alertEngine) finish(d *alertDelivery) {
	if d.cut {
		return // a shutdown cut a send short: still pending, the next start sends it again
	}
	var failed []string
	for _, s := range d.errs {
		if s != "" {
			failed = append(failed, s)
		}
	}
	delivery := deliverySent
	switch {
	case d.full == len(d.errs):
		delivery = deliveryDropped
	case len(failed) == len(d.errs):
		delivery = deliveryFailed
	case len(failed) > 0:
		delivery = deliveryPartial
	}
	if len(failed) > 0 {
		log.Printf("⚠️  %s alert not delivered everywhere: %s", d.n.Kind, strings.Join(failed, "; "))
	}
	if err := e.store.setEventDelivery(eventSeqs(d.n.Events), delivery, failed); err != nil {
		logThrottled("alert-log", "⚠️  Event delivery not logged: %v", err)
	}
}

func (e *alertEngine) sendWithRetry(ch AlertChannel, n alertNotice) error {
	for attempt := 0; ; attempt++ {
		retry, err := e.sendOnce(e.ctx, ch, n)
		if err == nil {
			return nil
		}
		if !retry || attempt >= len(e.retryDelays) || e.ctx.Err() != nil {
			return err
		}
		select {
		case <-e.ctx.Done():
			return err
		case <-time.After(e.retryDelays[attempt]):
		}
	}
}

// retryLater is a provider saying, in the body of a 200, to try again
// later: WeCom's, DingTalk's and Feishu's rate limits.
type retryLater struct{ error }

// sendOnce makes one attempt; retry says whether another may succeed
// (network trouble, 429, 5xx, a rate limit) as opposed to a settings or
// certificate problem.
func (e *alertEngine) sendOnce(ctx context.Context, ch AlertChannel, n alertNotice) (retry bool, err error) {
	// Errors reach the event log and the admin page: a provider quoting the
	// token, key or address it was sent must not put it there.
	defer func() {
		if err != nil {
			err = redactChannel(ch, err)
		}
	}()
	req, check, err := channelRequest(ctx, ch, n, time.Now())
	if err != nil {
		return false, err
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return !certError(err), netError(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return false, fmt.Errorf("HTTP %d (redirects are not followed)", resp.StatusCode)
	}
	if cerr := check(resp.StatusCode, body); cerr != nil {
		var later *retryLater
		return resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || errors.As(cerr, &later), cerr
	}
	return false, nil
}

// certError: the server's certificate was refused. Trying again in 30 s
// will not change that.
func certError(err error) bool {
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var hn x509.HostnameError
	var ci x509.CertificateInvalidError
	return errors.As(err, &cv) || errors.As(err, &ua) || errors.As(err, &hn) || errors.As(err, &ci)
}

// netError keeps the cause of a failed request and drops the request URL,
// which can carry a credential (a bot token in the path, a webhook key in
// the query).
func netError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return errors.New("timed out")
	}
	if errors.Is(err, context.Canceled) {
		return errors.New("canceled")
	}
	return errors.New(clipRunes(err.Error(), 160))
}

// channelSecrets are the parts of a channel's settings that are
// credentials: its token and secret, its address, and the keys in the
// address's path (Slack, Discord, Feishu) or query (WeCom, DingTalk).
// Longest first, so an address goes before the key inside it.
func channelSecrets(ch AlertChannel) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		if len(s) < 6 {
			return
		}
		for _, v := range []string{s, url.QueryEscape(s), url.PathEscape(s)} {
			if !seen[v] {
				seen[v] = true
				out = append(out, v)
			}
		}
	}
	add(ch.Token)
	if _, key, ok := strings.Cut(ch.Token, ":"); ok {
		add(key)
	}
	add(ch.Secret)
	add(ch.URL)
	if u, err := url.Parse(ch.URL); err == nil {
		for _, seg := range strings.Split(u.Path, "/") {
			if len(seg) >= 8 && strings.ContainsAny(seg, "0123456789") {
				add(seg)
			}
		}
		for _, vs := range u.Query() {
			for _, v := range vs {
				if len(v) >= 8 {
					add(v)
				}
			}
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return len(out[a]) > len(out[b]) })
	return out
}

// redactChannel takes a channel's credentials out of an error and clips it
// to a line's length.
func redactChannel(ch AlertChannel, err error) error {
	msg := err.Error()
	s := msg
	for _, x := range channelSecrets(ch) {
		s = strings.ReplaceAll(s, x, "***")
	}
	if s = clipRunes(s, 240); s == msg {
		return err
	}
	return errors.New(s)
}

// webhookEvent is an event as a generic webhook receives it: with the log's
// sequence number, so a receiver can drop a message it already has (one a
// shutdown cut short is sent again at the next start), without the
// delivery bookkeeping.
type webhookEvent struct {
	Seq      uint64       `json:"seq,omitempty"`
	Time     time.Time    `json:"time"`
	Kind     string       `json:"kind"`
	ServerID string       `json:"server_id"`
	Server   string       `json:"server"`
	Since    *time.Time   `json:"since,omitempty"`
	Downtime int64        `json:"downtime,omitempty"`
	Uptime   int64        `json:"uptime,omitempty"`
	Rebooted bool         `json:"rebooted,omitempty"`
	Issues   []AlertIssue `json:"issues,omitempty"`
}

func channelRequest(ctx context.Context, ch AlertChannel, n alertNotice, now time.Time) (*http.Request, func(int, []byte) error, error) {
	endpoint := ch.URL
	check := check2xx
	var payload any
	switch ch.Type {
	case "webhook":
		evs := make([]webhookEvent, len(n.Events))
		for i, ev := range n.Events {
			evs[i] = webhookEvent{
				Seq: ev.Seq, Time: ev.Time, Kind: ev.Kind, ServerID: ev.ServerID, Server: ev.Server, Since: ev.Since,
				Downtime: ev.Downtime, Uptime: ev.Uptime, Rebooted: ev.Rebooted, Issues: ev.Issues,
			}
		}
		p := map[string]any{
			"source": "pulse-ds", "kind": n.Kind, "title": n.Title, "text": n.Text,
			"time": n.At.UTC().Format(time.RFC3339), "events": evs,
		}
		if n.Late {
			p["late"] = true
		}
		payload = p
	case "telegram":
		base := "https://api.telegram.org"
		if ch.URL != "" {
			base = strings.TrimRight(ch.URL, "/")
		}
		endpoint = base + "/bot" + ch.Token + "/sendMessage"
		payload = map[string]any{"chat_id": ch.ChatID, "text": fitText(n.Text, 0, 4096), "disable_web_page_preview": true}
		check = checkTelegram
	case "wecom":
		payload = map[string]any{"msgtype": "text", "text": map[string]string{"content": fitText(n.Text, 2048, 0)}}
		check = checkErrcode
	case "dingtalk":
		if ch.Secret != "" {
			signed, err := dingtalkSignedURL(ch.URL, ch.Secret, now)
			if err != nil {
				return nil, nil, err
			}
			endpoint = signed
		}
		payload = map[string]any{"msgtype": "text", "text": map[string]string{"content": fitText(n.Text, 18000, 0)}}
		check = checkErrcode
	case "feishu":
		p := map[string]any{"msg_type": "text", "content": map[string]string{"text": fitText(feishuEscape(n.Text), 18000, 0)}}
		if ch.Secret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			p["timestamp"] = ts
			p["sign"] = feishuSign(ts, ch.Secret)
		}
		payload = p
		check = checkFeishu
	case "slack":
		payload = map[string]any{"text": fitText(slackEscape(n.Text), 0, 38000), "unfurl_links": false, "unfurl_media": false}
	case "discord":
		payload = map[string]any{
			"content": fitText(discordEscape(n.Text), 0, 2000),
			// Nobody is pinged, whatever the text says, and no link in it
			// unfolds into a preview.
			"allowed_mentions": map[string]any{"parse": []string{}},
			"flags":            4, // SUPPRESS_EMBEDS
		}
	default:
		return nil, nil, errors.New("unknown channel type")
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, nil, errors.New("invalid url") // (the URL itself may hold a credential)
	}
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("User-Agent", "Pulse-DS")
	if ch.Type == "webhook" && ch.Secret != "" {
		ts := strconv.FormatInt(now.Unix(), 10)
		req.Header.Set("X-Pulse-DS-Timestamp", ts)
		req.Header.Set("X-Pulse-DS-Signature", "sha256="+webhookSignature(ch.Secret, ts, body))
	}
	return req, check, nil
}

// Messages carry text from agents (disk models, mount points) and from the
// admin (server names); in a chat that interprets markup it stays text, so
// it can neither ping anyone nor turn into a link.

// slackEscape: the three characters Slack wants escaped; "<!channel>" and
// "<https://…|text>" become plain text.
func slackEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// feishuEscape: Feishu's text messages read <at user_id="all"> as a
// mention of everyone; the full-width brackets look the same and mean
// nothing.
func feishuEscape(s string) string {
	return strings.NewReplacer("<", "＜", ">", "＞").Replace(s)
}

// discordEscape: Discord's markdown characters are escaped, and those that
// only count at the start of a line (headings, lists) there.
func discordEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s) + len(s)/8)
	start := true
	for _, r := range s {
		switch {
		case r == '\n':
			start = true
		case strings.ContainsRune("\\*_~`|<>[]", r), start && strings.ContainsRune("#-+", r):
			b.WriteByte('\\')
			start = false
		case r != ' ':
			start = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// webhookSignature: HMAC-SHA256 over "<timestamp>.<body>", hex. A receiver
// recomputes it and rejects stale timestamps to stop replays.
func webhookSignature(secret, ts string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts))
	mac.Write([]byte("."))
	mac.Write(body)
	return hex.EncodeToString(mac.Sum(nil))
}

// dingtalkSignedURL adds DingTalk's signature: HMAC-SHA256 keyed with the
// secret over "<ms timestamp>\n<secret>", base64, as query parameters.
func dingtalkSignedURL(raw, secret string, now time.Time) (string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("invalid url")
	}
	ts := strconv.FormatInt(now.UnixMilli(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(ts + "\n" + secret))
	q := u.Query()
	q.Set("timestamp", ts)
	q.Set("sign", base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// feishuSign is Feishu's signature: HMAC-SHA256 keyed with
// "<s timestamp>\n<secret>" over nothing, base64.
func feishuSign(ts, secret string) string {
	mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func jsonObject(body []byte) map[string]any {
	var m map[string]any
	if json.Unmarshal(body, &m) != nil {
		return nil
	}
	return m
}

// providerMessage is the short explanation a provider put in its answer,
// if any: a JSON field, or a short plain-text body (Slack's "invalid_token").
func providerMessage(body []byte) string {
	if m := jsonObject(body); m != nil {
		for _, k := range []string{"description", "errmsg", "msg", "message", "StatusMessage", "error"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				// Clipped short only after the credentials are taken out
				// (redactChannel), so no part of one is left behind.
				return clipRunes(printable(s), 2000)
			}
		}
		return ""
	}
	s := strings.TrimSpace(string(body))
	if s != "" && len(s) <= 80 && utf8.ValidString(s) && !strings.ContainsAny(s, "<>") {
		return printable(s)
	}
	return ""
}

func printable(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.TrimSpace(s))
}

func statusError(status int, body []byte) error {
	if msg := providerMessage(body); msg != "" {
		return fmt.Errorf("HTTP %d: %s", status, msg)
	}
	return fmt.Errorf("HTTP %d", status)
}

func check2xx(status int, body []byte) error {
	if status < 200 || status > 299 {
		return statusError(status, body)
	}
	return nil
}

func checkTelegram(status int, body []byte) error {
	if err := check2xx(status, body); err != nil {
		return err
	}
	if ok, _ := jsonObject(body)["ok"].(bool); !ok {
		return errors.New("unexpected response")
	}
	return nil
}

// rateLimitCodes are the error codes that mean "too many messages, try
// again later": WeCom 45009, DingTalk 130101, Feishu 9499 and 11232.
var rateLimitCodes = map[int64]bool{45009: true, 130101: true, 9499: true, 11232: true}

func codeError(code int64, body []byte) error {
	err := fmt.Errorf("error %d", code)
	if msg := providerMessage(body); msg != "" {
		err = fmt.Errorf("error %d: %s", code, msg)
	}
	if rateLimitCodes[code] {
		return &retryLater{err}
	}
	return err
}

// checkErrcode: WeCom and DingTalk answer 200 with errcode 0 on success.
func checkErrcode(status int, body []byte) error {
	if err := check2xx(status, body); err != nil {
		return err
	}
	code, ok := jsonObject(body)["errcode"].(float64)
	if !ok {
		return errors.New("unexpected response")
	}
	if code != 0 {
		return codeError(int64(code), body)
	}
	return nil
}

// checkFeishu: code 0 (StatusCode 0 from the older API) on success.
func checkFeishu(status int, body []byte) error {
	if err := check2xx(status, body); err != nil {
		return err
	}
	m := jsonObject(body)
	for _, k := range []string{"code", "StatusCode"} {
		if code, ok := m[k].(float64); ok {
			if code == 0 {
				return nil
			}
			return codeError(int64(code), body)
		}
	}
	return errors.New("unexpected response")
}

// test sends a test message through one channel, now and once.
func (e *alertEngine) test(ch AlertChannel, zh bool, tz string) (bool, error) {
	if !e.testMu.TryLock() {
		return false, nil
	}
	defer e.testMu.Unlock()
	loc := time.Local
	if tz != "" {
		if l, err := time.LoadLocation(tz); err == nil {
			loc = l
		}
	}
	n := testNotice(ch, zh, loc, siteName(e.store), time.Now())
	ctx, cancel := context.WithTimeout(e.ctx, 15*time.Second)
	defer cancel()
	_, err := e.sendOnce(ctx, ch, n)
	return true, err
}

/* ---------------- HTTP ---------------- */

func writeConfigError(w http.ResponseWriter, err error) {
	var ce *alertConfigError
	if errors.As(err, &ce) {
		writeJSON(w, http.StatusBadRequest, ce)
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
}

// GET/POST /api/admin/alerts: the notification settings.
func handleAdminAlerts(store *Store, w http.ResponseWriter, r *http.Request) {
	if !isAuthenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	switch r.Method {
	case http.MethodGet:
		cfg, err := store.GetAlertConfig()
		if err != nil {
			http.Error(w, "failed to read alert settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, cfg)
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		var cfg AlertConfig
		if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
			http.Error(w, "invalid JSON payload", http.StatusBadRequest)
			return
		}
		if err := cfg.normalize(); err != nil {
			writeConfigError(w, err)
			return
		}
		if err := store.SaveAlertConfig(cfg); err != nil {
			log.Printf("⚠️  failed to save alert settings: %v", err)
			http.Error(w, "failed to save alert settings", http.StatusInternalServerError)
			return
		}
		if alerts != nil {
			alerts.setConfig(cfg)
		}
		writeJSON(w, http.StatusOK, cfg)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// POST /api/admin/alerts/test: one test message through the channel as the
// form has it (saved or not). {"ok": true} or {"ok": false, "error": "…"}.
func handleAdminAlertTest(w http.ResponseWriter, r *http.Request) {
	if !isAuthenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	var req struct {
		Channel  AlertChannel `json:"channel"`
		Language string       `json:"language"`
		TimeZone string       `json:"time_zone"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid JSON payload", http.StatusBadRequest)
		return
	}
	ch := req.Channel
	if err := ch.normalize(); err != nil {
		writeConfigError(w, err)
		return
	}
	if alerts == nil {
		http.Error(w, "alerts are not running", http.StatusServiceUnavailable)
		return
	}
	ran, err := alerts.test(ch, req.Language != "en", strings.TrimSpace(req.TimeZone))
	if !ran {
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "busy"})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// GET /api/admin/events?limit=&before=: the event log, newest first.
func handleAdminEvents(store *Store, w http.ResponseWriter, r *http.Request) {
	if !isAuthenticated(r) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	limit := 100
	if v, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil && v > 0 {
		limit = min(v, 500)
	}
	var before uint64
	if v, err := strconv.ParseUint(r.URL.Query().Get("before"), 10, 64); err == nil {
		before = v
	}
	evs, more, err := store.listEvents(before, limit)
	if err != nil {
		http.Error(w, "failed to read events", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"events": evs, "more": more})
}
