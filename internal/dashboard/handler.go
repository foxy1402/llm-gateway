package dashboard

import (
	"context"
	crand "crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/config"
	"llm-gateway/internal/proxy"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

// Deps bundles everything the dashboard handlers need.
type Deps struct {
	Store   *store.Store
	Reg     *registry.Registry
	Proxy   *proxy.Proxy
	Auth    *auth.Dashboard
	Env     *config.Env
	FailBan *auth.FailBan // guards the login endpoint; nil disables
}

// Mount registers all /dashboard/* routes on mux.
func Mount(mux *http.ServeMux, d *Deps) {
	dash := d.Auth

	api := &apiHandlers{d: d}

	// The dashboard renders user-controlled strings (provider IDs, log payloads)
	// but must never be sniffed into an executable context or framed. API responses
	// carry secrets (provider auth keys, the gateway API key on /endpoint), so they
	// must never be cached by a proxy or written to a browser's disk cache.
	secure := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Frame-Options", "DENY")
			w.Header().Set("Referrer-Policy", "no-referrer")
			if strings.HasPrefix(r.URL.Path, "/dashboard/api/") {
				w.Header().Set("Cache-Control", "no-store")
			}
			h.ServeHTTP(w, r)
		})
	}
	behindProxy := d.Env != nil && d.Env.BanCfg.BehindProxy
	withAuth := func(h http.Handler) http.Handler { return secure(dash.Middleware(sameOrigin(behindProxy, h))) }

	// Auth endpoints. The login POST is the brute-force target (a session
	// exposes every stored key), so it sits behind the fail-to-ban gate.
	var login http.Handler = http.HandlerFunc(dash.LoginHandler)
	if d.FailBan != nil {
		login = d.FailBan.Guard(login)
	}
	mux.Handle("POST /dashboard/api/login", secure(login))
	mux.Handle("POST /dashboard/api/logout", secure(http.HandlerFunc(dash.LogoutHandler)))

	// Domain APIs.
	mux.Handle("GET /dashboard/api/providers", withAuth(http.HandlerFunc(api.listProviders)))
	mux.Handle("POST /dashboard/api/providers", withAuth(http.HandlerFunc(api.createProvider)))
	mux.Handle("GET /dashboard/api/providers/{id}", withAuth(http.HandlerFunc(api.getProvider)))
	mux.Handle("PUT /dashboard/api/providers/{id}", withAuth(http.HandlerFunc(api.updateProvider)))
	mux.Handle("DELETE /dashboard/api/providers/{id}", withAuth(http.HandlerFunc(api.deleteProvider)))
	mux.Handle("POST /dashboard/api/providers/{id}/test", withAuth(http.HandlerFunc(api.testProvider)))
	mux.Handle("PUT /dashboard/api/providers/{id}/toggle", withAuth(http.HandlerFunc(api.toggleProvider)))
	mux.Handle("POST /dashboard/api/models/list", withAuth(http.HandlerFunc(api.listUpstreamModels)))

	// Multi-account + model pool management.
	mux.Handle("POST /dashboard/api/providers/{id}/accounts", withAuth(http.HandlerFunc(api.addAccount)))
	mux.Handle("PUT /dashboard/api/providers/{id}/accounts/{acctId}", withAuth(http.HandlerFunc(api.updateAccount)))
	mux.Handle("DELETE /dashboard/api/providers/{id}/accounts/{acctId}", withAuth(http.HandlerFunc(api.deleteAccount)))
	mux.Handle("PUT /dashboard/api/providers/{id}/accounts", withAuth(http.HandlerFunc(api.replaceAccounts)))
	mux.Handle("GET /dashboard/api/providers/{id}/models", withAuth(http.HandlerFunc(api.listProviderModels)))
	mux.Handle("POST /dashboard/api/providers/{id}/models/fetch", withAuth(http.HandlerFunc(api.fetchProviderModels)))

	mux.Handle("GET /dashboard/api/proxies", withAuth(http.HandlerFunc(api.listProxies)))
	mux.Handle("POST /dashboard/api/proxies", withAuth(http.HandlerFunc(api.createProxy)))
	mux.Handle("PUT /dashboard/api/proxies/{id}", withAuth(http.HandlerFunc(api.updateProxy)))
	mux.Handle("DELETE /dashboard/api/proxies/{id}", withAuth(http.HandlerFunc(api.deleteProxy)))
	mux.Handle("POST /dashboard/api/proxies/{id}/test", withAuth(http.HandlerFunc(api.testProxy)))

	mux.Handle("GET /dashboard/api/combos", withAuth(http.HandlerFunc(api.listCombos)))
	mux.Handle("POST /dashboard/api/combos", withAuth(http.HandlerFunc(api.createCombo)))
	mux.Handle("PUT /dashboard/api/combos/{id}", withAuth(http.HandlerFunc(api.updateCombo)))
	mux.Handle("DELETE /dashboard/api/combos/{id}", withAuth(http.HandlerFunc(api.deleteCombo)))
	mux.Handle("POST /dashboard/api/combos/{id}/test", withAuth(http.HandlerFunc(api.testCombo)))
	mux.Handle("PUT /dashboard/api/combos/{id}/toggle", withAuth(http.HandlerFunc(api.toggleCombo)))

	mux.Handle("GET /dashboard/api/logs", withAuth(http.HandlerFunc(api.listLogs)))
	mux.Handle("GET /dashboard/api/logs/chart", withAuth(http.HandlerFunc(api.logsChart)))
	mux.Handle("GET /dashboard/api/logs/{id}", withAuth(http.HandlerFunc(api.getLog)))
	mux.Handle("POST /dashboard/api/logs/clear", withAuth(http.HandlerFunc(api.clearLogs)))

	mux.Handle("GET /dashboard/api/settings", withAuth(http.HandlerFunc(api.getSettings)))
	mux.Handle("PUT /dashboard/api/settings", withAuth(http.HandlerFunc(api.updateSettings)))

	mux.Handle("GET /dashboard/api/export", withAuth(http.HandlerFunc(api.export)))
	mux.Handle("POST /dashboard/api/import", withAuth(http.HandlerFunc(api.importSQL)))

	mux.Handle("GET /dashboard/api/health", withAuth(http.HandlerFunc(api.health)))
	mux.Handle("GET /dashboard/api/overview", withAuth(http.HandlerFunc(api.overview)))
	mux.Handle("GET /dashboard/api/endpoint", withAuth(http.HandlerFunc(api.endpointInfo)))

	// Static SPA + login page.
	mux.Handle("GET /dashboard/login", secure(http.HandlerFunc(serveLogin)))
	mux.Handle("GET /dashboard/", withAuth(http.HandlerFunc(serveSPA)))
}

type apiHandlers struct{ d *Deps }

