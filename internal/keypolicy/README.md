# Client-key policies (`internal/keypolicy`)

Phi's fork. Limits what each client API key (`access.api-keys`) may do:

- **Models:** `{"mode":"all"}` or `{"mode":"allowlist","allow":[...]}`. A disallowed model gets 403 `model_not_allowed` before any account is touched, and model lists and model details hide it.
- **Reserves:** `[{"window":"weekly","min_left_percent":20}]` (also `five_hour`) keeps the key off every account whose window has that much or less left. Other keys keep using the account. When no account that serves the requested model is left, the key gets 429 `key_reserve_exhausted` with `Retry-After` at the earliest reset among those accounts.
- **Routes:** a key with a policy may use only the model routes (chat, completions, messages, responses and compact, decisions, the Codex responses routes, Gemini models, model lists). Every other authenticated route answers 403 `route_not_allowed`.

The feature is off unless `CPA_KEY_POLICY_FILE` names the policy file. Keys without their own entry get the `default` policy, if one is set, else no limits.

## The policy file

```json
{
  "schema": 1,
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
- Model patterns use `path.Match`: `*` never crosses `/`, so a prefixed route such as `session-phi/claude-opus-5-5` must be listed itself. A lone `*` and `auto` are refused; use `mode: all`. The check uses the name the client sent, without a thinking suffix such as `(high)`.
- Adding or renaming a stored field needs a `SchemaVersion` bump (`TestSchemaFieldsPinned`).

## Quota rule

`ReadWindow` reads the snapshot CPA already keeps in `Auth.Quota.Signals` and never calls a provider.

| Provider | Weekly | Five-hour | Left |
|---|---|---|---|
| `claude` | `Anthropic-Ratelimit-Unified-7d-{Utilization,Reset,Status}` | the `-5h-` set | `100 × (1 − utilization)` |
| `codex` | the `X-Codex-Primary-*` or `-Secondary-*` set with `Window-Minutes: 10080` | the set with `300` | `100 − Used-Percent` |
| others | unknown | unknown | |

- A reading at or below the reserve stays true until its reset. A reading above it counts for 15 minutes.
- A reading from a rejected response (`Status: rejected`, `X-Codex-Limit-Reached: true`) counts for 15 minutes only.
- No data, an unsupported provider or a passed reset is unknown, which follows `unknown_quota` (`allow` by default).
- An account is allowed only when every reserve window has strictly more left than its `min_left_percent`.

## Management API (`/v0/management`, management key required)

| Route | What it does |
|---|---|
| `GET /key-policies` | The document, each entry's `active` flag, `model_ids` and `status` (`ok` or `broken`). 404 when the feature is off. |
| `PUT /key-policies` | Replace the whole document; accepted only while the store is broken. |
| `PUT /key-policies/{hash\|default}` | `{"expected_revision":N,"policy":{...}}`. 400 invalid, 404 not a current key, 409 someone saved first. `0` creates. |
| `DELETE /key-policies/{hash\|default}?expected_revision=N` | Clear a policy. |
| `GET /key-policies/{hash\|default}/accounts` | Which accounts the policy allows now, with readings and reasons. |
| `POST /key-policies/keys` | `{"key":"...","policy":{...}}`: writes the policy, then adds the key. |
| `POST /key-policies/keys/{hash}/rotate` | `{"new_key":"..."}`: gives the new key the old key's policy, swaps the key, then drops the old entry. |
| `DELETE /key-policies/keys/{hash}` | Removes the key, then its policy. |

Request bodies refuse unknown fields. Key changes go through the management handler's lock and config writer (`internal/api/handlers/management/key_policy_keys.go`) and are applied before the route answers. A crash between the two writes leaves only an inert entry for a hash that is not a key. Keys added through the old `/api-keys` routes or a hand edit get the `default` policy.

## Call sites

| File | Hook |
|---|---|
| `internal/api/server_middleware.go` | route guard after a key authenticates, also on the realtime client-secret branch |
| `internal/api/server.go`, `server_management.go` | open the store, register the management routes |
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
