package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"llm-gateway/internal/config"
	"llm-gateway/internal/registry"
	"llm-gateway/internal/store"
)

// defaultMaxBodyBytes bounds the incoming request body when the gateway isn't
// told otherwise (env.MaxRequestBodyMB via SetMaxBodyBytes). 25 MiB comfortably
// covers base64-encoded vision/OCR payloads (a single high-res image commonly
// runs 5-20MB as base64 JSON) — the previous 4 MiB default silently rejected
// those with a 413 before routing ever saw the request.
const defaultMaxBodyBytes = 25 << 20 // 25 MiB

// maxLogPayload caps how many bytes of a request/response body we store in the
// request_log for dashboard inspection. Bodies larger than this are truncated.
const maxLogPayload = 4 << 10 // 4 KiB

// defaultMaxAccountsPerProviderCap bounds how many distinct accounts of ONE
// provider get tried within a single request's attempt budget. The actual
// per-unit budget is min(enabled accounts, this cap) — previously a flat "3"
// regardless of pool size, which silently left keys 4+ of a 5-key provider (or
// an unpinned combo member) untried even though they were healthy. That
// undermined the self-heal behavior users rely on: rotate to a fresh key when
// one hits 429/402/5xx. The cap itself still exists so one unlucky request
// can't serially burn through dozens of keys in a huge pool; override via
// SetMaxAccountsPerProviderCap (env MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER).
const defaultMaxAccountsPerProviderCap = 10

// defaultRequestBudget bounds the total wall-clock time one client request may
// spend rotating across accounts/providers. Without it, the attempt loop is
// bounded only per-attempt (2×timeout non-streaming), so an all-dead combo whose
// dials hang to the dial timeout could hold a handler for tens of minutes
// before answering. Streaming requests are exempt once bytes are committed (the
// client's own context governs a live generation), but the rotation before the
// first byte is still bounded here.
const defaultRequestBudget = 10 * time.Minute

// defaultAttemptBackoffBase is the first inter-attempt delay when a request
// rotates to the next account/provider after a retryable failure. Back-to-back
// retries against an already-rate-limiting upstream turn one client request into
// a burst; a small exponential delay with jitter lets the upstream recover and
// de-synchronizes concurrent requests. Override via SetAttemptBackoff.
const defaultAttemptBackoffBase = 100 * time.Millisecond

// attemptBackoffCap bounds the exponential inter-attempt delay.
const attemptBackoffCap = 2 * time.Second

type Proxy struct {
	registry *registry.Registry
	store    *store.Store
	client   *http.Client
	timeout  time.Duration
	// modelAliases maps names clients might send that match no provider/combo to
	// the name of the provider/combo that should actually serve the request.
	modelAliases map[string]string
	// maxBodyBytes caps the incoming request body read in peekBody. Defaults to
	// defaultMaxBodyBytes; overridden via SetMaxBodyBytes (env.MAX_REQUEST_BODY_MB).
	maxBodyBytes int64
	// maxAccountsPerProviderCap bounds the per-provider attempt budget. Defaults to
	// defaultMaxAccountsPerProviderCap; overridden via SetMaxAccountsPerProviderCap
	// (env.MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER).
	maxAccountsPerProviderCap int
	// minCompletionTokens is the floor tryMinTokensHeal bumps a too-small
	// max_tokens/max_completion_tokens value up to. Defaults to
	// minTokenFloorDefault; overridden via SetMinCompletionTokens
	// (env.MIN_COMPLETION_TOKENS). 0 disables the heal entirely.
	minCompletionTokens int
	// streamStall is the per-chunk idle timeout for streaming responses (see
	// streamStallTimeout). Overridable via SetStreamStallTimeout so operators can
	// relax it for slow long-reasoning models or tighten it for fast ones.
	streamStall time.Duration
	// requestBudget caps total wall-clock time across all rotation attempts for
	// one client request (see defaultRequestBudget). Overridable via
	// SetRequestBudget.
	requestBudget time.Duration
	// attemptBackoffBase is the first inter-attempt delay; subsequent retries back
	// off exponentially up to attemptBackoffCap (see SetAttemptBackoff).
	attemptBackoffBase time.Duration
	// proxyClients caches one client per egress proxy URL (see egress.go). Built
	// lazily on first use and never invalidated: a pool entry that's edited or
	// deleted is simply never looked up again (pins to it are cleared, and
	// disabled/cooling entries are skipped before clientFor runs), and a
	// handful of idle transports is cheaper than rebuilding one per request.
	proxyMu      sync.Mutex
	proxyClients map[string]*http.Client
	// logWG tracks the fire-and-forget request-log goroutines started by p.log
	// so tests (and a future graceful shutdown) can WaitLogs before closing the
	// store — otherwise a still-in-flight SQLite write races t.TempDir cleanup
	// under -race and flakily fails tests with "directory not empty".
	logWG sync.WaitGroup
	// logsMu + logsClosed close the WaitGroup race at shutdown: a p.log call
	// from an in-flight handler can land logWG.Add(1) while (or after)
	// shutdown's CloseLogs is already inside Wait — sync.WaitGroup panics on
	// Add racing Wait, and that panic is unrecoverable (it kills the process
	// from a goroutine). p.log takes the mutex, Add is only allowed while the
	// closed flag is still unset, and a late logger simply drops its row.
	logsMu     sync.Mutex
	logsClosed bool
}

func New(reg *registry.Registry, st *store.Store, timeout time.Duration) *Proxy {
	return &Proxy{
		registry:                  reg,
		store:                     st,
		client:                    &http.Client{Transport: newUpstreamTransport(timeout, nil)},
		timeout:                   timeout,
		maxBodyBytes:              defaultMaxBodyBytes,
		maxAccountsPerProviderCap: defaultMaxAccountsPerProviderCap,
		minCompletionTokens:       minTokenFloorDefault,
		streamStall:               streamStallTimeout,
		requestBudget:             defaultRequestBudget,
		attemptBackoffBase:        defaultAttemptBackoffBase,
		proxyClients:              map[string]*http.Client{},
	}
}

// SetModelAliases installs the client-name → route fallback map (MODEL_ALIASES).
func (p *Proxy) SetModelAliases(m map[string]string) { p.modelAliases = m }

// SetMaxBodyBytes overrides the incoming request body cap (MAX_REQUEST_BODY_MB).
// Values <= 0 are ignored so a misconfigured env can't accidentally disable the
// guard entirely.
func (p *Proxy) SetMaxBodyBytes(n int64) {
	if n > 0 {
		p.maxBodyBytes = n
	}
}

// SetMaxAccountsPerProviderCap overrides the per-provider attempt-budget cap
// (MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER). Values <= 0 are ignored.
func (p *Proxy) SetMaxAccountsPerProviderCap(n int) {
	if n > 0 {
		p.maxAccountsPerProviderCap = n
	}
}

// SetMinCompletionTokens overrides the too-small-max_tokens heal floor
// (MIN_COMPLETION_TOKENS). n < 0 is ignored (keeps the default); n == 0
// explicitly disables the heal, since some deployments may want to see the
// raw upstream error instead of a silently-bumped budget.
func (p *Proxy) SetMinCompletionTokens(n int) {
	if n >= 0 {
		p.minCompletionTokens = n
	}
}

// minTokenFloor returns the configured heal floor, or 0 (disabled) — kept as
// a method so the call site doesn't need to know the field name.
func (p *Proxy) minTokenFloor() int { return p.minCompletionTokens }

// SetStreamStallTimeout overrides the per-chunk streaming idle timeout
// (STREAM_STALL_TIMEOUT). Values <= 0 are ignored so a misconfigured env can't
// disable the stall watchdog entirely.
func (p *Proxy) SetStreamStallTimeout(d time.Duration) {
	if d > 0 {
		p.streamStall = d
	}
}