// sameOrigin rejects a state-changing request whose Origin header names a
// different site. SameSite=Strict on the session cookie already blocks classic
// cross-site form/fetch CSRF, but it was the ONLY defense: this adds the standard
// backstop so an admin panel that is reachable over the internet — and whose
// session can read every stored upstream key — does not depend on a single
// browser-side mechanism. A request with no Origin at all is allowed: curl and
// the gateway's own tooling send none, and a browser that omits it cannot have
// been driven cross-site.
func sameOrigin(behindProxy bool, h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			h.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin != "" && origin != requestOrigin(r, behindProxy) {
			slog.Warn("rejected cross-origin dashboard request", "origin", origin, "path", r.URL.Path)
			writeErr(w, http.StatusForbidden, "cross-origin request rejected")
			return
		}
		h.ServeHTTP(w, r)
	})
}

// requestOrigin reconstructs this request's own origin (scheme://host). It
// honors the PaaS TLS terminator's X-Forwarded-Proto the same way endpointInfo
// does, and — when the deployment is behind a trusted proxy — X-Forwarded-Host
// too: a front proxy that rewrites Host to an internal name (without setting
// X-Forwarded-Host) otherwise made every mutating dashboard request fail its
// same-origin check with a 403, breaking the admin panel. XFH is only consulted
// behind a trusted proxy (TRUSTED_PROXY), because it is client-spoofable and the
// current ignore-XFH behavior is what makes the check CSRF-safe without one.
func requestOrigin(r *http.Request, behindProxy bool) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if p := r.Header.Get("X-Forwarded-Proto"); p != "" {
		scheme = strings.ToLower(strings.TrimSpace(strings.SplitN(p, ",", 2)[0]))
	}
	host := r.Host
	if behindProxy {
		if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
			host = strings.TrimSpace(strings.SplitN(fwd, ",", 2)[0])
		}
	}
	return scheme + "://" + host
}

// validateID constrains user-chosen provider/combo IDs. They appear in URLs, log
// filters and request bodies, so an unconstrained value (encoded slashes, quotes,
// "..") produced permanent oddities and, before the test bodies were built with
// a marshaller, could rewrite the JSON sent upstream.
func validateID(kind, id string) string {
	if id == "" {
		return kind + " id is required"
	}
	if len(id) > 64 {
		return kind + " id must be at most 64 characters"
	}
	for _, c := range id {
		ok := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == ':'
		if !ok {
			return fmt.Sprintf("invalid %s id %q: use only letters, digits, '-', '_', '.' and ':'", kind, id)
		}
	}
	return ""
}

// --- helpers ---

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// decodeJSON decodes a request body into v, bounding the body first. Without a
// cap, create/update provider/combo/account/proxy/settings handlers read
// unbounded bodies into memory (and, for import-shaped payloads, into the DB);
// login and import were already capped, so this closes the remaining handlers.
func decodeJSON(r *http.Request, v any) error {
	r.Body = http.MaxBytesReader(nil, r.Body, 8<<20)
	return json.NewDecoder(r.Body).Decode(v)
}

func (api *apiHandlers) reload() {
	if err := api.d.Reg.Reload(api.d.Store); err != nil {
		slog.Warn("registry reload after mutation failed", "err", err)
	}
}

// --- providers ---

type providerPayload struct {
	ID              string           `json:"id"`
	Display         string           `json:"display"`
	BaseURL         string           `json:"base_url"`
	AuthKey         string           `json:"auth_key"`
	Model           string           `json:"model"`
	Weight          int              `json:"weight"`
	Tags            []string         `json:"tags"`
	Enabled         bool             `json:"enabled"`
	ResponsesNative bool             `json:"responses_native"`
	Accounts        []config.Account `json:"accounts,omitempty"`
	TokenParamMode  string           `json:"token_param_mode,omitempty"`
}

func (pp providerPayload) toConfig() config.Provider {
	return config.Provider{
		ID: pp.ID, Display: pp.Display, BaseURL: pp.BaseURL, AuthKey: pp.AuthKey,
		Model: pp.Model, Weight: pp.Weight, Tags: pp.Tags, Enabled: pp.Enabled,
		ResponsesNative: pp.ResponsesNative, TokenParamMode: pp.TokenParamMode,
	}
}

func (api *apiHandlers) listProviders(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, api.d.Reg.ListAllProviders())
}

func (api *apiHandlers) getProvider(w http.ResponseWriter, r *http.Request) {
	p := api.d.Reg.GetProvider(r.PathValue("id"))
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	writeJSON(w, 200, p)
}

func (api *apiHandlers) createProvider(w http.ResponseWriter, r *http.Request) {
	var p providerPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if p.ID == "" || p.BaseURL == "" || p.Model == "" {
		writeErr(w, 400, "id, base_url and model are required")
		return
	}
	if msg := validateID("provider", p.ID); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	// A POST is a create: SaveProviderWithAccounts upserts, so without this a
	// duplicate ID silently overwrote a working provider AND replaced its whole
	// account pool, while still answering 201.
	if api.d.Reg.GetProvider(p.ID) != nil {
		writeErr(w, 409, "a provider with this id already exists")
		return
	}
	// A combo and a provider sharing an ID is unresolvable on /v1: the combo wins
	// and silently shadows the provider with no warning anywhere.
	if api.d.Reg.GetCombo(p.ID) != nil {
		writeErr(w, 409, "a combo already uses this id")
		return
	}
	if err := proxy.ValidateBaseURL(p.BaseURL, api.d.Env.AllowPrivateBaseURL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if p.Weight < 1 {
		p.Weight = 1
	}
	if err := validateTokenParamModes(p); err != "" {
		writeErr(w, 400, err)
		return
	}
	// Account pins are part of the client's payload, so a bad one is a request
	// error, not a server fault: answer 400 here instead of letting saveProvider
	// surface its internal check as a 500 (that check stays as a backstop for
	// the synthesized default-account path).
	if err := api.validateAccountProxies(p.Accounts); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := api.saveProvider(p); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 201, p)
}

// validateTokenParamModes rejects a typo'd token_param_mode instead of
// silently storing a value that smart mode will never recognize (see
// proxy.ValidTokenParamMode; only "", "max_tokens", "max_completion_tokens").
func validateTokenParamModes(p providerPayload) string {
	if !proxy.ValidTokenParamMode(p.TokenParamMode) {
		return fmt.Sprintf("invalid token_param_mode %q on provider: must be \"\", \"max_tokens\", or \"max_completion_tokens\"", p.TokenParamMode)
	}
	for _, a := range p.Accounts {
		if !proxy.ValidTokenParamMode(a.TokenParamMode) {
			return fmt.Sprintf("invalid token_param_mode %q on account %q", a.TokenParamMode, a.Label)
		}
	}
	return ""
}

