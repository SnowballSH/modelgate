# modelgate

A single-binary, OpenAI-compatible LLM gateway in front of Anthropic,
OpenAI and OpenRouter. It issues its own revocable client keys and meters spend per key
and globally against hard monthly ceilings, so one set of provider
credentials can serve many clients without being handed to any of them.
Requests for Anthropic models are translated to the Anthropic Messages
API (streaming included); OpenAI models go to Chat Completions, or to the
Responses API when the model table says so; OpenRouter models go to its
Chat Completions API, pinned to the hosts the table names. modelgate
supplies the model name, spend accounting, and error responses. A key-management page
is embedded in the binary.

The per-field contract for every upstream — what is translated, passed
through, rejected or dropped — is in
[docs/compatibility.md](docs/compatibility.md). Release history is in
[CHANGELOG.md](CHANGELOG.md).

## Quickstart

```sh
mkdir -p /tmp/modelgate
printf '%s' "$ANTHROPIC_API_KEY" > /tmp/modelgate/anthropic.key
openssl rand -hex 32 > /tmp/modelgate/proxy.secret
cat > /tmp/modelgate/models.json <<'EOF'
{"models": {"claude-sonnet-5": {
  "provider_model": "claude-sonnet-5",
  "input_usd_per_mtok": 2.0, "output_usd_per_mtok": 10.0,
  "cache_read_usd_per_mtok": 0.20, "cache_write_usd_per_mtok": 2.50}}}
EOF

PUBLIC_ADDR=127.0.0.1:8080 ADMIN_ADDR=127.0.0.1:8081 METRICS_ADDR=127.0.0.1:8082 \
DATA_DIR=/tmp/modelgate/data \
ANTHROPIC_API_KEY_FILE=/tmp/modelgate/anthropic.key \
MODELS_CONFIG_FILE=/tmp/modelgate/models.json \
BUDGET_MONTHLY_USD=50 \
ADMIN_ALLOWED_USERS=you \
ADMIN_PROXY_SECRET_FILE=/tmp/modelgate/proxy.secret \
go run ./cmd/modelgate
```

