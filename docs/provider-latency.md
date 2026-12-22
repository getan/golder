# Provider timing and transport options

Shared across Chat Completions, Responses, Messages and Gemini v1beta. The
wire is the protocol the resolved driver actually uses, not the model name.
Compatible gateways do **not** necessarily support the same optional features.

## Measuring a turn

For the TUI use a private trace file (see [TUI timing](tui-latency.md)):

```sh
trace_file=$(mktemp /tmp/golder-timing.XXXXXX)
GOLDER_TUI_TRACE="$trace_file" golder
grep 'request-trace' "$trace_file"
```

`GOLDER_REQUEST_TRACE=1` instead writes summaries to stderr, useful headless.
Both are off by default. The runtime logs one summary per assistant turn,
not one per tool or one per entire conversation. It includes provider/model
labels, prompt/tool fingerprints and counts, not prompt or response text,
API keys, proxy addresses or raw errors. Treat this metadata as private.

* `build_ms`, `first_sse_ms` (first event, including WebSocket),
  `first_token_ms` (first model progress including reasoning or a tool call),
  `first_delivery_ms` (first update reaching the runtime) and `total_ms` are
  measured from TUI/REPL submission, run start for other callers, or the start
  of a subsequent tool turn. They are not measurements of terminal paint.
* `attempts` counts sends, including fallbacks. `status` is the final verdict.
  `request_bytes` is the first body size before HTTP compression; `wire_bytes`
  is the latest payload size without HTTP/framing overhead. `encoding` is the
  latest request encoding. Never infer network speed from token counts.
* `route`, `http`, `reused`, `dns_ms`, `tcp_ms`, `tls_ms`, `acquire_ms`,
  `upload_ms`, `ttfb_ms` and `headers_ms` describe the last attempt. Acquisition
  includes waiting for a connection; upload starts at acquisition. TTFB and
  headers are relative to the send start, `uploaded_at_ms` to turn start.
  Missing phases are -1 (e.g. connection already warm). `prewarm=pooled`
  indicates transport reuse; `hit` means adopting a speculative connection.
* `cache=unknown` means no cache metric, **not** a miss. `miss` means an
  explicit zero; `write` means creation without a read. `cache_read` includes
  cached tokens already counted in Chat, Responses and Gemini input. Only
  Messages adds separate cache reads/writes to its uncached input budget.
  Compare `prefix` (full system and ordered tools) with `static_prefix`
  (before Environment and ordered tools). Neither includes history or proves
  backend cache reuse.

Compare cold and warm turns separately on the same route, model, thinking
level, tools and similar prompt sizes. Alternate settings in fresh processes;
compare median and p95 with retries and cache states annotated. Real model
requests can incur charges. No model requests are made by preconnect.

## Controls

`*_ENDPOINTS` values are comma-separated **API roots**, including scheme,
port and path, e.g. `https://relay.example/v1`. No wildcards, credentials,
queries or fragments. Add a root only after confirming support for the chosen
wire/model. These settings never change provider or proxy selection.

| Setting | Effect |
| --- | --- |
| `GOLDER_PREWARM=0` | Disable speculative connections. Normally trusted interactive sessions warm once at startup and runs warm before tool sync. HTTPS uses TLS with ALPN, proxies and WS upgrades warm TCP only. A foreground dial can race a slow warmup after 5 ms. Up to 16 pending/ready sockets; 5 s dial budget, up to 30 s unused lifetime (5 s for h2). |
| `GOLDER_PROMPT_CACHE=0` | Disable Messages ephemeral breakpoints. Otherwise enabled for the native Anthropic API root and `GOLDER_MESSAGES_CACHE_ENDPOINTS`. Breakpoints cover tools, static system and most recent eligible message. Cache writes may cost more than ordinary input. Existing OpenAI session routing is independent. |
| `GOLDER_REQUEST_COMPRESSION=auto` | Opt into gzip for native Anthropic Messages and zstd for OpenAI Responses HTTP. `GOLDER_GZIP_ENDPOINTS` / `GOLDER_ZSTD_ENDPOINTS` enable compatible roots on any HTTP wire. For replayable bodies 32 KiB–32 MiB, require estimated savings of 15 ms after compression CPU time, using `GOLDER_UPLINK_MBPS` (integer, default 10). An explicit 415 retries once without encoding. Leave unset for plain uploads. |
| `GOLDER_RESPONSES_WS=1` | Opt into Responses WebSocket mode for OpenAI or `GOLDER_WS_ENDPOINTS`. Requires a session ID and a reusable route. Other wires, concurrent calls on a busy driver and Command Code use HTTP. |
| `GOLDER_SERVICE_TIER=priority` | **Potentially higher fees.** Explicit opt-in for OpenAI Chat and Responses. `GOLDER_TIER_ENDPOINTS` allows compatible roots to receive `priority` or the gateway-specific `ultrafast` value. No automatic paid upgrade. |

Extended cache retention is **off by default**. `GOLDER_CACHE_24H_ENDPOINTS`
requests `prompt_cache_retention=24h` only for explicitly listed Chat and
Responses roots. Confirm model support and data retention requirements first:
extended caching is distinct from storing responses and may be incompatible
with zero data retention. Do not opt in a shared root with unsupported models.

WebSocket mode uses `response.create` with `store=false`, including on HTTP
fallback. The driver reuses
one socket for up to 90 s idle or 50 minutes total. It checks the route,
account, session, model, tier, instructions and tools. Only matching replay
history and the last response ID qualify for `previous_response_id` plus
incremental input. Edited history uses full input. An upgrade failure falls
back before submission; an explicit missing prior response before generation
allows a full HTTP replay. A disconnect after writing with unknown outcome
is surfaced, not automatically resubmitted. No paid warmup generation,
cross-session continuation or persistent response-ID database is used.