// saveProvider persists the provider row and its account pool atomically. The
// account set follows the old syncAccounts rules: supplied accounts win; when
// none are supplied, a legacy AuthKey synthesizes a default account only if the
// provider has no accounts yet (keeps first-time single-key creation and
// imported legacy dumps working without the UI knowing about accounts).
func (api *apiHandlers) saveProvider(p providerPayload) error {
	out := make([]config.Account, 0, len(p.Accounts))
	for _, a := range p.Accounts {
		if a.AuthKey == "" {
			continue
		}
		if a.ID == "" {
			a.ID = p.ID + ":" + shortID()
		}
		a.ProviderID = p.ID
		if a.Weight < 1 {
			a.Weight = 1
		}
		out = append(out, a)
	}
	if len(out) == 0 {
		existing, err := api.d.Store.GetProvider(p.ID)
		if err != nil {
			return err
		}
		if existing == nil || len(existing.Accounts) > 0 || p.AuthKey == "" {
			// No account changes wanted → provider-only upsert.
			return api.d.Store.UpsertProvider(p.toConfig())
		}
		out = []config.Account{{
			ID: p.ID + ":" + shortID(), ProviderID: p.ID,
			Label: "default", AuthKey: p.AuthKey, Enabled: true, Weight: 1,
		}}
	}
	if err := api.validateAccountProxies(out); err != nil {
		return err
	}
	return api.d.Store.SaveProviderWithAccounts(p.toConfig(), out)
}

func (api *apiHandlers) updateProvider(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if api.d.Reg.GetProvider(id) == nil {
		writeErr(w, 404, "not found")
		return
	}
	var p providerPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	p.ID = id
	// Same required-field validation as create: saving a provider without
	// base_url/model would silently break its endpoint.
	if p.BaseURL == "" || p.Model == "" {
		writeErr(w, 400, "base_url and model are required")
		return
	}
	if err := proxy.ValidateBaseURL(p.BaseURL, api.d.Env.AllowPrivateBaseURL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if p.Weight < 1 {
		p.Weight = 1
	}
	if err := validateTokenParamModes(p); err != "" {
		writeErr(w, 400, err)
		return
	}
	// Same as create: a bad account pin is a 400, not saveProvider's 500.
	if err := api.validateAccountProxies(p.Accounts); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := api.saveProvider(p); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, p)
}

// --- proxy pool ---

type proxyPayload struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	URL     string `json:"url"`
	Enabled bool   `json:"enabled"`
}

// proxyRow is the dashboard-facing pool entry: the stored config plus its
// passive liveness (see registry.HealthTracker proxy methods). Status is one
// of "alive" (a response arrived through it), "dead" (transport failure, still
// cooling down), or "unknown" (never tried since restart — not a verdict).
func (api *apiHandlers) listProxies(w http.ResponseWriter, r *http.Request) {
	type proxyRow struct {
		config.ProxyEntry
		Status     string `json:"status"`
		Failures   int    `json:"failures"`
		CooldownMs int64  `json:"cooldown_ms"`
	}
	out := []proxyRow{}
	for _, e := range api.d.Reg.ListAllProxies() {
		failures, avail, ms, seen := api.d.Reg.Health().ProxyStatus(e.ID)
		status := "unknown"
		if seen {
			status = "alive"
			if !avail {
				status = "dead"
			}
		}
		out = append(out, proxyRow{ProxyEntry: e, Status: status, Failures: failures, CooldownMs: ms})
	}
	writeJSON(w, 200, out)
}

// getProxyEntry finds one pool entry by ID, or nil. There's no dedicated
// registry accessor (mirroring GetProvider/GetCombo) since the pool is small
// and only the dashboard needs single-entry lookups; ListAllProxies already
// takes the registry lock.
func (api *apiHandlers) getProxyEntry(id string) *config.ProxyEntry {
	for _, e := range api.d.Reg.ListAllProxies() {
		if e.ID == id {
			return &e
		}
	}
	return nil
}

// createProxy adds a new pool entry with a server-generated ID: unlike
// providers/combos, proxy entries have no natural user-facing identifier, so
// (unlike createProvider/createCombo) the ID is never taken from the request
// body — unconditionally discarding any client-supplied "id" keeps a POST
// from ever being able to silently overwrite an existing entry.
func (api *apiHandlers) createProxy(w http.ResponseWriter, r *http.Request) {
	var p proxyPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	p.URL = strings.TrimSpace(p.URL)
	if err := proxy.ValidateProxyURL(p.URL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	p.ID = "px-" + shortID()
	// New entries go on the end, keeping the pool in a stable, user-visible
	// rotation order.
	pos := 0
	for _, existing := range api.d.Reg.ListAllProxies() {
		pos = existing.Position + 1
	}
	entry := config.ProxyEntry{ID: p.ID, Label: p.Label, URL: p.URL, Enabled: p.Enabled, Position: pos}
	if err := api.d.Store.UpsertProxy(entry); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 201, entry)
}

// updateProxy edits an existing pool entry in place, preserving its position.
// Mirrors updateProvider/updateCombo: a PUT to an ID that doesn't exist is a
// 404, not a silent insert under a client-chosen path segment.
func (api *apiHandlers) updateProxy(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	existing := api.getProxyEntry(id)
	if existing == nil {
		writeErr(w, 404, "not found")
		return
	}
	var p proxyPayload
	if err := decodeJSON(r, &p); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	p.URL = strings.TrimSpace(p.URL)
	if err := proxy.ValidateProxyURL(p.URL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	entry := config.ProxyEntry{ID: id, Label: p.Label, URL: p.URL, Enabled: p.Enabled, Position: existing.Position}
	if err := api.d.Store.UpsertProxy(entry); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, entry)
}

