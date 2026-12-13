# LLM Gateway

A minimal-dependency Go service that aggregates multiple free/custom LLM provider endpoints behind a single **OpenAI-compatible** API. Callers use it exactly like the OpenAI API; the gateway routes each request to a real upstream, rotating across a pool and falling back on failure.

Configuration (providers, combos, settings) lives in an embedded SQLite database and is edited live through the built-in web dashboard. Everything can also be exported/imported as plain SQL for backup or version control.

## Why Go

- ~10–15 MB RSS idle (`modernc.org/sqlite` is pure Go — no CGO), vs ~80–120 MB for a Python FastAPI stack
- Native goroutines for concurrent upstream calls
- Single static binary, trivial multi-arch Docker image
- The OpenAI wire protocol is just HTTP + JSON — no SDK needed on the server

## Features

- **OpenAI-compatible API**: `/v1/chat/completions`, `/v1/completions`, `/v1/responses`, `/v1/models`, `/v1/embeddings` (`/v1/embeddings` must address a provider id directly — see [Combos](#combos))
- **Combos**: virtual model IDs that fan out to a pool of providers with configurable rotation and failure-aware fallback
- **Four rotation strategies**: `round-robin`, `weighted-round-robin` (smooth, Nginx-style), `priority` (ordered failover), `random`
- **`/v1/responses` translation**: providers without native Responses API support are transparently translated through chat completions
- **Health & cooldown**: failing upstreams are cooled down for a configurable window and skipped during selection
- **Streaming**: SSE passthrough for chat completions and translated Responses-format streaming
- **SQL export/import**: back up or migrate all config as a human-readable `.sql` file
- **Web dashboard**: manage providers, combos, settings; view request logs, health, and a requests-per-hour chart; test connectivity
- **Single binary**: frontend assets embedded via `go:embed`; no npm, no build step

## Quickstart

### Docker

```bash
docker run \
  -e GATEWAY_API_KEY=gw-your-secret \
  -e DASHBOARD_PASSWORD=admin123 \
  -e DASHBOARD_SECRET=$(head -c 32 /dev/urandom | base64) \
  -e DB_PATH=/data/gateway.db \
  -v gateway_data:/data \
  -p 8080:8080 \
  ghcr.io/foxy1402/llm-gateway:latest
```

Then open `http://localhost:8080/dashboard/` and sign in with `DASHBOARD_PASSWORD`. The `latest` tag is rebuilt on every push to `main`/`master` and ships `linux/amd64` + `linux/arm64`.

**Data directory permissions:** the image runs as the distroless `nonroot` user (uid/gid 65532) and bakes in a `/data` dir owned by that user. A named Docker volume (`-v gateway_data:/data`) inherits that owner on first mount, so it "just works." On a PaaS that mounts a *different* path or forces a root-owned volume, the gateway can't write SQLite and exits with `unable to open database file (14)`. Fixes, in order of preference:

- Point `DB_PATH` at a path your platform guarantees is writable (often a mounted app-storage volume).
- Pre-create the volume with uid 65532 ownership, e.g. `docker run --rm -v gateway_data:/data alpine chown -R 65532:65532 /data`.
- If your platform forces a specific uid, override with `docker run --user <their-uid> …` and a matching writable `DB_PATH`.

### From source

Requires Go 1.25+ (per `go.mod` and the `modernc.org/sqlite v1.55` dependency).

```bash
export GATEWAY_API_KEY=gw-your-secret
export DASHBOARD_PASSWORD=admin123
export DASHBOARD_SECRET=$(openssl rand -base64 32)   # or see table below for Windows
go run ./cmd/gateway
```

On first boot the SQLite DB is created empty. Add providers and combos via the dashboard.

### Docker Compose / Portainer

See [`docker-compose.example.yml`](docker-compose.example.yml):

```yaml
services:
  gateway:
    image: ghcr.io/foxy1402/llm-gateway:latest
    ports: ["8080:8080"]
    environment:
      GATEWAY_API_KEY: "gw-change-me"
      DASHBOARD_PASSWORD: "change-me"
      DASHBOARD_SECRET: "a-random-32-char-string-goes-here"
      DB_PATH: "/data/gateway.db"
    volumes: ["gateway_data:/data"]
    restart: unless-stopped
volumes:
  gateway_data:
```

## Environment variables

All bootstrap/secret config comes from env vars. Everything else lives in SQLite and is managed via the dashboard.

| Variable | Required | Default | Description |
|---|---|---|---|
| `GATEWAY_API_KEY` | yes | — | Bearer key callers use for `/v1/*` endpoints |
| `DASHBOARD_PASSWORD` | yes | — | Password to log in to the web dashboard |
| `DASHBOARD_SECRET` | yes | — | Random string used to sign session cookies (min 32 chars). See [Generating DASHBOARD_SECRET](#generating-dashboard_secret). |
| `GATEWAY_LISTEN` | no | `:8080` | Listen address. Accepts `:8080`, `8080` (bare port), or `0.0.0.0:8080`. Some PaaS hosts reject the leading `:`, so a plain port number like `8080` is normalized to `:8080` for you. |
| `GATEWAY_LOG_LEVEL` | no | `info` | `debug` \| `info` \| `warn` \| `error` |
| `DB_PATH` | no | `./gateway.db` | SQLite file path (use a mounted volume in Docker) |
| `REQUEST_TIMEOUT` | no | `60s` | Timeout for **connect + response headers** only (per attempt). Must be positive. Streaming bodies run unbounded until the client disconnects or the upstream stalls for 90s — a fixed timeout would kill long coding generations mid-edit. |
| `REQUEST_BUDGET` | no | `10m` | Total wall-clock budget for one client request across **all** account/provider rotation attempts. Bounds the worst case where every attempt is individually slow (e.g. an all-dead combo whose dials hang); without it such a request could pin a handler for many minutes. A live stream that has already started is governed by the client connection, not this budget. `0` or negative falls back to the default. |
| `STREAM_STALL_TIMEOUT` | no | `90s` | How long a streaming response may go without receiving a chunk before the gateway declares it stalled and terminates it (emitting an SSE error frame). Raise it for models that legitimately idle for long stretches between tokens. |
| `ATTEMPT_BACKOFF_BASE` | no | `100ms` | First delay before rotating to the next account/provider after a retryable failure; grows exponentially (capped at 2s) with jitter so a rate-limiting upstream isn't hammered and concurrent requests don't retry in lockstep. Set to `0` to disable inter-attempt backoff entirely. |
| `MAX_REQUEST_BODY_MB` | no | `25` | Cap on the incoming `/v1/*` request body size. Raise this if you send large base64-encoded images (vision/OCR) or documents — a single high-res image can easily be 5-20MB as base64 JSON. `0` or invalid values fall back to the default. |
| `MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER` | no | `10` | Self-heal ceiling: how many accounts (API keys) of **one** provider get tried within a single request before giving up on it. Default `10` covers realistic key pools in full (a provider with 5 keys tries all 5 before failing). Lower it if you'd rather fail fast than have one slow/unlucky request serially churn through a very large key pool. `0` or invalid values fall back to the default. |
| `MIN_COMPLETION_TOKENS` | no | `16` | Floor used by the [token-budget-too-small smart-mode heal](#smart-mode-token-budget-too-small): if a reasoning-tier model rejects a request because `max_tokens`/`max_completion_tokens` is too small to produce any output (e.g. a `max_tokens: 1` connection probe), the gateway bumps it up to this floor and retries once. Set to `0` to disable this heal entirely. |
| `MODEL_ALIASES` | no | — | Comma-separated `incoming=target` fallbacks, e.g. `gpt-4o=mycoding,vercel=qwen-vercel`. When a client sends a model that matches **neither a combo nor a provider** (common with agents/CLIs that hardcode a model ID), the gateway retries with `target`. Combos and providers always win over aliases. |
| `ALLOW_PRIVATE_BASE_URL` | no | `0` | Set to `1` to allow a provider `base_url` that points at a loopback/private/link-local address (`127.0.0.1`, `10.x`, `192.168.x`, `localhost`, `169.254.x`, …). Default `0` rejects such URLs when you save a provider or use fetch-models. You never need this for public providers — see [Allowing private base URLs](#allowing-private-base-urls). |
| `BAN_MAXFAIL` | no | `5` | Failed dashboard logins within `BAN_FIND_TIME` before the client IP is banned (429 + `Retry-After`). Guards the login that protects all stored provider keys. `0` disables the gate. |
| `BAN_FIND_TIME` | no | `10m` | Failure window for the login fail-to-ban counter |
| `BAN_TIME` | no | `30m` | Base ban duration; doubles per repeat offense |
| `BAN_MAX_TIME` | no | `24h` | Cap on the escalated ban duration |
| `TRUSTED_PROXY` | no | `0` | Whether the fail-to-ban gate trusts the `X-Forwarded-For`/`X-Real-IP` headers for the client's real IP. See [Setting TRUSTED_PROXY correctly](#setting-trusted_proxy-correctly) — getting this wrong either lets attackers evade bans or lets one attacker lock out every legitimate user. |
| `DASHBOARD_SECURE_COOKIE` | no | `TRUSTED_PROXY` | Whether the dashboard session cookie is marked `Secure` unconditionally (for a TLS-terminating proxy where the gateway itself sees plain HTTP). Defaults to the `TRUSTED_PROXY` value; set it explicitly to decouple the two trust decisions. The `Secure` attribute is never derived from the client-spoofable `X-Forwarded-Proto` header. |

### Setting TRUSTED_PROXY correctly

`TRUSTED_PROXY` controls one thing: whether the login fail-to-ban gate (`BAN_*`) believes the `X-Forwarded-For` / `X-Real-IP` headers when figuring out a caller's real IP, instead of the raw TCP connection address. Get it backwards and you get one of two bad outcomes:

- **Set `1` but nothing in front actually sets those headers truthfully** → any caller can put whatever IP they want in `X-Forwarded-For` and the ban gate will believe it, so an attacker just rotates a fake header value on every request to dodge the ban entirely.
- **Left unset (`0`) but there IS a trusted reverse proxy/load balancer in front** → every request's TCP source is the proxy itself, not the real visitor, so the gate sees one IP for *all* traffic. One attacker's failed logins bans that one IP — which is also the IP everyone else's traffic comes from — locking out every legitimate user, including you.

The question that actually decides it: **is there something you trust sitting between the public internet and the gateway process that itself sets/overwrites `X-Forwarded-For` (never just forwarding whatever the client sent)?**

When `TRUSTED_PROXY=1`, the gate reads the **last** entry of `X-Forwarded-For`: append-style load balancers put the client IP they observed there, while every earlier entry is client-controllable and hence spoofable. Platforms that overwrite the header send a single entry, so last == correct there too.

| Deployment | Set `TRUSTED_PROXY`? | Why |
|---|---|---|
| Managed PaaS with its own edge/LB in front by design (Render, Railway, Fly.io, Heroku, AWS/GCP/Azure *managed* app platforms, Cloudflare) | **`1`** | The platform's edge always terminates the public connection and forwards to your container with a trustworthy `X-Forwarded-For` — there is no way to reach your container except through that edge, so the gateway's TCP peer is always the platform's LB, never the real client. |
| **Raw cloud VM / IaaS with the container's port opened directly** (Oracle Cloud Compute, AWS EC2, GCP Compute Engine, DigitalOcean Droplet, Azure VM) via a security-list/NSG/firewall rule + `docker run -p`, and nothing else in front | **`0` (leave unset)** | ⚠️ This is **not** the PaaS case, even though it's "in the cloud." The public internet talks straight to your container's port — nothing rewrites headers, so anyone can forge `X-Forwarded-For` and dodge every ban. |
| Same raw cloud VM, but with an actual **Load Balancer product** in front (OCI Load Balancer, AWS ALB/ELB, GCP Cloud Load Balancing, DO Load Balancer) or Cloudflare (proxied), so the VM's port is no longer directly reachable | **`1`** | Now something you trust is terminating the public connection and setting `X-Forwarded-For` itself — same reasoning as the PaaS row. |
| Home server / self-hosted, with your **own** reverse proxy in front (nginx, Caddy, Traefik, Cloudflare Tunnel) that you control and that overwrites/sets `X-Forwarded-For` itself | **`1`** | Same reasoning again — you control the proxy, so the header can't be spoofed by the actual client, only by that trusted process. |
| Home server / self-hosted, port-forwarded straight to the gateway with **no** reverse proxy in front (the gateway's HTTP server receives the public connection directly) | **`0` (leave unset)** | Nothing sanitizes the header — any client can forge `X-Forwarded-For` themselves and evade every ban. The raw `RemoteAddr` is the only value that can't be spoofed here. |
| Home server / local-only, closed port (not exposed to the internet at all — LAN, `localhost`, VPN/Tailscale only) | **`0` (leave unset)** | The default; there's no untrusted public traffic to spoof headers in the first place, so trusting them buys nothing and only matters if you later add a reverse proxy in front. |

Rule of thumb: `TRUSTED_PROXY=1` is safe **only** when you're certain every request that reaches the gateway process already passed through infrastructure you control (or a reputable managed platform) that strips/rewrites `X-Forwarded-For` — never set it just because you're "on the cloud." A raw VM with a directly-opened port (the OCI-Compute-plus-`docker run -p` case) behaves exactly like a home router port-forward: the gateway's port itself is the only thing facing the internet, so it must stay `0`.

### Allowing private base URLs

Since provider `base_url`s get saved through the dashboard and dispatched to directly — and the fetch-models button echoes the response back — a `base_url` pointing at the deployment's own network is a server-side request forgery (SSRF) probe: `http://127.0.0.1:8080` reaches the gateway itself, and on most cloud/PaaS hosts `http://169.254.169.254/latest/meta-data/` reaches the metadata service that can hand out cloud credentials. So by default the gateway rejects `base_url`s whose host is a loopback/private/link-local IP (or `localhost`).

Set `ALLOW_PRIVATE_BASE_URL=1` **only** when a provider genuinely runs alongside the gateway:

- a local model server (`http://127.0.0.1:11434` for Ollama, llama.cpp, LM Studio),
- a sibling container on the same compose network (`http://vllm:8000`).

For public providers (OpenAI, Lightning AI, every aggregator, …) leave it unset — nothing about that traffic is private, and leaving the check on means a mistyped URL fails loudly at save time instead of silently probing somewhere unintended. `1` also only relaxes the private-address check; the scheme must still be `http`/`https` and the host non-empty.

### Generating DASHBOARD_SECRET

Any cryptographically random string ≥ 32 chars works. Generate locally (no website needed):

| Platform | Command |
|---|---|
| **Windows (PowerShell)** | `-join ((48..57)+(65..90)+(97..122) \| Get-Random -Count 48 \| ForEach-Object {[char]$_})` |
| **macOS / Linux** | `openssl rand -base64 32` |
| **macOS / Linux (alt)** | `head -c 32 /dev/urandom \| base64` |

Or an online generator if you prefer: [passwordsgenerator.net](https://passwordsgenerator.net/) (set length ≥ 32), [1Password's generator](https://1password.com/password-generator), or [bitwarden.com/password-generator](https://bitwarden.com/password-generator/). Prefer generating locally — the secret signs admin session cookies, so avoid pasting it into third-party sites.

## Verifying before you push (PaaS smoke test)

Don't ship blind. `scripts/deploy-smoke.ps1` reproduces exactly what CI and a real container deployment do and fails non-zero if anything regresses — build the image, boot it as `nonroot` with a fresh volume (catches the `CANTOPEN` DB crash), drive the dashboard admin API, check API-key auth, stream a slow SSE through a combo (catches stream-timeout bugs), and confirm streaming usage is logged as real tokens.

```powershell
powershell -ExecutionPolicy Bypass -File scripts\deploy-smoke.ps1
```

Requires Docker Desktop running locally. Green output = safe to push. Run this before every commit that touches `internal/proxy`, `internal/store`, `internal/dashboard`, `internal/config`, or `Dockerfile`.

## Concepts

### Providers

A provider is one upstream LLM endpoint: base URL, auth key, model name, weight, tags, enabled flag, and whether it speaks `/v1/responses` natively. Its **ID** is what callers use as the `model` field.

The **base URL** is the full OpenAI-compatible root *including its version path*. The gateway always appends a bare endpoint path (`/chat/completions`, `/completions`, `/responses`, `/embeddings`, `/models`) directly onto it, so you control the exact version:

- `https://api.groq.com/openai/v1` → `…/openai/v1/chat/completions`
- `https://generativelanguage.googleapis.com/v1beta/openai` → `…/v1beta/openai/chat/completions`
- `https://generativelanguage.googleapis.com/v1beta` → `…/v1beta/chat/completions`
- `https://open.bigmodel.cn/api/paas/v4` → `…/api/paas/v4/chat/completions`

No version-detection heuristics are applied, so any OpenAI-compatible host (including custom roots like `https://host/custom`) works out of the box.

### Combos

A combo is a virtual model ID bound to an ordered pool of provider IDs plus a rotation policy. Callers send `model: "<combo-id>"` and the gateway picks a healthy member, retrying others on failure.

| Rotation | Behavior |
|---|---|
| `round-robin` | Cycles members evenly (atomic counter modulo available). |
| `weighted-round-robin` | Smooth WRR — members picked in proportion to `weight`. |
| `priority` | Always tries members in order, skipping unhealthy ones (classic failover). |
| `random` | Random healthy member, weighted by provider `weight` (higher weight picked proportionally more often; uniform when all weights are 0/1). |

**`/v1/embeddings` cannot address a combo — by design, not a bug.** Embedding vectors from different models aren't interchangeable: they can differ in dimension and always live in a different (incompatible) vector space. If a combo silently rotated an embeddings request across providers/models, you could embed some documents with model A and a later query with model B — similarity search against that mix returns meaningless results, with nothing in the response telling you it happened. Requesting `model: "<combo-id>"` against `/v1/embeddings` fails fast with `404` (`"model %q is a combo; embeddings require a direct provider id"`) instead.

This doesn't cost you self-heal, though: **a direct provider with multiple accounts/keys already rotates across all of them on `/v1/embeddings`**, exactly like it does for chat completions (see [Failure & cooldown](#failure--cooldown)) — one provider id, many keys under it, no combo needed.

### Failure & cooldown

When an upstream returns a retryable status (default `401, 402, 403, 408, 425, 429, 500, 502, 503, 504, 509`) or times out, the gateway records a failure and cools that **account** (API key) down — a sibling key on the same provider stays in rotation. The codes that matter most:

- `402` — some OpenAI-compatible upstreams (e.g. some Vercel AI Gateway providers) report exhausted credits as "402 Payment Required" instead of `429`.
- `401`/`403` — a revoked or model-scoped key is the most common key-death mode, and it is account-scoped: a sibling key on the same endpoint very likely still works, so the gateway rotates instead of failing the request terminally.
- `408`/`425`/`509` — upstream request timeout / "too early" / bandwidth limit, all transient.

Cooldown starts at `health.cooldown` seconds (default 60) and **backs off exponentially** (doubling per consecutive failure, capped at 30 minutes) with jitter, so a provider that keeps failing is re-probed less and less often instead of being hit at full concurrency every window. A pure *timeout* (an upstream slow to emit its first token, e.g. a long-reasoning model) books only a short soft penalty rather than the full cooldown, so a slow-but-healthy provider doesn't flap out of rotation. Customize the status set via the `health.error_codes` dashboard/admin setting (comma-separated status codes) and the base window via `health.cooldown` (set it to `0` to disable cooldown entirely). A 404 on `/v1/completions` permanently flags that provider as not supporting the legacy endpoint (until restart).

Between rotation attempts the gateway waits a small exponential backoff (`ATTEMPT_BACKOFF_BASE`, default 100ms, capped at 2s, jittered) so one client request that draws several retryable failures doesn't become a burst against an already-rate-limiting upstream.

**Self-heal within one request**: a direct provider call or an unpinned combo member automatically rotates across that provider's *other* healthy keys — up to `MAX_ACCOUNT_ATTEMPTS_PER_PROVIDER` of them — before the request fails, so a single client call transparently survives one or more keys being rate-limited or out of credit. Pinned combo members (a member bound to one specific key) don't have siblings to fall back to *within that member*, but a same-provider sibling pinned to a **different** key on another combo member still rotates in normally.

### Egress proxy pool (optional)

Some upstreams rate-limit per **source IP** rather than per key — in that case a pool of 10 keys behind one IP still hits one shared ceiling, and no amount of key rotation helps. For those upstreams, the gateway keeps one shared **egress proxy pool** (dashboard → **Proxies**): entries are `http`/`https`/`socks5`/`socks5h` URLs with an explicit port (e.g. `socks5://user:pass@1.2.3.4:1080`), and validation happens at save time so a typo'd entry is a clear `400`, not a mystery dial failure mid-request.

**Egress is pinned per API key, not rotated.** In the provider editor, each account/key row has an **egress dropdown**: pick one pool entry and every request dispatched with that key leaves through that exact proxy — deterministic, so a key's upstream identity is stable. The default is **direct** (the gateway dials from its own address). There is deliberately no automatic proxy rotation: round-robin made egress unpredictable (whichever entry was next in the circle served, so one dead entry degraded a rotating slice of every request). To spread load across IPs, generate/pin several keys and give each its own pool entry. Smart-mode heal retries reuse the *same* pinned proxy so a healed retry doesn't hop IPs mid-conversation with an upstream that just accepted the connection. Deleting a pool entry cleanly reverts its keys to direct.

**A key whose pinned proxy is unusable is skipped, never silently unpinned.** If the pinned entry is deleted (pins are cleared on delete), disabled, or cooling down (see below), requests that would use that key are handed to the next eligible key instead — the gateway's own IP never substitutes for a pinned one. If every remaining key shares the same dead pin, the request fails with the attempt journal naming the proxy. Egress labels show in the gateway logs (`direct` vs the proxy's label) so "which IP did this 429 come from" is answerable at a glance; credentials are never logged (labels fall back to `scheme://host`, never the full URL).

**Connections stay warm for free.** Each pool entry gets one cached HTTP client whose transport is tuned for keep-alive reuse (10 idle sockets per origin, 90s idle lifetime), so repeat requests reuse the already-open TCP/TLS tunnel instead of paying connect+handshake per attempt. No fake traffic is ever sent — warmth comes purely from real requests sharing sockets, so an idle pool costs zero proxy bandwidth.

**Health is passive, not probed.** There is deliberately no background health checker pinging through your proxies (that would burn metered proxy bandwidth 24/7 to answer a question real traffic answers anyway). Instead each entry carries a lightweight alive/dead state learned only from real dispatches, shown in the dashboard **Proxies** table as `Alive` / `Dead · Ns` / `Unknown`:

- Any HTTP response through a proxy — even a `429`/`5xx` — proves the path to and through it is alive and clears its state to `Alive` (an error status says the *upstream* rejected the request, not that the proxy is down).
- Only a transport-level dial failure (connection refused, timeout, TLS failure) marks it `Dead` and cools it down for the `health.cooldown` window (default 60s); while cooling, keys pinned to it are skipped (see above).
- `Unknown` means "never tried since restart" — not a verdict, just no data yet.

A dead proxy therefore self-recovers: the next real attempt after its cooldown elapses tries it again, and a single successful response flips it back to `Alive`.

**Manual check: the `Test` button.** Each row in the Proxies table has a **Test** button that fetches a tiny public trace endpoint *through that entry's real client* (the same dial path requests use) and shows the round-trip latency in ms plus the exit IP the target saw — so you can confirm the entry works and verify which IP it leaves from, without sending any traffic to your upstreams or waiting for real dispatches. A test never books health: it can neither cool an entry down nor clear an existing cooldown (only real traffic does that).

### Smart mode: `max_tokens` vs `max_completion_tokens`

Some models — OpenAI's reasoning tier, and any OpenAI-compatible upstream that mirrors that behavior (observed live against Lightning AI's `openai/gpt-5.6-sol`) — hard-reject whichever of `max_tokens` / `max_completion_tokens` the client didn't send, e.g. `"this model is not supported MaxTokens, please use MaxCompletionTokens"`. This can't be a provider-wide setting by default, because every *other* model on that same provider is usually fine with whichever field the client used — so out of the box, smart mode is fully automatic and needs no configuration:

1. **Reactive heal (zero config)**: the gateway detects this specific error shape from the upstream's response (matching on both field names appearing together, regardless of status code or exact wording — seen as both `400` and `500` in the wild) and transparently retries **once**, on the exact same key/URL, with the field renamed. Because this is a request-shape mismatch and not an account-scoped failure, the healed retry never burns the key into cooldown and never consumes a self-heal rotation attempt — a single-key provider heals just as well as a five-key one.
2. **Learned cache (removes the extra round trip after the first request)**: once a heal succeeds for a given account, the gateway remembers which field that account's model wants (in memory; cleared on restart) and applies it *proactively* on every later request for that same account — so only the very first request to a newly-added quirky key ever pays the extra round trip. If a provider's bound model later changes and the learned preference turns out to be stale, step 1 above still runs as a safety net and re-learns the correct answer.
3. **Manual override (zero round trips, ever)**: if you already know a key needs a specific field, set it explicitly and skip auto-detection entirely — a `token_param_mode` of `""` (auto, default), `max_tokens`, or `max_completion_tokens` can be set on a provider, on an individual account/key (overrides the provider), or on a combo member (overrides both). Precedence is most-specific-wins: combo member → account → provider → learned cache → auto passthrough. In the dashboard this is the "max_tokens field" dropdown next to each provider's Upstream model and each combo member row.

If the body already has neither or both fields, or a healed/overridden retry fails for an unrelated reason, the real upstream response passes straight through to the client as usual.

### Smart mode: token budget too small

Reasoning-tier models can accept a token-limit field name that's correct but still reject the request because the *value* is too small for the model to produce any visible output — e.g. `max_tokens: 1` (a common "does this key work" connection probe some clients send), or a low ceiling combined with reasoning overhead eating the whole budget. The gateway detects this specific error class (e.g. `"...max_tokens or model output limit was reached. Please try again with higher max_tokens."`) and transparently bumps the value up to a floor before retrying once, on the same key — same request-shape reasoning as above: it doesn't burn the key into cooldown or consume a rotation attempt, and it chains after the field-name heal so both problems can be fixed within a single client-visible attempt. The floor defaults to 16 and is configurable via `MIN_COMPLETION_TOKENS` (set to `0` to disable this heal entirely).

### Smart mode: tool calls rejected on `/v1/chat/completions`

Some reasoning-tier models refuse tool-calling requests on `/v1/chat/completions` outright, independent of any field values — observed live against Lightning AI's `openai/gpt-5.6-sol`: `"Function tools with reasoning_effort are not supported for gpt-5.6-sol in /v1/chat/completions. To use function tools, use /v1/responses or set reasoning_effort to 'none'."` Two heals handle this, tried in order:

1. **Responses-endpoint reroute**: when the error names `/v1/responses` as the fix, the gateway translates that exact request into Responses-API shape, dispatches it (non-streaming) to the same account's `/v1/responses` endpoint, and translates the reply back into a chat-completions response — the client, which called `/v1/chat/completions`, never sees any of this happen. If the client asked for a streaming response, the (necessarily non-streaming, upstream) reply is wrapped as a minimal single-shot `chat.completion.chunk` SSE stream instead of true token-by-token translation between the two very different SSE formats — a deliberate simplicity trade-off: the reply "types out" all at once rather than incrementally, but tool calls and text both come through correctly. This heal does not (yet) cache a learned preference per account, so every tool-call request to an affected key pays one extra round trip.
2. **`reasoning_effort: "none"` fallback**: for upstreams whose error message is accurate (unlike Lightning's, which — verified live, directly against their raw API — still rejects the request even with `reasoning_effort: "none"` set), this heal injects that field and retries on the same endpoint.

Neither heal fires unless the request actually carries a `tools` array, so it can never misfire on a plain chat request that happens to 500 for an unrelated reason.

## API examples

### List models

```bash
curl -H "Authorization: Bearer $GATEWAY_API_KEY" http://localhost:8080/v1/models
```

### Chat completions

```bash
curl -H "Authorization: Bearer $GATEWAY_API_KEY" \
     -H "Content-Type: application/json" \
     -d '{"model":"free-mix","messages":[{"role":"user","content":"hello"}]}' \
     http://localhost:8080/v1/chat/completions
```

Streaming works by adding `"stream": true`; the gateway passes SSE chunks through.

### Responses API

```bash
curl -H "Authorization: Bearer $GATEWAY_API_KEY" \
     -H "Content-Type: application/json" \
     -d '{"model":"free-mix","input":"Tell me a joke","instructions":"Be brief"}' \
     http://localhost:8080/v1/responses
```

If the chosen upstream provider lacks native Responses support, the gateway translates the request to chat completions and the response back to the Responses shape.

### Direct provider call

Use a provider's ID as the model to bypass combos:

```bash
curl -H "Authorization: Bearer $GATEWAY_API_KEY" \
     -H "Content-Type: application/json" \
     -d '{"model":"groq-llama3","messages":[{"role":"user","content":"hi"}]}' \
     http://localhost:8080/v1/chat/completions
```

### Admin endpoints

```bash
# JSON health/config dump
curl -H "Authorization: Bearer $GATEWAY_API_KEY" http://localhost:8080/admin/status

# Hot-reload the registry from the DB
curl -X POST -H "Authorization: Bearer $GATEWAY_API_KEY" http://localhost:8080/admin/reload

# Download SQL export
curl -H "Authorization: Bearer $GATEWAY_API_KEY" http://localhost:8080/admin/export -o backup.sql

# Import SQL (replaces all providers, combos, settings)
curl -X POST -H "Authorization: Bearer $GATEWAY_API_KEY" \
     -H "Content-Type: application/sql" --data-binary @backup.sql \
     http://localhost:8080/admin/import
```

### Probes

- `GET /healthz` — always 200 (liveness)
- `GET /readyz` — 200 if at least one provider is enabled, else 503

## Export / import

The dashboard's **Export/Import** page (or `GET/POST /admin/export|import`) produces a plain `.sql` file:

```sql
-- LLM Gateway Export
-- Generated: 2026-07-31T00:00:00Z
-- Version: 1
BEGIN TRANSACTION;
DELETE FROM combo_members;
DELETE FROM combos;
DELETE FROM providers;
DELETE FROM settings;
INSERT INTO providers (...) VALUES (...), (...);
...
COMMIT;
```

Import validates the header, runs inside a transaction, and rolls back on any error. **Import replaces all providers, combos, and settings.**

## Dashboard

Served at `/dashboard/`. Sign in with `DASHBOARD_PASSWORD`. Sections:

- **Overview** — provider/combo counts, requests today, live health table, recent requests
- **Providers** — CRUD, weight/tags/edit, enable toggle, test button
- **Combos** — CRUD with drag-to-reorder members (matters for `priority`), test button
- **Request Logs** — filter by provider/endpoint/errors, pagination, 24h stacked bar chart
- **Settings** — cooldown, rotation error codes, log retention
- **Export/Import** — SQL backup and restore

The frontend is vanilla JS with no build step, embedded in the binary via `go:embed`.

## Development

```bash
go build ./...     # build
go test ./...      # unit + integration tests
go vet ./...       # vet
```

Project layout:

```
cmd/gateway/         entry point, env parsing, bootstrap
internal/config/     env + domain types
internal/store/      SQLite open/migrate, CRUD, export/import
internal/registry/   in-memory provider/combo cache + health/cooldown
internal/proxy/      request translation, rotation/retry, SSE streaming
internal/auth/       Bearer API key + dashboard session auth
internal/dashboard/  dashboard JSON API + embedded SPA
internal/middleware/ logging + panic recovery
```

## Error behavior

| Scenario | Behavior |
|---|---|
| Upstream 401 / 402 / 403 / 408 / 425 / 429 / 5xx | Rotate to the next account (same provider first, then next combo member), apply per-account cooldown |
| Upstream 404/405 on an *optional* endpoint (legacy `/v1/completions`, `/v1/embeddings`, native `/v1/responses`) | Mark provider unsupported for that endpoint, rotate |
| Upstream 404/405 on `/v1/chat/completions` | Surface the real upstream body unchanged — chat.completions is mandatory for every provider, so a 404 there means a bad base_url/auth/body, not a missing endpoint |
| Upstream rejects `max_tokens`/`max_completion_tokens` (wrong one for that model) | Auto-corrected and retried once on the same key, transparent to the client (see [Smart mode](#smart-mode-max_tokens-vs-max_completion_tokens)) |
| Every account/combo member exhausted after a retryable status | Surface the last real upstream status AND its body (plus `Retry-After` / `X-RateLimit-*`) instead of a generic error |
| Every account/combo member exhausted with no upstream response at all | `502` with OpenAI-shaped error |
| Upstream connect/header timeout | Rotate; a pure timeout books only a short soft penalty (see [Failure & cooldown](#failure--cooldown)) |
| Upstream stalls mid-stream (no chunk for `STREAM_STALL_TIMEOUT`) | Emit an SSE error frame (chat) / `response.failed` (Responses), then end the stream |
| Client disconnects mid-stream | Upstream request aborted (no eager rotation) |
| Stream stalls >90s between chunks | Stream gracefully terminated |
| Bad/missing API key | `401`, no upstream call |
| Unknown model | `404` OpenAI-shaped error |
| `/v1/embeddings` addressed to a combo id | `404` — embeddings require a direct provider id (by design, see [Combos](#combos)) |
| Body too large | `413` |
| Import without export header | `400`, no DB change |
| Import DB error | `500`, transaction rolled back |

## License

MIT
