package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

type Env struct {
	APIKey                        string
	AdminAPIKey                   string
	DashboardPassword             string
	DashboardSecret               string
	Listen                        string
	LogLevel                      string
	DBPath                        string
	RequestTimeout                time.Duration
	ModelAliases                  map[string]string
	BanCfg                        BanConfig
	MaxRequestBodyMB              int
	MaxAccountAttemptsPerProvider int
	MinCompletionTokens           int
	// AllowPrivateBaseURL permits provider base_urls that point at
	// loopback/private/link-local addresses. Off by default so an unvalidated URL
	// can't be used to probe the deployment's own network (the dashboard's
	// fetch-models button echoes the upstream response back); turn it on when a
	// provider genuinely runs alongside the gateway (local llama.cpp, a sibling
	// container).
	AllowPrivateBaseURL bool
	// RequestBudget caps total wall-clock time for one request's rotation across
	// accounts/providers (REQUEST_BUDGET). Zero means "use the proxy default".
	RequestBudget time.Duration
	// StreamStallTimeout overrides the per-chunk streaming idle timeout
	// (STREAM_STALL_TIMEOUT). Zero means "use the proxy default".
	StreamStallTimeout time.Duration
	// AttemptBackoffBase is the first inter-attempt delay (ATTEMPT_BACKOFF_BASE).
	// AttemptBackoffSet distinguishes an explicit "0" (disable backoff) from unset.
	AttemptBackoffBase time.Duration
	AttemptBackoffSet  bool
	// DashboardSecureCookie marks the dashboard session cookie Secure regardless
	// of r.TLS — set when TLS is terminated at a trusted proxy
	// (DASHBOARD_SECURE_COOKIE; defaults to TRUSTED_PROXY).
	DashboardSecureCookie bool
}

// BanConfig controls the dashboard-login fail-to-ban gate.
type BanConfig struct {
	MaxFail     int           // failures inside FindTime before a ban; 0 disables the gate
	FindTime    time.Duration // failure window
	BanTime     time.Duration // base ban duration, doubles per repeat offense
	MaxBan      time.Duration // cap for the escalated ban duration
	BehindProxy bool          // read client IP from X-Forwarded-For/X-Real-IP (PaaS behind a LB)
	// TrustedRanges is an optional CIDR allowlist. When non-empty,
	// X-Forwarded-For is honored only when the direct peer (RemoteAddr) falls
	// inside one of these ranges — closing the spoofed-XFF hole that exists
	// when the port is reachable directly.
	TrustedRanges []*net.IPNet
}