// SetRequestBudget overrides the whole-request wall-clock bound
// (REQUEST_BUDGET). Values <= 0 are ignored.
func (p *Proxy) SetRequestBudget(d time.Duration) {
	if d > 0 {
		p.requestBudget = d
	}
}

// SetAttemptBackoff overrides the first inter-attempt delay
// (ATTEMPT_BACKOFF_BASE). n == 0 explicitly disables inter-attempt backoff;
// n < 0 is ignored (keeps the default).
func (p *Proxy) SetAttemptBackoff(d time.Duration) {
	if d >= 0 {
		p.attemptBackoffBase = d
	}
}

// enabledAccountCount returns how many accounts of a provider could plausibly
// serve a request: real enabled rows, or 1 for legacy single-key providers
// that store the key on the provider itself (NextAccount synthesizes a single
// pseudo-account in that case).
func enabledAccountCount(p *config.Provider) int {
	if p == nil {
		return 0
	}
	if len(p.Accounts) == 0 {
		return 1
	}
	n := 0
	for _, a := range p.Accounts {
		if a.Enabled {
			n++
		}
	}
	return n
}

// accountBudget returns how many attempts an unpinned attempt-unit (a direct
// provider call, or an unpinned combo member) should get: every enabled key
// deserves a shot at serving the request, up to the safety cap.
func (p *Proxy) accountBudget(prov *config.Provider) int {
	n := enabledAccountCount(prov)
	if n < 1 {
		n = 1 // let the loop enter once and surface a proper "no account available" outcome
	}
	if n > p.maxAccountsPerProviderCap {
		n = p.maxAccountsPerProviderCap
	}
	return n
}

// peekInfo extracts routing fields without consuming more than the header JSON.
type peekInfo struct {
	Model  string
	Stream bool
	Raw    []byte
}

// peekBody reads the request body (bounded) and parses the routing fields.
func (p *Proxy) peekBody(r *http.Request) (*peekInfo, error) {
	r.Body = http.MaxBytesReader(nil, r.Body, p.maxBodyBytes)
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		return nil, fmt.Errorf("read body: %w", err)
	}
	var probe struct {
		Model  json.RawMessage `json:"model"`
		Stream bool            `json:"stream"`
	}
	_ = json.Unmarshal(raw, &probe)
	var model string
	if len(probe.Model) > 0 {
		var m string
		if err := json.Unmarshal(probe.Model, &m); err == nil {
			model = m
		}
	}
	return &peekInfo{Model: model, Stream: probe.Stream, Raw: raw}, nil
}

// ServeHTTP routes a proxied endpoint. `endpoint` is one of registry.Endpoint*.
// upstreamPath maps an endpoint to the upstream URL path for a provider that
// natively supports it.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request, endpoint string) {
	info, err := p.peekBody(r)
	if err != nil {
		writeError(w, http.StatusRequestEntityTooLarge, "could not read request body", "invalid_request_error")
		return
	}
	if info.Model == "" {
		writeError(w, http.StatusBadRequest, "missing model", "invalid_request_error")
		return
	}

	// Resolve the caller-facing model to a combo or provider, following MODEL_ALIASES
	// fallbacks when the name matches nothing concrete. Providers/combos always win
	// over aliases, and alias cycles resolve deterministically rather than looping.
	var aliasChain []string
	var combo *config.Combo
	var provider *config.Provider
	lookup := info.Model
	for {
		combo = p.registry.GetCombo(lookup)
		if combo != nil && !combo.Enabled {
			combo = nil
		}
		provider = p.registry.GetProvider(lookup)
		if combo != nil || provider != nil {
			break
		}
		target, ok := p.modelAliases[lookup]
		if !ok || target == lookup || slices.Contains(aliasChain, lookup) {
			writeError(w, http.StatusNotFound, fmt.Sprintf("model %q not found", info.Model), "invalid_request_error")
			return
		}
		slog.Info("model alias applied", "from", lookup, "to", target)
		aliasChain = append(aliasChain, lookup)
		lookup = target
	}

	// Embeddings bypass combos: the model must be a direct provider.
	if endpoint == registry.EndpointEmbeddings && combo != nil {
		writeError(w, http.StatusNotFound,
			fmt.Sprintf("model %q is a combo; embeddings require a direct provider id", info.Model),
			"invalid_request_error")
		return
	}
	if provider != nil && !provider.Enabled {
		writeError(w, http.StatusNotFound, fmt.Sprintf("model %q not found", info.Model), "invalid_request_error")
		return
	}

	// /v1/responses on a native provider forwards untouched; otherwise we translate
	// to chat completions. For combos the decision is per-attempt (each member differs).
	translateResponses := endpoint == registry.EndpointResponses

	// Build the attempt plan: either one provider or all combo members.
	var plan *rotationPlan
	if combo != nil {
		plan = p.newRotationPlan(combo, endpoint)
	}

	// Attempt budget: sized off each unit's actual account pool rather than a flat
	// multiplier, so a 5-key provider (or unpinned combo member) really gets up to
	// 5 tries instead of silently stopping at 3. A pinned combo member only ever
	// resolves to its one bound key, so it contributes just that key's budget.
	// Combo members each get +1 padding on top: rotationPlan.next doesn't know an
	// account pool is exhausted until the account-resolve call actually fails
	// (PinnedAccount/NextAccount), which costs one "discovery" iteration that
	// doesn't reach the network — without the pad that iteration would silently
	// eat into a later member's budget. For a direct provider there's no member
	// selection indirection (no plan.next), so no such discovery iteration exists
	// and no padding is needed.
	var maxAttempts int
	if plan != nil {
		for _, m := range plan.members {
			if m.AccountID != "" {
				maxAttempts += 2 // 1 dispatch + 1 exhaustion-discovery
				continue
			}
			maxAttempts += p.accountBudget(p.registry.GetProvider(m.ProviderID)) + 1
		}
	} else {
		maxAttempts = p.accountBudget(provider)
	}
	if maxAttempts == 0 {
		// Every member disabled/missing — previously a silent 502 with no log row.
		writeError(w, http.StatusBadGateway, "all upstreams failed", "gateway_error")
		p.log(info.Model, "", endpoint, http.StatusBadGateway, 0, "all upstreams failed: combo has no enabled members", nil, nil, nil, "", string(info.Raw), "", "", "")
		return
	}

	triedProviders := map[string]bool{} // providers whose account pool is exhausted for this request
	triedAccounts := map[string]bool{}  // accounts already burned during this request
	triedMembers := map[string]bool{}   // pinned members whose key already failed this request
	// lastFailStatus/lastFailLogID remember the most recent retryable upstream
	// response so that if every account/member is ultimately exhausted we can
	// surface that real status (e.g. 429/402) to the caller instead of an opaque
	// 502 "all upstreams failed" — useful signal for a client's own backoff.
	var lastFailStatus int
	var lastFailLogID string
	// lastFailHeaders/lastFailBody preserve the most recent upstream *error*
	// response so a terminal 429/401/5xx forwarded to the client still carries the
	// upstream's own pacing hints (Retry-After, X-RateLimit-*) and its real error
	// body instead of a synthesized generic message — the client SDK's backoff and
	// its error reporting both depend on that detail.
	var lastFailHeaders http.Header
	var lastFailBody []byte
	var lastFailContentType string
	// attemptJournal collects one short line per failed or skipped attempt so the
	// terminal log row answers "which upstream failed and why" — transport error,
	// HTTP status, cooldown skip — instead of a bare "all upstreams failed".
	var attemptJournal []string
	journal := func(format string, args ...any) {
		// Collapse whitespace: upstream bodies and transport errors can span
		// lines, and the error column renders as one dashboard row.
		s := strings.Join(strings.Fields(fmt.Sprintf(format, args...)), " ")
		if len(s) > 300 {
			s = s[:300]
		}
		attemptJournal = append(attemptJournal, s)
	}
	journalText := func() string {
		return strings.Join(attemptJournal, "; ")
	}
	// The attempt journal now travels in the log row's dedicated Attempts
	// field (see p.log): folding it into a 2xx row's Error column made served
	// requests render/filter as errors in the dashboard. Skipped/rotated
	// attempts still write no log row of their own — the terminal row for the
	// request (200 or exhausted) is the only trace, and it carries the journal
	// as attempts rather than as error text.

	// cancelAttempt releases the current iteration's attempt context. Declared
	// OUTSIDE the loop as a no-op and re-armed per iteration: early continues
	// (member/account/model resolution, before any context exists) call it
	// safely, and per-iteration cancel avoids piling up defers over the loop.
	cancelAttempt := func() {}
	// Every `continue` cancels explicitly (so nothing is held across a rotation),
	// but the many `return` paths — including the non-streaming success hot path —
	// did not. For real HTTP traffic net/http cancels the request context on
	// handler return so children were reaped anyway; the dashboard's test buttons
	// build their request with context.Background(), whose Done() is nil and never
	// fires, so each test click retained a context and a live timer for the full
	// 2×timeout. Cancel funcs are idempotent, so this defer is a no-op after an
	// explicit call and simply guarantees no path leaks.
	defer func() { cancelAttempt() }()

	// Whole-request wall-clock bound across all rotation attempts. Each attempt
	// is individually bounded (2×timeout non-streaming), but the loop itself was
	// unbounded: an all-dead combo whose dials hang to the dial timeout could
	// hold a handler for tens of minutes before answering. This caps the total
	// rotation time. Once bytes are committed on the streaming hot path the
	// deadline no longer matters (that path returns before the next iteration),
	// so a live generation is never cut off by it.
	budgetCtx, cancelBudget := context.WithTimeout(r.Context(), p.requestBudget)
	defer cancelBudget()

	// dispatchedLast marks that the previous loop iteration actually reached the
	// network, so the inter-attempt backoff is only paid between real retries —
	// not between pure "discovery" iterations that only resolve members/accounts.
	dispatchedLast := false

