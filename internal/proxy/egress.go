package proxy

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"llm-gateway/internal/config"
)

// Egress proxy pool: some upstreams rate-limit per source IP rather than per
// key. Each provider account (API key) may pin ONE pool entry as its fixed
// egress via Account.ProxyID — every request dispatched with that key leaves
// through that exact proxy, deterministically. Unpinned keys dial direct;
// nothing rotates automatically (the old per-attempt round-robin made egress
// unpredictable and is gone). Everything else keeps using the direct client —
// an extra hop is pure downside when the upstream counts per key.

// proxySchemes are the URL schemes http.Transport can dial through. socks5h
// defers DNS to the proxy (the usual choice when the proxy is the only host
// that can resolve or should see the upstream hostname); socks5 resolves
// locally. No third-party dependency is involved: net/http speaks both.
var proxySchemes = map[string]bool{
	"http":    true,
	"https":   true,
	"socks5":  true,
	"socks5h": true,
}

// ValidateProxyURL reports why raw is unusable as a pool entry, or nil if it is
// fine. Rejecting at save time matters: a bad URL here doesn't fail loudly at
// startup, it fails on some future request that was supposed to be routed
// around a rate limit.
func ValidateProxyURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("proxy url is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("proxy url %q is not a valid URL: %w", raw, err)
	}
	if !proxySchemes[strings.ToLower(u.Scheme)] {
		return fmt.Errorf("proxy url %q: scheme must be http, https, socks5 or socks5h", raw)
	}
	// Hostname (not just Host): "socks5://:1080" parses with a non-empty
	// Host (":1080") but no actual hostname to dial — reject that too.
	if u.Host == "" || u.Hostname() == "" {
		return fmt.Errorf("proxy url %q: missing host", raw)
	}
	// A SOCKS proxy has no default port and a typo'd one dials nowhere; HTTP
	// proxies rarely run on 80/443 either, so require the port in both cases
	// rather than let net/http guess.
	if u.Port() == "" {
		return fmt.Errorf("proxy url %q: missing port (e.g. %s://host:1080)", raw, u.Scheme)
	}
	return nil
}

// ValidateBaseURL reports why raw is unusable as a provider base_url, or nil if
// it is fine. base_url was the one user-supplied URL with no validation at all
// (only a non-empty check), even though it is dispatched to directly and the
// dashboard's "fetch models" button echoes the response body back to the caller —
// making an unvalidated value an SSRF probe against the deployment's own network
// and, on most PaaS hosts, its metadata service. Loopback/private/link-local
// destinations are rejected unless ALLOW_PRIVATE_BASE_URL=1, which a
// self-hosted setup pointing at a sibling container on the same network needs.
func ValidateBaseURL(raw string, allowPrivate bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("base_url is empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("base_url %q is not a valid URL: %w", raw, err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("base_url %q: scheme must be http or https", raw)
	}
	host := u.Hostname()
	if u.Host == "" || host == "" {
		return fmt.Errorf("base_url %q: missing host", raw)
	}
	if allowPrivate {
		return nil
	}
	// Only literal IPs are checked. Resolving hostnames here would make saving a
	// provider depend on DNS (and still be racy against a rebind), so this catches
	// the direct attempt rather than pretending to be an airtight SSRF boundary.
	if ip := net.ParseIP(host); ip != nil {
		if !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() {
			return fmt.Errorf("base_url %q points at a loopback/private/link-local address; set ALLOW_PRIVATE_BASE_URL=1 if that is intended", raw)
		}
	} else if looksLikeNumericHost(host) {
		// net.ParseIP accepts dotted-quad/decimal IPv4 and bracketed IPv6, but NOT
		// the alternative IPv4 encodings (hex 0x7f.0.0.1, decimal 2130706433, octal
		// 0177.0.0.1) — all of which the dialer DOES resolve to loopback/private
		// addresses. Reject numeric-looking hosts outright rather than let one slip
		// past the literal check.
		return fmt.Errorf("base_url %q uses a non-standard numeric address; use a standard IP or hostname (set ALLOW_PRIVATE_BASE_URL=1 to override)", raw)
	}
	if strings.EqualFold(host, "localhost") {
		return fmt.Errorf("base_url %q points at localhost; set ALLOW_PRIVATE_BASE_URL=1 if that is intended", raw)
	}
	return nil
}

