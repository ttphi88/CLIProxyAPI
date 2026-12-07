# Client-key policies (`internal/keypolicy`)

Phi's fork. Limits what each client API key (`access.api-keys`) may do:

- **Models:** `{"mode":"all"}` or `{"mode":"allowlist","allow":[...]}`. A disallowed model gets 403 `model_not_found` before any account is touched. The code is `model_not_found` because Codex never retries it, while it retries a 403 with any other code five times, and five more after falling back from WebSocket to HTTPS. Model lists and model details hide the model (Anthropic-format lists are checked on the decoded `claude-fable-5-dd-…` IDs, as `/v1/messages` is). The Codex-format list (`/v1/models?client_version=…`) keeps it with `"visibility":"hide"`, because Codex merges that list by slug into the models it ships with, and a dropped entry would still show from Codex's own copy. A body that names `model` twice at the top level gets 400 `duplicate_model_field`, because the check reads the first and an upstream parser may read the last.
- **Reserves:** `[{"window":"weekly","min_left_percent":20}]` (also `five_hour`) keeps the key off every account whose window has that much or less left. Other keys keep using the account. When no account that serves the requested model is left, the key gets 429 `key_reserve_exhausted` with `Retry-After` at the earliest reset among those accounts.
- **Routes:** a key with a policy may use only the model routes (chat, completions, messages, responses and compact, decisions, the Codex responses routes, Gemini models, model lists). Every other authenticated route answers 403 `route_not_allowed`.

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

Request bodies refuse unknown fields and anything after the JSON value. Key-list entries match the way the access provider authenticates them, trimmed: rotate replaces every entry that matches the old key and delete removes every one. Key changes go through the management handler's lock and config writer (`internal/api/handlers/management/key_policy_keys.go`) and are applied before the route answers. A policy write or policy delete for a key and the cleanup of the old entry after a rotate or delete run under the same lock, and the cleanup keeps the entry when the key was created again meanwhile. A crash between the two writes leaves only an inert entry for a hash that is not a key. Keys added through the old `/api-keys` routes or a hand edit get the `default` policy.

## Call sites

| File | Hook |
|---|---|
| `internal/api/server_middleware.go` | route guard after a key authenticates; 401 when no key authenticated; on the realtime client-secret branch the issuing key must still be a key, then its route guard applies |
| `internal/api/server.go`, `server_management.go` | open the store and the saved readings, start their saver, register the management routes; `Stop` ends the saver with a final save |
| `sdk/api/handlers/handlers_execution.go`, `handlers_stream.go` | model check and account gate first; 429 at the "no account" error sites |
| `sdk/api/handlers/handlers_interceptors.go`, `gemini/gemini_handlers.go` | hide models in lists and details |
| `sdk/api/handlers/openai/openai_responses_websocket.go` | keys with a policy skip the Codex duplex path, whose follow-up `response.create` frames start responses without an account pick |
| `sdk/cliproxy/auth/conductor_selection.go` | `authSelectionEligibility.allows` consults the request's `AccountGate` on every pick path |

## Open risks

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