attemptLoop:
	for attempt := 0; attempt < maxAttempts; attempt++ {
		// Between real rotations, back off briefly so a rate-limiting upstream
		// isn't hammered with back-to-back retries and concurrent requests don't
		// re-synchronize. Skipped on the first iteration (nothing failed yet).
		if attempt > 0 && dispatchedLast && p.attemptBackoffBase > 0 {
			select {
			case <-time.After(p.attemptBackoff(attempt)):
			case <-budgetCtx.Done():
				journal("request budget exhausted after %d attempt(s)", attempt)
				break attemptLoop
			case <-r.Context().Done():
				return
			}
		}
		dispatchedLast = false
		select {
		case <-budgetCtx.Done():
			journal("request budget exhausted after %d attempt(s)", attempt)
			break attemptLoop
		default:
		}
		var upstream *config.Provider
		var member *config.ComboMember
		if plan != nil {
			member = plan.next(p.registry, triedProviders, triedMembers)
			if member == nil {
				// Rotation is spent: every member is tried, provider-cooling,
				// endpoint-unsupported, or its provider vanished. This is THE
				// live path for a cooldown storm (sustained failures cool all
				// members, so the loop can break on the very first iteration
				// with no per-attempt lines at all) — summarize WHY nothing
				// was eligible or the terminal row would read
				// "all upstreams failed: " with nothing after it.
				journal("no eligible member (%s)", p.rotationBlockReason(combo, endpoint, triedProviders, triedMembers))
				break
			}
			upstream = p.registry.GetProvider(member.ProviderID)
			if upstream == nil || !upstream.Enabled {
				journal("%s: provider missing or disabled", member.ProviderID)
				triedProviders[member.ProviderID] = true
				cancelAttempt()
				continue
			}
		} else {
			upstream = provider
		}

		// Resolve which account serves this attempt. A combo member may pin one
		// specific key (member.AccountID); otherwise rotate across the provider's
		// pool. Either way the pick must happen before model resolution: a bound
		// model lives partly on the member and partly on the account itself.
		var account config.Account
		var ok bool
		if member != nil && member.AccountID != "" {
			account, ok = p.registry.PinnedAccount(upstream, member.AccountID, p.registry.Health(), triedAccounts)
		} else {
			account, ok = p.registry.NextAccount(upstream, p.registry.Health(), triedAccounts)
		}
		if !ok {
			if member != nil && member.AccountID != "" {
				// Only this pinned key is out (tried/disabled/cooling); same-provider
				// siblings pinned to other keys must stay reachable.
				journal("%s: pinned key %s unavailable (cooling down or already tried)", upstream.ID, member.AccountID)
				triedMembers[memberKey(*member)] = true
			} else {
				journal("%s: no eligible key left (all cooling down or already tried)", upstream.ID)
				triedProviders[upstream.ID] = true
				// Direct-provider path (plan == nil): the loop re-targets this same
				// provider every iteration, and NextAccount will keep reporting no
				// eligible key, so a bare continue just spins the remaining budget
				// doing nothing. Stop immediately instead.
				if plan == nil {
					break
				}
			}
			cancelAttempt()
			continue
		}

		// Model precedence: combo member > pinned/rotated key's own binding >
		// provider default. The member wins because it's the most specific,
		// deliberately-configured layer (e.g. "vercel key2 → gpt-oss").
		model := upstream.Model
		if account.Model != "" {
			model = account.Model
		}
		if member != nil && member.Model != "" {
			model = member.Model
		}
		// No model resolved at any layer: dispatching would forward an empty
		// "model" and surface the upstream's opaque "model not found" 404.
		// Skip this member instead so siblings with a real pin can still serve.
		if model == "" {
			slog.Warn("no upstream model resolved for attempt",
				"provider", upstream.ID, "account", account.Label)
			journal("%s: no model configured (provider/key/member all empty)", upstream.ID)
			// Burn the account so no later member can pick this same model-less key
			// again. Only burn the MEMBER when the member itself is what's broken —
			// i.e. it pinned this key. Burning an UNPINNED member here also retired
			// its healthy sibling keys, so a single blank-model key in an aggregator
			// pool turned every request that rotated onto it into a hard 502 while
			// correctly-configured keys sat idle. The +1 member budget padding covers
			// the extra discovery iteration this costs.
			triedAccounts[account.ID] = true
			switch {
			case member == nil:
				triedProviders[upstream.ID] = true
			case member.AccountID != "":
				triedMembers[memberKey(*member)] = true
			}
			if plan == nil {
				writeError(w, http.StatusBadGateway,
					fmt.Sprintf("no upstream model configured for provider %q: set a default model on the provider or pin one on the key/combo member", upstream.ID),
					"gateway_error")
				return
			}
			cancelAttempt()
			continue
		}
		triedAccounts[account.ID] = true
		authKey := account.AuthKey

		// logID tags log entries with the account that actually served the response
		// so quota burn is traceable per key without breaking provider-level queries
		// (dashboard filters use provider ID prefix match).
		logID := upstream.ID
		if len(upstream.Accounts) > 0 {
			logID = upstream.ID + "[" + account.Label + "]"
		}

		// Per-attempt responses decision: for a combo each member decides for itself.
		nativeThisAttempt := translateResponses && upstream.ResponsesNative
		format := StreamFormatChat
		if translateResponses && !nativeThisAttempt {
			format = StreamFormatResponses
		}

		upstreamPath := upstreamPathFor(endpoint, nativeThisAttempt)

		// Build upstream request body.
		body := info.Raw
		if translateResponses && !nativeThisAttempt {
			translated, err := ResponsesToChatRequest(body, model)
			if err != nil {
				slog.Error("responses->chat translation failed", "err", err)
				writeError(w, http.StatusInternalServerError, "responses translation failed", "gateway_error")
				return
			}
			body = translated
		} else {
			// Rewrite model field to the attempt's chosen model.
			rewritten, err := rewriteModel(body, model)
			if err != nil {
				writeError(w, http.StatusBadRequest, "invalid request body", "invalid_request_error")
				return
			}
			body = rewritten
		}

		// Proactive smart-mode applies (below) rewrite chat-completions field
		// names; a native Responses-shape body has different fields
		// (max_output_tokens, reasoning.effort) and must be left untouched.
		if !nativeThisAttempt {
			// Smart max_tokens/max_completion_tokens mode, proactive half: if this
			// exact account already has an explicit pin OR a previously LEARNED
			// preference (from a prior live auto-heal, see tryTokenParamHeal below),
			// apply it now so this attempt skips the failing first round trip
			// entirely instead of paying it again on every request.
			if mode := p.resolveTokenParamMode(upstream, account, member); mode != "" {
				if fixed, ok := applyTokenParamMode(body, mode); ok {
					body = fixed
				}
			}

			// Reasoning-tier tool-call quirk, proactive half: if this exact account
			// was previously LEARNED to need reasoning_effort forced to "none" for
			// tool-call requests (see tryReasoningEffortHeal below), apply it now so
			// this attempt skips the failing first round trip entirely.
			if p.resolveReasoningEffortNone(upstream.ID, account.ID) {
				if fixed, ok := applyReasoningEffortNone(body); ok {
					body = fixed
				}
			}
		}

		// Dispatch. base_url is the full OpenAI-compatible root including its own
		// version (https://api.groq.com/openai/v1, https://generativelanguage.googleapis.com/v1beta/openai,
		// https://open.bigmodel.cn/api/paas/v4…). We append the endpoint name
		// directly — no version heuristics — so the result is exactly what the user
		// typed plus /chat/completions (or /completions, /responses, /embeddings).
		upstreamURL := buildUpstreamURL(upstream.BaseURL, upstreamPath)

		// The upstream request lives on the CLIENT's request context throughout:
		// client-cancel (Esc in Cursor) aborts the upstream stream (#11), and the
		// stream runs unbounded. Header/connect/TLS timeouts are enforced at the
		// transport level (ResponseHeaderTimeout etc.), so a fixed wall-clock context
		// timeout never kills a live stream mid-generation (#1).
		// Non-streaming attempts are additionally bounded in total (headers + body
		// window) because a 200-then-hang body has no other watchdog — and are
		// nested under the whole-request budget so a long rotation chain is capped.
		attemptCtx := r.Context()
		cancelAttempt() // release the previous iteration's context, if any
		cancelAttempt = func() {}
		if !info.Stream {
			var cancel context.CancelFunc
			attemptCtx, cancel = context.WithTimeout(budgetCtx, 2*p.timeout)
			cancelAttempt = cancel
		}
		upReq, err := http.NewRequestWithContext(attemptCtx, http.MethodPost, upstreamURL, bytes.NewReader(body))
		if err != nil {
			// Almost always a malformed base_url (bad scheme, stray space, …).
			// That's an endpoint-level defect, identical in effect to a transport
			// failure — so rotate to the next combo member instead of hard-502ing
			// the whole combo on one mistyped URL.
			p.registry.Health().RecordFailure(upstream.ID, 0)
			slog.Warn("failed to build upstream request (check base_url)", "provider", logID, "url", upstreamURL, "err", err)
			journal("%s: bad base_url (%v)", logID, err)
			if plan == nil {
				writeError(w, http.StatusBadGateway, "failed to build upstream request", "gateway_error")
				p.log(info.Model, logID, endpoint, http.StatusBadGateway, 0, err.Error(), nil, nil, nil, upstreamURL, string(body), "", "", "")
				return
			}
			triedProviders[upstream.ID] = true
			cancelAttempt()
			continue
		}
		upReq.Header.Set("Content-Type", "application/json")
		upReq.Header.Set("Authorization", "Bearer "+authKey)
		upReq.Header.Set("Accept", "text/event-stream, application/json")
		upReq.Header.Set("X-Accel-Buffering", "no")

		// Egress selection is per KEY (per account): a key with a proxy_id pin
		// always dials through that exact pool entry; an unpinned key dials
		// direct. The heals below reuse this same client so a healed retry
		// doesn't hop IPs mid-conversation with an upstream that just accepted
		// the connection.
		egress, egressUsable := p.egressForAccount(account)
		if !egressUsable {
			// The key is pinned to a proxy that is deleted/disabled/cooling.
			// Skip the key for this request — NEVER substitute a direct dial,
			// which would silently defeat the pin. The first transport failure
			// through a pinned proxy cools it (below), so sibling keys sharing
			// the same dead pin skip here without dialing it again.
			journal("%s: key %s pinned proxy %s unavailable — skipping key", logID, account.Label, account.ProxyID)
			// Burn the key for THIS request: the pin can't recover mid-request
			// (cooldown outlasts it), and without this NextAccount would keep
			// re-discovering the same skipped key and spin the attempt budget.
			triedAccounts[account.ID] = true
			cancelAttempt()
			continue
		}
		dispatch := egress.client

		start := time.Now()
		dispatchedLast = true
		resp, err := dispatch.Do(upReq)
		if err != nil {
			// Client-initiated abort (Esc) or parent deadline: the caller is gone, so
			// rotating to another provider is wasted and would even fire after the
			// client disconnected. Fail fast without rotating (#2, #11).
			if errors.Is(err, context.Canceled) || r.Context().Err() != nil {
				slog.Info("client aborted upstream dispatch", "provider", upstream.ID)
				return
			}
			// Transport-level failure (conn refused, dial timeout, header timeout):
			// the endpoint itself is unreachable, not the key.
			//
			// Passive proxy health: only a transport error through a pool entry can
			// implicate the PROXY (an HTTP status, even 429/5xx, proves the proxy
			// forwarded fine). A failed pinned entry cools down, so the very next
			// key sharing that pin skips without dialing (see egressUsable above) —
			// no background probes needed.
			//
			// Charge the PROVIDER only on a direct dial (proxyID == "") — a pinned
			// proxy fault says nothing about the upstream, and cooling every key
			// because one proxy died would be the old round-robin blast radius all
			// over again.
			//
			// A pure TIMEOUT (net.Error.Timeout(): header timeout on an upstream slow
			// to emit its first token, e.g. a long-reasoning model with TTFT > the
			// header timeout) books only a short SOFT penalty. A full provider
			// cooldown there took a healthy-but-slow endpoint out of rotation for the
			// whole window, every time — the provider flapped in and out of rotation.
			// A connection-level failure (refused, reset, no route) still books the
			// full provider cooldown: that endpoint really is unreachable.
			if egress.proxyID != "" {
				p.registry.Health().RecordProxyFailure(egress.proxyID)
			} else if isTimeoutErr(err) {
				p.registry.Health().RecordSoftFailure(upstream.ID)
			} else {
				p.registry.Health().RecordFailure(upstream.ID, 0)
			}
			slog.Warn("upstream dispatch failed", "provider", logID, "egress", egressForLog(egress.label), "err", err)
			journal("%s: transport error via %s: %v", logID, egressForLog(egress.label), err)
			// A transport failure through a PINNED proxy implicates the proxy, not
			// the endpoint — sibling keys on a different egress (direct or another
			// pin) may still reach it, so rotate on exactly like the retryable-status
			// path below. A direct-dial transport failure still fails fast: the
			// endpoint itself is unreachable and every key would fail identically.
			if plan == nil && egress.proxyID == "" {
				writeError(w, http.StatusBadGateway, "upstream request failed", "gateway_error")
				p.log(info.Model, logID, endpoint, http.StatusBadGateway, time.Since(start), err.Error(), nil, nil, nil, upstreamURL, string(body), "", "", "")
				return
			}
			if egress.proxyID == "" {
				triedProviders[upstream.ID] = true
			}
			cancelAttempt()
			continue
		}

		// Reactive smart-mode heal ladder (chat-shaped bodies only). All four heal
		// classes are request-shape quirks of chat-completions bodies:
		// embeddings/completions/legacy endpoints have no max_tokens-family or
		// tools fields, and native /v1/responses uses different field names
		// entirely — peeking those error bodies against chat-shaped matchers
		// can only produce false positives. A TRANSLATED /v1/responses request
		// is chat-shaped by the time it reaches the upstream (ResponsesToChatRequest
		// already rewrote it), so its rejections speak chat field names and the
		// ladder applies to it exactly like a native chat request; the native
		// passthrough (nativeThisAttempt) is the one /v1/responses form that must
		// stay out. Each heal fires at most once per attempt and redispatches on
		// the same account/URL, so one attempt costs at most 5 upstream dispatches
		// (1 + 4 heals) in the worst case where every heal matches but none fully
		// fixes the request.
		var healNote, healURL string
		if endpoint == registry.EndpointChatCompletions ||
			(endpoint == registry.EndpointResponses && !nativeThisAttempt) {
			// Heal redispatches must be bounded even on the streaming path, where
			// attemptCtx is the unbounded client context: a hung heal redispatch
			// otherwise holds the handler (and its socket) until the client
			// disconnects. Bound it to the same 2×header-timeout window the
			// non-streaming attempt uses; a heal is a short error-probe round trip,
			// never a live generation, so it needs no unbounded window.
			healCtx, cancelHeal := context.WithTimeout(attemptCtx, 2*p.timeout)
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if healedResp, healedBody, healed := p.tryTokenParamHeal(healCtx, dispatch, resp, upstreamURL, authKey, body, upstream.ID, account.ID); healed {
					resp, body, healNote = healedResp, healedBody, "healed max_tokens field"
				}
			}
			// A second, independent heal: the field-name fix above can succeed and
			// still leave a fresh rejection because the *value* (e.g. max_tokens: 1,
			// a common "does this key work" connection probe) is too small for a
			// reasoning-tier model to emit anything. Chained so both quirks can be
			// fixed within the same attempt instead of needing two round trips
			// through the account-rotation loop (which wouldn't even help here,
			// since every sibling account fails on the same too-small value).
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if healedResp, healedBody, healed := p.tryMinTokensHeal(healCtx, dispatch, resp, upstreamURL, authKey, body, upstream.ID, account.ID, p.minTokenFloor()); healed {
					resp, body, healNote = healedResp, healedBody, "healed max_tokens floor"
				}
			}
			// A third, independent heal: some models (Lightning AI's
			// "openai/gpt-5.6-sol") reject tool calls on /v1/chat/completions
			// outright, no matter what request fields are tweaked — the upstream's
			// own error names the real fix: use /v1/responses instead. Reroute this
			// exact request through /v1/responses (buffered, then translated back
			// to chat-completions shape) rather than burning the account/rotating —
			// again a request-shape problem identical across every sibling account.
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if healedResp, healedBody, note, healed := p.tryResponsesRerouteHeal(healCtx, dispatch, resp, upstream.BaseURL, authKey, body, upstream.ID, account.ID, info.Stream, info.Model); healed {
					resp, body, healNote = healedResp, healedBody, note
					healURL = buildUpstreamURL(upstream.BaseURL, "/responses")
				}
			}
			// A fourth, independent heal: a reasoning-tier model can reject
			// tool-call requests unless reasoning_effort is explicitly "none" — on
			// SOME upstreams this is the accurate fix (unlike Lightning above,
			// where the reroute heal already handles it); kept as a fallback for
			// those. Same request-shape reasoning as the others.
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if healedResp, healedBody, healed := p.tryReasoningEffortHeal(healCtx, dispatch, resp, upstreamURL, authKey, body, upstream.ID, account.ID); healed {
					resp, body, healNote = healedResp, healedBody, "healed reasoning_effort"
				}
			}
			// Un-learn hook: if reasoning_effort was already forced to "none"
			// proactively for this account and the upstream STILL rejects with
			// the same conflict wording, the learned pin is wrong for the
			// current model — drop it so the next request starts from scratch
			// instead of paying a wasted rewrite on every tool call.
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if p.resolveReasoningEffortNone(upstream.ID, account.ID) &&
					looksLikeReasoningEffortToolsConflict(healPeek(resp)) {
					p.registry.Health().ForgetReasoningEffortNone(upstream.ID, account.ID)
				}
			}
			// Release the heal context now that the ladder is done — no heal ever
			// outlives its attempt, and a per-iteration defer would pile up contexts
			// over the rotation loop.
			cancelHeal()
		}
		// Any HTTP response at all — even a 429/5xx — proves the TCP/TLS path
		// to and through the egress proxy is alive. Record the proxy success
		// here (before the retryable/terminal branches below diverge): passive
		// liveness with zero probe traffic.
		if egress.proxyID != "" {
			p.registry.Health().RecordProxySuccess(egress.proxyID)
		}
		// healNote/healURL feed the request log below; when the reroute heal
		// fired, the logged URL must be the /responses URL the body actually
		// went to, not the original chat-completions URL.
		logURL := upstreamURL
		if healURL != "" {
			logURL = healURL
		}

		// Retryable upstream status → record and rotate within this provider's pool.
		// 429/402/5xx from a key are account-scoped (that key is over quota, out of
		// credit, or broken) so the next attempt re-tries the SAME provider's other
		// accounts — this applies equally to a direct-provider call (plan == nil)
		// and a combo member: a 5-key direct provider must self-heal onto key 2
		// exactly like a combo would, not fail the whole request because key 1
		// happened to be picked first. Before this fix, plan == nil short-circuited
		// straight to the client on the very first retryable response and never
		// gave sibling keys a chance.
		if p.registry.Health().IsRetryable(resp.StatusCode) {
			peek, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<10))
			_, _ = io.Copy(io.Discard, resp.Body) // drain so the socket can be reused
			resp.Body.Close()
			// Account-scoped failure only: one burned key doesn't take the whole
			// pool out of rotation (that's the entire point of multi-account). The
			// account enters cooldown; other accounts on the same endpoint stay live.
			// Provider-level cooldown is reserved for transport failures where the
			// endpoint itself is unreachable and ALL keys would fail identically.
			p.registry.Health().RecordAccountFailure(upstream.ID, account.ID)
			lastFailStatus, lastFailLogID = resp.StatusCode, logID
			lastFailHeaders = resp.Header.Clone()
			lastFailBody = peek
			lastFailContentType = resp.Header.Get("Content-Type")
			// Body snippet (not the request we sent, which may hold the caller's
			// prompt) logged here because this attempt is otherwise invisible: the
			// per-attempt failure below skips writing a request_log row (that would
			// be one row per rotated key per request), so this is the only place
			// the actual upstream rejection reason surfaces for debugging.
			slog.Warn("upstream retryable status", "provider", logID, "status", resp.StatusCode,
				"egress", egressForLog(egress.label), "body", strings.TrimSpace(string(peek)))
			journal("%s: upstream returned %d (%s)", logID, resp.StatusCode, strings.TrimSpace(string(peek)))
			// NOTE: provider is NOT dropped from triedProviders — NextAccount will
			// yield a different key next time plan.next (or the plan==nil direct
			// path, which always re-targets the same provider) re-selects it.
			cancelAttempt()
			continue
		}

		// 404/405 endpoint-unsupported handling. Every OpenAI-compatible provider
		// MUST implement chat.completions — a 404 there means our URL is wrong
		// (bad base_url), not that the provider "doesn't support" it. Only the
		// *optional* endpoints (legacy /v1/completions, /v1/embeddings) can
		// genuinely be unimplemented.
		//
		// /v1/responses is deliberately NOT in this set even when the provider is
		// flagged responses_native: MarkUnsupported is provider- and
		// endpoint-scoped with no TTL and no un-mark, and SupportsEndpoint is the
		// filter rotation uses — so one wrong responses_native checkbox
		// permanently blacklisted /v1/responses for every combo containing that
		// provider, including the translation path that would have worked fine,
		// and not even fixing the flag plus a reload recovered it. A native 404
		// instead falls through to the "any remaining 404" branch below, which
		// surfaces the real upstream body so the misconfiguration is visible.
		optional := endpoint == registry.EndpointCompletions ||
			endpoint == registry.EndpointEmbeddings
		if (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) && optional {
			_, _ = io.Copy(io.Discard, resp.Body) // drain so the socket can be reused
			resp.Body.Close()
			p.registry.Health().MarkUnsupported(upstream.ID, endpoint)
			journal("%s: does not support %s (404)", logID, endpoint)
			if plan == nil {
				writeError(w, resp.StatusCode, fmt.Sprintf("provider does not support %s", endpoint), "invalid_request_error")
				p.log(info.Model, logID, endpoint, resp.StatusCode, time.Since(start), "unsupported endpoint", nil, nil, nil, upstreamURL, string(body), "", "", "")
				return
			}
			triedProviders[upstream.ID] = true
			cancelAttempt()
			continue
		}
		// Any remaining 404/405 on chat.completions (or a non-optional endpoint) is
		// a bad path/auth/body — surface the real upstream body so the misconfig is
		// visible instead of masquerading as "unsupported endpoint".
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_, _ = io.Copy(io.Discard, resp.Body) // drain remainder so the socket can be reused
			resp.Body.Close()
			copyContentHeaders(w, resp)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(bodyBytes)
			p.log(info.Model, logID, endpoint, resp.StatusCode, time.Since(start), strings.TrimSpace(string(bodyBytes)), nil, nil, nil, logURL, string(body), string(bodyBytes), "", "")
			return
		}

		// Non-2xx other than the above → surface to caller (e.g. 400 from upstream).
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			bodyBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			_, _ = io.Copy(io.Discard, resp.Body) // drain remainder so the socket can be reused
			resp.Body.Close()
			copyContentHeaders(w, resp)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(bodyBytes)
			p.log(info.Model, logID, endpoint, resp.StatusCode, time.Since(start), strings.TrimSpace(string(bodyBytes)), nil, nil, nil, logURL, string(body), string(bodyBytes), "", "")
			return
		}

		// Success path.
		p.registry.Health().RecordSuccess(upstream.ID)
		p.registry.Health().RecordAccountSuccess(upstream.ID, account.ID)
		if info.Stream {
			// SSE streaming. Status was checked above BEFORE streaming starts, so any
			// retryable error was already rotated — we only reach here on a 2xx and
			// can safely commit the client response headers.
			translateStream := format == StreamFormatResponses
			// Upstream chunks are Responses-shaped only on the native passthrough;
			// on the translate path they arrive chat-shaped even though we emit
			// responses events, so usage extraction must be told which parser
			// applies (see streamResponse's usageResponses).
			usageResponses := translateResponses && nativeThisAttempt
			promptTokens, completionTokens, cachedTokens, streamErr := p.streamResponse(w, resp, format, translateStream, usageResponses, r.Context())
			errMsg := ""
			if streamErr != nil {
				// The stream died after a 2xx. Distinguish WHO killed it: a client
				// abort (Esc mid-generation) makes the select fire on the canceled
				// client context even though the upstream was perfectly healthy —
				// penalizing the account here used to poison one healthy key per
				// abort, and enough aborted streams cooled down an entire combo into
				// "all upstreams failed" 502s. A failed write to the client is the
				// same class: the caller hung up. Upstream death (read error, stall)
				// still marks the account failed to feed rotation/cooldown. The
				// upstream detail is kept in the log even on the abort path so a
				// coincidental upstream failure isn't silently swallowed.
				switch {
				case errors.Is(streamErr, errClientWriteFailed):
					errMsg = "client hung up mid-stream (" + streamErr.Error() + ")"
				case errors.Is(streamErr, context.Canceled) || r.Context().Err() != nil:
					errMsg = "client disconnected mid-stream (upstream: " + streamErr.Error() + ")"
				case errors.Is(streamErr, errStreamStalled):
					// Stalled, not proven dead: a long-reasoning model can idle past the
					// stall window without being broken. Book a short soft penalty so a
					// genuinely wedged key still rotates out briefly, but a merely slow
					// one isn't cooled down for the full window.
					p.registry.Health().RecordSoftFailure(upstream.ID)
					errMsg = streamErr.Error()
				default:
					// A death this far into a 2xx stream through a PINNED proxy is a
					// dropped tunnel, not a burned key: the proxy already proved it can
					// forward (the headers made it through), so the fault lives on the
					// proxy path. Book the proxy so sibling keys pinned to it skip
					// without dialing; burning the API key would cool a healthy key
					// for a fault it didn't cause.
					if egress.proxyID != "" {
						p.registry.Health().RecordProxyFailure(egress.proxyID)
					} else {
						p.registry.Health().RecordAccountFailure(upstream.ID, account.ID)
					}
					errMsg = streamErr.Error()
				}
			}
			p.log(info.Model, logID, endpoint, 200, time.Since(start), errMsg, promptTokens, completionTokens, cachedTokens, logURL, string(body), "", healNote, journalText())
			return
		}

		// Non-streaming: the attempt context (2×header-timeout bound set above) is
		// the only body-read watchdog, and read errors must not be swallowed — a
		// truncated body would otherwise be forwarded as a syntactically-valid
		// 200 (client sees a cut-off JSON blob and retries nothing). Read one byte
		// PAST the cap so an oversized body is detected rather than silently
		// truncated: a truncated-but-valid JSON prefix forwarded as 200 was
		// indistinguishable from a complete answer to the client.
		const maxRespBody = 10 << 20
		respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, maxRespBody+1))
		resp.Body.Close()
		if readErr != nil {
			// Client-initiated abort, exactly as on the streaming path: the attempt
			// context is a child of the client's, so an Esc / SDK timeout / closed tab
			// surfaces here as context.Canceled. Penalizing that poisoned one healthy
			// key per aborted request — the same cascade the streaming path already
			// guards against, reached through the non-streaming door. A
			// DeadlineExceeded from the attempt's OWN 2×timeout bound is a genuine
			// upstream stall and must still count, so match Canceled specifically
			// plus the client context.
			if errors.Is(readErr, context.Canceled) || r.Context().Err() != nil {
				slog.Info("client aborted mid-body", "provider", logID)
				return
			}
			// A body that dies mid-read through a PINNED proxy is a dropped tunnel
			// (the headers already came through it) — it implicates the proxy path,
			// not the key, so cool the proxy entry; on a direct dial it remains an
			// account-scoped failure: rotate to another key/member exactly like a
			// retryable status would.
			if egress.proxyID != "" {
				p.registry.Health().RecordProxyFailure(egress.proxyID)
			} else {
				p.registry.Health().RecordAccountFailure(upstream.ID, account.ID)
			}
			journal("%s: body read error: %v", logID, readErr)
			slog.Warn("upstream body read failed", "provider", logID, "err", readErr)
			cancelAttempt()
			continue
		}
		// Oversized body: LimitReader stopped one byte past the cap, so a response
		// that hit exactly maxRespBody+1 bytes is intact only if the upstream sent
		// precisely that many. Treat ">= cap" as truncated and refuse to forward
		// it: cutting a large batch-embeddings/long-generation body and labelling
		// the fragment a 200 hands the client corrupt JSON it cannot detect.
		if len(respBody) > maxRespBody {
			p.registry.Health().RecordAccountFailure(upstream.ID, account.ID)
			journal("%s: response body exceeded %d bytes, not forwarding a truncated body", logID, maxRespBody)
			slog.Warn("upstream response body too large", "provider", logID, "limit", maxRespBody)
			cancelAttempt()
			continue
		}

		var promptTokens, completionTokens, cachedTokens *int
		// The usage extractor follows the BODY shape, not whether we
		// translated: a translated attempt reads usage back from the
		// responses-shaped body it just produced, a native /v1/responses
		// passthrough reads it from the raw responses-shaped upstream body,
		// and everything else is chat-shaped. (Previously the native
		// passthrough fell into the chat extractor and silently lost the
		// counts — input_tokens is not prompt_tokens.)
		if translateResponses && !nativeThisAttempt {
			translated, err := ChatToResponsesResponse(respBody, info.Model)
			if err != nil {
				slog.Error("chat->responses translation failed", "err", err)
				writeError(w, http.StatusInternalServerError, "responses translation failed", "gateway_error")
				p.log(info.Model, logID, endpoint, 500, time.Since(start), err.Error(), nil, nil, nil, logURL, string(body), string(respBody), healNote, "")
				return
			}
			respBody = translated
			promptTokens, completionTokens, cachedTokens = extractResponsesUsage(respBody)
		} else if translateResponses {
			promptTokens, completionTokens, cachedTokens = extractResponsesUsage(respBody)
		} else {
			promptTokens, completionTokens, cachedTokens = extractChatUsage(respBody)
		}

		w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/json")
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(respBody)
		p.log(info.Model, logID, endpoint, resp.StatusCode, time.Since(start), "", promptTokens, completionTokens, cachedTokens, logURL, string(body), string(respBody), healNote, journalText())
		return
	}

	if lastFailStatus != 0 {
		copyRateLimitHeaders(w, lastFailHeaders)
		if len(lastFailBody) > 0 {
			// Forward the upstream's real error body (and its Content-Type) so the
			// client sees the actual rejection reason — e.g. "invalid api key" —
			// instead of a synthesized generic message.
			ct := lastFailContentType
			if ct == "" {
				ct = "application/json"
			}
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(lastFailStatus)
			_, _ = w.Write(lastFailBody)
		} else {
			writeUpstreamError(w, lastFailStatus)
		}
		p.log(info.Model, lastFailLogID, endpoint, lastFailStatus, 0,
			fmt.Sprintf("all accounts exhausted, last status %d", lastFailStatus),
			nil, nil, nil, "", string(info.Raw), "", "", journalText())
		return
	}
	// Nothing ever got an HTTP response (all transport failures, skips, or
	// cooldowns). The journal is the only diagnostic: it names each account and
	// whether it died dialing (endpoint/network problem) or was skipped (health
	// state the gateway itself booked).
	writeError(w, http.StatusBadGateway, "all upstreams failed", "gateway_error")
	p.log(info.Model, "", endpoint, http.StatusBadGateway, 0,
		"all upstreams failed",
		nil, nil, nil, "", string(info.Raw), "", "", journalText())
}