// looksLikeNumericHost reports whether host is an alternative/non-standard
// numeric IP encoding that net.ParseIP rejects but the dialer still resolves:
// an all-numeric host, a 0x-prefixed hex form, a 0-prefixed octal form, or a
// single integer. A real hostname always contains a letter, dot-separated label
// alphabet, so rejecting pure-numeric/host-with-no-letters is safe.
func looksLikeNumericHost(host string) bool {
	// IPv6 bracket content was already handled by ParseIP.
	if strings.Contains(host, ":") {
		return false
	}
	// Any letter other than the hex 'x'/'X' prefix marker means a real name.
	hexPrefix := strings.HasPrefix(host, "0x") || strings.HasPrefix(host, "0X")
	for _, c := range host {
		switch {
		case c >= '0' && c <= '9':
		case c == '.':
		case (c == 'x' || c == 'X') && hexPrefix:
		default:
			return false
		}
	}
	// All chars are digits/dots/x: a numeric address (or a bare integer).
	return host != ""
}

// newUpstreamTransport builds the shared upstream transport. proxyURL nil = dial
// direct. Every knob is identical across direct and proxied clients so routing
// through the pool can't quietly change streaming/timeout behavior.
//
// Connection warmth: Go's Transport keeps idle keep-alive connections warm
// automatically — the pool clients below are cached per proxy URL, so repeat
// requests reuse the already-open TCP/TLS tunnel to the proxy (and through it,
// the upstream) instead of paying connect+handshake per attempt. The idle
// knobs here size that warm set: enough idle sockets per proxy to absorb
// normal concurrency, a bounded idle lifetime so a dead NAT binding or a
// rotated proxy-side IP is re-dialed rather than served stale, and cleanup of
// fully-idle transports.
func newUpstreamTransport(timeout time.Duration, proxyURL *url.URL) *http.Transport {
	tr := &http.Transport{
		DisableCompression: true,
		// Header timeout only: covers connect → first response bytes. Once headers
		// arrive, the stream lives on the client's request context (cancel = Esc) and
		// the per-chunk stall detector in stream.go. Applied as a transport timeout
		// (not a context) so canceling the request context later cleans up the body
		// without the timeout ever firing mid-stream.
		ResponseHeaderTimeout: timeout,
		DialContext: (&net.Dialer{
			Timeout:   timeout,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout: min(timeout, 10*time.Second),
		// Warm-pool idle tuning. MaxIdleConnsPerHost caps warm sockets PER
		// ORIGIN (per upstream host through a given proxy), not per proxy —
		// one proxy fronting many upstreams keeps a warm socket per upstream,
		// which is exactly the set a rotation-heavy workload reuses. Defaults
		// (2 per host, no idle timeout) would churn TLS handshakes under any
		// concurrency; these values hold the warm set without hoarding fds.
		MaxIdleConns:        100,
		MaxIdleConnsPerHost: 10,
		// Cap concurrent sockets per upstream host so one slow/hanging upstream
		// can't accumulate unbounded connections (and their goroutines) — excess
		// requests queue on a freed socket instead.
		MaxConnsPerHost:       50,
		IdleConnTimeout:       90 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	if proxyURL != nil {
		tr.Proxy = http.ProxyURL(proxyURL)
	}
	return tr
}

// clientFor returns the cached client for one pool entry, building it on first
// use. Clients are cached per proxy URL rather than per request so connections
// (and TLS sessions) to a given proxy are reused across requests — building a
// transport per call would leak sockets under load.
func (p *Proxy) clientFor(rawURL string) (*http.Client, error) {
	p.proxyMu.Lock()
	defer p.proxyMu.Unlock()
	if c, ok := p.proxyClients[rawURL]; ok {
		return c, nil
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil {
		// url.Error's own Error() string embeds the full input URL verbatim,
		// userinfo (user:pass) included — never propagate it as-is, since the
		// caller logs this error and that's exactly the credential leak
		// proxyLabel exists to prevent. Only the underlying parse reason is safe.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			return nil, fmt.Errorf("parse proxy url: %w", urlErr.Err)
		}
		return nil, fmt.Errorf("parse proxy url: invalid")
	}
	c := &http.Client{Transport: newUpstreamTransport(p.timeout, u)}
	if p.proxyClients == nil {
		p.proxyClients = map[string]*http.Client{}
	}
	p.proxyClients[rawURL] = c
	return c, nil
}

// egressEntry is one selected egress route: either the direct client or a pool
// proxy's cached client. proxyID is "" for direct; the dispatch path records
// passive health against it (see ServeHTTP).
type egressEntry struct {
	client  *http.Client
	label   string // "" = direct, else the proxy's log label
	proxyID string // "" = direct, else the pool entry ID
}

// egressForAccount picks the egress for one upstream attempt based on the
// ACCOUNT (API key) being dispatched: a key with a proxy_id pin dials through
// that exact pool entry, every time; an unpinned key dials direct. This
// replaced the old provider/combo-level "rotate through the pool" toggle —
// round-robin made egress unpredictable (whichever proxy was next in the circle
// served, so one dead entry degraded a rotating slice of every request).
//
// usable=false means the key HAS a pin but it cannot be honored right now
// (entry deleted/disabled/cooling/unparseable): the caller must SKIP the key
// for this request rather than dial direct — silently substituting the
// gateway's own IP would defeat the exact reason the pin exists (per-IP rate
// limits, geo requirements).
func (p *Proxy) egressForAccount(account config.Account) (entry egressEntry, usable bool) {
	if account.ProxyID == "" {
		return egressEntry{client: p.client}, true
	}
	pool, ok := p.registry.ProxyByID(account.ProxyID)
	if !ok || !pool.Enabled || pool.URL == "" {
		slog.Warn("account pinned proxy is not usable — skipping key",
			"proxy", account.ProxyID, "account", account.Label,
			"reason", map[bool]string{true: "not in pool", false: "disabled"}[!ok])
		return egressEntry{}, false
	}
	if !p.registry.Health().IsProxyAvailable(pool.ID) {
		slog.Warn("account pinned proxy is cooling down — skipping key",
			"proxy", pool.ID, "account", account.Label)
		return egressEntry{}, false
	}
	client, err := p.clientFor(pool.URL)
	if err != nil {
		slog.Warn("account pinned proxy url is unusable — skipping key",
			"proxy", pool.ID, "account", account.Label, "err", err)
		return egressEntry{}, false
	}
	return egressEntry{client: client, label: proxyLabel(pool), proxyID: pool.ID}, true
}

// egressForLog turns the label egressFor returned into something readable in a
// log line, so "which IP did this 429 come from" is answerable at a glance.
func egressForLog(label string) string {
	if label == "" {
		return "direct"
	}
	return label
}

// ProxyTestResult is the dashboard-facing outcome of one manual pool-entry probe.
type ProxyTestResult struct {
	OK        bool   `json:"ok"`
	LatencyMs int64  `json:"latency_ms"`
	Status    int    `json:"status,omitempty"`    // HTTP status of the probe response
	EgressIP  string `json:"egress_ip,omitempty"` // exit IP the probe target saw
	HTTPProto string `json:"http_proto,omitempty"`
	Error     string `json:"error,omitempty"`
}

// TestProxyEntry probes one pool entry the way real traffic uses it: the entry's
// own cached client (same dial path, warm transport) GETs probeURL through the
// proxy. Reaching ANY HTTP response proves the tunnel works; a trace-shaped
// key=value body additionally yields the exit IP, the most useful single
// diagnostic for "where does this entry actually leave from".
//
// Deliberately NOT wired into passive health: a manual test must neither clear
// a cooldown (RecordProxySuccess) nor book one (RecordProxyFailure) — rotation
// health reflects dispatched traffic only.
func (p *Proxy) TestProxyEntry(entry config.ProxyEntry, probeURL string, timeout time.Duration) ProxyTestResult {
	if strings.TrimSpace(entry.URL) == "" {
		return ProxyTestResult{Error: "entry has no URL configured"}
	}
	client, err := p.clientFor(entry.URL)
	if err != nil {
		// clientFor already strips userinfo from parse errors — safe to surface.
		return ProxyTestResult{Error: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL, nil)
	if err != nil {
		return ProxyTestResult{Error: "build probe request: " + err.Error()}
	}
	req.Header.Set("User-Agent", "llm-gateway-proxy-test")
	start := time.Now()
	resp, err := client.Do(req)
	latency := time.Since(start).Milliseconds()
	if err != nil {
		// Dial/TLS errors name the proxy host:port only (Go redacts basic-auth
		// passwords in url.Error; the userinfo never survives into dial errors),
		// matching the same discipline as clientFor above.
		return ProxyTestResult{LatencyMs: latency, Error: "dial through proxy failed: " + err.Error()}
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	_, _ = io.Copy(io.Discard, resp.Body) // drain so the socket can be reused
	res := ProxyTestResult{LatencyMs: latency, Status: resp.StatusCode, OK: resp.StatusCode == http.StatusOK}
	for _, line := range strings.Split(string(body), "\n") {
		k, v, found := strings.Cut(strings.TrimSpace(line), "=")
		if !found {
			continue
		}
		switch k {
		case "ip":
			res.EgressIP = v
		case "http":
			res.HTTPProto = v
		}
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = fmt.Sprintf("proxy answered with HTTP %d (tunnel reachable, probe target unhappy)", resp.StatusCode)
	}
	return res
}

// proxyLabel renders a pool entry for logs WITHOUT its credentials — the raw URL
// carries user:pass in userinfo and logs are read (and pasted into issues) far
// more casually than a config page.
func proxyLabel(e config.ProxyEntry) string {
	if e.Label != "" {
		return e.Label
	}
	if u, err := url.Parse(e.URL); err == nil && u.Host != "" {
		return u.Scheme + "://" + u.Host
	}
	return e.ID
}
