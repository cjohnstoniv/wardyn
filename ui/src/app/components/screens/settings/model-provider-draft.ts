/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The provider editor's form state and its two translations: a stored
// ModelProvider into a draft, and a draft back into the record PUT
// /model-providers stores. Pure, so the rules the packet settled (the id made
// from the name, every compatible agent ticked, rule 8) are testable without
// rendering the dialog.
import { IMPOSSIBLE } from "../../../lib/integrations";
import { LOCAL_MODEL_EDITOR } from "../../../lib/local-model-copy";
import { MODEL_PROVIDERS, PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import type { AzureSettings, InferencePath, ModelProvider, ModelProviderKind, ProviderHarness } from "../../../lib/types/site";
import { agentCapabilityFor } from "../providers/agents-tab";
import {
  deploymentRoutesFrom,
  deploymentRowsFrom,
  modelRowsFrom,
  withDeployments,
  withModels,
  type DeploymentRouteDraft,
  type DeploymentRowDraft,
  type ModelRowDraft,
} from "./model-provider-models-draft";

// The seven kinds the editor draws, in the kind step's order (mp-packet-B.html
// "Case (a) first", M9's one added row, and the Azure Foundry row after it): Claude subscription, Amazon
// Bedrock, Anthropic API key, OpenAI API key, Your own endpoint, Local model
// server, Azure Foundry. "Amazon Bedrock" is ONE kind-step option
// that starts a bedrock_sso draft — the "How people sign in" toggle inside the
// form (#538, E3) is what reaches bedrock_bearer; that kind is never a kind-
// step option of its own; editing a stored bedrock_bearer provider reaches the
// form directly via draftFrom, bypassing this list.
export const EDITOR_KINDS = [
  "anthropic_subscription",
  "bedrock_sso",
  "anthropic_api_key",
  "openai_api_key",
  "custom_endpoint",
  "local_model",
  "azure_foundry",
] as const;
export type EditorKind = (typeof EDITOR_KINDS)[number];

// A kind step row is offered when the server lists the kind. A server that sends no list is an older one: it
// offers every kind but Azure Foundry, which it cannot save.
export const kindOffered = (kind: EditorKind, available?: readonly ModelProviderKind[]) =>
  available ? available.includes(kind) : kind !== "azure_foundry";

export type AzureRoute = NonNullable<AzureSettings["route"]>;
export const AZURE_DEFAULT_ROUTE: AzureRoute = "openai_v1";
// The route each harness's API dialect needs (the server's mp400AzurePair), and each route's path as the admin reads it.
export const AZURE_HARNESS_ROUTE: Record<string, AzureRoute | undefined> = { "claude-code": "anthropic", "codex-cli": "openai_v1" };
export const AZURE_ROUTE_PATH: Record<AzureRoute, string> = { openai_v1: "/openai/v1", anthropic: "/anthropic" };
// Only the Messages harness takes a fast deployment (mp400AzureFastModel).
export const AZURE_FAST_HARNESS = "claude-code";

export const isAzure = (kind: ModelProviderKind) => kind === "azure_foundry";
export const isBedrock = (kind: ModelProviderKind) => kind === "bedrock_sso" || kind === "bedrock_bearer";

// One catalog agent a provider can serve (SetupStatus.harnesses without the
// no-managed-auth rows).
export interface HarnessRow {
  id: string;
  display: string;
}

export interface HarnessDraft {
  ticked: boolean;
  model: string;
  path: string;
  // azure_foundry's claude-code row only: fast_model, the second deployment. Absent for every other row.
  fastModel?: string;
}

// One extra header row (custom_endpoint only). `placeholder` is the row's own value placeholder, shown while
// the value is empty: UI-only, never sent.
export interface HeaderDraft {
  name: string;
  value: string;
  placeholder?: string;
}

export interface ProviderDraft {
  kind: ModelProviderKind;
  name: string;
  baseUrl: string;
  authHeader: string;
  // Shown with "{token}" where the wire format carries "%s".
  authFormat: string;
  // Bedrock kinds only (bedrock_sso, bedrock_bearer) — mp.Bedrock's fields.
  region: string;
  // bedrock_bearer only: bedrock.base_url, the gateway address a Bedrock key row routes through.
  bedrockBaseUrl: string;
  ssoStartUrl: string;
  ssoAccountId: string;
  ssoRoleName: string;
  // local_model only. `useToken` is the "This server asks for a token" switch (auth is
  // sent only while it is on); the three limits are text, empty meaning the default.
  useToken: boolean;
  // local_model only: local.allow_on_laptop_runners, the "Let runs on a person's own computer…" switch.
  laptopRunners: boolean;
  models: string[];
  maxContext: string;
  maxOutput: string;
  keepAlive: string;
  // gateway_identity: the "Send the person and run to this gateway" switch and its Token audience. Named
  // apart from the editor's own `audience`, which is who the provider is available to.
  gatewayOn: boolean;
  gatewayAudience: string;
  // gateway_identity.inspection: the "Let this gateway check prompts" switch.
  gatewayInspect: boolean;
  // The address, audience and inspection the stored row sends identity with, or null when it does not: what
  // a Base URL edit compares against, and what turning it off is a change from.
  gatewaySaved: { baseUrl: string; audience: string; inspect: boolean } | null;
  // custom_endpoint only: how people connect. Off is "Paste a token"; on is "Sign in", and the fields below
  // are the stored `oidc` block's. The block's authorize_url and token_url are not here: a save carries them.
  oidcOn: boolean;
  oidcIssuer: string;
  oidcClientId: string;
  // The operator secret holding the client's secret; "" is a public client.
  oidcSecret: string;
  oidcScopes: string[];
  // "Match the person to their console sign-in": on is identity_binding "console", off is "none".
  oidcBound: boolean;
  // "Request an identity token (openid)": off is require_id_token false, which the server allows only with
  // identity_binding "none". On keeps whatever the stored block had (absent or true).
  oidcIdToken: boolean;
  // azure_foundry only: azure.endpoint and azure.route.
  azureEndpoint: string;
  azureRoute: AzureRoute;
  // custom_endpoint only: extra_headers, the non-secret headers a gateway routes on.
  headers: HeaderDraft[];
  // anthropic_api_key, openai_api_key, custom_endpoint and local_model: the models a run may pick (models).
  modelRows: ModelRowDraft[];
  // custom_endpoint only: deployments and deployment_routes, one row each as typed (model-provider-deployments.tsx).
  deploymentRows: DeploymentRowDraft[];
  deploymentRoutes: DeploymentRouteDraft[];
  // custom_endpoint only: path_prefixes, one row each as typed.
  prefixes: string[];
  // custom_endpoint only: alias_hosts, one row each as typed.
  aliasHosts: string[];
  // custom_endpoint, and anthropic_api_key / openai_api_key with a base_url: inference_paths, one row each as typed.
  inferencePaths: InferencePath[];
  harnesses: Record<string, HarnessDraft>;
}

// The address a provider's gateway is reached at: a Bedrock row's bedrock.base_url, any other row's base_url.
export const providerGatewayAddress = (p: ModelProvider) => (isBedrock(p.kind) ? (p.bedrock?.base_url ?? "") : (p.base_url ?? ""));
// The same address as the draft has it now.
// Every kind with a base_url of its own may declare inference paths (the server refuses them without one).
export const acceptsInferencePaths = (d: ProviderDraft) => !isBedrock(d.kind) && !isAzure(d.kind) && d.baseUrl.trim() !== "";
// The kinds whose editor offers inference paths, once a base_url is set.
export const hasInferencePaths = (d: ProviderDraft) =>
  (isEndpoint(d.kind) || d.kind === "anthropic_api_key" || d.kind === "openai_api_key") && d.baseUrl.trim() !== "";
export const draftGatewayAddress = (d: ProviderDraft) => (isBedrock(d.kind) ? d.bedrockBaseUrl : d.baseUrl);
// The kinds that may send run identity to a gateway. A Bedrock sign-in row may only where the install signs
// AWS requests at its proxy (the editor asks the server's answer): SigV4 signs the Host.
export const gatewayKind = (kind: ModelProviderKind) =>
  kind === "anthropic_api_key" || kind === "openai_api_key" || kind === "custom_endpoint" || kind === "bedrock_bearer" || kind === "bedrock_sso";

export const isEndpoint = (kind: ModelProviderKind) => kind === "custom_endpoint";
export const isLocal = (kind: ModelProviderKind) => kind === "local_model";

// The vendor host a key kind's route-through re-points (providerPublicHosts).
export const vendorHost = (kind: ModelProviderKind) =>
  kind === "openai_api_key" ? "api.openai.com" : "api.anthropic.com";

// Where a provider's calls go when it has no gateway: the vendor's host, or a Bedrock row's regional runtime host.
export const directHost = (d: ProviderDraft) =>
  isBedrock(d.kind) ? `bedrock-runtime.${d.region.trim() || "us-east-1"}.amazonaws.com` : vendorHost(d.kind);

// The provides-line under the dialog title (§2.2, per kind) — the editor's own
// wording, distinct from the list row's compact providesLine (model-providers-
// copy.ts), which drops the trailing period for a table cell.
export function editorProvidesLine(kind: ModelProviderKind, signIn = false): string {
  if (signIn && isEndpoint(kind)) return PROVIDER_EDITOR.OIDC.PROVIDES;
  switch (kind) {
    case "azure_foundry":
      return PROVIDER_EDITOR.PROVIDES_ENTRA;
    case "bedrock_sso":
      return PROVIDER_EDITOR.PROVIDES_SSO;
    case "anthropic_subscription":
      return PROVIDER_EDITOR.PROVIDES_CLAUDE;
    case "custom_endpoint":
      return PROVIDER_EDITOR.PROVIDES_TOKEN;
    case "local_model":
      return LOCAL_MODEL_EDITOR.DESCRIPTION;
    default:
      return PROVIDER_EDITOR.PROVIDES_KEY;
  }
}

// The catalog's own reason this kind can't drive this agent, or undefined.
// bedrock_sso and bedrock_bearer both fold to IMPOSSIBLE's single "bedrock"
// row (lib/integrations.ts's AiType has no separate entry for either) — cast
// as a loose Record rather than AiType so custom_endpoint (no IMPOSSIBLE row
// at all) still falls through to undefined instead of a type error.
// azure_foundry serves each harness on one route only: the reason names the route that harness needs, read
// with the draft's own route and the harness's display name.
export function incompatibleReason(
  kind: ModelProviderKind,
  harness: string,
  azure?: { route: AzureRoute; display: string },
): string | undefined {
  const need = AZURE_HARNESS_ROUTE[harness];
  if (isAzure(kind)) return azure && need && need !== azure.route ? PROVIDER_EDITOR.ROUTE_INCOMPATIBLE(azure.display, AZURE_ROUTE_PATH[need]) : undefined;
  const cap = agentCapabilityFor(harness);
  const key = isBedrock(kind) ? "bedrock" : kind;
  return cap && (IMPOSSIBLE as Record<string, Partial<Record<string, string>>>)[key]?.[cap];
}

const toDisplayFormat = (f: string) => f.replace("%s", "{token}");
const toWireFormat = (f: string) => f.replace("{token}", "%s");

// A new provider: named after its kind (packet A, QA-5), every compatible agent
// ticked, and a custom endpoint's header scheme at the server's own defaults.
export function newDraft(kind: EditorKind, harnesses: HarnessRow[]): ProviderDraft {
  return {
    kind,
    name: MODEL_PROVIDERS.KIND[kind],
    baseUrl: "",
    authHeader: "Authorization",
    authFormat: "Bearer {token}",
    region: "",
    bedrockBaseUrl: "",
    ssoStartUrl: "",
    ssoAccountId: "",
    ssoRoleName: "",
    useToken: false,
    laptopRunners: false,
    models: [],
    maxContext: "",
    maxOutput: "",
    keepAlive: "",
    gatewayOn: false,
    gatewayAudience: "",
    gatewayInspect: false,
    gatewaySaved: null,
    oidcOn: false,
    oidcIssuer: "",
    oidcClientId: "",
    oidcSecret: "",
    oidcScopes: [],
    oidcBound: true,
    oidcIdToken: true,
    azureEndpoint: "",
    azureRoute: AZURE_DEFAULT_ROUTE,
    headers: [],
    modelRows: [],
    deploymentRows: [],
    deploymentRoutes: [],
    prefixes: [],
    aliasHosts: [],
    inferencePaths: [],
    harnesses: Object.fromEntries(
      // Azure Foundry starts on its default route, so only the harness that route serves is ticked.
      harnesses.map((h) => [h.id, { ticked: isAzure(kind) ? AZURE_HARNESS_ROUTE[h.id] === AZURE_DEFAULT_ROUTE : !incompatibleReason(kind, h.id), model: "", path: "" }]),
    ),
  };
}

// An existing provider's draft. Its stored agents are kept even when the
// catalog read is missing one, so a save never drops an agent it did not show.
export function draftFrom(p: ModelProvider, harnesses: HarnessRow[]): ProviderDraft {
  const rows: Record<string, HarnessDraft> = {};
  for (const h of harnesses) rows[h.id] = { ticked: false, model: "", path: "" };
  for (const h of p.harnesses ?? [])
    rows[h.harness] = { ticked: true, model: h.model ?? "", path: h.path ?? "", ...(h.fast_model ? { fastModel: h.fast_model } : {}) };
  return {
    kind: p.kind,
    name: p.name ?? "",
    baseUrl: p.base_url ?? "",
    authHeader: p.auth?.header ?? "Authorization",
    authFormat: toDisplayFormat(p.auth?.format ?? "Bearer %s"),
    region: p.bedrock?.region ?? "",
    bedrockBaseUrl: p.bedrock?.base_url ?? "",
    ssoStartUrl: p.bedrock?.sso_start_url ?? "",
    ssoAccountId: p.bedrock?.sso_account_id ?? "",
    ssoRoleName: p.bedrock?.sso_role_name ?? "",
    useToken: !!p.auth,
    laptopRunners: !!p.local?.allow_on_laptop_runners,
    models: p.local?.models ?? [],
    maxContext: p.local?.max_context ? String(p.local.max_context) : "",
    maxOutput: p.local?.max_output ? String(p.local.max_output) : "",
    keepAlive: p.local?.keep_alive_seconds ? String(p.local.keep_alive_seconds) : "",
    gatewayOn: !!p.gateway_identity,
    gatewayAudience: p.gateway_identity?.audience ?? "",
    gatewayInspect: p.gateway_identity?.inspection === "gateway",
    gatewaySaved: p.gateway_identity
      ? { baseUrl: providerGatewayAddress(p), audience: p.gateway_identity.audience, inspect: p.gateway_identity.inspection === "gateway" }
      : null,
    oidcOn: !!p.oidc,
    oidcIssuer: p.oidc?.issuer ?? "",
    oidcClientId: p.oidc?.client_id ?? "",
    oidcSecret: p.oidc?.client_secret_ref ?? "",
    oidcScopes: p.oidc?.scopes ?? [],
    oidcBound: p.oidc?.identity_binding !== "none",
    oidcIdToken: p.oidc?.require_id_token !== false,
    azureEndpoint: p.azure?.endpoint ?? "",
    azureRoute: p.azure?.route ?? AZURE_DEFAULT_ROUTE,
    // A header whose value lives in the secret store is not an editable row: providerFrom puts it back unchanged.
    headers: (p.extra_headers ?? []).filter((h) => !h.secret).map((h) => ({ name: h.name, value: h.value })),
    modelRows: modelRowsFrom(p.models),
    deploymentRows: deploymentRowsFrom(p.deployments),
    deploymentRoutes: deploymentRoutesFrom(p.deployment_routes),
    prefixes: p.path_prefixes ?? [],
    aliasHosts: p.alias_hosts ?? [],
    inferencePaths: (p.inference_paths ?? []).map((r) => ({ ...r })),
    harnesses: rows,
  };
}

// The provider id is made from the name at first save and fixed after it
// (decision 3): the server's grammar ([a-z0-9._-], at most 64), and a numeric
// suffix when another provider already holds it.
export function providerIdFrom(name: string, taken: string[]): string {
  const base =
    name
      .toLowerCase()
      .replace(/[^a-z0-9._-]+/g, "-")
      .replace(/^-+|-+$/g, "")
      .slice(0, 60) || "provider";
  let id = base;
  for (let n = 2; taken.includes(id); n++) id = `${base}-${n}`;
  return id;
}

// A limit field: empty is the default (absent), anything else goes to the server as typed, so its
// "must be between" answer is the one the admin reads.
const limit = (v: string): number | undefined => (v.trim() === "" ? undefined : Number(v));

// The record a Save writes. `base` is the stored provider when editing: its id
// stays, and anything the editor doesn't show (turned off, a per-agent header
// scheme) is carried through untouched.
export function providerFrom(draft: ProviderDraft, base: ModelProvider | null, taken: string[]): ModelProvider {
  const endpoint = isEndpoint(draft.kind);
  const local = isLocal(draft.kind);
  const bedrock = isBedrock(draft.kind);
  const azure = isAzure(draft.kind);
  const sso = draft.kind === "bedrock_sso";
  const name = draft.name.trim();
  // Trimmed as the server trims them; the UI-only placeholder never goes. None, or any other kind, is no key.
  // The stored provider's secret-backed rows, which the editor does not show, go back exactly as stored.
  const headers = endpoint
    ? [
        ...draft.headers.map((h) => ({ name: h.name.trim(), value: h.value.trim() })),
        ...(base?.extra_headers ?? []).filter((h) => h.secret).map((h) => ({ ...h })),
      ]
    : [];
  // Sent as typed, trimmed: the server normalises and refuses ("/" included). Only a blank row is dropped.
  // None, or any other kind, is no key.
  const prefixes = endpoint ? draft.prefixes.map((p) => p.trim()).filter((p) => p !== "") : [];
  // Likewise: sent trimmed for the server to normalise and refuse; only a blank row is dropped.
  const aliasHosts = endpoint ? draft.aliasHosts.map((h) => h.trim()).filter((h) => h !== "") : [];
  // Sent as typed, trimmed; only a blank row is dropped. Kept only with a base_url, as the server needs one.
  // None is no key.
  // A kind whose editor hides the rows (a subscription or local model with a base_url) carries its stored ones
  // through; where the rows are shown, deleting them all clears the list.
  const inferencePaths = acceptsInferencePaths(draft)
    ? draft.inferencePaths.map((r) => ({ ...r, path: r.path.trim() })).filter((r) => r.path !== "")
    : [];
  const harnesses: ProviderHarness[] = Object.entries(draft.harnesses)
    .filter(([, h]) => h.ticked)
    .map(([id, h]) => ({
      ...base?.harnesses?.find((x) => x.harness === id),
      harness: id,
      // A local model's agent asks for one of the listed models; the first when none was picked.
      model: h.model.trim() || (local ? draft.models[0] : undefined),
      path: endpoint ? h.path.trim() : undefined,
      // An endpoint's Claude Code row edits its fast model, so clearing it removes it.
      ...(endpoint && id === AZURE_FAST_HARNESS && { fast_model: h.fastModel?.trim() || undefined }),
      // The fast deployment is the Messages harness's only, on its own route; any other kind keeps what is stored.
      ...(azure && { fast_model: id === AZURE_FAST_HARNESS && draft.azureRoute === "anthropic" ? h.fastModel?.trim() || undefined : undefined }),
    }));
  return withDeployments(withModels({
    ...base,
    id: base?.id ?? providerIdFrom(name || MODEL_PROVIDERS.KIND[draft.kind], taken),
    name,
    kind: draft.kind,
    base_url: draft.baseUrl.trim() || undefined,
    // Absent is off; a stored field the editor doesn't show rides along inside it.
    gateway_identity: draft.gatewayOn && gatewayKind(draft.kind)
      ? { ...base?.gateway_identity, audience: draft.gatewayAudience.trim(), inspection: draft.gatewayInspect && !isBedrock(draft.kind) ? "gateway" : undefined }
      : undefined,
    // The stored block's authorize_url and token_url ride along inside it: dropping one would change the
    // sign-in's address and delete everyone's sign-in. Binding "console" is also the absent value.
    oidc:
      endpoint && draft.oidcOn
        ? {
            ...base?.oidc,
            issuer: draft.oidcIssuer.trim(),
            client_id: draft.oidcClientId.trim(),
            client_secret_ref: draft.oidcSecret || undefined,
            scopes: draft.oidcScopes,
            identity_binding: draft.oidcBound ? undefined : "none",
            // On writes nothing new (absent is true; a stored true rides along), so turning it back on is no change.
            require_id_token: draft.oidcIdToken ? base?.oidc?.require_id_token || undefined : false,
          }
        : undefined,
    auth:
      endpoint || (local && draft.useToken)
        ? { header: draft.authHeader.trim() || undefined, format: toWireFormat(draft.authFormat.trim()) || undefined }
        : undefined,
    local: local
      ? {
          ...base?.local,
          models: draft.models,
          max_context: limit(draft.maxContext),
          max_output: limit(draft.maxOutput),
          keep_alive_seconds: limit(draft.keepAlive),
          allow_on_laptop_runners: draft.laptopRunners || undefined,
        }
      : undefined,
    // Anything the editor doesn't show (a custom Bedrock endpoint override) is
    // carried through untouched, same rule as the endpoint kind's per-harness
    // auth_header/auth_format above.
    bedrock: bedrock
      ? {
          ...base?.bedrock,
          region: draft.region.trim() || undefined,
          base_url: draft.bedrockBaseUrl.trim() || undefined,
          sso_start_url: sso ? draft.ssoStartUrl.trim() || undefined : undefined,
          sso_account_id: sso ? draft.ssoAccountId.trim() || undefined : undefined,
          sso_role_name: sso ? draft.ssoRoleName.trim() || undefined : undefined,
        }
      : undefined,
    // azure_foundry's address is azure.endpoint: no base_url, auth or bedrock goes with it (the server refuses them).
    azure: azure ? { ...base?.azure, endpoint: draft.azureEndpoint.trim() || undefined, route: draft.azureRoute } : undefined,
    extra_headers: headers.length > 0 ? headers : undefined,
    path_prefixes: prefixes.length > 0 ? prefixes : undefined,
    alias_hosts: aliasHosts.length > 0 ? aliasHosts : undefined,
    inference_paths: inferencePaths.length > 0 ? inferencePaths : undefined,
    harnesses,
  }, draft), draft);
}

const normURL = (u?: string) => (u ?? "").trim().replace(/\/$/, "");
// The server's NormalizeProviderPathPrefix: spaces and one trailing slash trimmed.
export const normPrefix = (p: string) => p.trim().replace(/\/$/, "");
const header = (p: ModelProvider) =>
  isEndpoint(p.kind) || (isLocal(p.kind) && p.auth) ? p.auth?.header?.trim() || "Authorization" : "";

// Rule 8, the server's providerAddressChanged: where requests go, or how each
// person's credential is sent, differs — which deletes everyone's credential
// for the provider (E9). E9's colfoot names "Bedrock's region or endpoint"
// alongside the base URL/path/header this already covered; the AWS access
// portal and its pin are identity, not address, so they don't belong here.
//
// A kind change is the same fact by a different door: it is only reachable
// today via E3's "How people sign in" toggle (bedrock_sso <-> bedrock_bearer —
// every other kind is fixed after first save, decision 3), and the server
// mints a fresh UID on any kind change (assignModelProviderUIDs), which
// orphans every credential given under the old one. Owner ruling 2026-09-25
// (PR #1038 review): the existing confirm covers it verbatim — no new string,
// no new dialog.
// laptopBaseUrlRefused: the switch is on and Base URL names a host other than host.docker.internal, which
// the server refuses (mp400LocalLaptopHost); the editor says so under Base URL before Save.
export function laptopBaseUrlRefused(draft: ProviderDraft): boolean {
  if (!isLocal(draft.kind) || !draft.laptopRunners || !draft.baseUrl.trim()) return false;
  try {
    return new URL(draft.baseUrl.trim()).hostname.toLowerCase().replace(/\.$/, "") !== "host.docker.internal";
  } catch {
    return true;
  }
}

// The server's oidcAddress (internal/api/endpoint_oidc.go): "" for a provider with no sign-in block, else the
// authority, the client, the scopes and the binding, and a marker only when require_id_token is false. Compared as the server compares them: nothing trimmed, the
// scopes sorted but never de-duplicated (a repeat is a change), and an absent binding read as "console".
const oidcAddress = (p: ModelProvider): string =>
  p.oidc
    ? JSON.stringify([
        p.oidc.issuer,
        p.oidc.authorize_url ?? "",
        p.oidc.token_url ?? "",
        p.oidc.client_id,
        [...(p.oidc.scopes ?? [])].sort(),
        p.oidc.identity_binding || "console",
        ...(p.oidc.require_id_token === false ? ["id_token:not_required"] : []),
      ])
    : "";

// How the sign-in block differs between two versions of one provider, when it does: added (Paste a token to
// Sign in), removed (the other way), or edited. Only the digest's terms count, as for addressChanged.
export type OIDCChange = "to_sign_in" | "to_paste" | "edited";
export function oidcChange(a: ModelProvider, b: ModelProvider): OIDCChange | null {
  if (oidcAddress(a) === oidcAddress(b)) return null;
  return !a.oidc ? "to_sign_in" : !b.oidc ? "to_paste" : "edited";
}

// A name in the case the server stores it (Go's CanonicalMIMEHeaderKey): a name with a character a header
// cannot carry stays as typed, for the server's own refusal.
const canonicalHeader = (n: string) =>
  /^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(n)
    ? n
        .split("-")
        .map((w) => w.charAt(0).toUpperCase() + w.slice(1).toLowerCase())
        .join("-")
    : n;

// The server's extraHeadersAddress: the rows in name order, `name:value` a line each, or `name;secret=<source>`
// for a header whose value lives in the secret store, after the server's own trimming and canonical case. No
// headers is "".
const extraHeadersAddress = (p: ModelProvider): string =>
  (p.extra_headers ?? [])
    .map((h) => ({ name: canonicalHeader(h.name.trim()), value: h.value.trim(), secret: (h.secret ?? "").trim() }))
    .sort((x, y) => (x.name < y.name ? -1 : x.name > y.name ? 1 : 0))
    .map((h) => (h.secret ? `${h.name};secret=${h.secret}\n` : `${h.name}:${h.value}\n`))
    .join("");

// The server's pathPrefixesAddress: the prefixes, after the server's normalising, sorted. None is "".
const pathPrefixesAddress = (p: ModelProvider): string =>
  (p.path_prefixes ?? [])
    .map(normPrefix)
    .sort()
    .join("\n");

// The server's NormalizeProviderAliasHost: spaces trimmed, lower case, one trailing dot dropped.
export const normAliasHost = (h: string) => h.trim().toLowerCase().replace(/\.$/, "");

// The server's aliasHostsAddress: the alias hosts, after the server's normalising, sorted. None is "".
export const aliasHostsAddress = (hosts: string[] | undefined): string =>
  (hosts ?? [])
    .map(normAliasHost)
    .filter((h) => h !== "")
    .sort()
    .join("\n");

export function addressChanged(a: ModelProvider, b: ModelProvider): boolean {
  if (
    a.kind !== b.kind ||
    aliasHostsAddress(a.alias_hosts) !== aliasHostsAddress(b.alias_hosts) ||
    extraHeadersAddress(a) !== extraHeadersAddress(b) ||
    pathPrefixesAddress(a) !== pathPrefixesAddress(b) ||
    oidcAddress(a) !== oidcAddress(b) ||
    normURL(a.base_url) !== normURL(b.base_url) ||
    header(a) !== header(b) ||
    normURL(a.bedrock?.region) !== normURL(b.bedrock?.region) ||
    normURL(a.bedrock?.base_url) !== normURL(b.bedrock?.base_url) ||
    normURL(a.azure?.endpoint) !== normURL(b.azure?.endpoint) ||
    (a.azure?.route ?? "") !== (b.azure?.route ?? "")
  ) {
    return true;
  }
  return (a.harnesses ?? []).some((ha) =>
    (b.harnesses ?? []).some(
      (hb) =>
        hb.harness === ha.harness &&
        ((ha.path ?? "").trim() !== (hb.path ?? "").trim() || (ha.auth_header ?? "") !== (hb.auth_header ?? "")),
    ),
  );
}

// Which field a refused save's own sentence is about (M9: the field it names is
// outlined beside the red card). Read off the server's wording, so a refusal the
// editor doesn't recognise outlines nothing and the card still says all of it.
export type RefusedField =
  | "base_url"
  | "gateway_audience"
  | "models"
  | "max_context"
  | "max_output"
  | "keep_alive_seconds"
  | "azure_endpoint"
  | "azure_route";

export function refusedField(message: string | null): RefusedField | null {
  if (!message) return null;
  // The provider id is quoted at the sentence's start and may spell a field's name ("audience", "local.models"),
  // so only what follows it is read. A refusal without that opening is read whole.
  const rest = message.replace(/^.*?model_providers: "[a-z0-9._-]*": /s, "");
  if (rest.includes("model must be one of local.models")) return null; // a harness's, see refusedHarness
  if (rest.startsWith("inference_paths")) return null; // the inference path rows', marked by the server's own field
  if (rest.startsWith("deployment")) return null; // the deployment rows', marked by the server's own field
  if (rest.startsWith("path_prefixes")) return null; // the path rows', marked by the server's own field, never base_url
  if (rest.startsWith("alias_hosts")) return null; // the host name rows', marked by the server's own field, never base_url
  // The audience's refusals, matched at their fixed opening: the duplicate one quotes what the admin typed.
  if (/^(gateway_identity[.:] ?audience|moved to a new address, so gateway_identity\.audience)/.test(rest)) return "gateway_audience";
  if (rest.includes("azure.endpoint")) return "azure_endpoint";
  if (rest.includes("azure.route")) return "azure_route";
  if (rest.includes("base_url")) return "base_url";
  if (rest.includes("local.models")) return "models";
  return (["max_context", "max_output", "keep_alive_seconds"] as const).find((f) => rest.includes(`local.${f}`)) ?? null;
}

// The agent whose Model the server refused ("codex-cli: model must be one of local.models").
export function refusedHarness(message: string | null): string | null {
  return message?.match(/: ([a-z0-9-]+): model must be one of local\.models/)?.[1] ?? null;
}

// Whether the refusal names this chip, at the position the server quotes a model name: 'local.models:
// "x" is not a model name' and 'local.models lists "x" twice' (mp400LocalModel, mp400LocalModelDup).
// Not anywhere in the sentence: the provider id is quoted at its start and may equal a chip's name.
export const refusedModel = (message: string | null, name: string): boolean =>
  !!message && (message.includes(`local.models: "${name}" is not`) || message.includes(`local.models lists "${name}" twice`));

// The Azure field a refused save is about: the server's own field name when it sent one, else the sentence's wording.
export const azureRefusedField = (message: string | null, field: string | null): "azure_endpoint" | "azure_route" | null =>
  field === "azure.endpoint" ? "azure_endpoint" : field === "azure.route" ? "azure_route" : (["azure_endpoint", "azure_route"] as const).find((f) => refusedField(message) === f) ?? null;
