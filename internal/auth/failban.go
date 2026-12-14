package auth

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-gateway/internal/config"
)

// BanSettingsKey is the settings-table entry under which the ban state is
// persisted, so a redeploy doesn't reset brute-force progress.
const BanSettingsKey = "failban:state"

// maxTrackedIPs bounds the in-memory (and persisted) map so a botnet spraying
// failures from fresh IPs can't grow it without limit.
const maxTrackedIPs = 10000

// ipState is the per-client record. Fails holds unix-second timestamps of
// recent failures; Until is the ban deadline; Level is the escalation strike
// count, kept across bans so slow brute force locks itself out harder.
type ipState struct {
	Fails []int64 `json:"fails,omitempty"`
	Until int64   `json:"until,omitempty"`
	Level int     `json:"level,omitempty"`
}

// FailBan counts failed requests per client IP and temporarily rejects
// further attempts once the threshold is crossed.
type FailBan struct {
	cfg  config.BanConfig
	save func(string) error // nil disables persistence
	now  func() time.Time   // test hook

	mu  sync.Mutex
	ips map[string]*ipState

	// saveMu serializes the (relatively slow) DB write so a burst of failures
	// doesn't stack concurrent SQLite writes, while keeping that write OFF the
	// hot f.mu critical section: under a brute-force spray every 401 used to
	// serialize through a JSON marshal + SQLite write with f.mu held, queueing
	// legitimate login checks behind it. snapshotLocked captures the state under
	// f.mu; the caller then persists outside it.
	saveMu sync.Mutex
}

// snapshotLocked returns a JSON blob of the current state. Callers hold f.mu.
func (f *FailBan) snapshotLocked() (string, bool) {
	if f.save == nil {
		return "", false
	}
	b, err := json.Marshal(f.ips)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// persist persists a snapshot taken under f.mu, OUTSIDE the lock. The saveMu
// serialization means the last-writer wins; each snapshot is a complete view of
// the map, so an interleaved later write is always at least as fresh.
func (f *FailBan) persist(snapshot string) {
	if f.save == nil {
		return
	}
	f.saveMu.Lock()
	defer f.saveMu.Unlock()
	_ = f.save(snapshot) // persistence is best-effort; in-memory state still bans
}

// NewFailBan builds a gate; `initial` is a previously persisted state blob
// (from GetSetting(BanSettingsKey)), and save persists future state changes.
func NewFailBan(cfg config.BanConfig, initial string, save func(string) error) *FailBan {
	f := &FailBan{
		save: save,
		now:  time.Now,
		ips:  map[string]*ipState{},
	}
	if cfg.MaxFail <= 0 {
		cfg.MaxFail = 5
	}
	if cfg.FindTime <= 0 {
		cfg.FindTime = 10 * time.Minute
	}
	if cfg.BanTime <= 0 {
		cfg.BanTime = 30 * time.Minute
	}
	if cfg.MaxBan < cfg.BanTime {
		cfg.MaxBan = 24 * time.Hour
	}
	f.cfg = cfg
	if initial != "" {
		_ = json.Unmarshal([]byte(initial), &f.ips) // corrupt state starts fresh
		f.mu.Lock()
		f.sweepLocked() // drop entries that decayed during the downtime
		f.mu.Unlock()
	}
	return f
}

// Guard wraps a handler: banned IPs get 429 + Retry-After without touching the
// handler; otherwise the response status feeds the counter — 401/403 count as
// failures, success clears the failure window (escalation level is kept).
func (f *FailBan) Guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := f.ClientIP(r)
		if until, banned := f.check(ip); banned {
			secs := until.Unix() - f.now().Unix() + 1
			w.Header().Set("Retry-After", strconv.FormatInt(secs, 10))
			http.Error(w, fmt.Sprintf("too many failed attempts; try again in %d minutes", (secs+59)/60), http.StatusTooManyRequests)
			return
		}
		sw := &statusCapture{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		switch {
		case sw.status == http.StatusUnauthorized || sw.status == http.StatusForbidden:
			f.fail(ip)
		case sw.status >= 200 && sw.status < 300:
			// Only a real login success clears the window — a 400 for a
			// malformed body must not reset an attacker's failure counter.
			f.success(ip)
		}
		// 4xx format errors and 5xx neither count nor reset.
	})
}