func upstreamPathFor(endpoint string, nativeResponses bool) string {
	switch endpoint {
	case registry.EndpointChatCompletions:
		return "/chat/completions"
	case registry.EndpointCompletions:
		return "/completions"
	case registry.EndpointResponses:
		if nativeResponses {
			return "/responses"
		}
		return "/chat/completions"
	case registry.EndpointEmbeddings:
		return "/embeddings"
	default:
		return "/chat/completions"
	}
}

// buildUpstreamURL appends an endpoint path to the provider's base URL. The base
// is expected to already be the full OpenAI-compatible root including its version
// (https://api.groq.com/openai/v1, https://generativelanguage.googleapis.com/v1beta/openai,
// https://open.bigmodel.cn/api/paas/v4). Only a stray trailing slash on the base is
// normalized away — no version detection, so any current-or-future API prefix works.
func buildUpstreamURL(base, path string) string {
	return strings.TrimSuffix(base, "/") + path
}

// BuildUpstreamURL is a public wrapper so the dashboard joins upstream URLs the
// same way as the proxy (used by the fetch-models helper).
func BuildUpstreamURL(base, path string) string { return buildUpstreamURL(base, path) }

// rewriteModel replaces the "model" field in the JSON body.
func rewriteModel(body []byte, model string) ([]byte, error) {
	// Patch only the top-level "model" field's byte slice instead of
	// unmarshalling + remarshalling the whole body (#3, polish): large FIM
	// completions prompts would otherwise be fully copied twice per request.
	// We locate the top-level "model" key via a token scan and splice its value;
	// on any shape surprise we fall back to the safe full round-trip below.
	if val, ok := spliceModel(body, model); ok {
		return val, nil
	}
	b, err := json.Marshal(model)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	m["model"] = b
	return json.Marshal(m)
}

