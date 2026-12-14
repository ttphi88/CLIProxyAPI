# Client-key policies (`internal/keypolicy`)

Phi's fork. Limits what each client API key (`access.api-keys`) may do:

- **Models:** `{"mode":"all"}` or `{"mode":"allowlist","allow":[...]}`. A disallowed model gets 403 `model_not_found` before any account is touched. The code is `model_not_found` because Codex never retries it, while it retries a 403 with any other code five times, and five more after falling back from WebSocket to HTTPS. Model lists and model details hide the model (Anthropic-format lists are checked on the decoded `claude-fable-5-dd-…` IDs, as `/v1/messages` is). The Codex-format list (`/v1/models?client_version=…`) keeps it with `"visibility":"hide"`, because Codex merges that list by slug into the models it ships with, and a dropped entry would still show from Codex's own copy. A body that names `model` twice at the top level gets 400 `duplicate_model_field`, because the check reads the first and an upstream parser may read the last.
- **Reserves:** `[{"window":"weekly","min_left_percent":20}]` (also `five_hour`) keeps the key off every account whose window has that much or less left. Other keys keep using the account. When no account that serves the requested model is left, the key gets 429 `key_reserve_exhausted` with `Retry-After` at the earliest reset among those accounts.
- **Routes:** a key with a policy may use only the model routes (chat, completions, messages, responses and compact, decisions, the Codex responses routes, Gemini models, model lists) and its own usage (`/api/oauth/usage`, `/backend-api/wham/usage`). Every other authenticated route answers 403 `route_not_allowed`.
- **Weekly limit:** `{"weekly_limit":{"usd":50}}` refuses the key once its spend in its current 7-day window reaches the limit. See Weekly spend limit.

The feature is off unless `CPA_KEY_POLICY_FILE` names the policy file. Keys without their own entry get the `default` policy, if one is set, else no limits. With the feature on, a request that authenticates to no client key, which upstream lets through when the key list is empty, gets 401 `no_client_keys`.

## The policy file

```json
{
  "schema": 1,
  "last_revision": 5,
  "default": null,
  "keys": {
    "<sha256 hex of the key>": {
      "note": "team laptop",
      "models": { "mode": "allowlist", "allow": ["claude-sonnet-*", "gpt-6.2-sol"] },
      "reserves": [{ "window": "weekly", "min_left_percent": 20 }],
      "unknown_quota": "allow",
      "revision": 5,
      "updated_at": "2026-12-03T09:40:00Z"
    }
  }
}
```

- Create it once as `{"schema":1,"keys":{}}` on a writable volume. CPA reads it only at startup; hand edits are not watched.
- A missing or corrupt file fails closed: every authenticated request gets 503 `key_policy_unavailable`, the operator's keys too, while the management API keeps answering. `PUT /v0/management/key-policies` with a whole document repairs it.
- Saves write a temp file, fsync it, keep the previous bytes in `<file>.prev`, rename it over the file and fsync the folder.
- Model patterns use `path.Match`: `*` never crosses `/`, so a prefixed route such as `session-phi/claude-opus-5-5` must be listed itself. A pattern that matches `auto` (which resolves to a model only after the check) or any name (a lone `*`, `**`, `[a-z]*`) is refused; use `mode: all`. An allowlist never allows `auto`. The check uses the name the client sent, without a thinking suffix such as `(high)`.
- Revisions come from the document's `last_revision` counter, shared by every entry including `default`. It only grows, so an entry deleted and created again never gets a revision an editor may still hold, and that editor's save gets 409. `expected_revision` is still the entry's current revision, `0` for an entry that doesn't exist. A file without the counter loads with it at its highest entry revision; a repair (`PUT /key-policies`) keeps it at or above every revision readable in the new document, the file it replaces and that file's `.prev`.
- Adding or renaming a stored field needs a `SchemaVersion` bump (`TestSchemaFieldsPinned`). `last_revision` joined schema 1 without one because no policy file existed before it.
- CPA reads schema 1 and 2. Schema 2 adds `weekly_limit`. A document without any `weekly_limit` is written as schema 1, so a CPA rolled back to schema 1 (and CPAMP releases that know only schema 1) can still read it; `GET /key-policies` reports the stored schema. A schema 1 file that sets `weekly_limit` is refused like any invalid file.

## Weekly spend limit

`internal/keyspend` meters every key's spend in USD, limited or not, so a limit set mid-window applies to the spend the key already has.