// ClientIP resolves the caller's IP. Direct deployments use RemoteAddr; behind
// a PaaS load balancer (BehindProxy) the platform's X-Forwarded-For carries the
// real client — trust it only there, or spoofed headers would evade bans.
//
// When trusted, the LAST XFF entry is used: append-style load balancers append
// the client IP they observed to whatever the client sent, so every earlier
// entry is attacker-controllable (leftmost would let a brute-forcer rotate a
// spoofed first hop and never accumulate failures). Platforms that overwrite
// XFF entirely send a single entry, where rightmost is that entry anyway.
//
// When TrustedRanges is set, the forwarded headers are honored ONLY when the
// directly-connected peer (RemoteAddr host) falls inside one of those ranges.
// Otherwise a client that reaches the port directly — not through the load
// balancer — could present a fresh spoofed XFF per request and never
// accumulate failures; such a peer falls through to its RemoteAddr, which is
// what the gate then counts. Empty TrustedRanges keeps the legacy assumption
// that a single trusted LB fronts every connection.
func (f *FailBan) ClientIP(r *http.Request) string {
	if f.cfg.BehindProxy && f.peerTrusted(r) {
		if v := r.Header.Get("X-Forwarded-For"); v != "" {
			parts := strings.Split(v, ",")
			if p := net.ParseIP(strings.TrimSpace(parts[len(parts)-1])); p != nil {
				return p.String()
			}
		}
		if p := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); p != nil {
			return p.String()
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil {
		if p := net.ParseIP(host); p != nil {
			return p.String()
		}
		return host
	}
	if p := net.ParseIP(r.RemoteAddr); p != nil {
		return p.String()
	}
	return r.RemoteAddr
}

// peerTrusted reports whether the directly-connected peer's RemoteAddr host
// falls inside one of the configured trusted proxy ranges. Empty ranges
// means "trust every peer" (legacy single-LB assumption).
func (f *FailBan) peerTrusted(r *http.Request) bool {
	if len(f.cfg.TrustedRanges) == 0 {
		return true
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	for _, n := range f.cfg.TrustedRanges {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// check reports whether ip is currently banned and prunes stale state so the
// map stays bounded by recently-active addresses.
func (f *FailBan) check(ip string) (time.Time, bool) {
	f.mu.Lock()
	st, ok := f.ips[ip]
	if !ok {
		f.mu.Unlock()
		return time.Time{}, false
	}
	now := f.now()
	st.prune(now, f.cfg.FindTime)
	if st.Until > now.Unix() {
		f.mu.Unlock()
		return time.Unix(st.Until, 0), true
	}
	var snapshot string
	changed := false
	if evictable(st, now, f.cfg.FindTime) {
		delete(f.ips, ip)
		changed = true
	}
	if changed {
		snapshot, _ = f.snapshotLocked()
	}
	f.mu.Unlock()
	if changed {
		f.persist(snapshot)
	}
	return time.Time{}, false
}

func (f *FailBan) fail(ip string) {
	f.mu.Lock()
	now := f.now()
	st := f.ips[ip]
	if st == nil {
		if len(f.ips) >= maxTrackedIPs {
			f.sweepLocked()
			if len(f.ips) >= maxTrackedIPs {
				// Refusing to track a new IP only means the spray isn't counted;
				// every banned IP already in the map stays banned.
				f.mu.Unlock()
				return
			}
		}
		st = &ipState{}
		f.ips[ip] = st
	}
	st.prune(now, f.cfg.FindTime)
	st.Fails = append(st.Fails, now.Unix())
	if len(st.Fails) >= f.cfg.MaxFail {
		st.Level++
		st.Until = now.Add(f.banDuration(st.Level)).Unix()
		st.Fails = st.Fails[:0]
	}
	snapshot, _ := f.snapshotLocked()
	f.mu.Unlock()
	f.persist(snapshot)
}

func (f *FailBan) success(ip string) {
	f.mu.Lock()
	st := f.ips[ip]
	if st == nil {
		f.mu.Unlock()
		return
	}
	var snapshot string
	changed := false
	if len(st.Fails) > 0 {
		st.Fails = st.Fails[:0]
		changed = true
	}
	if changed {
		snapshot, _ = f.snapshotLocked()
	}
	f.mu.Unlock()
	if changed {
		f.persist(snapshot)
	}
}

// banDuration doubles the base duration per strike (30m, 1h, 2h…), capped.
func (f *FailBan) banDuration(level int) time.Duration {
	d := f.cfg.BanTime
	for i := 1; i < level && d < f.cfg.MaxBan; i++ {
		d *= 2
		if d > f.cfg.MaxBan {
			return f.cfg.MaxBan
		}
	}
	return d
}

// sweepLocked drops evictable entries so the map stays bounded by addresses
// that still matter: no recent failures, and either no escalation strike or a
// strike whose ban expired longer than FindTime ago.
func (f *FailBan) sweepLocked() {
	now := f.now()
	for ip, st := range f.ips {
		st.prune(now, f.cfg.FindTime)
		if evictable(st, now, f.cfg.FindTime) {
			delete(f.ips, ip)
		}
	}
}

// evictable is the single retention rule shared by check and sweepLocked. A
// Level>0 entry (a repeat offender) used to be kept FOREVER, so a few thousand
// banned IPs saturated the map and fail() silently stopped counting new
// addresses — brute-force protection off, persisted across restarts. Now a
// strike is kept only while its ban is active or for one FindTime of grace
// past expiry, and only while it has no recent failures; beyond that the
// entry must go so the map can always make room.
func evictable(st *ipState, now time.Time, findTime time.Duration) bool {
	if len(st.Fails) != 0 || st.Until > now.Unix() {
		return false // active ban or recent failures: still matters
	}
	if st.Level == 0 {
		return true
	}
	return st.Until > 0 && st.Until <= now.Add(-findTime).Unix()
}

func (s *ipState) prune(now time.Time, window time.Duration) {
	cutoff := now.Add(-window).Unix()
	kept := s.Fails[:0]
	for _, ts := range s.Fails {
		if ts > cutoff {
			kept = append(kept, ts)
		}
	}
	s.Fails = kept
}

// statusCapture records the response status so Guard can classify the outcome.
// Handlers that only call Write() leave status 0 until WriteHeader fires.
type statusCapture struct {
	http.ResponseWriter
	status int
}

func (s *statusCapture) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusCapture) Write(b []byte) (int, error) {
	if s.status == 0 {
		s.status = http.StatusOK
	}
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the underlying writer (Flusher etc.).
func (s *statusCapture) Unwrap() http.ResponseWriter { return s.ResponseWriter }