// spliceModel replaces the value of the top-level "model" field by byte splice.
// It walks the first object level with a streaming decoder; once the "model" key
// is found it replaces the value's byte span without copying other large fields.
// Returns ok=false on any shape that isn't a flat-object "model" string, forcing
// the caller's structural fallback.
func spliceModel(body []byte, model string) ([]byte, bool) {
	quoted := strconv.Quote(model)
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return nil, false
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return nil, false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, false
		}
		key, _ := keyTok.(string)
		if key != "model" {
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return nil, false
			}
			continue
		}
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil {
			return nil, false
		}
		if len(raw) < 2 || raw[0] != '"' || raw[len(raw)-1] != '"' {
			return nil, false
		}
		// After decoding, InputOffset points just past the value. The value's start
		// is exactly end-len(raw) since RawMessage holds the raw bytes verbatim.
		end := dec.InputOffset()
		start := end - int64(len(raw))
		out := make([]byte, 0, len(body)-len(raw)+len(quoted))
		out = append(out, body[:start]...)
		out = append(out, quoted...)
		out = append(out, body[end:]...)
		return out, true
	}
	return nil, false
}

func (p *Proxy) log(modelIn, providerID, endpoint string, status int, latency time.Duration, errMsg string, pt, ct, cached *int, upstreamURL string, reqPayload string, respSnippet string, healNote string, attempts string) {
	// Truncate payloads to avoid storing megabytes per log entry. errMsg gets the
	// same cap: upstream errors embed full JSON bodies that can dwarf a payload.
	if len(reqPayload) > maxLogPayload {
		reqPayload = string(reqPayload[:maxLogPayload])
	}
	if len(respSnippet) > maxLogPayload {
		respSnippet = string(respSnippet[:maxLogPayload])
	}
	if len(errMsg) > maxLogPayload {
		errMsg = string(errMsg[:maxLogPayload])
	}
	entry := config.LogEntry{
		Timestamp:        time.Now().Unix(),
		ModelIn:          modelIn,
		ProviderUsed:     providerID,
		Endpoint:         endpoint,
		Status:           status,
		LatencyMs:        latency.Milliseconds(),
		PromptTokens:     pt,
		CompletionTokens: ct,
		CachedTokens:     cached,
		Error:            errMsg,
		UpstreamURL:      upstreamURL,
		RequestPayload:   reqPayload,
		ResponseSnippet:  respSnippet,
		HealNote:         healNote,
		Attempts:         attempts,
	}
	// Async to avoid blocking the response path. Tracked on logWG so WaitLogs
	// can drain in-flight writes before the store closes (tests, shutdown).
	//
	// Add happens under logsMu and only while logsClosed is still unset: a
	// row racing a concurrent CloseLogs must either be counted before its Wait
	// starts or be dropped. An Add that slips in beside Wait panics the
	// process (see the logsClosed field comment), and after CloseLogs the
	// store may already be closed, so dropping the row is the correct outcome.
	p.logsMu.Lock()
	if p.logsClosed {
		p.logsMu.Unlock()
		slog.Debug("dropping request log row after CloseLogs")
		return
	}
	p.logWG.Add(1)
	p.logsMu.Unlock()
	go func() {
		defer p.logWG.Done()
		// This write happens after the response is already on the wire, so a panic
		// here (nil store during shutdown, driver bug) would kill the process for a
		// request the client already got. Contain it.
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("panic writing request log", "panic", fmt.Sprint(rec), "stack", string(debug.Stack()))
			}
		}()
		if err := p.store.LogRequest(entry); err != nil {
			slog.Warn("failed to write request log", "err", err)
		}
	}()
}

