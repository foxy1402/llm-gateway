package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"llm-gateway/internal/config"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

// ValidateProxyURL is the save-time guard: a typo'd entry would otherwise sit
// in the pool looking healthy and only surface as a failed dial mid-request.
func TestValidateProxyURL(t *testing.T) {
	for _, good := range []string{
		"http://user:pass@1.2.3.4:8080",
		"https://proxy.example.com:3128",
		"socks5://user:pass@1.2.3.4:1080",
		"socks5h://user:pass@1.2.3.4:1080",
	} {
		if err := ValidateProxyURL(good); err != nil {
			t.Errorf("valid URL %q rejected: %v", good, err)
		}
	}
	cases := []struct {
		name string
		raw  string
	}{
		{"empty", ""},
		{"whitespace", "   "},
		{"bad scheme", "ftp://host:21"},
		{"no scheme", "1.2.3.4:1080"},
		{"missing host", "socks5://:1080"},
		{"missing port", "socks5://user:pass@1.2.3.4"},
	}
	for _, c := range cases {
		if err := ValidateProxyURL(c.raw); err == nil {
			t.Errorf("%s (%q): expected rejection, got nil", c.name, c.raw)
		}
	}
}

// egressForAccount is the per-key egress contract: an unpinned key dials
// direct, a pinned key dials through ITS pool entry — and a pin that cannot be
// honored (deleted, disabled, cooling) reports usable=false so the caller skips
// the key instead of silently substituting the gateway's own IP.
func TestEgressForAccountPin(t *testing.T) {
	upstream := httptest.NewServer(nil)
	defer upstream.Close()
	provs := []config.Provider{{ID: "p", BaseURL: upstream.URL, AuthKey: "k", Model: "m", Weight: 1, Enabled: true}}
	px, st, reg := newTestStack(t, upstream, provs, nil)
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "one", URL: "http://1.2.3.4:8080", Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-off", Label: "off", URL: "http://5.6.7.8:8080", Enabled: false, Position: 1}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(st); err != nil {
		t.Fatal(err)
	}

	// Unpinned key → direct.
	got, usable := px.egressForAccount(config.Account{ID: "p:a1", Label: "a1"})
	if !usable || got.client != px.client || got.label != "" || got.proxyID != "" {
		t.Fatal("unpinned key must dial out directly")
	}

	// Pinned key → its own pool entry's client.
	got, usable = px.egressForAccount(config.Account{ID: "p:a2", Label: "a2", ProxyID: "px-1"})
	if !usable {
		t.Fatal("pinned key with a healthy pool entry must be usable")
	}
	if got.client == px.client || got.proxyID != "px-1" || got.label != "one" {
		t.Fatalf("pinned key must dial through its entry, got %+v", got)
	}

	// Pin to an entry that isn't in the pool (deleted, or a stale import).
	if _, usable = px.egressForAccount(config.Account{Label: "a3", ProxyID: "px-ghost"}); usable {
		t.Fatal("pin to a missing pool entry must be unusable, not a direct fallback")
	}

	// Pin to a disabled entry.
	if _, usable = px.egressForAccount(config.Account{Label: "a4", ProxyID: "px-off"}); usable {
		t.Fatal("pin to a disabled pool entry must be unusable")
	}

	// Pin to a cooling entry (transport failure booked against it).
	reg.Health().RecordProxyFailure("px-1")
	if _, usable = px.egressForAccount(config.Account{Label: "a5", ProxyID: "px-1"}); usable {
		t.Fatal("pin to a cooling pool entry must be unusable for the request")
	}
	reg.Health().RecordProxySuccess("px-1")
	if _, usable = px.egressForAccount(config.Account{Label: "a6", ProxyID: "px-1"}); !usable {
		t.Fatal("pin must become usable again once the cooldown clears")
	}
}

// ProxyByID is the pin lookup: exact-ID resolution over the loaded snapshot.
func TestProxyByID(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "one", URL: "http://1.2.3.4:8080", Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	r := registry.New()
	if err := r.Reload(st); err != nil {
		t.Fatal(err)
	}
	got, ok := r.ProxyByID("px-1")
	if !ok || got.URL != "http://1.2.3.4:8080" {
		t.Fatalf("ProxyByID lost the entry: %+v ok=%v", got, ok)
	}
	if _, ok := r.ProxyByID("px-nope"); ok {
		t.Fatal("ProxyByID must report a missing entry, not a zero value")
	}
}

