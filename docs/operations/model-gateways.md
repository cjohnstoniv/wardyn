> Part of the [Operations](../OPERATIONS.md) split (task pages under `docs/operations/`).

# Model gateways and detectors: setup

- Wardyn plugs in an established model gateway or PII detector that you run yourself. It builds neither, bundles neither and does not change them.
- Every recipe here is a `custom_endpoint` provider (or the `detector_sidecar_url` policy field) pointed at your own deployment. Model providers › Your own endpoint can start from a preset for some of these gateways, which fills only the fields it names and records nothing; everything else is yours to set.
- [An external AI gateway](ai-gateway.md) covers agentgateway, run identity and MCP federation.
- The [glossary](../GLOSSARY.md) tells a model gateway apart from the other gateways, proxies and brokers in and around Wardyn.

## Every gateway

1. Serve the gateway over `https://`. A provider's `base_url` must be `https://`.
2. Give wardynd the gateway's certificate authority: the Helm value `trustedCA`, or `WARDYN_TRUSTED_CA_FILE` outside Helm.
3. Add the gateway host to the policy's `allowed_domains`, exactly as [Internal model gateway](../OPERATIONS.md#internal-model-gateway) says.
4. Add a `custom_endpoint` provider whose `base_url` is the gateway. Each person's key is stored as for any provider. Wardyn sends it in the `auth` header and format you set (`Authorization` and `Bearer %s` by default) and drops the sandbox's own value.
5. Put any header the gateway routes on in the provider's `extra_headers` (below).
6. For a second API family on the same host under the same token, list its paths in `path_prefixes` (below).
7. For a second host name of the same gateway (a CNAME), list it in `alias_hosts` ([below](#other-host-names-of-the-gateway)).
8. `allow_person_credential_on_laptop_runners` (default `false`) lets runs on a person's managed runner use this gateway with the person's own credential ([laptop runners](hybrid-laptops.md#a-model-gateway-on-a-laptop-runner)). Not with `gateway_identity`, and not for `local_model` (which has `local.allow_on_laptop_runners`).

## Codex CLI on a Responses-style endpoint

- A `custom_endpoint` provider can serve `codex-cli`: enable `codex-cli` on the provider's harness list and set its Model. The harness catalogue accepts that kind for it (`harnessCatalog`, [`harness.go`](../../internal/api/harness.go)).
- The run's Codex CLI calls the proxy's `/wardyn/llm/openai` route with a placeholder key. The proxy sends `POST .../responses` to `base_url` plus the harness entry's `path`, with the person's own token in the provider's auth header.
- The endpoint must serve the OpenAI Responses API at that path. The base URL given to Codex CLI ends in `/v1` unless `base_url` plus `path` already carries a path (`codexBaseURL`, [`runs_dispatch_provider.go`](../../internal/api/runs_dispatch_provider.go)).
- Tests pin the path handling ([`codex_route_test.go`](../../internal/egress/proxy/codex_route_test.go)). No gateway's Responses support is tested.

## Recipes

### LiteLLM

- Serve TLS with `--ssl_keyfile_path` and `--ssl_certfile_path`.
- Virtual keys need Postgres. Give each person a key from `/key/generate` with `models` set to the aliases they may use.
- Self-serve keys need SSO, and OIDC sign-in to the gateway is an Enterprise feature, so people paste a key.
- On Bedrock or Vertex backends, set `CLAUDE_CODE_DISABLE_EXPERIMENTAL_BETAS=1` in the `config` map of an organisation component. The model-env deny list does not hold it.

### Portkey, self-hosted

- Portkey serves no TLS, so put a TLS front before it.
- Add one provider per vendor key, with the extra header `x-portkey-provider: anthropic` for Claude Code.
- Codex CLI needs a second provider with `openai`, at its own hostname (not tested).
- A `pc-` config does not work.
- For a private upstream, add the extra header `x-portkey-custom-host` and list the host in the gateway's `TRUSTED_CUSTOM_HOSTS` (exact hostnames, Portkey 1.14.0 or later).

### Portkey, hosted

- Set the auth header to `x-portkey-api-key` and the format to `%s`.
- Add the extra header `x-portkey-provider: @slug` and use plain model names.
- Give the key a Config with `forward_headers: ["anthropic-beta"]`.
- Only the header contract is tested. No hosted account is.

### OpenRouter

- Use `https://openrouter.ai/api` with `Bearer` auth, on an organisation account with each person's own key. Its terms bar reselling or transferring access.
- `openrouter/auto` in `allowed_models` admits any model.
- Its Responses route is stateless, and Codex CLI through it is not tested.

## Extra headers

| Rule | Value |
|---|---|
| Where | A `custom_endpoint` provider only. None by default. |
| How many | At most 8, each value 1 to 2048 bytes |
| Order on the wire | The stored credential, then the extra headers, which replace a sandbox header of the same name |
| Refused names | Credential headers the proxy owns, hop-by-hop and framing headers, `X-Wardyn-*`, the provider's auth header, and, unless secret-backed, any name that reads as a credential (below) |
| Refused values | A value that looks like an API key or matches a secret format |
| On a change | Every person's stored credential for the provider is removed, as for a `base_url` change. A running run keeps the old headers, so its credential stops even after a key is saved again, unless started before this release (below): relaunch it |

- A name reads as a credential when a word in it, ignoring case and one trailing `s`, is `key`, `token`, `secret`, `auth`, `password`, `cookie`, `credential`, `authorization`, `authentication`, `authenticate` or `oauth`.
- A word also counts when it is, with or without one trailing `s`, `apikey`, `authkey`, `accesskey`, `authtoken`, `accesstoken`, `secretkey`, `privatekey`, `clientsecret`, `sessiontoken`, `refreshtoken` or `bearertoken`.
- A word also counts when it ends, with or without one trailing `s`, with `password`, `passwd`, `token`, `secret`, `credential` or `cookie` (`x-dbpassword`, `x-usertoken`). Only the end counts: `X-Tokenizer-Version` is accepted.
- Words are cut at non-alphanumerics, between letters and digits and at camelCase steps, as the admin wrote the name on save. `X-ApiKey`, `X-Key2`, `X-Authorization` and `X-PortKey-Provider` (camelCase makes `Key` a word) are refused. `X-Monkey`, `X-Author` and `x-portkey-provider` are not.
- `extra_headers` values are stored in clear in the model-provider block. They are not secrets. For a value that is, use a secret-backed header (below).
- Two harnesses of one run share a gateway host only through the same provider. Otherwise the run is refused, so give each harness's provider its own hostname.
- On a gateway host the proxy drops every `x-portkey-*` header the sandbox sends, except the header the stored credential owns.
- A run started before this release, on a provider with no `path_prefixes`, can pick up a key saved again after an `extra_headers` edit and send it with the old headers. Stop such a run before the key is saved again, then relaunch it.
- The `model_provider.write` audit row lists the header names by provider, never a value ([audit actions](../AUDIT-ACTIONS.md)).

### Secret-backed headers

A header can take its value from the secret store. Only the `shared` source is served: one value for the organisation.

| Step | How |
|---|---|
| Declare | `{"name": "X-Team-Secret", "value": "", "secret": "shared"}` in `extra_headers` |
| Store or rotate | `PUT /api/v1/model-providers/{id}/headers/{name}/secret` with `{"value", "base_url"}`; `204`. A rotated value is taken within 15 minutes |
| Remove | `DELETE` on the same path; `204` |
| Read back | No route returns the value. `GET /model-providers` adds `header_secrets`: name, source, stored, since when |

- The boundary must list the gateway's host under [`provider_secret_headers`](boundary.md#what-the-boundary-holds). Until then a save is refused (`409 boundary_secret_header`, naming the contact) and so is a run.
- It needs `https://`. The value is 8 to 2048 bytes. The name is not a request id such as `X-Request-Id`; credential-like names are allowed.
- `person` and `service_grant` are refused at save as not available in this release.
- Adding, removing or re-sourcing one is an address change, as any header edit is. Rotating the value is not.
- A run is refused at launch while no value is stored, and as `provider_header_withheld` when the header or its gateway's credential is withheld.
- The value is read from the secret store at each resolve, held in the run proxy's memory, and sent only to the gateway's own host, port and scheme, where the provider's credential goes. The sandbox is not given it. No Wardyn route returns it.
- The proxy removes the sandbox's own header of that name, on the MCP route too, and refuses an opaque CONNECT to the gateway.
- A gateway that echoes request headers returns the value into the sandbox unless the response scrub catches it ([residuals](../CREDENTIALS.md#residuals)).
- A person's own runner refuses such a run ([laptops](hybrid-laptops.md#a-model-gateway-on-a-laptop-runner)).
- Downgrade: remove every secret-backed header first. An older server reads one as a plain header with an empty value and refuses it.

## Models a provider lists

A provider can list the models it serves (`models`, Settings → Model providers → Models people can pick). People pick one per run from the list, and the run's proxy refuses every other model name.

| Rule | Value |
|---|---|
| Where | `anthropic_api_key`, `openai_api_key`, `custom_endpoint` and `local_model`; other kinds refuse the list |
| Entry | `{id, context_window?}`: an id as the provider names it (letters, digits and `._:/@+[]-`, 1 to 256 characters, no repeats), and an optional context window in tokens, 1 to 10,000,000 |
| How many | At most 64 |
| Harness defaults | With a list, each harness's `model` is required and must be on it, and so must `fast_model` when set. `model` stays the default a run gets when it picks none |
| `local_model` | Each id must also be on `local.models`, and the same name rules apply (no `/`, no cloud tag) |
| No list | Runs use each harness's `model`, and the proxy does not check model names, as before |

- A person picks with the run-create body's `model`, or the console's Model picker under the harness's provider. It is the model of the run's own agent.
- A model the provider does not list, or any pick on a provider with no list, is refused `422` `model_not_listed`.
- The run keeps the pick (`model` on the run), and revive and restart keep it.
- The run's start checks the pick against the provider again. A pick the provider stopped listing is refused `model_not_listed`, and the run fails before any credential is made.
- The harness gets the pick where it gets `model`: `ANTHROPIC_MODEL` for Claude Code, `WARDYN_CODEX_MODEL` for the Codex CLI.
- Claude Code's tier models (`ANTHROPIC_DEFAULT_OPUS_MODEL`, `ANTHROPIC_DEFAULT_SONNET_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL`) are all set to the pick, so its background calls ask for a listed model. The small tier takes `fast_model` instead when it is set.
- The proxy allows the whole list on the provider's host and port, not only the pick, so an app that calls several listed models keeps working.
- A run keeps the list it started with, through revive and restart: a later change to the list reaches new runs only.
- A remote runner needs the `provider_models` proxy setting for a run with a list; an older one is refused the run with `runner_proxy_setting_unsupported`. This does not apply to `local_model`, whose list narrows its allowlist.
- It holds every lane a model call can leave by: the brokered route, the plain lane, a terminated tunnel and a `via_org` route.
- The provider's key goes to its host on any port, unless the provider lists `path_prefixes`, which binds the key to `base_url`'s port over TLS. So those lanes refuse a port of that host the list is not for.
- The model gate may refuse a call before the credential is added. On a call that passes, the path scope (`path_prefixes`, when the provider lists any) governs whether the credential is attached.
- The run's governed `allowed_models` list is checked first, so a call passes only a model both lists hold. On `local_model` the list narrows the server's allowlist instead.
- The proxy reads the model as the `allowed_models` gate does: from the JSON body of the Anthropic Messages and OpenAI chat, completions and responses routes. A path that names a deployment or engine (`deployments/{name}` or `engines/{name}`, in any case) must name a listed model too, unless the provider maps its deployments ([deployments](#deployments-a-provider-maps)).
- It fails closed the same way. These are refused: a body with no readable `model`; an encoded or over-limit body; a batch or upload; any other request on that address that is not a read. An operation the provider does not declare in `deployment_routes` is refused too.
- A refusal is a `403` or `400` in the route's provider error shape, with a `brokered:provider-models` decision row.
- A body the proxy has no room to hold at that moment is a `502` with a `brokered:llm` row instead, as under `allowed_models`.
- A run whose providers map deployments names the provider in a refusal, as `model provider "<name>"`, and sets the `X-Wardyn-Provider` header. Any other run's refusal on a configured gateway says `the configured model gateway`, so an older proxy image still loads its config. The address is never shown.
- The context window is shown to people only. The Claude Code and Codex CLI images read no context-window setting from Wardyn.

## More paths on the same host

`path_prefixes` gives an app's own SDK, calling the gateway directly through the run's proxy, the same person's credential as the harness, with no second provider or sign-in. Example: `base_url` `https://gw.corp.example/inference`, `path_prefixes` `["/deployments"]`. A deployment route under a prefix still meets the model check when the provider lists `models`: map its deployments and declare the route ([deployments](#deployments-a-provider-maps)).

| Rule | Value |
|---|---|
| Where | A `custom_endpoint` provider only. None by default. |
| Host and token | `base_url`'s own scheme, host, port and per-person token. A prefix is a path only. |
| How many | At most 8 |
| Each prefix | Starts with `/`, one trailing slash trimmed. Only ASCII letters, digits and `-._~$&+,=:@/`; no empty, `.` or `..` segment. `base_url`'s path follows the same rules |
| Refused | A duplicate, a prefix inside another, a prefix that overlaps `base_url`'s path, any prefix when `base_url` has no path, and `gateway_identity` on the same provider |
| Harness `path` | With prefixes, refused when the brokered call would send a `;`, an empty or dot segment, or an escaped `/`, `\` or `%` |
| Refusal | `400` with reason `model_provider_path_prefix_invalid` and field `path_prefixes`, or `harnesses.<harness>.path` for a harness path |
| Private gateway | A direct call passes the run's ordinary egress checks, not the brokered route's gateway check, so a gateway on an RFC 1918 address needs its own `internal_hosts` entry |
| On a change | Every person's stored credential for the provider is removed, as for a `base_url` change. A running run's credential stops at its next refresh, even after a key is saved again |

- The proxy adds the credential only over TLS to `base_url`'s port, to a path that is `base_url`'s path or a prefix, or under one, on whole segments: `/deployments` covers `/deployments/x`, never `/deploymentsX`.
- A direct request whose path has a `.`, `..` or empty segment, a `;`, a backslash, or an escaped `/`, `\` or `%` gets none. An escaped letter, digit or `-._~` is read decoded.
- The harness's brokered calls are judged on the path the broker sends, decoded once. A `;`, `//` or leftover escape such as `%25` there gets none; a single `%2F` is sent as `/` and keeps it.
- Other paths, ports and cleartext requests get no credential, and are otherwise handled by the run's policy, model checks and TLS rules. On every path to `base_url`'s port over HTTPS the sandbox's own credential header is dropped, so a sandbox can no longer send a token of its own there.
- Prefixes add no host: the provider already adds its gateway host to the run's allowlist. Wardyn terminates TLS on that host, with the run's own CA, so a direct HTTPS call can carry the credential.
- A remote runner needs the `injection_path_prefixes` proxy setting; an older one is refused the run with `runner_proxy_setting_unsupported`.
- The brokered `/wardyn/llm/*` route still goes to `base_url`. A prefix is for direct calls, so it has no brokered form.
- A direct request is inspected like any request to a model host. With an `allowed_models` list or the provider's own `models` list, a route that names no checkable model is refused, unless it names a deployment the provider maps on a known model route or a declared deployment route.
- A prefix applies on every alias host too ([other host names](#other-host-names-of-the-gateway)).

## Other host names of the gateway

`alias_hosts` gives an app's SDK that calls the gateway by a second name the same person's or service grant's credential as `base_url`'s host. Example: `base_url` `https://gw.corp.example/inference`, `alias_hosts` `["gw-apps.corp.example"]`.

| Rule | Value |
|---|---|
| Where | A `custom_endpoint` provider only. None by default |
| Each name | A host name only, lower-case letters, digits, `-` and `.` in two or more labels. No wildcard, IP address, port, scheme or path: it takes `base_url`'s `https` and port |
| How many | At most 8 |
| Refused | `base_url`'s own host, a duplicate, a model vendor's host (`anthropic.com`, `api.openai.com`, Bedrock's `bedrock*.amazonaws.com`, and `*.openai.azure.com`, `*.cognitiveservices.azure.com`, `*.services.ai.azure.com`), another provider's host or alias, and `gateway_identity` on the same provider |
| Refusal | `400` with reason `model_provider_alias_host_invalid` and field `alias_hosts` |
| On a change | Every person's stored credential for the provider is removed, as for a `base_url` change. A running run's credential stops at its next refresh |

- Each name gets `base_url`'s credential, the same one, under the same rule: only over TLS, only on `base_url`'s port, and only on `base_url`'s path and `path_prefixes` when the provider lists any. With alias names, `base_url`'s host is held to TLS on its port too.
- Each name is added to the run's allowlist and terminated with the run's CA on `base_url`'s port. It is treated as `base_url`'s host: inspected, checked against `allowed_models`, the provider's `models` and `deployments`, and metered under the provider, with the name as the call's host.
- Each name gets the provider's `extra_headers` on `base_url`'s port and scheme only. The sandbox's gateway routing headers are stripped on every port. A refusal names the provider and never shows the name.
- `alias_hosts` is set only here. A policy `api_key` grant that sets it is refused, so no policy can extend a credential to another host this way.
- A connection to a name on another port is an ordinary tunnel with no credential, as it is for `base_url`'s host.
- The gateway must present a certificate valid for each name, trusted as `base_url`'s is. A name on a private address needs its own `internal_hosts` entry: an alias never gets the gateway's private-address allowance.
- A ceiling or policy that denies a name withholds the provider's credential from the run. Each name stays a model host under the same model limits.
- The brokered `/wardyn/llm/*` route still goes to `base_url`. A name is for direct calls.
- A remote runner needs the `injection_alias_hosts` and `alias_origins` proxy settings; an older one is refused the run with `runner_proxy_setting_unsupported`.

## Deployments a provider maps

`deployments` and `deployment_routes` let an app's SDK call a gateway deployment by id on a provider that lists `models`. Example: `models` `[{"id": "big-1"}]`, `deployments` `[{"id": "dep-7f3a9c", "model": "big-1"}]`, `deployment_routes` `[{"path": "/deployments/{id}/infer", "shape": "openai_chat"}]`.

| Rule | Value |
|---|---|
| Where | A `custom_endpoint` provider that lists `models`. None by default |
| `deployments` entry | `{id, model}`: an id of letters, digits and `._~-`, 1 to 128 characters, not `.`, `..`, `deployments` or `engines`, listed once; and a model from `models`. At most 64 |
| `deployment_routes` entry | The gateway's own POST operation naming a deployment: an absolute path, one `{id}` segment (not last), under `base_url`'s path or a path prefix. Not a route Wardyn already reads; no two match one path. At most 4 |
| Refusal | `400` with reason `model_provider_deployment_invalid` and field `deployments` or `deployment_routes` |
| On a change | No credential is removed. A running run keeps the map it started with |

- A POST whose whole path matches a declared route, with a mapped id in the `{id}` slot, is a call to that deployment's model. No other operation that names no model is admitted.
- A known model route (chat, completions, responses, messages) whose path names one deployment (`deployments/{id}` or `engines/{id}`) is a call to that deployment's model. With a map, every deployment a path names must be mapped; map a deployment named like a model to itself.
- The deployment's model must be on the run's `allowed_models` list when one is set, and on `models`. A body may leave `model` out; if it has one, it must be a non-empty string on both lists too. The body must be a JSON object, an encoded body is refused, and a rerouting key in it is refused.
- These are refused: an id the provider does not map; a path that names two deployments; a path two routes match. A path spelled with a percent escape, and a body `model` that is empty or not a string, are refused too.
- On either route form, a query that names `deployment`, `deployments`, `engine`, `model` or `model_id`, in any case, is refused; other parameters, such as `api-version`, pass.
- Before downgrading Wardyn, drain the runs of providers that map deployments and remove their `deployments` or disable them: an older server reads a deployment id as a model name.
- A passing call is metered like any model call, with no `inference_paths` entry needed. A declared route's answer is read in the route's `shape`; a known route's by its own dialect. The usage row's request model is the deployment's model.
- A route's path is the full path on the gateway, `base_url`'s path included, as in `inference_paths`. `{id}` is one segment bound to `deployments`. `{name}` in `inference_paths` matches any segment. A deployment route may not match the same paths as an `inference_paths` entry: declare it once, here.
- A route names a deployment only by `{id}`: a `deployments` or `engines` segment, in any case, must be directly followed by `{id}`, and a path that names another deployment is not that route's call. With `path_prefixes`, the route's path for every mapped id must be under one, or the credential would not reach it.
- A remote runner needs the `provider_deployments` proxy setting; an older one is refused the run with `runner_proxy_setting_unsupported`.
- The provider's name appears in a refusal that names it, so a name is shown to the run; keep it free of anything a run should not read.

## Inference paths a provider declares

`inference_paths` lets the run's meter count a gateway's own model routes, such as an inference route an app's SDK calls instead of `/v1/messages`. Example: `base_url` `https://gw.corp.example/inference`, `inference_paths` `[{"path": "/inference/deployments/{deployment}/infer", "shape": "anthropic_messages"}]`.

| Rule | Value |
|---|---|
| Where | Any provider with a `base_url`. None by default |
| Path | On `base_url`'s host, the full path the gateway serves. A segment `{name}` (a-z and `_`) matches any one segment; the last segment is a literal. Otherwise the `path_prefixes` rules |
| Shape | The usage dialect of its answers: `anthropic_messages`, `openai_chat`, `openai_responses` (also Azure OpenAI's) or `ollama` |
| How many | At most 16; two paths that can match the same path are refused |
| Refusal | `400` with reason `model_provider_inference_path_invalid` and field `inference_paths` |
| On a change | Nothing else changes: no credential is removed, and no route, check or allowlist entry is added |

- A matching POST is counted from its answer like any model call, on the brokered `/wardyn/llm/*` route and on direct calls through the run's proxy.
- A declared path wins over the built-in parsers on that host and port. The same path on another host or port is untouched.
- Without a declared path, a brokered call to an unparsed path is still recorded as uncounted, `unknown_shape` ([monitoring](monitoring.md#model-token-usage)).
- A remote runner needs the `inference_paths` proxy setting; an older one is refused the run with `runner_proxy_setting_unsupported`.

## What Wardyn checks, and what the gateway does

| Check | Where it runs |
|---|---|
| `allowed_models` reads the request's `model` and nothing else | Wardyn, before the gateway |
| `fallbacks`, `models`, `context_window_fallbacks`, `content_policy_fallbacks`, `router_settings_override` and `preset` in a body are refused whenever an `allowed_models` list admitted a model named in the request body, whatever the inspection mode; with no list they are refused in `block` and logged in `alert` | Wardyn, before the gateway ([rerouting keys](../POLICIES.md#llm_inspection--llminspectionspec)) |
| Prompt inspection and the known-secret match | Wardyn, unless the provider sets `gateway_identity.inspection` to `gateway` |
| Routing, fallbacks, rate limits, guardrails and the gateway's own logs | The gateway |

- `allowed_models` lists the aliases a person may name. A gateway can serve a different model, and metering records the model the answer names, or the request's when the answer names none.
- With `inspection: gateway`, Wardyn still matches the run's secret values, and skips the rerouting-key check unless an `allowed_models` list applies to a model named in the body. The gateway must then run its own guardrails: LiteLLM needs `default_on: true` on each.
- Wardyn's checks are a guardrail, [not DLP](../../threatmodel/THREAT-MODEL.md).

## Presidio as the detector

1. Run the Presidio analyzer yourself. It listens on port `3000`, and `POST /analyze` is the route Wardyn calls.
2. Add its host to the policy's `allowed_domains`.
3. Set the policy's `llm_inspection`:

```json
{
  "llm_inspection": {
    "mode": "block",
    "detector_sidecar_url": "http://presidio.corp.example:3000/analyze",
    "detector_sidecar_format": "presidio",
    "block_min_severity": "medium",
    "on_scanner_error": "block"
  }
}
```

- The URL is the full `/analyze` address. Wardyn sends `{text, language: "en", score_threshold: 0.5}` and names no entities, so your recognizers decide what is found.
- `block` mode needs `block_min_severity` of at least `medium`. Names, locations, organisations, nationality, religious and political groups, dates, URLs, UUIDs, MAC and IP addresses and US driver licences are `low`; other entities are `high` from a score of `0.85` and `medium` below it.
- A Presidio outage lets the request through. Set `on_scanner_error: block` when an outage must block it.
- Every hit is category `pii` with detector `sidecar:<entity type>` when the type is 1 to 64 ASCII letters, digits, `_`, `.` or `-`, else `sidecar:finding`.
  - That check bounds the type's length and characters, not its meaning: a recognizer whose entity type is matched text of that shape (one word, an unbroken number) puts that text in the detector name.
  - Apart from that type, a finding carries no content and no name of the secret.

## Pinned versions

| Component | Version | Pinned and asserted by |
|---|---|---|
| LiteLLM | `v1.83.10-stable` | `TestGatewayRecipes_Live` in [`gateway_recipes_docker_test.go`](../../internal/egress/proxy/gateway_recipes_docker_test.go) |
| Portkey | `1.15.2` | the same test |
| Presidio analyzer | `2.2.363` | the same test |

- The test pins and asserts these versions. It runs in the `docker-tagged-live` nightly against [`test/gatewayfake`](../../test/gatewayfake), with the images pinned by digest. It asserts the credential swap, the Portkey headers, metered streaming usage, the rerouting refusal, and a Presidio hit and a code-like prompt it does not block.
- Hosted Portkey's header contract is covered by [`gateway_portkey_strip_test.go`](../../internal/egress/proxy/gateway_portkey_strip_test.go). OpenRouter and Codex CLI through Portkey or OpenRouter are not tested.