// WaitLogs blocks until every fire-and-forget request-log write started before
// this call has finished. Tests call this before closing the store so a
// background SQLite write can't race t.TempDir cleanup; a future graceful
// shutdown can use it before closing the store too.
func (p *Proxy) WaitLogs() { p.logWG.Wait() }

// CloseLogs is the shutdown counterpart of WaitLogs: it marks the logger
// closed under the mutex and only THEN waits. A forced srv.Close() releases
// in-flight handlers, whose deferred p.log calls race straight into this
// function — without the closed flag those Adds could interleave with the
// Wait below and panic unrecoverably (sync: WaitGroup misuse). After the
// flag is set, any racing p.log drops its row instead (see p.log).
func (p *Proxy) CloseLogs() {
	p.logsMu.Lock()
	p.logsClosed = true
	p.logWG.Wait()
	p.logsMu.Unlock()
}

// attemptBackoff returns the inter-attempt delay before the Nth rotation:
// exponential in the attempt number (base×2ⁿ⁻¹, capped) with ±25% jitter so
// concurrent requests that all drew the same 429 don't retry in lockstep.
func (p *Proxy) attemptBackoff(attempt int) time.Duration {
	d := p.attemptBackoffBase
	for i := 1; i < attempt && d < attemptBackoffCap; i++ {
		d *= 2
	}
	if d > attemptBackoffCap {
		d = attemptBackoffCap
	}
	return time.Duration(float64(d) * (0.75 + rand.Float64()*0.5))
}

