package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"llm-gateway/internal/config"
)

// A pin must round-trip through the store and the pool entry's deletion must
// cleanly revert every key pinned to it (the gateway treats a pin to a missing
// proxy as "key unusable", so leaving dangling pins would silently strand keys).
func TestDeleteProxyClearsAccountPins(t *testing.T) {
	st := open(t)
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-1", Label: "one", URL: "http://p1:8080", Enabled: true, Position: 0}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProxy(config.ProxyEntry{ID: "px-2", Label: "two", URL: "http://p2:8080", Enabled: true, Position: 1}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertProvider(config.Provider{ID: "p", BaseURL: "u", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.ReplaceAccounts("p", []config.Account{
		{ID: "p:k1", ProviderID: "p", Label: "pinned-1", AuthKey: "a", Enabled: true, Weight: 1, ProxyID: "px-1"},
		{ID: "p:k2", ProviderID: "p", Label: "pinned-2", AuthKey: "b", Enabled: true, Weight: 1, ProxyID: "px-2"},
		{ID: "p:k3", ProviderID: "p", Label: "direct", AuthKey: "c", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatal(err)
	}

	pins := func() map[string]string {
		t.Helper()
		p, err := st.GetProvider("p")
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]string{}
		for _, a := range p.Accounts {
			m[a.ID] = a.ProxyID
		}
		return m
	}

	if got := pins(); got["p:k1"] != "px-1" || got["p:k2"] != "px-2" || got["p:k3"] != "" {
		t.Fatalf("pins not stored as written: %v", got)
	}

	if err := st.DeleteProxy("px-1"); err != nil {
		t.Fatalf("DeleteProxy: %v", err)
	}
	got := pins()
	if got["p:k1"] != "" {
		t.Fatalf("deleting a pool entry must revert its keys to direct, p:k1 still pinned to %q", got["p:k1"])
	}
	if got["p:k2"] != "px-2" {
		t.Fatalf("unrelated pin must survive, p:k2 lost its pin (got %q)", got["p:k2"])
	}
	if got["p:k3"] != "" {
		t.Fatalf("direct key must stay direct, got %q", got["p:k3"])
	}
}

// The proxy_id column must land on a database created before per-key pinning
// existed — otherwise the first account read after upgrade fails with
// "no such column" (the exact failure mode the shape migrations exist for) —
// and pin writes must work on the migrated table.
func TestMigratedLegacyDBAcceptsProxyPins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	seedLegacyDB(t, path) // provider_accounts without model/token_param_mode/proxy_id

	st, err := Open(context.Background(), path)
	if err != nil {
		t.Fatalf("open legacy db: %v", err)
	}
	defer st.Close()

	// The column physically exists on the migrated table.
	cols, err := columnNames(context.Background(), st.DB(), "provider_accounts")
	if err != nil {
		t.Fatal(err)
	}
	hasProxyID := false
	for _, c := range cols {
		if c == "proxy_id" {
			hasProxyID = true
		}
	}
	if !hasProxyID {
		t.Fatalf("proxy_id column missing after migration, have %v", cols)
	}

	// Legacy rows read back with an empty pin (the direct-dial default).
	p, err := st.GetProvider("lightning")
	if err != nil {
		t.Fatalf("read accounts after migration: %v", err)
	}
	if len(p.Accounts) != 2 {
		t.Fatalf("legacy accounts lost: %+v", p.Accounts)
	}
	for _, a := range p.Accounts {
		if a.ProxyID != "" {
			t.Fatalf("migrated legacy account must default to direct, %s pinned to %q", a.ID, a.ProxyID)
		}
	}

	// And a pin written on the migrated table persists.
	if err := st.ReplaceAccounts("lightning", []config.Account{
		{ID: "lightning:k1", ProviderID: "lightning", Label: "key one", AuthKey: "sk-acct-1", Enabled: true, Weight: 1, ProxyID: "px-new"},
		{ID: "lightning:k2", ProviderID: "lightning", Label: "key two", AuthKey: "sk-acct-2", Enabled: true, Weight: 1},
	}); err != nil {
		t.Fatalf("write pin on migrated table: %v", err)
	}
	p2, err := st.GetProvider("lightning")
	if err != nil {
		t.Fatal(err)
	}
	if p2.Accounts[0].ProxyID != "px-new" || p2.Accounts[1].ProxyID != "" {
		t.Fatalf("pin round-trip failed on migrated table: %+v", p2.Accounts)
	}
}

// columnNames lists a table's columns in declaration order via table_info.
func columnNames(ctx context.Context, db *sql.DB, table string) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT name FROM pragma_table_info(?)", table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}