func LoadEnv() (*Env, error) {
	e := &Env{
		APIKey:            os.Getenv("GATEWAY_API_KEY"),
		AdminAPIKey:       os.Getenv("ADMIN_API_KEY"),
		DashboardPassword: os.Getenv("DASHBOARD_PASSWORD"),
		DashboardSecret:   os.Getenv("DASHBOARD_SECRET"),
		Listen:            normalizeListen(getEnv("GATEWAY_LISTEN", ":8080")),
		LogLevel:          getEnv("GATEWAY_LOG_LEVEL", "info"),
		DBPath:            getEnv("DB_PATH", "./gateway.db"),
	}
	e.BanCfg = BanConfig{
		MaxFail:     getEnvInt("BAN_MAXFAIL", 5),
		FindTime:    getEnvDur("BAN_FIND_TIME", 10*time.Minute),
		BanTime:     getEnvDur("BAN_TIME", 30*time.Minute),
		MaxBan:      getEnvDur("BAN_MAX_TIME", 24*time.Hour),
		BehindProxy: os.Getenv("TRUSTED_PROXY") == "1",
	}
	// TRUSTED_PROXY_RANGES: comma-separated CIDRs whose direct peers (the load
	// balancers) are allowed to set X-Forwarded-For/X-Real-IP. A bad entry is
	// logged and skipped; if none parse the setting stays empty and the legacy
	// trust-every-peer behavior applies.
	if raw := os.Getenv("TRUSTED_PROXY_RANGES"); raw != "" {
		for _, entry := range strings.Split(raw, ",") {
			entry = strings.TrimSpace(entry)
			if entry == "" {
				continue
			}
			_, n, err := net.ParseCIDR(entry)
			if err != nil {
				slog.Warn("invalid TRUSTED_PROXY_RANGES entry, ignoring it", "entry", entry)
				continue
			}
			e.BanCfg.TrustedRanges = append(e.BanCfg.TrustedRanges, n)
		}
	}
	// Default of 25MB comfortably covers base64-encoded vision/OCR payloads
	// (a single high-res image commonly runs 5-20MB as base64 JSON) while still
	// bounding worst-case memory per request; raise it if callers send larger
	// documents/images.
	e.MaxRequestBodyMB = getEnvInt("MAX_REQUEST_BODY_MB", 25)
	if e.MaxRequestBodyMB <= 0 {
		e.MaxRequestBodyMB = 25
	}
	// Clamp: main.go turns this into int64(mb) << 20 bytes, and anything past
	// 4096 (4 GiB per request) is almost certainly a misconfiguration anyway.
	if e.MaxRequestBodyMB > 4096 {
		slog.Warn("MAX_REQUEST_BODY_MB above 4096 is clamped", "requested", e.MaxRequestBodyMB)
		e.MaxRequestBodyMB = 4096
	}
	// Per-provider self-heal attempt cap: how many accounts of ONE provider get
	// tried within a single request before giving up on it. Default 10 covers
	// realistic key pools in full (a 5-key provider tries all 5); raise it if you
	// run larger pools, or lower it if you'd rather fail fast than serially churn
	// through many keys on one slow/unlucky request.
	e.MaxAccountAttemptsPerProvider = getEnvInt("MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER", 10)
	if e.MaxAccountAttemptsPerProvider <= 0 {
		e.MaxAccountAttemptsPerProvider = 10
	}
	// Floor for the too-small max_tokens/max_completion_tokens self-heal: some
	// reasoning-tier models (e.g. Lightning AI's "openai/gpt-5.6-sol") can't
	// emit any output within a tiny budget like max_tokens: 1, a value clients
	// commonly send as a cheap "does this API key work" connection probe.
	// Default 16 fixes that without materially changing real completions. Set
	// to 0 to disable the heal and let the raw upstream error pass through.
	e.MinCompletionTokens = getEnvInt("MIN_COMPLETION_TOKENS", 16)
	e.AllowPrivateBaseURL = os.Getenv("ALLOW_PRIVATE_BASE_URL") == "1"
	// Dashboard session cookie Secure attribute. This is a TLS-termination trust
	// decision and is deliberately separate from TRUSTED_PROXY (which is about
	// client-IP provenance): the two used to ride one flag, and the cookie one
	// additionally consulted the client-spoofable X-Forwarded-Proto. Defaults to
	// the TRUSTED_PROXY setting so an existing proxied deployment keeps working,
	// but can be set independently with DASHBOARD_SECURE_COOKIE.
	e.DashboardSecureCookie = e.BanCfg.BehindProxy
	if v := os.Getenv("DASHBOARD_SECURE_COOKIE"); v != "" {
		e.DashboardSecureCookie = v == "1" || strings.EqualFold(v, "true")
	}
	if e.APIKey == "" {
		return nil, fmt.Errorf("GATEWAY_API_KEY is required")
	}
	if len(e.APIKey) < 24 {
		// Not fatal: it gates /v1/* only, but a short key is brute-forceable when
		// the port is internet-exposed. Never log the key itself.
		slog.Warn("GATEWAY_API_KEY is short — use a random 32+ character key (e.g. openssl rand -hex 32)", "length", len(e.APIKey))
	}
	if e.DashboardPassword == "" {
		return nil, fmt.Errorf("DASHBOARD_PASSWORD is required")
	}
	if e.DashboardSecret == "" {
		return nil, fmt.Errorf("DASHBOARD_SECRET is required (min 32 chars)")
	}
	if len(e.DashboardSecret) < 32 {
		return nil, fmt.Errorf("DASHBOARD_SECRET must be at least 32 characters")
	}
	if t := os.Getenv("REQUEST_TIMEOUT"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return nil, fmt.Errorf("REQUEST_TIMEOUT invalid: %w", err)
		}
		// Reject non-positive values: 0 (or negative) makes every non-streaming
		// attemptCtx expire instantly, so every request fails as a transport error
		// AND providers get cooled down for a config typo. A duration of "0" is a
		// footgun, not a valid "disable" signal — the gateway always needs some
		// header timeout.
		if d <= 0 {
			return nil, fmt.Errorf("REQUEST_TIMEOUT must be positive, got %q", t)
		}
		e.RequestTimeout = d
	} else {
		e.RequestTimeout = 60 * time.Second
	}
	// Whole-request rotation budget (see proxy.defaultRequestBudget). Bounds the
	// total wall-clock time spent rotating across accounts/providers for one
	// client request; without it an all-dead combo could pin a handler for many
	// minutes. 0 or negative falls back to the proxy default.
	if t := os.Getenv("REQUEST_BUDGET"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return nil, fmt.Errorf("REQUEST_BUDGET invalid: %w", err)
		}
		if d > 0 {
			e.RequestBudget = d
		}
	}
	// Per-chunk streaming idle timeout (see proxy.streamStallTimeout). Raise it for
	// models that legitimately idle for long stretches between tokens.
	if t := os.Getenv("STREAM_STALL_TIMEOUT"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return nil, fmt.Errorf("STREAM_STALL_TIMEOUT invalid: %w", err)
		}
		if d > 0 {
			e.StreamStallTimeout = d
		}
	}
	// First inter-attempt delay before rotation (see proxy.defaultAttemptBackoffBase).
	// 0 explicitly disables inter-attempt backoff.
	if t := os.Getenv("ATTEMPT_BACKOFF_BASE"); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return nil, fmt.Errorf("ATTEMPT_BACKOFF_BASE invalid: %w", err)
		}
		if d >= 0 {
			e.AttemptBackoffBase = d
			e.AttemptBackoffSet = true
		}
	}
	// MODEL_ALIASES: comma-separated incoming=target pairs. When a client sends a
	// model name that matches neither a provider nor a combo (common with agents
	// that default the model to their provider's name, e.g. "vercel"), the left-hand
	// name routes to the combo/provider on the right. Exact names always win —
	// aliases are a fallback only.
	if raw := os.Getenv("MODEL_ALIASES"); raw != "" {
		m, err := parseAliases(raw)
		if err != nil {
			return nil, err
		}
		e.ModelAliases = m
	}
	return e, nil
}