- **Window:** a key's first charged call opens a 7-day window; at its end the spend returns to zero and the next call opens a new one. Token counts (`count_tokens`) never open a window and cost nothing, and a failure without tokens costs nothing.
- **Charge:** `Manager.Publish` hands each usage record to the meter inline, before the plugin queue, so a finished call counts before the next admission. The record's model is priced with the price book: the service tier's tariff if the book has one for the record's tier, else the base tariff, then the highest context tier the call's total input is above; the sum is rounded once to micro-dollars. A record whose model has no price costs the book's highest rates and is logged. Tokens CPA could not classify cost the output rate.
- **Admission:** after model routing, before dispatch (native, plugin and Home branches, `count_tokens` too), a key with a limit is refused once its spend reaches the limit, and a call to a model without a price is refused before any upstream request. The checked models are what the usage records will name: each serving account's execution model (an alias resolves to its upstream name; a thinking suffix is dropped), the plugin's or Home grant's model, and on Codex the image tool's model (`gpt-image-2` unless the request's tool names another). Calls already running may overshoot the limit.
- **What clients see** (`keyspend/shapes.go`, for a key with a limit):

| Entry protocol | Every response | At the limit |
|---|---|---|
| Claude (`/v1/messages`, `count_tokens`) | `anthropic-ratelimit-unified-status`, `-7d-utilization` (0 to 1), `-7d-reset`, `-7d-status` (`allowed`, `allowed_warning` from 80%, `rejected`), `-representative-claim: seven_day`, `-reset` | 429 `rate_limit_error` with the same headers and `Retry-After` |
| OpenAI and Codex (chat, responses, the Codex routes) | `x-codex-secondary-used-percent`, `-window-minutes: 10080`, `-reset-at`; nothing in the primary slot | 429 `{"error":{"type":"usage_limit_reached","resets_at","resets_in_seconds","limit_window_minutes":10080}}`, which Codex never retries, with the same headers and `Retry-After` |
| Responses WebSocket | the key's `codex.rate_limits` event before each `response.created`; the account's events are dropped | the same 429 as an error event with the headers |
| Others (Gemini) | none | 429 `key_weekly_limit_reached` in CPA's refusal shape |

  A model without a price gets 403 (`permission_error`; `model_not_priced` outside Claude). Without a price book, or when `key-usage.sqlite` could not be opened, a key with a limit gets 503 `key_spend_unavailable`.
- **Key over account:** with `passthrough-headers` on, the account's limit headers (Claude's `anthropic-ratelimit-unified-*`, Codex's `x-codex-*` window, credit and limit headers, not other `x-codex-*` such as turn state) are dropped for a key whose own headers are set, on success and on errors, so the key's values are the only ones the client sees. A key without a limit sees the account's, as before.
- **Usage endpoints** for the calling key: `GET /api/oauth/usage` answers `{"five_hour":null,"seven_day":{"utilization":<percent>,"resets_at":"<RFC 3339>"}}` and `GET /backend-api/wham/usage` answers `{"plan_type":"team","rate_limit":{"allowed","limit_reached","primary_window":null,"secondary_window":{"used_percent","limit_window_seconds":604800,"reset_after_seconds","reset_at"}}}`. A key without a limit gets null windows. Without an open window the reset reads a full week from now.
- **Storage:** `key-usage.sqlite` next to the policy file (mode 0600, WAL) holds the windows, keyed by `(key_hash, kind)` with `weekly` the only kind, the reset receipts and the price book. The meter writes a full snapshot in one transaction every 30 seconds and once more in `Stop`; a crash loses at most 30 seconds of spend. An unreadable file is renamed to `key-usage.sqlite.bad-<time>` and a new one starts, so limits count from zero.
- **Reset:** a reset names the window it clears. It commits the cleared window and a receipt (the window's ID and the reset time) under the same lock as the snapshot save before it answers, so a save that snapshotted the window earlier can't write it back. A retry naming the window it already reset succeeds and leaves a newer window alone; a usage record requested before the reset is not charged.
- **Rotation** moves the key's open window and its receipt to the new key, saved before the route answers. **Reset usage** is the way to give a key a fresh budget.

## Quota rule

`ReadWindow` reads an account's quota snapshot, the newer of the one CPA keeps in `Auth.Quota.Signals` and the saved one (see Saved quota readings), and never calls a provider.

| Provider | Weekly | Five-hour | Left |
|---|---|---|---|
| `claude` | `Anthropic-Ratelimit-Unified-7d-{Utilization,Reset,Status}` | the `-5h-` set | `100 × (1 − utilization)` |
| `codex` | the `X-Codex-Primary-*` or `-Secondary-*` set with `Window-Minutes: 10080` | the set with `300` | `100 − Used-Percent` |
| others | unknown | unknown | |

- A reading at or below the reserve stays true until its reset. A reading above it counts for 15 minutes.
- A reading from a rejected response (`Status: rejected`, `X-Codex-Limit-Reached: true`) counts for 15 minutes only.
- No data, an unsupported provider or a passed reset is unknown, which follows `unknown_quota` (`allow` by default).
- An account is allowed only when every reserve window has strictly more left than its `min_left_percent`. Left percentages are rounded to six decimals, so Claude's `0.70` utilization is exactly 30% left.

## Saved quota readings

CPA keeps `Auth.Quota` in memory only, so after a restart every account would read as unknown until it serves a request. `Readings` keeps each Claude and Codex account's last snapshot in `quota-readings.json`, next to the policy file:

```json
{
  "<auth id>": {
    "provider": "codex",
    "observed_at": "2026-12-06T22:21:27.936344+07:00",
    "signals": { "X-Codex-Primary-Used-Percent": "85", "X-Codex-Primary-Window-Minutes": "10080", "X-Codex-Primary-Reset-At": "1796829687" }
  }
}
```

- The server saves every minute and once more in `Stop`. Each listed account keeps the newer of its live and saved snapshot; accounts CPA no longer lists are dropped. The file is written only when it changes, through a temp file, fsync and rename, with mode 0600.
- The gate, the refusal and the accounts view use the newer of the live and the saved snapshot. A saved snapshot of another provider, or one dated more than a minute ahead of the clock (the clock stepped back across a restart, or a hand edit), is ignored, and the next save drops it. The quota rule above applies to it unchanged, so a saved reading above the reserve is stale after 15 minutes, and one at or below it counts until its reset.
- A missing or corrupt file starts empty with a warning; the next save replaces it. It never affects the policy store.
- CPA's own `Auth.Quota`, the scheduler and the management auth-files view never see saved readings.

## Management API (`/v0/management`, management key required)

| Route | What it does |
|---|---|
| `GET /key-policies` | The document, each entry's `active` flag, `model_ids` and `status` (`ok` or `broken`). 404 when the feature is off. |
| `PUT /key-policies` | Replace the whole document; accepted only while the store is broken. |
| `PUT /key-policies/{hash\|default}` | `{"expected_revision":N,"policy":{...}}`. 400 invalid, 404 not a current key, 409 someone saved first. `0` creates. |
| `DELETE /key-policies/{hash\|default}?expected_revision=N` | Clear a policy. A hash that is a current client key keeps its entry: 409 `policy_in_use` (remove the key and its policy with `DELETE /key-policies/keys/{hash}`). The default and entries of hashes that are not keys are cleared; 409 when someone saved first. |
| `GET /key-policies/{hash\|default}/accounts` | Which accounts the policy allows now, with readings and reasons. |
| `POST /key-policies/keys` | `{"key":"...","policy":{...}}`: writes the policy, then adds the key. Without `policy` the key follows the default: an inert entry left under its hash is removed and `entry` is null. |
| `POST /key-policies/keys/{hash}/rotate` | `{"new_key":"..."}`: gives the new key the old key's policy, swaps the key, then drops the old entry. |
| `DELETE /key-policies/keys/{hash}` | Removes the key, then its policy. |
| `PUT /key-policies/prices` | CPAMP's whole price book: `{"version":"<sha256 of the book>","models":{"<model>":{"usd_per_1m":{"input","output","cache_read","cache_write"},"context_tiers":[{"above_input_tokens":N,"usd_per_1m":{...}}],"service_tiers":{"priority":{"usd_per_1m":{...},"context_tiers":[...]}}}}}`. Rates are USD per million tokens; context tiers ascend; service tier names are lowercase. Stored before it answers; the stored version again is a no-op. Answers `{"version","models","received_at"}`. |
| `GET /key-policies/prices` | The stored book's `version` (empty before the first push), model count and `received_at`. |
| `GET /key-policies/usage` | `{"keys":{"<hash>":{"weekly_limit_usd":50\|null,"weekly":{"window_id","started_at","resets_at","spent_usd"}\|null}}}` for every current key and any other hash with an open window. |
| `POST /key-policies/{hash}/usage/reset` | `{"expected_window_id":"..."}`: 204 once the cleared window and its receipt are saved, also for a retry naming the window already reset; 409 `spend_window_changed` with the `current` window for any other ID. |

Request bodies refuse unknown fields and anything after the JSON value. Key-list entries match the way the access provider authenticates them, trimmed: rotate replaces every entry that matches the old key and delete removes every one. Key changes go through the management handler's lock and config writer (`internal/api/handlers/management/key_policy_keys.go`) and are applied before the route answers. A policy write or policy delete for a key and the cleanup of the old entry after a rotate or delete run under the same lock, and the cleanup keeps the entry when the key was created again meanwhile. A crash between the two writes leaves only an inert entry for a hash that is not a key. Keys added through the old `/api-keys` routes or a hand edit get the `default` policy.

## Call sites

| File | Hook |
|---|---|
| `internal/api/server_middleware.go` | route guard after a key authenticates; 401 when no key authenticated; on the realtime client-secret branch the issuing key must still be a key, then its route guard applies |
| `internal/api/server.go`, `server_management.go` | open the store, the saved readings and the spend meter, start their savers, register the management routes; `Stop` ends the savers with a final save |
| `internal/api/server_routes.go` | the two usage endpoints |
| `sdk/cliproxy/usage/manager.go` | `Publish` hands each record to the spend meter before the plugin queue |
| `sdk/api/handlers/handlers_execution.go`, `handlers_stream.go` | spend admission after routing in the native branch and in the plugin and Home executor paths |
| `sdk/api/handlers/header_filter.go`, `handlers_errors.go` | the account's limit headers are dropped for a key whose own are set |
| `sdk/api/handlers/openai/openai_responses_websocket_forward.go` | the key's `codex.rate_limits` event and the key's headers on error events |
| `internal/runtime/executor/codex_executor_request.go` | `CodexImageToolModel`: the image tool's billing model, for the admission check |
| `sdk/api/handlers/handlers_execution.go`, `handlers_stream.go` | model check and account gate first; 429 at the "no account" error sites |
| `sdk/api/handlers/handlers_interceptors.go`, `gemini/gemini_handlers.go` | hide models in lists and details |
| `sdk/api/handlers/openai/openai_responses_websocket.go` | keys with a policy skip the Codex duplex path, whose follow-up `response.create` frames start responses without an account pick |
| `sdk/cliproxy/auth/conductor_selection.go` | `authSelectionEligibility.allows` consults the request's `AccountGate` on every pick path |

## Open risks

- A Responses WebSocket already open in Codex duplex mode (a key without a policy when it connected) is not checked turn by turn; a weekly limit added mid-connection applies from its next connection, like any policy.
- An error event the upstream sends inside a Responses WebSocket stream keeps its own headers object; the key's headers replace the account's only on error events CPA builds.

- Plugin executors and Home grants get the model check but not the reserve, which applies to CPA's own account picks.
- `/v1/tunnel` checks the key list itself and uses no upstream account; it is not guarded.
- Duplex is decided when the WebSocket connects: a policy added to a key mid-connection applies from its next connection.
- Model-specific windows such as `7d_sonnet` are ignored; CPA's own cooldown handles their 429.
- A reading hovering at the reserve can move a guest's session between accounts.
- A saved reading at or below the reserve keeps the key off the account until its recorded reset. An early usage reset by the provider isn't seen until the account serves a request (another key's or a key without a policy).
- A crash loses up to one minute of readings; a clean stop saves them.
- An account logged in again under a new auth ID starts without a reading.
- `quota-readings.json` holds rate-limit header values and auth IDs, which contain account emails, but no tokens. It is mode 0600 in the policy file's folder.
- A realtime client secret issued through a plugin access provider can't be checked against that provider's keys; it keeps working until it expires (2 hours at most).
- With `home.enabled`, the Gemini model-detail route (`GET /v1beta/models/{model}`) goes to the Home handler (`internal/api/server_routes.go`, `geminiGetHandler` → `handleHomeGeminiModel`), which returns the catalog entry without the policy filter. A key can read a hidden model's catalog entry there; requests for that model are still refused (review r1, F15).