// isTimeoutErr reports whether a dispatch error was a timeout (as opposed to a
// connection-level failure). Timeouts mean "slow", not "dead", so the caller
// books only a soft penalty; a refused/reset connection means unreachable.
func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func writeError(w http.ResponseWriter, status int, msg, typ string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": msg, "type": typ, "code": typ},
	})
}

func writeUpstreamError(w http.ResponseWriter, upstreamStatus int) {
	writeError(w, upstreamStatus, fmt.Sprintf("upstream returned %d", upstreamStatus), "upstream_error")
}

// copyContentHeaders forwards an upstream response's Content-* headers to the
// client, minus Content-Length, plus the rate-limit signaling headers a client
// SDK uses to pace its own retries. The bodies these callers forward are read
// through a 1 MiB LimitReader, so a larger upstream error body would advertise a
// length longer than what actually gets written and net/http would treat the
// short write as a truncated response instead of a clean 4xx. Letting net/http
// compute the length keeps the two in sync.
//
// Retry-After and X-RateLimit-*/RateLimit-* are forwarded because dropping them
// degraded the client's own backoff to guessing exactly when the upstream had
// told us how long to wait.
// copyRateLimitHeaders forwards only the pacing hints from an upstream error
// response. Used on the terminal (all-accounts-exhausted) path where there is
// no upstream body to copy wholesale: the client still deserves the upstream's
// Retry-After / rate-limit signals so its own backoff is informed.
func copyRateLimitHeaders(w http.ResponseWriter, h http.Header) {
	for k, v := range h {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Retry-After" || strings.HasPrefix(ck, "X-Ratelimit-") || strings.HasPrefix(ck, "Ratelimit-") {
			w.Header()[k] = v
		}
	}
}