// parseAliases parses "a=x, b=y" into map[a]x, map[b]y, validating every pair.
func parseAliases(raw string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(raw, ",") {
		lhs, rhs, found := strings.Cut(pair, "=")
		lhs, rhs = strings.TrimSpace(lhs), strings.TrimSpace(rhs)
		if !found || lhs == "" || rhs == "" {
			return nil, fmt.Errorf("MODEL_ALIASES entry %q must be incoming=target", strings.TrimSpace(pair))
		}
		out[lhs] = rhs
	}
	return out, nil
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getEnvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 0 {
		slog.Warn("invalid integer env, using fallback", "key", key, "value", v)
		return fallback
	}
	return n
}

func getEnvDur(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < 0 {
		slog.Warn("invalid duration env, using fallback", "key", key, "value", v)
		return fallback
	}
	return d
}

// normalizeListen coerces the various forms users put in GATEWAY_LISTEN into a
// valid net.Listen "host:port" address. Some PaaS hosts reject a leading ":" or
// expect a bare port number. Accepted inputs:
//
//	"8080"          → ":8080"      (bare port)
//	":8080"         → ":8080"      (already valid)
//	"0.0.0.0:8080"  → "0.0.0.0:8080"
//	"localhost:9000"→ "localhost:9000"
//	"[::]:8080"     → unchanged    (IPv6 with port)
func normalizeListen(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ":8080"
	}
	// Bare port number (no colon anywhere).
	if !strings.Contains(s, ":") {
		return ":" + s
	}
	// Anything containing a colon is passed through — covers IPv6, host:port, :port.
	return s
}

// SlogLevel maps GATEWAY_LOG_LEVEL to a slog level.
func (e *Env) SlogLevel() int {
	switch e.LogLevel {
	case "debug":
		return -4 // slog.LevelDebug
	case "warn":
		return 4 // slog.LevelWarn
	case "error":
		return 8 // slog.LevelError
	default:
		return 0 // slog.LevelInfo
	}
}
