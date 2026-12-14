CREATE TABLE IF NOT EXISTS settings (
    key   TEXT PRIMARY KEY,
    value TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS providers (
    id               TEXT PRIMARY KEY,
    display          TEXT NOT NULL,
    base_url         TEXT NOT NULL,
    auth_key         TEXT NOT NULL,
    model            TEXT NOT NULL,
    weight           INTEGER NOT NULL DEFAULT 1,
    tags             TEXT NOT NULL DEFAULT '',
    enabled          INTEGER NOT NULL DEFAULT 1,
    responses_native INTEGER NOT NULL DEFAULT 0,
    -- '' (auto, default) | 'max_tokens' | 'max_completion_tokens' — manual pin
    -- for the max_tokens/max_completion_tokens smart mode (see internal/proxy/token_param.go).
    token_param_mode TEXT NOT NULL DEFAULT '',
    -- DEPRECATED, unused: per-key egress pinning (provider_accounts.proxy_id)
    -- replaced provider/combo-level proxy rotation. The column is kept only so
    -- exports taken before the removal still import.
    proxy_rotate     INTEGER NOT NULL DEFAULT 0,
    created_at       INTEGER NOT NULL DEFAULT (unixepoch())
);

-- proxies: the shared egress pool. Entries are not rotated automatically —
-- each provider_accounts row may pin ONE entry via proxy_id; unpinned keys
-- dial direct (see internal/proxy/egress.go).
CREATE TABLE IF NOT EXISTS proxies (
    id         TEXT PRIMARY KEY,
    label      TEXT NOT NULL DEFAULT '',
    url        TEXT NOT NULL, -- scheme://[user:pass@]host:port, scheme in http/https/socks5/socks5h
    enabled    INTEGER NOT NULL DEFAULT 1,
    position   INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE TABLE IF NOT EXISTS provider_accounts (
    id               TEXT PRIMARY KEY,
    provider_id      TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    label            TEXT NOT NULL DEFAULT '',
    auth_key         TEXT NOT NULL,
    model            TEXT NOT NULL DEFAULT '',
    enabled          INTEGER NOT NULL DEFAULT 1,
    position         INTEGER NOT NULL DEFAULT 0,
    weight           INTEGER NOT NULL DEFAULT 1,
    token_param_mode TEXT NOT NULL DEFAULT '', -- overrides the provider's setting; '' = inherit
    -- pins this key's egress to one proxies.id; '' = direct dial, no proxy.
    -- Plain TEXT (no FK): SQLite only allows ADD COLUMN with a REFERENCES
    -- clause when the default is NULL, and '' must mean "direct".
    proxy_id         TEXT NOT NULL DEFAULT '',
    created_at       INTEGER NOT NULL DEFAULT (unixepoch())
);

CREATE TABLE IF NOT EXISTS provider_models (
    provider_id TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    model_id    TEXT NOT NULL,
    position    INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (provider_id, model_id)
);

CREATE TABLE IF NOT EXISTS combos (
    id           TEXT PRIMARY KEY,
    display_name TEXT NOT NULL,
    rotation     TEXT NOT NULL DEFAULT 'round-robin',
    enabled      INTEGER NOT NULL DEFAULT 1,
    -- DEPRECATED, unused: replaced by per-key egress pinning (see providers.proxy_rotate).
    proxy_rotate INTEGER NOT NULL DEFAULT 0,
    created_at   INTEGER NOT NULL DEFAULT (unixepoch())
);

-- combo_members: each row pins one provider (+ optionally one account key + model).
-- account_id NULL means rotate across all of the provider's keys; ON DELETE SET NULL
-- falls back to key rotation when the pinned account is removed. Members are always
-- rewritten with sequential positions on save, so (combo_id, position) is the PK.
CREATE TABLE IF NOT EXISTS combo_members (
    combo_id         TEXT NOT NULL REFERENCES combos(id) ON DELETE CASCADE,
    provider_id      TEXT NOT NULL REFERENCES providers(id) ON DELETE CASCADE,
    account_id       TEXT REFERENCES provider_accounts(id) ON DELETE SET NULL,
    model            TEXT NOT NULL DEFAULT '',
    token_param_mode TEXT NOT NULL DEFAULT '', -- overrides account/provider settings; '' = inherit
    position         INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (combo_id, position)
);

CREATE TABLE IF NOT EXISTS request_log (
    id                INTEGER PRIMARY KEY AUTOINCREMENT,
    ts                INTEGER NOT NULL DEFAULT (unixepoch()),
    model_in          TEXT NOT NULL,
    provider_used     TEXT NOT NULL,
    endpoint          TEXT NOT NULL,
    status            INTEGER NOT NULL,
    latency_ms        INTEGER NOT NULL,
    prompt_tokens     INTEGER,
    completion_tokens INTEGER,
    cached_tokens     INTEGER,
    error             TEXT,
    upstream_url      TEXT DEFAULT '',
    request_payload   TEXT DEFAULT '',
    response_snippet  TEXT DEFAULT '',
    heal_note         TEXT DEFAULT '',
    attempts          TEXT DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_log_ts ON request_log(ts DESC);
-- Composite (filter, ts DESC) indexes: every dashboard log query is
-- "WHERE <col> = ? ORDER BY ts DESC LIMIT/OFFSET", which a single-column index
-- cannot serve — the planner had to scan the table and build a temp B-tree for
-- the sort, dragging both 4 KiB payload columns off disk for every row (~930ms
-- on a 300k-row log, twice per page because of the COUNT, every 5s while the
-- logs view auto-refreshes).
CREATE INDEX IF NOT EXISTS idx_log_provider_ts ON request_log(provider_used, ts DESC);
CREATE INDEX IF NOT EXISTS idx_log_endpoint_ts ON request_log(endpoint, ts DESC);
CREATE INDEX IF NOT EXISTS idx_log_status_ts ON request_log(status, ts DESC);
CREATE INDEX IF NOT EXISTS idx_accounts_provider ON provider_accounts(provider_id);
CREATE INDEX IF NOT EXISTS idx_models_provider ON provider_models(provider_id);