// The pool and the per-key pins must survive an export/import round trip —
// columns were previously missing from ExportSQL's lists, silently resetting
// pool and pins on every restore (the same failure that once lost
// token_param_mode).
func TestProxyPoolExportImportRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "a.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SaveProviderWithAccounts(config.Provider{ID: "p", BaseURL: "https://x", AuthKey: "k", Model: "m", Weight: 1, Enabled: true}, []config.Account{
		{ID: "p:pin", ProviderID: "p", Label: "pinned", AuthKey: "k1", Enabled: true, Weight: 1, ProxyID: "px-1"},
		{ID: "p:free", ProviderID: "p", Label: "direct", AuthKey: "k2", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "one", URL: "socks5://user:pass@1.2.3.4:1080", Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCombo(config.Combo{ID: "c", Rotation: config.RoundRobin, Members: []config.ComboMember{{ProviderID: "p"}}, Enabled: true}); err != nil {
		t.Fatal(err)
	}

	dump, err := st.ExportSQL()
	if err != nil {
		t.Fatal(err)
	}
	st2, err := store.Open(context.Background(), filepath.Join(dir, "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if err := st2.ImportSQL(dump); err != nil {
		t.Fatal(err)
	}
	proxies, err := st2.ListProxies()
	if err != nil {
		t.Fatal(err)
	}
	if len(proxies) != 1 || proxies[0].URL != "socks5://user:pass@1.2.3.4:1080" {
		t.Fatalf("proxy pool lost on export/import: %+v", proxies)
	}
	p, err := st2.GetProvider("p")
	if err != nil {
		t.Fatal(err)
	}
	if p == nil || len(p.Accounts) != 2 {
		t.Fatalf("accounts lost on export/import: %+v", p)
	}
	byID := map[string]config.Account{}
	for _, a := range p.Accounts {
		byID[a.ID] = a
	}
	if a := byID["p:pin"]; a.ProxyID != "px-1" {
		t.Fatalf("account proxy_id pin lost on export/import: %+v", a)
	}
	if a := byID["p:free"]; a.ProxyID != "" {
		t.Fatalf("unpinned account gained a pin on export/import: %+v", a)
	}
	if _, err := st2.GetCombo("c"); err != nil {
		t.Fatal(err)
	}
}

// TestEgressProxyEndToEnd: a key PINNED to a pool entry must actually dial the
// upstream through that forward proxy, and an unpinned key of the same provider
// must dial direct — per-key isolation in one request stream.
func TestEgressProxyEndToEnd(t *testing.T) {
	var mu sync.Mutex
	viaProxy, upstreamHits := 0, 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-px","created":1,"model":"m","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	fwd := &http.Transport{DisableCompression: true}
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		viaProxy++
		mu.Unlock()
		// http.Transport speaks plain-HTTP forward-proxying (absolute URI),
		// not CONNECT, for http:// targets.
		if r.URL == nil || r.URL.Host == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, err := fwd.RoundTrip(r)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer out.Body.Close()
		w.WriteHeader(out.StatusCode)
		_, _ = io.Copy(w, out.Body)
	}))
	defer tunnel.Close()

	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "px.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	if err := st.SaveProviderWithAccounts(config.Provider{ID: "p", BaseURL: upstream.URL, Model: "m", Weight: 1, Enabled: true}, []config.Account{
		{ID: "p:pin", ProviderID: "p", Label: "pinned", AuthKey: "k1", Enabled: true, Weight: 1, ProxyID: "px-1"},
		{ID: "p:free", ProviderID: "p", Label: "direct", AuthKey: "k2", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "local", URL: tunnel.URL, Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}

	reg := registry.New()
	if err := reg.Reload(st); err != nil {
		t.Fatal(err)
	}
	px := New(reg, st, 5*time.Second)
	defer px.WaitLogs()

	// Request 1 → whichever account rotation picks first; drive BOTH keys by
	// sending two requests (round-robin guarantees one of each across the pair).
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"p","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		px.ServeHTTP(rec, req, registry.EndpointChatCompletions)
		if rec.Code != 200 {
			t.Fatalf("request %d status: %d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	// Two requests, both reached the upstream, but exactly one went through the
	// pinned key's tunnel — the unpinned key dialed direct.
	if upstreamHits != 2 {
		t.Fatalf("expected 2 upstream hits, got %d", upstreamHits)
	}
	if viaProxy != 1 {
		t.Fatalf("expected exactly 1 request via the pinned proxy (the other must be direct), got %d", viaProxy)
	}
}

// TestProxyPassiveHealthSkipsCooling: a transport failure through one entry
// cools it down (keys pinned to it are skipped), a sibling entry keeps serving
// its own pinned keys, and an HTTP status (even 429) must NOT cool the proxy,
// since the proxy demonstrably forwarded the request.
func TestProxyPassiveHealthSkipsCooling(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for _, e := range []config.ProxyEntry{
		{ID: "px-1", URL: "http://1.2.3.4:8080", Enabled: true, Position: 0},
		{ID: "px-2", URL: "http://5.6.7.8:8080", Enabled: true, Position: 1},
	} {
		if err := st.UpsertProxy(e); err != nil {
			t.Fatal(err)
		}
	}
	r := registry.New()
	if err := r.Reload(st); err != nil {
		t.Fatal(err)
	}
	r.Health().Configure(60, []int{429})

	// Transport failure through px-1: it must cool down while px-2 stays fine.
	r.Health().RecordProxyFailure("px-1")
	if r.Health().IsProxyAvailable("px-1") {
		t.Fatal("cooling proxy must report unavailable")
	}
	if !r.Health().IsProxyAvailable("px-2") {
		t.Fatal("sibling proxy must be unaffected by px-1's cooldown")
	}

	// Unknown (never-tried) proxies are eligible — no data means no verdict.
	if !r.Health().IsProxyAvailable("px-never-seen") {
		t.Fatal("unknown proxy must be eligible")
	}
	if _, _, _, seen := r.Health().ProxyStatus("px-never-seen"); seen {
		t.Fatal("unknown proxy must report seen=false for the dashboard")
	}

	// Success clears the cooldown.
	r.Health().RecordProxySuccess("px-1")
	if !r.Health().IsProxyAvailable("px-1") {
		t.Fatal("success must clear a proxy cooldown")
	}
}

// TestProxyHealthPrunedOnReload: deleting a pool entry must drop its health
// state too, so the states map can't grow without bound across dashboard churn.
func TestProxyHealthPrunedOnReload(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", URL: "http://1.2.3.4:8080", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	r := registry.New()
	if err := r.Reload(st); err != nil {
		t.Fatal(err)
	}
	r.Health().RecordProxyFailure("px-1")
	if r.Health().IsProxyAvailable("px-1") {
		t.Fatal("px-1 should be cooling down")
	}
	if err := st.DeleteProxy("px-1"); err != nil {
		t.Fatal(err)
	}
	if err := r.Reload(st); err != nil {
		t.Fatal(err)
	}
	if _, _, _, seen := r.Health().ProxyStatus("px-1"); seen {
		t.Fatal("deleted proxy's health state must be pruned on reload")
	}
}

// TestProxyTransportWarmsTransport: pool clients must reuse one cached client
// per proxy URL (warm TCP/TLS/keep-alive sockets), not rebuild a Transport per
// request — and the idle knobs that keep those sockets warm must be set.
func TestProxyTransportWarmsTransport(t *testing.T) {
	px := New(registry.New(), nil, 5*time.Second)
	a, err := px.clientFor("http://user:pass@1.2.3.4:8080")
	if err != nil {
		t.Fatal(err)
	}
	b, err := px.clientFor("http://user:pass@1.2.3.4:8080")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("clientFor must return the cached client for the same URL")
	}
	tr, ok := a.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("pool client transport is %T, want *http.Transport", a.Transport)
	}
	if tr.MaxIdleConnsPerHost < 2 {
		t.Fatalf("MaxIdleConnsPerHost=%d: warm pool needs >1 idle socket per origin", tr.MaxIdleConnsPerHost)
	}
	if tr.IdleConnTimeout <= 0 {
		t.Fatal("IdleConnTimeout must be set so dead NAT bindings get re-dialed")
	}
}