Create a key through the admin API. In production a reverse proxy adds
both headers after authenticating you (see [Admin boundary](#admin-boundary));
here you add them yourself:

```sh
curl -s -X POST 127.0.0.1:8081/api/keys \
  -H "X-Modelgate-Proxy-Secret: $(cat /tmp/modelgate/proxy.secret)" \
  -H 'Remote-User: you' -H 'Content-Type: application/json' \
  -d '{"label": "laptop"}'
```

Then use the returned `full_key` like any OpenAI endpoint:

```sh
curl -s 127.0.0.1:8080/v1/chat/completions \
  -H "Authorization: Bearer mg_..." \
  -d '{"model": "claude-sonnet-5", "messages": [{"role": "user", "content": "hi"}]}'
```

A container image is published as `ghcr.io/snowballsh/modelgate` on each
tag, tagged with the version and `latest`, and built with the tag as the
version `modelgate --version` prints (an unreleased build prints `dev`).
The pre-built admin UI is checked in under `webui/dist`, so
`go build ./cmd/modelgate` needs no JavaScript toolchain.

## Listeners

| Listener | Serves | Auth |
|---|---|---|
| `PUBLIC_ADDR` | `POST /v1/chat/completions`, `GET /v1/models` | `Authorization: Bearer` modelgate key |
| `ADMIN_ADDR` | Admin JSON API under `/api/`, the embedded admin UI everywhere else | Proxy secret and an allowlisted identity |
| `METRICS_ADDR` | `GET /metrics` (Prometheus), `GET /ready` | None: keep it on loopback |

The listeners share no routes. Any other path answers
`404 {"error":{"type":"invalid_request_error","code":"not_found"}}`.

## Configuration

All configuration is environment variables. The service refuses to start
when a required value is missing, malformed or unreadable — there is no
partial startup — and it refuses before any port opens.

| Variable | Meaning | Default and validation |
|---|---|---|
| `PUBLIC_ADDR` | Public listener address | Required |
| `ADMIN_ADDR` | Admin listener address | Required |
| `METRICS_ADDR` | Metrics and readiness listener address | Unset disables the listener |
| `DATA_DIR` | Directory for the SQLite store; created `0700` if missing | Required, must be writable |
| `MODELS_CONFIG_FILE` | The [model table](#model-table) | Required, must load |
| `BUDGET_MONTHLY_USD` | Global hard spend ceiling per UTC calendar month | Required; a positive finite number (`0`, negatives, `NaN` and `Inf` are refused) |
| `BUDGET_MONTHLY_USD_ANTHROPIC` | Hard spend ceiling per UTC calendar month for the table's `anthropic` models, on top of the global budget | Unset: no ceiling of its own; otherwise validated like `BUDGET_MONTHLY_USD` |
| `BUDGET_MONTHLY_USD_OPENAI` | The same for the table's `openai` models | Unset: no ceiling of its own; otherwise validated like `BUDGET_MONTHLY_USD` |
| `BUDGET_MONTHLY_USD_OPENROUTER` | The same for the table's `openrouter` models | Unset: no ceiling of its own; otherwise validated like `BUDGET_MONTHLY_USD` |
| `ADMIN_ALLOWED_USERS` | Comma-separated identities allowed on the admin listener, matched exactly; blanks are dropped | Required, at least one identity |
| `ADMIN_PROXY_SECRET_FILE` | File holding the secret the reverse proxy sends as `X-Modelgate-Proxy-Secret`; trailing CR/LF characters are trimmed | Required; the secret must be at least 32 bytes |
| `ADMIN_IDENTITY_HEADER` | Header carrying the authenticated identity | `Remote-User` |
| `ANTHROPIC_API_KEY_FILE` | Anthropic credential file | Required when the table has an Anthropic model; must be non-empty |
| `ANTHROPIC_BASE_URL` | Anthropic origin | `https://api.anthropic.com` |
| `OPENAI_API_KEY_FILE` | OpenAI credential file | Required when the table has an OpenAI model; must be non-empty |
| `OPENAI_BASE_URL` | OpenAI origin | `https://api.openai.com` |
| `OPENROUTER_API_KEY_FILE` | OpenRouter credential file | Required when the table has an OpenRouter model; must be non-empty |
| `OPENROUTER_BASE_URL` | OpenRouter API base, without `/v1` | `https://openrouter.ai/api` |
| `DEFAULT_MAX_TOKENS` | Output cap sent when a request names none and the model's row sets no `default_max_tokens` | `4096`; a positive integer no larger than `MAX_OUTPUT_TOKENS` |
| `MAX_OUTPUT_TOKENS` | Largest output (`n` × the cap) a request may ask for; larger requests get a 400 | `128000`; a positive integer |
| `MAX_BODY_BYTES` | Public request body limit | `1048576` (1 MiB); a positive integer |
| `RATE_LIMIT_PER_KEY_RPM` | Per-key request rate (token bucket, burst equal to the rate) | `60`; a positive integer |
| `MAX_CONCURRENT_REQUESTS` | Global cap on admitted requests in flight | `8`; a positive integer |
| `MAX_CONCURRENT_BODIES` | Global cap on request bodies being read, parsed and translated before admission; see [Request body memory](#request-body-memory) | `MAX_CONCURRENT_REQUESTS`; a positive integer |
| `MAX_BODIES_PER_KEY` | Cap on the body slots one key holds at once | A quarter of `MAX_CONCURRENT_BODIES`, rounded up (2 for 8); a positive integer no larger than `MAX_CONCURRENT_BODIES` |
| `REQUEST_DEADLINE` | Hard per-request deadline, streams included (Go duration) | `10m`; positive |
| `WEB_SEARCH_ENABLED` | Gateway-wide switch for provider-native [web search](#web-search) | `false`; `true` or `false` (also `1`/`0`, `t`/`f`, `TRUE`/`FALSE`); anything else refuses startup |

Fixed timings: a public request body must arrive within 30 seconds of the
headers, request headers within 10 seconds, idle keep-alive connections
close after 2 minutes, and a stream that sends nothing for 5 minutes is
aborted with `504 timeout`.

## Model table

`MODELS_CONFIG_FILE` maps public model IDs to the provider that serves
them, the provider's own model name, USD prices per million tokens, and
optionally the request features the provider refuses for that model. A
request naming a model absent from the table is refused, and a table
entry without all four prices refuses the whole table: an unpriced
request can never run.

| Field | Meaning |
|---|---|
| `provider` | `anthropic` (the default), `openai` or `openrouter`. |
| `openrouter` | Required on `openrouter` rows and refused on others: `{"only": [...]}`, the OpenRouter host slugs that may serve the model. See [OpenRouter](#openrouter). |
| `upstream_api` | Which OpenAI API serves the model: `chat_completions` (the default) or `responses`. An `openrouter` model takes only `chat_completions`. An unknown value, or any value on an Anthropic model, refuses the table. |
| `provider_model` | The model name sent upstream. Required. |
| `input_usd_per_mtok`, `output_usd_per_mtok`, `cache_read_usd_per_mtok`, `cache_write_usd_per_mtok` | All four required, all positive. |
| `forced_tool_choice` | Optional boolean, default `true`. `false` declares that the model refuses forced tool use, and modelgate answers a request whose `tool_choice` is `"required"`, a named function or custom tool, or an `allowed_tools` set in `required` mode with a 400 of its own. |
| `reasoning_efforts` | Optional list of the `reasoning_effort` levels the model accepts, compared against the request's `reasoning_effort` before translation and drawn from `none`, `minimal`, `low`, `medium`, `high`, `xhigh`, `max` (exact, lowercase). A request naming any other level gets a 400 of its own. Omitted or `null` accepts every level; an empty list or an unknown level refuses the table. |
| `default_max_tokens` | Optional integer, 1–128000: the output cap sent when a request names neither `max_completion_tokens` nor `max_tokens`. Absent, the gateway's `DEFAULT_MAX_TOKENS` applies. A value above `MAX_OUTPUT_TOKENS` refuses startup. |
| `sampling` | Optional boolean: whether `temperature` and `top_p` are forwarded. `false` removes both before the provider call. Absent means `true` on `anthropic` and `chat_completions` rows and `false` on `responses` rows. |
| `image_input` | Optional boolean, default `false`. `true` translates `image_url` content parts on `anthropic` and `responses` rows; otherwise such a request gets a 400 naming the model (`model <id> does not support image input`), whichever message role carries the image: the check runs before translation, so the translator's own `unsupported content part: image_url` surfaces only on a row with `image_input: true`, for an image in a `system`, `assistant` or `tool` message. A `chat_completions` row forwards `text`, `image_url` and `refusal` parts unchanged either way and refuses any other part type. |
| `price_tiers` | Optional list of `{"above_input_tokens", "input_usd_per_mtok", "output_usd_per_mtok", "cache_read_usd_per_mtok", "cache_write_usd_per_mtok"}`. When a prompt's input tokens — uncached, cache-read and cache-write together — exceed a threshold, the whole request is booked at that tier's four prices. Thresholds are positive and strictly ascending and every price is positive; `[]` refuses the table. |
| `max_input_tokens` | Optional positive integer, written as a JSON integer (`1e6` and `1000000.0` refuse the table): the largest prompt, in tokens, the provider accepts for the model — its context window, unless the provider documents that it rejects any prompt above a smaller input maximum whatever the output cap. Admission bounds the request's prompt at this figure (see Spend ceilings); booking does not. A value that is not a positive integer, or a `price_tiers` threshold at or above it (a tier no prompt can reach), refuses the table. Absent, the prompt is bounded by the body alone. |
| `cache_ttl` | Optional, `"5m"` (the default) or `"1h"`, `anthropic` rows only: the lifetime requested on every cache breakpoint. Set `cache_write_usd_per_mtok` to the price of that lifetime (2× input for `"1h"`, 1.25× for `"5m"`). |
| `web_search` | Optional object, `anthropic` and `responses` rows only: the row's provider-native [web search](#web-search). All four fields are required: `tool` (`"web_search_20250305"` on an Anthropic row, `"web_search"` on a Responses row), `usd_per_search` (positive), `max_uses` (1–10: the most searches one request may run) and `input_tokens_per_search` (1–10,000,000: the input one search may add to every later iteration, used only for the reservation). Absent or `null`, the row cannot search. Anything else refuses the table. |

The limits are checked after the key's model allowlist and before the
request takes a concurrency slot or reserves any cost, so a refused
request holds no shared capacity, books nothing and never reaches the
provider. The 400 names the model and the rule:

```json
{"error": {"type": "invalid_request_error", "code": "invalid_request_error",
  "message": "model claude-opus-5-5 does not support forced tool_choice; use \"auto\""}}
```

Fields the running build does not know are ignored, so a table written
for a newer release loads in an older one (without the newer rules: v0.6.0
serves a v0.7.0 table with none of the five fields above, and v0.8.0
serves a table with `web_search` blocks as if it had none), and a table
written for an older release loads unchanged.

OpenAI reports cache writes on the Responses API as
`input_tokens_details.cache_write_tokens`, part of `input_tokens`, and
bills them at its cache-write rate (1.25× input for the default
30-minute lifetime), so set `cache_write_usd_per_mtok` to that rate.
Since v0.9.0 the gateway books them at it; v0.8.0 and earlier booked
them as plain input. A `chat_completions` row reports no cache writes. Each provider referenced by the table
must have its credential file configured, and each gets its own circuit
breaker.

### OpenRouter

OpenRouter resells one model through many hosts at different prices and
data policies, so an `openrouter` row names its hosts and every request
carries OpenRouter's `provider` object:

- `only`: the row's hosts. Pick hosts that share the row's prices. A bare
  slug also matches that host's variants and service tiers.
- `zdr: true` and `data_collection: "deny"`: zero-retention endpoints. They
  also admit OpenRouter's Safety Retention endpoints, which may keep prompts
  to prevent abuse, unless the OpenRouter account's privacy setting is **ZDR
  only**. Set it before using the provider.
- `max_price`: the row's dearest input and output prices. A host that
  raises its price stops being used, and with none left the request fails.

A client's own `provider` object is ignored. Other differences from an
`openai` `chat_completions` row:

- The output cap is sent as `max_tokens` alone, the larger of the client's
  two caps, because hosts may ignore `max_completion_tokens`.
- A request is booked at the table's price or at the `usage.cost`
  OpenRouter reports, whichever is higher.
- OpenRouter can report a failure inside a 200. It is answered, counted and
  logged as the failure it is, and any usage it reports is booked. It is
  retried only when it delivered no output and reported no usage.
- A call that ends with no output and no reported usage books nothing, though
  OpenRouter may still charge for its prompt. Set a credit limit on the key at
  OpenRouter as the backstop.
- Reasoning is not forwarded. A stream cut after its first chunk is booked at
  its whole output cap, since hidden reasoning may have been billed.
- Only `function` tools are accepted. OpenRouter runs and bills its own server
  tools, which no reservation covers.
- A flagged prompt or a refusal answers 400 and does not count toward the
  circuit breaker. Missing credit or a spent key limit is a
  `provider_auth_error`; a full in-flight budget is a rate limit.
- A host may ignore `stop`, `seed` or the penalties, and nothing reports it.

A current table, at the providers' published prices:

```json
{
  "models": {
    "claude-opus-5-5": {
      "provider_model": "claude-opus-5-5",
      "forced_tool_choice": false,
      "input_usd_per_mtok": 4.0,
      "output_usd_per_mtok": 20.0,
      "cache_read_usd_per_mtok": 0.2,
      "cache_write_usd_per_mtok": 5.0
    },
    "claude-sonnet-5": {
      "provider_model": "claude-sonnet-5",
      "input_usd_per_mtok": 2.0,
      "output_usd_per_mtok": 10.0,
      "cache_read_usd_per_mtok": 0.2,
      "cache_write_usd_per_mtok": 2.5
    },
    "claude-haiku-4-5": {
      "provider_model": "claude-haiku-4-5",
      "input_usd_per_mtok": 1.0,
      "output_usd_per_mtok": 5.0,
      "cache_read_usd_per_mtok": 0.1,
      "cache_write_usd_per_mtok": 1.25
    },
    "gpt-6-sol": {
      "provider": "openai",
      "upstream_api": "responses",
      "provider_model": "gpt-6-sol",
      "reasoning_efforts": ["none", "low", "medium", "high", "xhigh", "max"],
      "input_usd_per_mtok": 2.0,
      "output_usd_per_mtok": 10.0,
      "cache_read_usd_per_mtok": 0.2,
      "cache_write_usd_per_mtok": 2.0
    },
    "gpt-5.6-terra": {
      "provider": "openai",
      "upstream_api": "responses",
      "provider_model": "gpt-5.6-terra",
      "input_usd_per_mtok": 2.0,
      "output_usd_per_mtok": 12.0,
      "cache_read_usd_per_mtok": 0.2,
      "cache_write_usd_per_mtok": 2.0
    },
    "gpt-6-luna": {
      "provider": "openai",
      "upstream_api": "responses",
      "provider_model": "gpt-6-luna",
      "reasoning_efforts": ["none", "low", "medium", "high", "xhigh", "max"],
      "input_usd_per_mtok": 0.1,
      "output_usd_per_mtok": 0.5,
      "cache_read_usd_per_mtok": 0.01,
      "cache_write_usd_per_mtok": 0.1
    }
  }
}
```

Claude Opus 5.5 and Claude Fable 5.1 refuse forced tool use; GPT-6 Sol
and Luna have no `minimal` effort. Anthropic cache writes above are the
five-minute rate, 1.25× input; a row with `cache_ttl: "1h"` carries the
one-hour rate, 2× input. A model whose price changes with prompt size
declares `price_tiers`, and admission reserves at the dearest tier.

## Request parameters on Anthropic models

| Request field | Handling |
|---|---|
| `reasoning_effort` | Translated to `output_config.effort`. `none` and `minimal` map to `low`; `low`, `medium`, `high`, `xhigh` and `max` pass through; anything else is a 400. Omitting it leaves the model's default (`medium` on Claude Opus 5.5, `high` on most others). |
| `temperature`, `top_p` | Forwarded, unless the row declares `sampling: false` or `reasoning_effort` is set: models that accept effort reject a temperature other than 1.0 and a `top_p` below 0.99, so effort displaces both. |
| `frequency_penalty`, `presence_penalty`, `seed`, `logprobs`, `top_logprobs`, `logit_bias` | Dropped, and named in `X-Modelgate-Dropped-Params`. |
| `stop` | Forwarded as `stop_sequences`. A `null`, an empty string, and a list with no non-empty entry all mean unset. |
| `system`, `developer` messages | Folded into the `system` prompt, which carries a prompt-cache breakpoint. |
| `response_format`, `n` other than 1 | Rejected with a 400. |

Anthropic's list of effort-supporting models does not name
`claude-haiku-4-5`, so a `reasoning_effort` on that model is refused
upstream: the client gets `400 invalid_request_error` with modelgate's
fixed message ("the provider rejected the translated request"), and the
upstream's own reason goes to the log, never to the client. Top-level
effort shapes the rendered prompt, so changing it between requests does
not reuse Anthropic's cached prefixes from earlier turns.

## Request parameters on the Responses upstream

| Request field | Handling |
|---|---|
| `reasoning_effort` | Sent as `reasoning.effort` unchanged; anything outside `none`, `minimal`, `low`, `medium`, `high`, `xhigh` and `max` is a 400. Declare a model's accepted levels with `reasoning_efforts` to have modelgate refuse the rest; otherwise an unsupported level is refused upstream. |
| `temperature`, `top_p` | Dropped unless the row declares `sampling: true`: this upstream serves reasoning models, which accept only the default of either. |
| `max_completion_tokens`, `max_tokens` | Sent as `max_output_tokens`, which caps reasoning and visible output together. |
| `system`, `developer` messages | Folded into `instructions`. |
| `response_format` | Translated to `text.format`. |
| `stop`, `frequency_penalty`, `presence_penalty`, `seed`, `logprobs`, `top_logprobs`, `logit_bias` | Dropped, and named in `X-Modelgate-Dropped-Params`. |
| `n` other than 1 | Rejected with a 400. |

Requests are sent with `store: false`, so nothing is retained upstream.
The known cost of that: a Chat Completions history carries no reasoning
items, so an assistant tool call goes back with its `call_id` alone and
the model re-reasons after every tool result — reasoning it bills for and
`max_output_tokens` caps alongside the answer.

## Web search

A client opts a request into provider-native web search with the Chat
Completions field `web_search_options`; `{}` turns it on. Three switches
decide what happens to it:

1. `WEB_SEARCH_ENABLED`, gateway-wide, default `false`.
2. The key's `web_search` flag, default `false`, set through the admin
   API or UI.
3. The model row's `web_search` block.

With either of the first two off, the field is dropped unread and named
in `X-Modelgate-Dropped-Params` (`web_search_options`), and the request
proceeds without search, so turning search off never breaks a chat
client that always sends the field. With both on, the field is read
strictly (an object with only `search_context_size` — `low`, `medium` or
`high` — and `user_location` — `{"type": "approximate", "approximate":
{"city", "region", "country", "timezone"}}`, `country` a two-letter
code), and a request is refused with `400 invalid_request_error` when the
field is malformed (outcome `web_search_invalid`), when the row has no
`web_search` block (`model <id> does not support web search`, outcome
`web_search_unsupported`), or when it also carries `tools` (outcome
`web_search_with_tools`): search with client tools is refused to keep
injected page text away from anything that acts. The client's own object
is never forwarded; the upstream gets the row's tool:

- **Anthropic:** `{"type": "web_search_20250305", "name": "web_search",
  "max_uses": <row max_uses>, "user_location": ...}`, the basic tool,
  which runs no code execution and is eligible for zero data retention.
  `search_context_size` has no Anthropic equivalent and is named
  dropped (`web_search_options.search_context_size`).
- **Responses:** `{"type": "web_search", "search_context_size": ...,
  "user_location": ...}` and a top-level `max_tool_calls` of the row's
  `max_uses`.

The answer cites its sources the way Open WebUI reads them: each distinct
`http(s)` source, in first-use order, becomes one `url_citation`
annotation `{"type": "url_citation", "url_citation": {"url", "title"}}`
(streamed in `delta.annotations`, and in `message.annotations` otherwise),
and the cited text is followed by `[n]` markers naming those annotations.
Anthropic requires citations to be shown when its output is shown to end
users. Search blocks and search calls themselves never reach the client.

**Cost.** A search costs the row's `usd_per_search` plus its results as
input tokens, re-read on every later sampling of the provider's
server-side loop. Admission reserves `max_uses` (U) fees and the input the
loop can bill for a prompt bound P, A = `input_tokens_per_search` and the
request's output cap O. Anthropic's loop samples up to 10 times whatever
U is (past the last search Claude can keep asking and get
`max_uses_exceeded`); all U searches can run in parallel in the first
sampling, and every later sampling re-reads their results and what the
earlier samplings wrote: `10·P + 9·(A·U + O)`. The Responses API's
`max_tool_calls` stops after U calls, so at most U + 1 samplings:
`(U+1)·P + U·A·U`. Neither bound is held at `max_input_tokens`, since
the loop's billed input can exceed the context window. At U = 3,
A = 25,000 and P = 10,000, a Claude Fable 5.1 row with a 32,000-token
output cap holds about $22.89. Booking adds `usd_per_search` per search to the reported token
cost: Anthropic's `usage.server_tool_use.web_search_requests`, and on the
Responses API, which reports no count, every `web_search_call` output
item. A stream cut before its final usage books the searches it showed
and the input that loop could have billed. See
[docs/compatibility.md](docs/compatibility.md#web-search).

## Public API

`POST /v1/chat/completions` and `GET /v1/models`, OpenAI's wire format.
Authenticate with `Authorization: Bearer mg_<id>_<secret>`; a missing,
malformed, unknown, revoked or expired key gets `401 invalid_api_key`,
and the body is not read until the key checks out. `GET /v1/models` lists
the table's models the key may use.

A request is admitted in this order: the key, the key's rate limit, a
body slot, the body (size and read deadline), the JSON, the model and
the key's allowlist, the model's declared limits, the web search
switches, the translation for
the model's upstream, the output bounds, a concurrency slot, a
reservation of the request's worst-case cost against the key quota, the
monthly budget and the monthly ceiling of the model's provider, then the
provider's circuit breaker. The reservation's refusals come in this
order: a spent key quota, a spent global budget, a spent provider
ceiling, then `cap_reserved` when any of the three is reached only by
requests in flight. A request the gateway cannot translate is therefore
refused with a 400 before it holds a concurrency slot or reserves any
cost, and a request refused for its key, its rate or a full set of body
slots is answered without its body being read. A request refused for
want of a body slot has already spent one of its key's rate tokens. On
a `chat_completions` row that includes a message whose
`content` is neither a string, `null` nor an array of JSON objects, each
with exactly one lowercase `type` of `text`, `image_url` or `refusal`, and only the keys that type allows (`text`: `type`, `text`, `cache_control`; `image_url`: `type`, `image_url`; `refusal`: `type`, `refusal`), each key spelled exactly and at most once
(`invalid message content: ...`), because the gateway counts that row's
image parts before forwarding them; v0.6.0 forwarded such content unread.

A response whose request carried parameters the upstream cannot honour
or the row drops names every one of them in `X-Modelgate-Dropped-Params`; see
[docs/compatibility.md](docs/compatibility.md).

Every response carries `X-Request-ID`: the caller's own value when it is
1–128 characters of `A-Z a-z 0-9 - _ . :`, otherwise a minted
`req_<32 hex>`. The request log line carries the same id.

A 429 that waiting will clear carries `Retry-After` in whole seconds: the
time until the key's rate bucket refills, `1` when every concurrency
slot, every gateway body slot or every one of the key's body slots is
taken, and `5` for `cap_reserved`. A 429 for an exhausted quota, budget
or provider ceiling carries `x-should-retry: false` instead, which the
OpenAI SDKs honour; only the next month or an operator clears it. An
upstream 429 is answered as `rate_limited` without `Retry-After`.

### Errors

Every error is OpenAI's shape,
`{"error": {"message": "...", "type": "...", "code": "..."}}`. The message
is modelgate's own: an upstream's error body never reaches the client.

| Status | `type` | `code` | When |
|---|---|---|---|
| 400 | `invalid_request_error` | `invalid_request_error` | Invalid JSON, a field modelgate or the upstream refuses, a non-positive `max_tokens` or `n`, output above `MAX_OUTPUT_TOKENS`, a declared model limit, or any other upstream 4xx |
| 400 | `invalid_request_error` | `context_length_exceeded` | The upstream says the conversation does not fit the context window; `param` is `messages` |
| 401 | `authentication_error` | `invalid_api_key` | The key is missing, unknown, revoked or expired |
| 404 | `invalid_request_error` | `model_not_found` | The model is not in the table, or not on the key's allowlist |
| 404 | `invalid_request_error` | `not_found` | Unknown route |
| 408 | `invalid_request_error` | `request_timeout` | The body did not arrive within 30 seconds |
| 413 | `invalid_request_error` | `request_too_large` | The body exceeds `MAX_BODY_BYTES` |
| 429 | `rate_limit_error` | `rate_limited` | The key's rate limit, the key's body slots all taken (`this key's concurrent request limit is reached; retry shortly`), every gateway body slot taken (`too many request bodies in flight; retry shortly`), every concurrency slot taken, or an upstream 429 |
| 429 | `rate_limit_error` | `cap_reserved` | The key quota, the budget or the provider's ceiling is not spent but is fully held by requests in flight; retry after `Retry-After` |
| 429 | `insufficient_quota` | `insufficient_quota` | The key's monthly quota, the global monthly budget or the provider's monthly ceiling is spent; the message says which (`monthly anthropic spend ceiling exhausted` for a provider) |
| 500 | `api_error` | `api_error` | The store failed |
| 502 | `api_error` | `provider_auth_error` | The upstream refused modelgate's credential |
| 503 | `api_error` | `provider_unavailable` | Upstream 5xx or transport failure after retries, the provider's circuit is open, or a Responses run reported `failed` |
| 504 | `api_error` | `timeout` | The request deadline or the stream idle timeout expired |

After a stream has started, a failure arrives as one in-band SSE event
carrying the same error body, and the stream ends without `[DONE]`.

Upstream calls are retried up to three attempts with exponential backoff
on 429, 5xx and transport failures; a stream only while nothing has
reached the client. Five upstream failures without a success between
them (credential refusals, 429s, 5xx or transport errors; other 4xx and
timeouts do not count) open that provider's circuit for 30 seconds.

## Admin API

All routes are on `ADMIN_ADDR`, JSON in and out.

| Route | Body | Answer |
|---|---|---|
| `GET /api/keys` | | `200 {"keys": [key, ...]}` |
| `POST /api/keys` | `{"label": "ci", "models": ["claude-sonnet-5"], "quota_usd": 10, "expires_at": "2026-12-31T23:59:59Z", "web_search": false}`; only `label` is required | `201 {"key": key, "full_key": "mg_..."}` |
| `POST /api/keys/{id}/revoke` | | `200 {"key": key}`; `404` for an unknown id |
| `POST /api/keys/{id}/web-search` | `{"web_search": true}` or `false`; required | `200 {"key": key}`; `400` without a boolean; `404` for an unknown id |
| `GET /api/usage` | | `200 {"month", "budget_usd", "spend_usd", "keys": [{"id", "label", "spend_usd", "quota_usd"}], "providers": [{"provider", "spend_usd", "budget_usd"}]}`; `providers` lists, by name, every provider with a ceiling or with spend this month, and `budget_usd` is `null` for one without a ceiling |
| `GET /api/models` | | `200 {"models": [{"id", "provider"}]}` |

A key object carries `id`, `prefix`, `label`, `models`, `quota_usd`,
`expires_at`, `revoked_at`, `revoked_by`, `last_used_at`, `created_at`,
`created_by`, `web_search` (whether the key may use [web search](#web-search),
default `false`) and `month_spend_usd`. `models` is the key's allowlist:
`null` (or omitted at creation) allows every model in the table, a list
allows exactly those models, and an empty list `[]` allows none, so every
request the key makes is refused. Every listed model must be in the
table; `quota_usd` must be positive; `expires_at` must be RFC 3339 and in
the future. A refused creation is a 400 with code `invalid_request_error`
or, for a model not in the table, `unknown_model`.

### Admin boundary

modelgate does not log admins in itself; a reverse proxy in front of
`ADMIN_ADDR` does, and modelgate authenticates the proxy. Every admin
request — API and UI alike — must carry:

- `X-Modelgate-Proxy-Secret` exactly once, equal to the contents of
  `ADMIN_PROXY_SECRET_FILE` (compared in constant time), and
- the `ADMIN_IDENTITY_HEADER` header exactly once, with a value listed in
  `ADMIN_ALLOWED_USERS`.

The proxy must authenticate the user, set both headers, and strip any
client-supplied copies. A reachable port proves nothing: any process that
can reach `ADMIN_ADDR` but lacks the secret is refused, and so is a
proxied user who is not on the allowlist.

Every refusal is the same
`403 {"error":{"message":"admin access denied","type":"permission_error","code":"forbidden"}}`:
a missing, wrong or duplicated secret; a missing, duplicated or
unlisted identity. The WARN log line `admin request refused` records only
`reason` (`proxy_secret` or `identity`) and `remote_addr`, never a
presented value. A `POST` carrying a `Sec-Fetch-Site` other than
`same-origin` or `none` (a missing header is allowed, as from curl), or a
`Content-Type` other than JSON, is refused as `403 cross_site_request`,
because the proxy may authenticate with a cookie a hostile page could
ride.

Startup fails if either variable is unset, the secret file is unreadable,
or the secret is shorter than 32 bytes. Keep `METRICS_ADDR` on loopback:
it has no authentication at all.

## Keys

Keys look like `mg_<id>_<secret>`. Only the SHA-256 of the secret is
stored; the full key is shown exactly once, by the create call. Rotation
is create-new then revoke-old. Each key may carry a model allowlist, a
monthly USD quota, and an expiry.

## Spend ceilings

Every completed request's token usage is priced from the model table and
accumulated per key and globally by UTC calendar month. A model with
`price_tiers` is priced by the prompt's total input tokens — uncached,
cache-read and cache-write together: above a threshold the whole
request, output and cache tokens included, is booked at that tier. A
stream cut before the provider reported its prompt size is booked, on
the estimated size, at the dearest tier. Reasoning tokens are part of
the output count and are billed as output tokens; when the upstream
reports them separately they are passed on in
`usage.completion_tokens_details.reasoning_tokens`.

Admission reserves each request's worst-case cost — the body's bytes
plus 2,048 tokens of overhead at the dearest input-side price of any
tier, plus the largest output the request allows at the dearest output
price — and holds it until the real usage is booked. Every image part is
also charged a fixed allowance, whether it arrives inline or as an
`https://` URL: 4,784 tokens on an Anthropic row and 36,000 on an OpenAI
row. On the translated upstreams a part is an image when its `type` says
so, and an inline image's base64 is then not counted as text; on a
`chat_completions` row, whose content parts are forwarded unparsed (compacted,
semantically identical JSON), a
part is an image exactly when its `type` is `image_url`, and the bytes
stay counted. The bound assumes a provider bills an image block by its
dimensions, never by tokenising its bytes as text, and rejects a payload
that is not an image; a `chat_completions` row forwards only content
parts with exactly one lowercase `type` of `text`, `image_url` or `refusal`, and only the keys that type allows (`text`: `type`, `text`, `cache_control`; `image_url`: `type`, `image_url`; `refusal`: `type`, `refusal`), and refuses any other with a 400. A request is admitted
only while recorded spend plus every reservation stays below the key
quota and the budget, so concurrent requests can overshoot a cap by at
most one request's bound. Recorded spend at a cap answers
`insufficient_quota`; a cap held only by reservations answers the
retryable `cap_reserved`. The output bound is the request's own cap when
it names one, and otherwise the model's `default_max_tokens` (or
`DEFAULT_MAX_TOKENS`).

A provider ceiling (`BUDGET_MONTHLY_USD_ANTHROPIC`,
`BUDGET_MONTHLY_USD_OPENAI`) caps the month's spend on the models whose
row names that provider, under the same rule and from the same
reservation: a request holds its worst-case cost against its key quota,
the global budget and its provider's ceiling at once, and releases or
settles all three together. The global budget still caps the sum, so a
ceiling above it never binds, and a provider without a ceiling is capped
only by the budget. Every booking records the provider of the row that
served it, so a provider's month-to-date spend survives a restart, a
model leaving the table, and a row moving to another provider. Usage
booked before v0.8.0 is attributed once, at the upgrade, by the table
the upgrade starts with; a row for a model that table no longer lists
stays unattributed and counts against the global budget only. The table
is read once at startup, so a request is always booked against the
provider it was admitted against.

A row that declares `max_input_tokens` holds the prompt side of that
bound — text bytes, image allowances and overhead together — at the
declared figure, still priced at the dearest input-side rate; the output
side is unchanged. This rests on the provider rejecting, and not billing,
a prompt longer than the model's context window, cached tokens included
(see [docs/compatibility.md](docs/compatibility.md#context-window)).
Booking is never capped: the provider's reported usage is booked in full.

A request that searches reserves and books more; see
[Web search](#web-search).

A stream cut before its final usage event is booked from an estimate:
output of at least one token per four streamed characters, and the whole
output cap when the call can bill output it never streams (every
Responses or OpenRouter call, and any call with a `reasoning_effort`), and input of one
token per four bytes of text plus each image's allowance, at most the
row's `max_input_tokens`. A non-streaming call keeps running when the
client hangs up, because the provider bills it either way, and its real
usage is booked.

## Request body memory

A request's body is read whole, parsed and translated before the request
can take a concurrency slot, so the body stage has bounds of its own: at
most `MAX_CONCURRENT_BODIES` requests across the gateway, and at most
`MAX_BODIES_PER_KEY` of them from one key, hold a body slot at once. A
request takes its slot after its key and its rate limit pass and before
a byte of its body is read, and gives it back once it takes a
concurrency slot or is refused, whatever the reason, the body read
timeout and a client that hangs up mid-body included. A request over
either bound is answered `429 rate_limited` with `Retry-After: 1` at
once, unread, and the message says which bound refused it; nothing
queues. Such a request has already spent one of its key's rate tokens,
since the rate limit is checked first. Unauthenticated requests are answered before their body is read
and take no slot.

The per-key bound keeps one key from starving the rest: with the
defaults, 8 slots and 2 per key, a key that opens requests and drips
their bodies holds at most 2 slots, so at least 6 stay free unless four
keys do the same at once. A slot is held at most for the body read
deadline, 30 seconds from the request's headers, which a slow sender
cannot extend by trickling bytes; it is not shortened, because a 4 MiB
body needs about 32 seconds at 1 Mbit/s and 16 at 2 Mbit/s.

Request bodies therefore occupy at most about
`(MAX_CONCURRENT_BODIES + MAX_CONCURRENT_REQUESTS) × c`, where `c` is the
memory one request at `MAX_BODY_BYTES` costs through parsing and
translation, roughly twice the body (about 7–8 MiB measured for a 4 MiB
body), however many connections or keys clients use. With the defaults,
8 + 8 slots, that is about 32 MiB at the default 1 MiB `MAX_BODY_BYTES`
and about 128 MiB at 4 MiB. Size the container's memory limit above that
plus the process's own footprint, and lower `MAX_CONCURRENT_BODIES`
before raising `MAX_BODY_BYTES`.

## Metrics

`GET /metrics` on `METRICS_ADDR`:

| Metric | Type | Labels |
|---|---|---|
| `modelgate_requests_total` | counter | `outcome` (`success`, `client_aborted`, or an error code from the table above, with `quota_exhausted`/`budget_exhausted`/`provider_budget_exhausted` for the three caps, and `web_search_invalid`/`web_search_unsupported`/`web_search_with_tools` for the web search refusals, which answer `400 invalid_request_error`), `model` (`unknown` until admission resolves it) |
| `modelgate_request_duration_seconds` | histogram | `model` |
| `modelgate_tokens_total` | counter | `direction` (`input`, `output`, `cache_read`, `cache_write`), `model` |
| `modelgate_web_searches_total` | counter | `model`; provider-native web searches booked |
| `modelgate_provider_errors_total` | counter | `kind` (`auth`, `rate_limited`, `timeout`, `rejected`, `unavailable`) |
| `modelgate_usage_booking_failures_total` | counter | none; the provider billed spend the quota and budget do not count |
| `modelgate_in_flight` | gauge | none; provider calls in flight |
| `modelgate_keys` | gauge | none |
| `modelgate_request_bodies_in_flight` | gauge | none; bodies holding a body slot |
| `modelgate_request_body_refusals_total` | counter | `limit` (`gateway`: every body slot taken; `key`: the key's `MAX_BODIES_PER_KEY` taken); requests refused unread, also counted as outcome `rate_limited` |
| `modelgate_budget_usd` | gauge | none |
| `modelgate_month_spend_usd` | gauge, read at scrape | none; `NaN` when the store read fails |
| `modelgate_provider_budget_usd` | gauge | `provider`; only providers with a ceiling |
| `modelgate_provider_month_spend_usd` | gauge, read at scrape | `provider`; every provider with a ceiling or with spend this month (unattributed pre-v0.8.0 spend is in `modelgate_month_spend_usd` only); `NaN` for each provider with a ceiling when the store read fails |
| `modelgate_breaker_open` | gauge, read at scrape | `provider` |

`GET /ready` answers `200 ready` when the store answers a ping, commits a
write, and every configured provider key file is readable and non-empty;
otherwise `503` with the reason.

## Logs

JSON `slog` records on stderr.

Every request through the public listener logs exactly one record, at INFO,
when its outcome is known — pre-admission rejections included:

| Field | Value |
|---|---|
| `msg` | `request` |
| `request_id` | the `X-Request-ID` the response carries |
| `key_id` | the key's id, empty when authentication failed |
| `model` | the resolved model id, `unknown` until admission resolves it |
| `upstream` | `chat_completions` or `responses` on OpenAI and OpenRouter models; empty on Anthropic models and when admission failed |
| `reasoning_effort` | the canonical effort, empty when the request named none or one outside the vocabulary |
| `stream` | whether the client asked for a stream |
| `web_search` | whether the request was sent with provider-native web search |
| `status` | the outcome, the same label the request metric carries |
| `duration_ms`, `version` | elapsed time and the build's version |

No field carries a client-supplied string: `model` is compared against the
model table and `reasoning_effort` against the accepted vocabulary before
either is logged.

When an upstream answers 4xx or 5xx its error is logged at WARN
(`anthropic`, `openai` or `openrouter`, then `upstream rejected the
request`) with the status and the upstream's message, redacted of
credential-shaped text and truncated to 512 bytes. A 401 or 403 logs no
message, since those bodies can quote the refused key. Request bodies are
never logged.

## Deployment notes

**Graceful drain.** On `SIGTERM` or `SIGINT` modelgate stops accepting
connections and waits up to 30 seconds for in-flight requests, then
exits. Give the container a stop timeout longer than that (for example
`podman run --stop-timeout 40`, or `StopTimeout=40` in a Quadlet) — the
common default of 10 seconds kills the process mid-drain. A stream still
running when the drain window ends is cut, and its usage may go unbooked.

**Schema versioning.** The store records its schema version in SQLite's
`PRAGMA user_version` and migrates forward at startup, one transaction
per step. v0.6.0 is schema version 2; it stamps a v0.5.0 database as
version 1 without altering it, then adds version 2. A database stamped by
a newer release is refused rather than opened. v0.5.0 ignores the
version and the added table, so rolling back from v0.6.0 to v0.5.0 keeps
working; back up `DATA_DIR` before any upgrade regardless. v0.8.0 is
schema version 3: it rebuilds the usage table with the provider that
served each row, attributing existing rows by the model table it starts
with, in one transaction that loses or duplicates no row.

**Rolling back from v0.8.0.** v0.6.0 to v0.7.1 refuse a version 3
database at startup. Rolling back the image alone, such as a deploy
tool's digest rollback, therefore leaves the gateway failing closed and
down. Snapshot `DATA_DIR` immediately before deploying v0.8.0; to roll
back, stop the gateway, restore `DATA_DIR` from that snapshot, then start
the older image. Spend booked between the snapshot and the rollback is
lost from the store, though not from the providers' bills.

**Single instance.** Reservations, rate buckets and circuit breakers are
in memory. Run one instance per data directory.

## Development

```sh
go test -race ./...
go test -race -tags integration ./internal/integration/...
```

Integration tests run the built server against fake upstreams and the
official `openai-go` client. After changing `webui/src`, rebuild the UI
with `bun install && bun run build` in `webui/` and commit `webui/dist`; CI
rebuilds it and fails if any file differs, appears or disappears.

## License

MIT — see [LICENSE](LICENSE).
