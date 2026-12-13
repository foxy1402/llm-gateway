package dashboard

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"llm-gateway/internal/auth"
	"llm-gateway/internal/config"
	"llm-gateway/internal/proxy"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

// pinServer is authServer with a proxy pool + two-key provider seeded BEFORE
// the registry's first reload, so validateAccountProxies sees the pool. Needed
// because withAuth guards even a nil Auth — the Auth: nil pattern 401s.
func pinServer(t *testing.T) (*httptest.Server, *http.Client, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { st.Close() })
	// The pool entry points at a bound-then-closed port: dialing it fails
	// instantly (connection refused) — no DNS timeout noise in the probe test.
	dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	deadURL := dead.URL
	dead.Close()
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "edge", URL: deadURL, Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProvider(config.Provider{ID: "p1", BaseURL: "https://x", Model: "m", Weight: 1, Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceAccounts("p1", []config.Account{
		{ID: "p1:k1", ProviderID: "p1", Label: "k1", AuthKey: "a", Enabled: true, Weight: 1},
		{ID: "p1:k2", ProviderID: "p1", Label: "k2", AuthKey: "b", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatal(err)
	}
	reg := registry.New()
	if err := reg.Reload(st); err != nil {
		t.Fatalf("reload: %v", err)
	}
	dash := auth.NewDashboard(testPassword, "test-secret-value")
	mux := http.NewServeMux()
	Mount(mux, &Deps{Store: st, Reg: reg, Proxy: proxy.New(reg, st, 5*time.Second), Auth: dash, Env: &config.Env{}})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	authed := &http.Client{Jar: jar}
	resp, err := authed.Post(srv.URL+"/dashboard/api/login", "application/json",
		strings.NewReader(`{"password":"`+testPassword+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("login failed with %d", resp.StatusCode)
	}
	return srv, authed, st
}

// PUT /dashboard/api/providers/{id}/accounts/{acctId} is the per-key instant
// toggle (Disable button) + pin editor: omitted fields untouched, unknown
// provider/account 404, pin to a non-pool proxy 400.
func TestUpdateAccountEndpoint(t *testing.T) {
	srv, authed, st := pinServer(t)

	put := func(body string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodPut, srv.URL+"/dashboard/api/providers/p1/accounts/p1:k2", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := authed.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	acct := func(id string) config.Account {
		t.Helper()
		p, err := st.GetProvider("p1")
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range p.Accounts {
			if a.ID == id {
				return a
			}
		}
		t.Fatalf("account %s missing", id)
		return config.Account{}
	}
	drain := func(resp *http.Response) {
		t.Helper()
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}

	// Disable one key instantly; the sibling is untouched.
	resp := put(`{"enabled":false}`)
	if resp.StatusCode != 200 {
		t.Fatalf("disable: got %d", resp.StatusCode)
	}
	drain(resp)
	if a := acct("p1:k2"); a.Enabled {
		t.Fatal("k2 must be disabled after PUT enabled=false")
	}
	if a := acct("p1:k1"); !a.Enabled {
		t.Fatal("k1 must be untouched")
	}

	// Pin via the same endpoint; enabled omitted → stays false (untouched).
	resp = put(`{"proxy_id":"px-1"}`)
	if resp.StatusCode != 200 {
		t.Fatalf("pin: got %d", resp.StatusCode)
	}
	drain(resp)
	a := acct("p1:k2")
	if a.ProxyID != "px-1" {
		t.Fatalf("k2 pin not applied, got %q", a.ProxyID)
	}
	if a.Enabled {
		t.Fatal("omitted enabled must stay untouched")
	}

	// Clearing the pin (empty string = direct) works too.
	resp = put(`{"proxy_id":""}`)
	drain(resp)
	if resp.StatusCode != 200 {
		t.Fatalf("unpin: got %d", resp.StatusCode)
	}
	if a := acct("p1:k2"); a.ProxyID != "" {
		t.Fatalf("empty proxy_id must clear the pin, got %q", a.ProxyID)
	}

	// A pin to a proxy that isn't in the pool is a 400, never a silent pin.
	resp = put(`{"proxy_id":"px-ghost"}`)
	if resp.StatusCode != 400 {
		t.Fatalf("ghost pin: got %d, want 400", resp.StatusCode)
	}
	drain(resp)

	// Unknown provider and unknown account 404.
	req, err := http.NewRequest(http.MethodPut, srv.URL+"/dashboard/api/providers/ghost/accounts/x", strings.NewReader(`{"enabled":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = authed.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drain(resp)
	if resp.StatusCode != 404 {
		t.Fatalf("unknown provider: got %d, want 404", resp.StatusCode)
	}
	req, err = http.NewRequest(http.MethodPut, srv.URL+"/dashboard/api/providers/p1/accounts/p1:nope", strings.NewReader(`{"enabled":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp, err = authed.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	drain(resp)
	if resp.StatusCode != 404 {
		t.Fatalf("unknown account: got %d, want 404", resp.StatusCode)
	}
}

// validateAccountProxies is the shared guard on every account write path: a
// pin must reference a pool entry the registry actually knows.
func TestValidateAccountProxies(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(context.Background(), filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "edge", URL: "http://p1:8080", Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	reg := registry.New()
	if err := reg.Reload(st); err != nil {
		t.Fatal(err)
	}
	api := &apiHandlers{d: &Deps{Store: st, Reg: reg}}

	if err := api.validateAccountProxies([]config.Account{{Label: "a", ProxyID: "px-1"}}); err != nil {
		t.Fatalf("valid pin rejected: %v", err)
	}
	if err := api.validateAccountProxies([]config.Account{{Label: "a"}}); err != nil {
		t.Fatalf("empty pin (direct) rejected: %v", err)
	}
	err = api.validateAccountProxies([]config.Account{{Label: "k2", ProxyID: "px-ghost"}})
	if err == nil || !strings.Contains(err.Error(), "k2") || !strings.Contains(err.Error(), "px-ghost") {
		t.Fatalf("ghost pin must be rejected naming the account and proxy, got %v", err)
	}
}

// POST /dashboard/api/proxies/{id}/test (the Test button): 200 with a
// structured result even when the probe itself fails (ok=false + reason), 404
// on an unknown entry, and — critically — no passive-health booking, so a
// manual probe can never cool an entry down or resurrect it.
func TestProxyTestEndpoint(t *testing.T) {
	srv, authed, st := pinServer(t)

	post := func(path string) (int, []byte) {
		t.Helper()
		resp, err := authed.Post(srv.URL+path, "application/json", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, body
	}

	// px-1 points at http://p1:8080 — nothing listens there, so the probe fails
	// at the dial, but the ENDPOINT still answers 200 with a structured result.
	code, body := post("/dashboard/api/proxies/px-1/test")
	if code != 200 {
		t.Fatalf("test endpoint: got %d body=%s", code, body)
	}
	var res struct {
		OK        bool   `json:"ok"`
		LatencyMs int64  `json:"latency_ms"`
		Error     string `json:"error"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		t.Fatalf("decode result: %v (%s)", err, body)
	}
	if res.OK || !strings.Contains(res.Error, "dial through proxy failed") {
		t.Fatalf("probe of a dead entry must fail with a dial error, got %+v", res)
	}

	code, _ = post("/dashboard/api/proxies/ghost/test")
	if code != 404 {
		t.Fatalf("unknown entry: got %d, want 404", code)
	}

	// The failed probe must not have booked passive health: the entry still
	// reports "unknown" (never tried) on the dashboard list.
	resp, err := authed.Get(srv.URL + "/dashboard/api/proxies")
	if err != nil {
		t.Fatal(err)
	}
	var list []struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&list); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	for _, p := range list {
		if p.ID == "px-1" && p.Status != "unknown" {
			t.Fatalf("manual probe must not book health, px-1 status = %q", p.Status)
		}
	}
	_ = st // pinServer's store is kept alive by t.Cleanup
}