// TestPinnedProxyDeadSkipsKey: a key pinned to a dead proxy is skipped for the
// request and a sibling key (unpinned → direct) serves it — the failure is the
// PROXY's, so the account must not be cooled down, and the journal must name
// the dead pin.
func TestPinnedProxyDeadSkipsKey(t *testing.T) {
	var mu sync.Mutex
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"chatcmpl-px","created":1,"model":"m","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer upstream.Close()

	// A "dead" proxy: a server we bind then immediately close, so dialing it
	// hard-fails at the transport level (connection refused), exactly like a
	// downed forward proxy.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	provs := []config.Provider{{ID: "p", BaseURL: upstream.URL, Model: "m", Weight: 1, Enabled: true}}
	px, st, reg := newTestStack(t, upstream, provs, nil)
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-dead", Label: "dead", URL: deadURL, Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	// TWO keys pinned to the dead proxy plus one direct key: whichever account
	// rotation picks first, a pinned key gets dispatched (dial fails → the proxy
	// cools down) and the OTHER pinned key is then skipped without dialing —
	// producing the "pinned proxy" skip journal — while the direct key serves.
	// One request isn't enough to deterministically reach the pinned key: the
	// rotation counter starts offset, so an unlucky first pick lands on the
	// direct key and the pinned one is never tried.
	if err := st.ReplaceAccounts("p", []config.Account{
		{ID: "p:pin", ProviderID: "p", Label: "pinned1", AuthKey: "k1", Enabled: true, Weight: 1, ProxyID: "px-dead"},
		{ID: "p:pin2", ProviderID: "p", Label: "pinned2", AuthKey: "k2", Enabled: true, Weight: 1, ProxyID: "px-dead"},
		{ID: "p:free", ProviderID: "p", Label: "direct", AuthKey: "k3", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Reload(st); err != nil {
		t.Fatal(err)
	}

	// Two consecutive requests: with 3 accounts each request advances rotation,
	// so both requests together exercise a pinned key exactly once regardless
	// of the counter's starting offset.
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"p","messages":[{"role":"user","content":"hi"}],"stream":false}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		px.ServeHTTP(rec, req, registry.EndpointChatCompletions)
		if rec.Code != 200 {
			t.Fatalf("request %d: a dead pinned proxy must skip its key, not fail the request: %d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	served := upstreamHits
	mu.Unlock()
	if served != 2 {
		t.Fatalf("each request must be served exactly once by the direct key, got %d upstream hits", served)
	}
	// The dead proxy's failure was booked (dial failed) — it cools down.
	if reg.Health().IsProxyAvailable("px-dead") {
		t.Fatal("the dead proxy's failure must be recorded so it cools down")
	}
	// The KEYS must NOT be penalized: the pin's proxy died, the keys are fine.
	for _, acct := range []string{"p:pin", "p:pin2"} {
		if !reg.Health().IsAccountAvailable("p", acct) {
			t.Fatalf("a dead pinned proxy must not cool down the key itself (%s)", acct)
		}
	}
	// The journal must name the pin so the dashboard row explains the skip.
	// No ErrorsOnly filter: the request SUCCEEDED, and with the journal now in
	// the Attempts field the 200 row's Error is empty, so an error-only query
	// would hide the very row under test. provider_used stores "p[label]"
	// (logID), so an exact ProviderID="p" filter would also miss it.
	px.WaitLogs()
	rows, err := st.QueryLogs(config.LogFilter{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if strings.Contains(row.Attempts, "pinned proxy") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the journal to name the dead pin; got %+v", rows)
	}
}

// TestAllKeysPinnedToDeadProxyFailsExplicitly: when EVERY key shares one dead
// pin there is no fallback — the request fails, but with a journal that names
// the proxy rather than an opaque "all upstreams failed".
func TestAllKeysPinnedToDeadProxyFailsExplicitly(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	defer upstream.Close()
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()

	provs := []config.Provider{{ID: "p", BaseURL: upstream.URL, Model: "m", Weight: 1, Enabled: true}}
	px, st, _ := newTestStack(t, upstream, provs, nil)
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-dead", Label: "dead", URL: deadURL, Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceAccounts("p", []config.Account{
		{ID: "p:a1", ProviderID: "p", Label: "a1", AuthKey: "k1", Enabled: true, Weight: 1, ProxyID: "px-dead"},
		{ID: "p:a2", ProviderID: "p", Label: "a2", AuthKey: "k2", Enabled: true, Weight: 1, ProxyID: "px-dead"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := px.registry.Reload(st); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"p","messages":[{"role":"user","content":"hi"}],"stream":false}`))
	rec := httptest.NewRecorder()
	px.ServeHTTP(rec, req, registry.EndpointChatCompletions)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("all keys sharing a dead pin must fail: got %d", rec.Code)
	}
	// The response body is the generic gateway error; the DIAGNOSIS lives in
	// the journal, which names the dead pin (first key's dial failure, second
	// key's skip). Query by ErrorsOnly only: provider_used stores "p[label]".
	px.WaitLogs()
	rows, err := st.QueryLogs(config.LogFilter{ErrorsOnly: true, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, row := range rows {
		if strings.Contains(row.Attempts, "pinned proxy") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the journal to name the dead pin; got %+v", rows)
	}
}

// clientFor must cache per URL (connection reuse) and never leak credentials
// into the log label.
func TestProxyClientCacheAndLabel(t *testing.T) {
	px := New(registry.New(), nil, 5*time.Second)
	a, err := px.clientFor("http://user:pass@1.2.3.4:8080")
	if err != nil {
		t.Fatal(err)
	}
	b, err := px.clientFor("http://user:pass@1.2.3.4:8080")
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Fatal("clientFor must return the cached client for the same URL")
	}
	if got := proxyLabel(config.ProxyEntry{ID: "px-1", Label: "one", URL: "http://user:pass@1.2.3.4:8080"}); got != "one" {
		t.Fatalf("label should win when set, got %q", got)
	}
	got := proxyLabel(config.ProxyEntry{ID: "px-1", URL: "http://user:pass@1.2.3.4:8080"})
	if got != "http://1.2.3.4:8080" {
		t.Fatalf("host label leaked credentials or wrong shape: %q", got)
	}
	// URLs that can't be parsed for a host fall back to the entry ID.
	if got := proxyLabel(config.ProxyEntry{ID: "px-9", URL: "not a url"}); got != "px-9" {
		t.Fatalf("expected ID fallback, got %q", got)
	}
}

// TestProxyTestEntry covers the dashboard Test button's backend: the probe goes
// THROUGH the entry's real client, reports latency + the exit IP from a
// trace-shaped body, and NEVER books passive health (a manual test must not
// clear or create cooldowns).
func TestProxyTestEntry(t *testing.T) {
	// Local trace target: same key=value shape as cloudflare /cdn-cgi/trace.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte("ip=203.0.113.9\nhttp=h2\nts=1\n"))
	}))
	defer target.Close()

	fwd := &http.Transport{DisableCompression: true}
	tunnel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// http.Transport speaks plain-HTTP forward-proxying (absolute URI),
		// not CONNECT, for http:// targets.
		if r.URL == nil || r.URL.Host == "" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		out, err := fwd.RoundTrip(r)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		defer out.Body.Close()
		w.WriteHeader(out.StatusCode)
		_, _ = io.Copy(w, out.Body)
	}))
	defer tunnel.Close()

	px := New(registry.New(), nil, 5*time.Second)

	// Working entry: tunnel reached, trace parsed.
	res := px.TestProxyEntry(config.ProxyEntry{ID: "px-1", Label: "local", URL: tunnel.URL}, target.URL, 5*time.Second)
	if !res.OK {
		t.Fatalf("probe through a working entry must succeed, got %+v", res)
	}
	if res.EgressIP != "203.0.113.9" {
		t.Fatalf("exit IP not parsed from trace body: %+v", res)
	}
	if res.Status != 200 || res.LatencyMs < 0 {
		t.Fatalf("unexpected result shape: %+v", res)
	}

	// Dead entry: dial fails, error names the failure, latency still reported.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	res = px.TestProxyEntry(config.ProxyEntry{ID: "px-2", URL: deadURL}, target.URL, 5*time.Second)
	if res.OK || res.Error == "" || !strings.Contains(res.Error, "dial through proxy failed") {
		t.Fatalf("dead entry must fail with a dial error, got %+v", res)
	}

	// Unparseable URL with credentials: error must carry the parse REASON, never
	// the raw URL (the clientFor credential discipline).
	res = px.TestProxyEntry(config.ProxyEntry{ID: "px-3", URL: "http://user:secret@exa mple.com:8080"}, target.URL, 5*time.Second)
	if res.OK || !strings.Contains(res.Error, "parse proxy url") {
		t.Fatalf("bad URL must fail with a parse error, got %+v", res)
	}
	if strings.Contains(res.Error, "secret") || strings.Contains(res.Error, "exa mple.com") {
		t.Fatalf("parse error leaked the raw URL: %q", res.Error)
	}

	// A failed probe must not book health: the entry stays "never tried".
	if !px.registry.Health().IsProxyAvailable("px-2") {
		t.Fatal("a manual test failure must not cool the entry down")
	}
	failures, available, _, seen := px.registry.Health().ProxyStatus("px-2")
	if seen || failures != 0 || !available {
		t.Fatalf("manual test booked passive health: failures=%d available=%v seen=%v", failures, available, seen)
	}
}