func copyContentHeaders(w http.ResponseWriter, resp *http.Response) {
	for k, v := range resp.Header {
		ck := http.CanonicalHeaderKey(k)
		if ck == "Content-Length" {
			continue
		}
		if strings.HasPrefix(k, "Content-") || ck == "Retry-After" ||
			strings.HasPrefix(ck, "X-Ratelimit-") || strings.HasPrefix(ck, "Ratelimit-") {
			w.Header()[k] = v
		}
	}
}

// --- usage extraction ---

// decodeCount converts a token count that some upstreams emit as a JSON
// float (123.0) rather than an integer. json.Unmarshal refuses to decode
// 123.0 into an int field, and it fails the WHOLE body — so a single float
// count silently dropped every token number for that provider. float64
// accepts both 123 and 123.0; the value is a whole token count by
// definition, so truncation never loses information.
func decodeCount(f float64) int { return int(f) }

func extractChatUsage(body []byte) (prompt, completion, cached *int) {
	// Counts decode as float64 (not int) for the reason on decodeCount.
	var v struct {
		Usage struct {
			PromptTokens        float64 `json:"prompt_tokens"`
			CompletionTokens    float64 `json:"completion_tokens"`
			PromptTokensDetails *struct {
				CachedTokens float64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &v) == nil && (v.Usage.PromptTokens > 0 || v.Usage.CompletionTokens > 0) {
		p := decodeCount(v.Usage.PromptTokens)
		c := decodeCount(v.Usage.CompletionTokens)
		if d := v.Usage.PromptTokensDetails; d != nil && d.CachedTokens > 0 {
			ct := decodeCount(d.CachedTokens)
			cached = &ct
		}
		return &p, &c, cached
	}
	return nil, nil, nil
}

func extractResponsesUsage(body []byte) (prompt, completion, cached *int) {
	// Counts decode as float64 (not int) for the reason on decodeCount.
	var v struct {
		Usage struct {
			InputTokens        float64 `json:"input_tokens"`
			OutputTokens       float64 `json:"output_tokens"`
			InputTokensDetails *struct {
				CachedTokens float64 `json:"cached_tokens"`
			} `json:"input_tokens_details"`
		} `json:"usage"`
	}
	if json.Unmarshal(body, &v) == nil && (v.Usage.InputTokens > 0 || v.Usage.OutputTokens > 0) {
		p := decodeCount(v.Usage.InputTokens)
		c := decodeCount(v.Usage.OutputTokens)
		if d := v.Usage.InputTokensDetails; d != nil && d.CachedTokens > 0 {
			ct := decodeCount(d.CachedTokens)
			cached = &ct
		}
		return &p, &c, cached
	}
	return nil, nil, nil
}