func (api *apiHandlers) deleteProxy(w http.ResponseWriter, r *http.Request) {
	if api.getProxyEntry(r.PathValue("id")) == nil {
		writeErr(w, 404, "not found")
		return
	}
	if err := api.d.Store.DeleteProxy(r.PathValue("id")); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// proxyProbeURL is what the Test button fetches THROUGH a pool entry: a tiny,
// auth-free, anycast endpoint whose key=value trace body includes ip= — so the
// result shows not just "it works" but WHICH exit IP the entry leaves from.
var proxyProbeURL = "https://www.cloudflare.com/cdn-cgi/trace"

// testProxy probes one pool entry with its real client (same dial path as
// dispatch) and reports reachability, latency, and the exit IP. Never touches
// passive health — see proxy.Proxy.TestProxyEntry.
func (api *apiHandlers) testProxy(w http.ResponseWriter, r *http.Request) {
	entry := api.getProxyEntry(r.PathValue("id"))
	if entry == nil {
		writeErr(w, 404, "not found")
		return
	}
	if api.d.Proxy == nil {
		writeErr(w, 500, "egress stack not wired")
		return
	}
	writeJSON(w, 200, api.d.Proxy.TestProxyEntry(*entry, proxyProbeURL, 10*time.Second))
}

// deleteProvider 404s on an unknown id rather than reporting a successful delete
// of nothing. Mirrors the PUT handlers, and matters because the SPA cannot tell
// the difference otherwise — a delete aimed at the wrong id looked like a success
// at every layer.
func (api *apiHandlers) deleteProvider(w http.ResponseWriter, r *http.Request) {
	if api.d.Reg.GetProvider(r.PathValue("id")) == nil {
		writeErr(w, 404, "not found")
		return
	}
	if err := api.d.Store.DeleteProvider(r.PathValue("id")); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// toggleProvider flips ONLY the enabled flag of one provider via a dedicated
// single-column store call. The one-click toggle previously PUT the full
// provider snapshot back: any unrelated validation failure on that snapshot
// (bad base_url, stale model, a sibling account's proxy pin) blocked the toggle,
// and the page-load snapshot round-tripped over keys edited elsewhere. This
// path validates nothing but the flag itself.
func (api *apiHandlers) toggleProvider(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if api.d.Reg.GetProvider(id) == nil {
		writeErr(w, 404, "not found")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	// Pointer + nil check: a plain bool would treat an omitted field as false
	// and silently disable the provider.
	if err := decodeJSON(r, &req); err != nil || req.Enabled == nil {
		writeErr(w, 400, `body must be {"enabled":bool}`)
		return
	}
	found, err := api.d.Store.SetProviderEnabled(id, *req.Enabled)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "not found")
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "updated"})
}

// testBody builds the probe request sent through the proxy pipeline. Marshalled,
// never concatenated: a provider/combo id containing a quote used to inject
// arbitrary keys into this JSON (including "stream" and a larger "max_tokens",
// defeating the deliberately minimal probe).
func testBody(model string) string {
	b, err := json.Marshal(map[string]any{
		"model":      model,
		"messages":   []map[string]string{{"role": "user", "content": "ping"}},
		"max_tokens": 1,
		"stream":     false,
	})
	if err != nil {
		return `{}`
	}
	return string(b)
}

// testProvider sends a minimal chat-completions through the proxy pipeline.
func (api *apiHandlers) testProvider(w http.ResponseWriter, r *http.Request) {
	p := api.d.Reg.GetProvider(r.PathValue("id"))
	if p == nil {
		writeErr(w, 404, "not found")
		return
	}
	res := api.runTest(testBody(p.ID), registry.EndpointChatCompletions)
	writeJSON(w, 200, res)
}

func (api *apiHandlers) testCombo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if api.d.Reg.GetCombo(id) == nil {
		writeErr(w, 404, "not found")
		return
	}
	res := api.runTest(testBody(id), registry.EndpointChatCompletions)
	writeJSON(w, 200, res)
}

// toggleCombo is the combo twin of toggleProvider: flip only the enabled flag,
// never the full member list (which the registry may validate against data
// that changed since the page loaded).
func (api *apiHandlers) toggleCombo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if api.d.Reg.GetCombo(id) == nil {
		writeErr(w, 404, "not found")
		return
	}
	var req struct {
		Enabled *bool `json:"enabled"`
	}
	if err := decodeJSON(r, &req); err != nil || req.Enabled == nil {
		writeErr(w, 400, `body must be {"enabled":bool}`)
		return
	}
	found, err := api.d.Store.SetComboEnabled(id, *req.Enabled)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "not found")
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "updated"})
}

type testResult struct {
	Status       int    `json:"status"`
	LatencyMs    int64  `json:"latency_ms"`
	ProviderUsed string `json:"provider_used,omitempty"`
	Error        string `json:"error,omitempty"`
}

// runTest drives a real request through the whole proxy pipeline, so it records
// health, can trigger smart heals, and writes a request_log row exactly like
// live traffic. That fidelity is the point of the button, but it does mean a test
// against a rate-limited key puts that key into cooldown for real.
//
// ProviderUsed is recovered from the log row the request just wrote — for a combo
// test "which member actually served this" is the single most useful result, and
// it was previously declared and never filled in.
func (api *apiHandlers) runTest(body string, endpoint string) testResult {
	req, err := http.NewRequest("POST", "http://internal"+proxyPathFor(endpoint), strings.NewReader(body))
	if err != nil {
		return testResult{Error: err.Error()}
	}
	req.Header.Set("Content-Type", "application/json")
	rec := newCapture()
	start := time.Now()
	api.d.Proxy.ServeHTTP(rec, req, endpoint)
	lat := time.Since(start).Milliseconds()
	res := testResult{Status: rec.status(), LatencyMs: lat, Error: rec.errorString()}
	// Log writes are fire-and-forget; drain them so the row is queryable.
	api.d.Proxy.WaitLogs()
	if rows, err := api.d.Store.QueryLogs(config.LogFilter{Limit: 1}); err == nil && len(rows) == 1 {
		res.ProviderUsed = rows[0].ProviderUsed
	}
	return res
}

// listUpstreamModels queries {base_url}/models (base is the full OpenAI-compatible
// root) and returns the model IDs so the SPA can populate a dropdown in Add Provider.
func (api *apiHandlers) listUpstreamModels(w http.ResponseWriter, r *http.Request) {
	var req struct {
		BaseURL string `json:"base_url"`
		AuthKey string `json:"auth_key"`
	}
	if err := decodeJSON(r, &req); err != nil || req.BaseURL == "" {
		writeErr(w, 400, "base_url required")
		return
	}
	// This endpoint dispatches to a caller-supplied URL and echoes the upstream
	// response back, so an unvalidated base_url is a network probe with a
	// convenient oracle. Same validation as saving a provider.
	if err := proxy.ValidateBaseURL(req.BaseURL, api.d.Env.AllowPrivateBaseURL); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	ids, err := fetchModelIDs(req.BaseURL, req.AuthKey, api.d.Env.AllowPrivateBaseURL)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"models": ids})
}

// fetchModelIDs GETs {baseURL}/models and returns the sorted model IDs.
// Shared by the ad-hoc models/list endpoint and the provider-pool fetcher.
//
// ValidateBaseURL only ever sees the FIRST URL: the default http.Client then
// follows redirects silently, so an upstream answering 302 to a private
// address turned the SSRF guard into a one-time check. CheckRedirect re-runs
// the same rule on scheme://host of every hop (the dial target — path and
// query are irrelevant) and errors to stop the chain; the hop cap bounds
// redirect loops the validator cannot catch.
func fetchModelIDs(baseURL, authKey string, allowPrivate bool) ([]string, error) {
	url := proxy.BuildUpstreamURL(baseURL, "/models")
	httpReq, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	if authKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+authKey)
	}
	httpReq.Header.Set("Accept", "application/json")
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 5 {
				return fmt.Errorf("stopped after 5 redirects")
			}
			if err := proxy.ValidateBaseURL(req.URL.Scheme+"://"+req.URL.Host, allowPrivate); err != nil {
				return fmt.Errorf("redirect to %s rejected: %w", req.URL.Scheme+"://"+req.URL.Host, err)
			}
			return nil
		},
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("upstream unreachable: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 512 bytes is plenty to identify the failure without turning the error
		// (surfaced verbatim to the dashboard user) into a 4 KiB echo of an
		// attacker-controlled upstream body.
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return nil, fmt.Errorf("upstream returned %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var parsed struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err := json.Unmarshal(body, &parsed); err != nil {
		return nil, fmt.Errorf("upstream did not return a models list: %w", err)
	}
	ids := make([]string, 0, len(parsed.Data))
	for _, m := range parsed.Data {
		if m.ID != "" {
			ids = append(ids, m.ID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// --- provider accounts & models ---

// validateAccountProxies rejects an account pinning a proxy that isn't in the
// pool. Without this a typo'd or stale proxy_id saves fine and then silently
// skips the key at every dispatch ("pinned proxy not in pool") — a config typo
// should fail loudly at save time instead.
func (api *apiHandlers) validateAccountProxies(accounts []config.Account) error {
	for _, a := range accounts {
		if a.ProxyID == "" {
			continue
		}
		if _, ok := api.d.Reg.ProxyByID(a.ProxyID); !ok {
			return fmt.Errorf("account %q pins proxy %q which is not in the proxy pool", a.Label, a.ProxyID)
		}
	}
	return nil
}

// addAccount appends one account to a provider. AuthKey is required.
func (api *apiHandlers) addAccount(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	p, err := api.d.Store.GetProvider(pid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "provider not found")
		return
	}
	var req struct {
		Label   string `json:"label"`
		AuthKey string `json:"auth_key"`
		Model   string `json:"model"`
		// Pointer: omitted must default to ENABLED, not Go's zero-value false —
		// a client that doesn't send the field used to create a dead key.
		Enabled *bool  `json:"enabled"`
		Weight  int    `json:"weight"`
		ProxyID string `json:"proxy_id"`
	}
	if err := decodeJSON(r, &req); err != nil || req.AuthKey == "" {
		writeErr(w, 400, "auth_key required")
		return
	}
	accounts := append([]config.Account{}, p.Accounts...)
	if req.Weight < 1 {
		req.Weight = 1
	}
	enabled := req.Enabled == nil || *req.Enabled
	newAcct := config.Account{
		ID: pid + ":" + shortID(), ProviderID: pid, Label: req.Label,
		AuthKey: req.AuthKey, Model: req.Model, Enabled: enabled, Weight: req.Weight,
		ProxyID: req.ProxyID,
	}
	if err := api.validateAccountProxies([]config.Account{newAcct}); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	accounts = append(accounts, newAcct)
	if err := api.d.Store.ReplaceAccounts(pid, accounts); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 201, map[string]string{"status": "added"})
}

// accountPayload wraps config.Account for JSON decoding on the bulk write
// path: "enabled" must decode through a *bool so an OMITTED field defaults to
// true. Decoding straight into config.Account maps missing to Go's zero value
// (false), silently disabling every key in the round-tripped pool. The outer
// field sits at a shallower depth than the promoted config.Account.Enabled, so
// encoding/json resolves the duplicate name in its favor.
type accountPayload struct {
	config.Account
	Enabled *bool `json:"enabled"`
}

// toAccount merges the wrapper back into a storable account.
func (a accountPayload) toAccount() config.Account {
	out := a.Account
	out.Enabled = a.Enabled == nil || *a.Enabled
	return out
}

// replaceAccounts swaps the entire account pool (used by the UI save).
func (api *apiHandlers) replaceAccounts(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	existing, err := api.d.Store.GetProvider(pid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if existing == nil {
		writeErr(w, 404, "provider not found")
		return
	}
	var req struct {
		Accounts []accountPayload `json:"accounts"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	out := make([]config.Account, 0, len(req.Accounts))
	for _, a := range req.Accounts {
		acct := a.toAccount()
		if acct.AuthKey == "" {
			continue
		}
		if acct.ID == "" {
			acct.ID = pid + ":" + shortID()
		}
		acct.ProviderID = pid
		if acct.Weight < 1 {
			acct.Weight = 1
		}
		// Same guard as every other account write path: a typo'd mode is stored
		// but never matched by smart rotation, so the key silently keeps the
		// provider default forever.
		if !proxy.ValidTokenParamMode(acct.TokenParamMode) {
			writeErr(w, 400, fmt.Sprintf("invalid token_param_mode %q on account %q: must be \"\", \"max_tokens\", or \"max_completion_tokens\"", acct.TokenParamMode, acct.Label))
			return
		}
		out = append(out, acct)
	}
	if err := api.validateAccountProxies(out); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	if err := api.d.Store.ReplaceAccounts(pid, out); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "saved"})
}

// updateAccount flips one saved account's enabled flag and/or egress pin in one
// click, without going through the full provider form — the quick per-key
// Disable button. Omitted fields leave the account untouched.
//
// The write goes through Store.UpdateAccountFields (a single-row UPDATE)
// instead of the old GetProvider → mutate → ReplaceAccounts cycle: two
// concurrent toggles each wrote back the account list as THEY read it, losing
// each other's change or resurrecting a key deleted in between, and a stale
// pin on an unrelated sibling account blocked this account's toggle.
func (api *apiHandlers) updateAccount(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	acctID := r.PathValue("acctId")
	var req struct {
		Enabled *bool   `json:"enabled"`
		ProxyID *string `json:"proxy_id"`
	}
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	// UpdateAccountFields errors on a no-op update, so answer the empty body
	// cleanly instead of surfacing that as a 500.
	if req.Enabled == nil && req.ProxyID == nil {
		writeErr(w, 400, "nothing to update: set enabled and/or proxy_id")
		return
	}
	var proxyID *string
	if req.ProxyID != nil {
		pin := strings.TrimSpace(*req.ProxyID)
		proxyID = &pin
		// Only THIS account's pin is validated: a stale sibling pin must not
		// block the toggle (the whole-pool check stays on the bulk write paths).
		if pin != "" {
			if _, ok := api.d.Reg.ProxyByID(pin); !ok {
				writeErr(w, 400, fmt.Sprintf("account %q pins proxy %q which is not in the proxy pool", acctID, pin))
				return
			}
		}
	}
	found, err := api.d.Store.UpdateAccountFields(pid, acctID, req.Enabled, proxyID)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if !found {
		writeErr(w, 404, "account not found")
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "updated"})
}

// deleteAccount removes one account by ID.
func (api *apiHandlers) deleteAccount(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	acctID := r.PathValue("acctId")
	p, err := api.d.Store.GetProvider(pid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "provider not found")
		return
	}
	kept := []config.Account{}
	for _, a := range p.Accounts {
		if a.ID != acctID {
			kept = append(kept, a)
		}
	}
	if err := api.d.Store.ReplaceAccounts(pid, kept); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// listProviderModels returns the stored fetched pool.
func (api *apiHandlers) listProviderModels(w http.ResponseWriter, r *http.Request) {
	p, err := api.d.Store.GetProvider(r.PathValue("id"))
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "provider not found")
		return
	}
	writeJSON(w, 200, map[string]any{"models": p.Models})
}

// fetchProviderModels pulls the live /models list using the provider's first
// enabled account (or its legacy key) and persists it to provider_models.
func (api *apiHandlers) fetchProviderModels(w http.ResponseWriter, r *http.Request) {
	pid := r.PathValue("id")
	p, err := api.d.Store.GetProvider(pid)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if p == nil {
		writeErr(w, 404, "provider not found")
		return
	}
	auth := p.AuthKey
	for _, a := range p.Accounts {
		if a.Enabled {
			auth = a.AuthKey
			break
		}
	}
	ids, err := fetchModelIDs(p.BaseURL, auth, api.d.Env.AllowPrivateBaseURL)
	if err != nil {
		writeErr(w, 502, err.Error())
		return
	}
	if err := api.d.Store.ReplaceModels(pid, ids); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]any{"models": ids})
}

// shortID returns a short random hex suffix for account IDs.
func shortID() string {
	var b [6]byte
	_, _ = crand.Read(b[:])
	return fmt.Sprintf("%x", b[:])
}

// proxyPathFor builds the client-facing path ("/v1/chat/completions" etc.) for a
// synthetic in-memory request through the same mux the real API uses. These are
// gateway routes, NOT upstream paths, so they always stay versioned at /v1.
func proxyPathFor(endpoint string) string {
	switch endpoint {
	case registry.EndpointResponses:
		return "/v1/responses"
	case registry.EndpointCompletions:
		return "/v1/completions"
	default:
		return "/v1/chat/completions"
	}
}

// capture implements http.ResponseWriter for in-memory test calls.
type capture struct {
	header http.Header
	code   int
	buf    []byte
}

func newCapture() *capture                     { return &capture{header: http.Header{}, code: 200} }
func (c *capture) Header() http.Header         { return c.header }
func (c *capture) WriteHeader(code int)        { c.code = code }
func (c *capture) Write(b []byte) (int, error) { c.buf = append(c.buf, b...); return len(b), nil }
func (c *capture) status() int                 { return c.code }
func (c *capture) errorString() string {
	if c.code < 400 {
		return ""
	}
	var e struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(c.buf, &e) == nil && e.Error.Message != "" {
		return e.Error.Message
	}
	return string(c.buf)
}

// Flush exists so capture satisfies http.Flusher if needed.
func (c *capture) Flush() {}

// --- combos ---

// comboMemberPayload is one provider(+key)+model binding in a combo. AccountID
// pins the member to one API key of the provider ("" = rotate across its keys).
type comboMemberPayload struct {
	ProviderID     string `json:"provider_id"`
	AccountID      string `json:"account_id"`
	Model          string `json:"model"`
	TokenParamMode string `json:"token_param_mode,omitempty"`
}

type comboPayload struct {
	ID          string               `json:"id"`
	DisplayName string               `json:"display_name"`
	Rotation    string               `json:"rotation"`
	Members     []comboMemberPayload `json:"members"`
	Enabled     bool                 `json:"enabled"`
}

func (cp comboPayload) toConfig() config.Combo {
	members := make([]config.ComboMember, 0, len(cp.Members))
	for _, m := range cp.Members {
		if m.ProviderID == "" {
			continue
		}
		members = append(members, config.ComboMember{ProviderID: m.ProviderID, AccountID: m.AccountID, Model: m.Model, TokenParamMode: m.TokenParamMode})
	}
	return config.Combo{
		ID: cp.ID, DisplayName: cp.DisplayName, Rotation: config.RotationPolicy(cp.Rotation),
		Members: members, Enabled: cp.Enabled,
	}
}

func (api *apiHandlers) listCombos(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, api.d.Reg.ListAllCombos())
}

func (api *apiHandlers) createCombo(w http.ResponseWriter, r *http.Request) {
	var c comboPayload
	if err := decodeJSON(r, &c); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	if c.ID == "" {
		writeErr(w, 400, "id required")
		return
	}
	if msg := validateID("combo", c.ID); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	// UpsertCombo upserts, so a duplicate POST silently replaced an existing
	// combo's whole member list while answering 201.
	if api.d.Reg.GetCombo(c.ID) != nil {
		writeErr(w, 409, "a combo with this id already exists")
		return
	}
	// A combo shadows a same-ID provider on /v1 with no warning anywhere.
	if api.d.Reg.GetProvider(c.ID) != nil {
		writeErr(w, 409, "a provider already uses this id")
		return
	}
	if c.Rotation == "" {
		c.Rotation = string(config.RoundRobin)
	}
	if err := api.validateCombo(c); err != "" {
		writeErr(w, 400, err)
		return
	}
	if err := api.d.Store.UpsertCombo(c.toConfig()); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 201, c)
}

func (api *apiHandlers) updateCombo(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if api.d.Reg.GetCombo(id) == nil {
		writeErr(w, 404, "not found")
		return
	}
	var c comboPayload
	if err := decodeJSON(r, &c); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	c.ID = id
	if err := api.validateCombo(c); err != "" {
		writeErr(w, 400, err)
		return
	}
	if err := api.d.Store.UpsertCombo(c.toConfig()); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, c)
}

// validateCombo enforces the multi-account contract: every member provider exists,
// any pinned account belongs to that provider, and any explicitly-chosen member
// model belongs to that provider's fetched pool (empty model = provider default,
// always allowed). This prevents a combo from silently pointing at a key/model the
// upstream doesn't expose — and keeps bogus pins from surfacing later as opaque
// SQLite FK violations on insert.
func (api *apiHandlers) validateCombo(c comboPayload) string {
	// The rotation enum must be one of the four known policies: any other string
	// silently fell back to round-robin at request time (retry.go), so a typo
	// looked accepted in the UI while behaving as something else entirely.
	switch config.RotationPolicy(c.Rotation) {
	case config.RoundRobin, config.WeightedRoundRobin, config.Priority, config.Random:
	case "":
		// handled by callers defaulting to round-robin before validation
	default:
		return fmt.Sprintf("invalid rotation %q: must be one of %q, %q, %q, %q",
			c.Rotation, config.RoundRobin, config.WeightedRoundRobin, config.Priority, config.Random)
	}
	for _, m := range c.Members {
		p := api.d.Reg.GetProvider(m.ProviderID)
		if p == nil {
			return "unknown provider in members: " + m.ProviderID
		}
		if !proxy.ValidTokenParamMode(m.TokenParamMode) {
			return fmt.Sprintf("invalid token_param_mode %q on member for provider %q", m.TokenParamMode, m.ProviderID)
		}
		if m.AccountID != "" {
			found := false
			for _, a := range p.Accounts {
				if a.ID == m.AccountID {
					found = true
					break
				}
			}
			if !found {
				if len(p.Accounts) == 0 {
					return fmt.Sprintf("member pins account %q but provider %q has no accounts", m.AccountID, m.ProviderID)
				}
				return fmt.Sprintf("unknown account %q on provider %q", m.AccountID, m.ProviderID)
			}
		}
		if m.Model == "" {
			continue
		}
		known := false
		for _, pm := range p.Models {
			if pm == m.Model {
				known = true
				break
			}
		}
		if !known && len(p.Models) > 0 {
			return fmt.Sprintf("model %q not in provider %q fetched pool", m.Model, p.ID)
		}
	}
	return ""
}

func (api *apiHandlers) deleteCombo(w http.ResponseWriter, r *http.Request) {
	if api.d.Reg.GetCombo(r.PathValue("id")) == nil {
		writeErr(w, 404, "not found")
		return
	}
	if err := api.d.Store.DeleteCombo(r.PathValue("id")); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "deleted"})
}

// --- logs ---

func (api *apiHandlers) listLogs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	f := config.LogFilter{
		ProviderID: q.Get("provider"),
		Endpoint:   q.Get("endpoint"),
		// Clamp the page size: rows carry 4 KiB-truncated payloads, so an
		// unbounded limit lets one request pull the entire log (and its
		// payloads) into memory.
		Limit:  min(max(atoi(q.Get("limit"), 50), 1), 500),
		Offset: max(atoi(q.Get("offset"), 0), 0),
	}
	if q.Get("errors_only") == "1" || q.Get("errors_only") == "true" {
		f.ErrorsOnly = true
	}
	if v := q.Get("since"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			f.Since = t.Unix()
		}
	}
	if v := q.Get("until"); v != "" {
		if t, err := time.Parse(time.RFC3339, v); err == nil {
			f.Until = t.Unix()
		}
	}
	entries, err := api.d.Store.QueryLogs(f)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	total, err := api.d.Store.CountLogs(f)
	if err != nil {
		// Keep serving the page of rows, but don't present a misleading total.
		slog.Warn("log count failed", "err", err)
		total = -1
	}
	writeJSON(w, 200, map[string]any{"items": entries, "total": total, "limit": f.Limit, "offset": f.Offset})
}

func (api *apiHandlers) logsChart(w http.ResponseWriter, r *http.Request) {
	// Clamp like listLogs: a negative value put the cutoff in the FUTURE, so the
	// chart came back empty with no error to explain it, and a huge one scanned
	// the whole table for the same empty result.
	hours := min(max(atoi(r.URL.Query().Get("hours"), 24), 1), 24*90)
	data, err := api.d.Store.RequestsPerHour(hours)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, data)
}

func (api *apiHandlers) getLog(w http.ResponseWriter, r *http.Request) {
	idStr := r.PathValue("id")
	if idStr == "" {
		writeErr(w, 400, "id required")
		return
	}
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		writeErr(w, 400, "invalid id")
		return
	}
	entry, err := api.d.Store.GetLog(id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	if entry == nil {
		writeErr(w, 404, "log entry not found")
		return
	}
	writeJSON(w, 200, entry)
}

func (api *apiHandlers) clearLogs(w http.ResponseWriter, r *http.Request) {
	n, err := api.d.Store.ClearLogs()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"status": "cleared", "deleted": n})
}

func atoi(s string, fallback int) int {
	if s == "" {
		return fallback
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return fallback
	}
	return n
}

// --- settings ---

func (api *apiHandlers) getSettings(w http.ResponseWriter, r *http.Request) {
	all, err := api.d.Store.AllSettings()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	// Reserved runtime state (failban:state = banned IPs + failure timestamps,
	// potentially 10k entries) is gateway bookkeeping, not configuration — do not
	// echo it to the browser.
	for k := range all {
		if store.IsReservedSetting(k) {
			delete(all, k)
		}
	}
	// Ensure defaults present for the UI.
	for _, k := range []string{"health.cooldown", "health.error_codes", "log.retention_days"} {
		if _, ok := all[k]; !ok {
			all[k] = ""
		}
	}
	// Mask the API key display; we surface only a derived hint.
	all["_gateway_api_key_masked"] = mask(api.d.Env.APIKey)
	writeJSON(w, 200, all)
}

func mask(s string) string {
	if len(s) <= 8 {
		return strings.Repeat("•", len(s))
	}
	return s[:4] + strings.Repeat("•", len(s)-8) + s[len(s)-4:]
}

// endpointInfo returns the full public-facing v1 base URL for this gateway
// (scheme + host from the request) and the real API key, so the SPA can offer
// one-click copy. Gated by session auth — anyone reaching it is already an admin.
func (api *apiHandlers) endpointInfo(w http.ResponseWriter, r *http.Request) {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	host := r.Host
	if fwd := r.Header.Get("X-Forwarded-Host"); fwd != "" {
		host = fwd
	}
	base := scheme + "://" + host + "/v1"
	writeJSON(w, 200, map[string]string{
		"base_url": base,
		"api_key":  api.d.Env.APIKey,
	})
}

// writableSettings are the keys the dashboard may set. Without an allowlist any
// key/value was accepted, including the reserved "failban:state" — a PUT could
// wipe the persisted brute-force ban state that guards the login page.
var writableSettings = map[string]bool{
	"health.cooldown":    true,
	"health.error_codes": true,
	"log.retention_days": true,
}

func (api *apiHandlers) updateSettings(w http.ResponseWriter, r *http.Request) {
	var m map[string]string
	if err := decodeJSON(r, &m); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	for k, v := range m {
		if !writableSettings[k] {
			writeErr(w, 400, fmt.Sprintf("setting %q is not writable", k))
			return
		}
		// Validate here rather than relying on the readers' silent fallbacks, so a
		// typo is reported instead of quietly ignored at load time.
		switch k {
		case "health.cooldown", "log.retention_days":
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n <= 0 {
				writeErr(w, 400, fmt.Sprintf("%s must be a positive integer, got %q", k, v))
				return
			}
		case "health.error_codes":
			for _, part := range strings.Split(v, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				if n, err := strconv.Atoi(part); err != nil || n < 100 || n > 599 {
					writeErr(w, 400, fmt.Sprintf("health.error_codes must be comma-separated HTTP status codes, got %q", part))
					return
				}
			}
		}
	}
	// One transaction: a per-key loop left an unpredictable subset committed when a
	// later key failed while the UI reported that nothing was saved.
	if err := api.d.Store.SetSettings(m); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "saved"})
}

// --- export/import ---

func (api *apiHandlers) export(w http.ResponseWriter, r *http.Request) {
	out, err := api.d.Store.ExportSQL()
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	w.Header().Set("Content-Type", "application/sql")
	w.Header().Set("Content-Disposition", "attachment; filename=gateway-export-"+time.Now().Format("2006-01-02")+".sql")
	_, _ = w.Write([]byte(out))
}

func (api *apiHandlers) importSQL(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8<<20))
	if err != nil {
		writeErr(w, 400, "could not read body")
		return
	}
	if err := api.d.Store.ImportSQL(string(body)); err != nil {
		if store.IsValidation(err) {
			writeErr(w, 400, err.Error())
		} else {
			writeErr(w, 500, err.Error())
		}
		return
	}
	// Self-heal legacy v1 dumps: synthesize default accounts/model entries where the
	// dump only carried providers.auth_key/model (it predates the account pool).
	// ImportSQL has ALREADY committed at this point, so the request context must
	// not be able to cancel the finalize: a client disconnect mid-import used to
	// leave the DB replaced but the registry stale, while reporting failure.
	if err := api.d.Store.FinalizeImport(context.Background()); err != nil {
		writeErr(w, 500, "finalize import: "+err.Error())
		return
	}
	api.reload()
	writeJSON(w, 200, map[string]string{"status": "imported"})
}

// --- health / overview ---

func (api *apiHandlers) health(w http.ResponseWriter, r *http.Request) {
	snaps := api.d.Reg.Health().Snapshot()
	// Enrich with display names.
	byID := map[string]*config.Provider{}
	for _, p := range api.d.Reg.ListAllProviders() {
		byID[p.ID] = p
	}
	type row struct {
		config.HealthSnapshot
		Display string `json:"display"`
		Enabled bool   `json:"enabled"`
	}
	out := []row{}
	// Include providers with no health record too.
	seen := map[string]bool{}
	for _, s := range snaps {
		seen[s.ProviderID] = true
		rw := row{HealthSnapshot: s}
		if p, ok := byID[s.ProviderID]; ok {
			rw.Display = p.Display
			rw.Enabled = p.Enabled
		}
		out = append(out, rw)
	}
	for _, p := range api.d.Reg.ListAllProviders() {
		if !seen[p.ID] {
			out = append(out, row{
				HealthSnapshot: config.HealthSnapshot{ProviderID: p.ID, Available: true},
				Display:        p.Display,
				Enabled:        p.Enabled,
			})
		}
	}
	writeJSON(w, 200, out)
}

func (api *apiHandlers) overview(w http.ResponseWriter, r *http.Request) {
	provs := api.d.Reg.ListAllProviders()
	combos := api.d.Reg.ListAllCombos()
	today, err := api.d.Store.CountLogsToday()
	if err != nil {
		slog.Warn("count today", "err", err)
	}
	enabledProvs := 0
	for _, p := range provs {
		if p.Enabled {
			enabledProvs++
		}
	}
	enabledCombos := 0
	for _, c := range combos {
		if c.Enabled {
			enabledCombos++
		}
	}
	writeJSON(w, 200, map[string]any{
		"providers_total":   len(provs),
		"providers_enabled": enabledProvs,
		"combos_total":      len(combos),
		"combos_enabled":    enabledCombos,
		"requests_today":    today,
	})
}

// --- static ---

// loginHTML is served on the login page.
const loginHTML = `<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>LLM Gateway — Login</title>
<style>body{font-family:system-ui,-apple-system,Segoe UI,Roboto,sans-serif;display:flex;align-items:center;justify-content:center;min-height:100vh;margin:0;background:#0b1220;color:#e6edf3}
.card{background:#0f1926;padding:28px;border-radius:10px;width:340px;box-shadow:0 6px 24px rgba(0,0,0,.4)}
h1{font-size:18px;margin:0 0 16px}input{width:100%;padding:10px;border-radius:6px;border:1px solid #22303f;background:#0b1220;color:#e6edf3;box-sizing:border-box}
button{margin-top:12px;width:100%;padding:10px;background:#2563eb;color:#fff;border:0;border-radius:6px;cursor:pointer}
.err{color:#f87171;margin-top:10px;font-size:13px;min-height:1em}</style></head>
<body><form class="card" onsubmit="return doLogin(event)"><h1>LLM Gateway</h1>
<input type="password" id="pw" placeholder="Dashboard password" autofocus autocomplete="current-password">
<button type="submit">Sign in</button><div class="err" id="err"></div></form>
<script>async function doLogin(e){e.preventDefault();const errEl=document.getElementById('err');try{const pw=document.getElementById('pw').value;const res=await fetch('/dashboard/api/login',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({password:pw})});if(res.ok){location.href='/dashboard/'}else{const msg=(await res.text()).trim();errEl.textContent=msg||'Invalid password'}}catch(err){errEl.textContent='Network error — could not reach the gateway'}}</script>
</body></html>`

func serveLogin(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, loginHTML)
}

func serveSPA(w http.ResponseWriter, r *http.Request) {
	assets, err := staticFiles()
	if err != nil {
		http.Error(w, "assets unavailable", 500)
		return
	}
	// Revalidate static assets on every load: browsers cached index.html/app.js
	// across upgrades, so a stale SPA kept calling endpoints of an older server
	// long after the binary changed. no-cache (not no-store) still allows the
	// cache to serve the asset once the server confirms it is unchanged.
	w.Header().Set("Cache-Control", "no-cache")
	path := strings.TrimPrefix(r.URL.Path, "/dashboard")
	if path == "" || path == "/" {
		path = "index.html"
	} else {
		path = strings.TrimPrefix(path, "/")
	}
	b, err := fs.ReadFile(assets, path)
	if err != nil {
		// SPA fallback.
		b, err = fs.ReadFile(assets, "index.html")
		if err != nil {
			http.Error(w, "not found", 404)
			return
		}
	}
	switch {
	case strings.HasSuffix(path, ".js"):
		w.Header().Set("Content-Type", "application/javascript")
	case strings.HasSuffix(path, ".css"):
		w.Header().Set("Content-Type", "text/css")
	default:
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	}
	_, _ = w.Write(b)
}
