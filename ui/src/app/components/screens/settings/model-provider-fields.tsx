/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { type ModelProvidersList } from "../../../lib/api/model-providers";
import { LOCAL_MODEL_EDITOR } from "../../../lib/local-model-copy";
import { MODEL_PROVIDERS, PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { LOCAL_MODEL_DEFAULTS, type ModelProvider } from "../../../lib/types/site";
import { AGENTS, AGENTS_EXTRA } from "../../../lib/workspace-providers-copy";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { Mono } from "../../wardyn/code-block";
import { Field, Switch } from "../../wardyn/form-primitives";
import { useOperator } from "../../wardyn/operator-context";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { ModelChips } from "./model-chips";
import { LaptopRunnersSwitch } from "./model-provider-laptop";
import { ExtraHeaders } from "./model-provider-extra-headers";
import { ProviderDeployments } from "./model-provider-deployments";
import { ProviderModels } from "./model-provider-models";
import { InferencePaths } from "./model-provider-inference-paths";
import { PathPrefixes } from "./model-provider-path-prefixes";
import { AliasHosts } from "./model-provider-alias-hosts";
import { GatewayPresets } from "./model-provider-gateway-presets";
import { AzureFields } from "./model-provider-azure";
import { HarnessBlock } from "./model-provider-harness";
import { OidcChoice, OidcFields } from "./model-provider-oidc";
import { applyPreset, type PresetId } from "./model-provider-presets";
import {
  EDITOR_KINDS,
  directHost,
  draftGatewayAddress,
  hasInferencePaths,
  isAzure,
  isBedrock,
  isEndpoint,
  isLocal,
  kindOffered,
  oidcChange,
  providerFrom,
  refusedField,
  laptopBaseUrlRefused,
  refusedModel,
  type HarnessRow,
  type ProviderDraft,
} from "./model-provider-draft";
import { GatewayIdentity, sameAddress } from "./model-provider-gateway-identity";

// The kind step: picking a kind moves on — there is no Next. Claude
// subscription is disabled with the sign-in image's own reason rather than
// hidden (QB-5) when it doesn't resolve yet.
export function KindStep({
  onPick,
  onCancel,
  subscriptionAvailable,
  kindsAvailable,
  entraLoginConfigured,
}: {
  onPick: (kind: (typeof EDITOR_KINDS)[number]) => void;
  onCancel: () => void;
  subscriptionAvailable: boolean;
  // The kinds the server lists; absent from an older one. Azure Foundry is offered only when listed, and is
  // disabled with its reason until the console's Microsoft Entra sign-in is set up.
  kindsAvailable?: ModelProvidersList["kindsAvailable"];
  entraLoginConfigured: boolean;
}) {
  return (
    <div className="space-y-4">
      <div role="group" aria-labelledby="mp-kind-title" className="space-y-2">
        <p id="mp-kind-title" className="text-xs font-medium text-foreground">
          {PROVIDER_EDITOR.KIND_TITLE}
        </p>
        <div className="overflow-hidden rounded-lg border border-border">
          {EDITOR_KINDS.filter((kind) => kindOffered(kind, kindsAvailable)).map((kind) => {
            const reason =
              kind === "anthropic_subscription" && !subscriptionAvailable
                ? PROVIDER_EDITOR.CLAUDE_IMAGE_MISSING
                : kind === "azure_foundry" && !entraLoginConfigured
                  ? PROVIDER_EDITOR.ENTRA_MISSING
                  : undefined;
            const disabled = !!reason;
            return (
              <button
                key={kind}
                type="button"
                disabled={disabled}
                onClick={() => onPick(kind)}
                className={`block w-full border-b border-border px-3 py-2 text-left text-body last:border-b-0 hover:enabled:bg-accent disabled:cursor-not-allowed${disabled ? " hatch-unavailable" : ""}`}
              >
                {/* A disabled row dims its label only: the reason under it keeps full contrast. */}
                <span className={disabled ? "opacity-60" : undefined}>{MODEL_PROVIDERS.KIND[kind]}</span>
                {reason && <p className="mt-0.5 text-xs font-normal text-muted-foreground">{reason}</p>}
              </button>
            );
          })}
        </div>
      </div>
      <div className="flex justify-end">
        <Button type="button" variant="ghost" onClick={onCancel}>
          {PROVIDER_EDITOR.CANCEL}
        </Button>
      </div>
    </div>
  );
}

export function ProviderFields({
  draft,
  setDraft,
  harnesses,
  refused,
  refusedAt,
  editing,
  people,
  gatewayIssuer,
  gatewayJwksPath,
  ssoGateway,
}: {
  draft: ProviderDraft;
  setDraft: React.Dispatch<React.SetStateAction<ProviderDraft | null>>;
  harnesses: HarnessRow[];
  // The last refused save's sentence: the field it is about is outlined.
  refused: string | null;
  // The field the server's refusal named, when it named one.
  refusedAt: string | null;
  // The stored provider being edited, and how many people hold a credential for it.
  editing: ModelProvider | null;
  people: number;
  gatewayIssuer?: string;
  gatewayJwksPath?: string;
  // The install signs AWS requests at its proxy, so a sign-in row may send run identity.
  ssoGateway: boolean;
}) {
  const set = (patch: Partial<ProviderDraft>) => setDraft((d) => d && { ...d, ...patch });
  // The gateway preset last pressed: only decides which placeholders and hints show, and is never saved.
  const [preset, setPreset] = React.useState<PresetId | null>(null);
  // A new address needs its audience entered again (the server refuses a kept one), so an edit that
  // leaves the saved address clears it, and one that returns to it restores it.
  const setBaseUrl = (value: string) => {
    const saved = draft.gatewaySaved;
    const patch = isBedrock(draft.kind) ? { bedrockBaseUrl: value } : { baseUrl: value };
    set(saved ? { ...patch, gatewayAudience: sameAddress(value, saved.baseUrl) ? saved.audience : "" } : patch);
  };
  const endpoint = isEndpoint(draft.kind);
  const local = isLocal(draft.kind);
  const badField = refusedField(refused);
  const laptopBad = laptopBaseUrlRefused(draft);
  const bedrock = isBedrock(draft.kind);
  const sso = draft.kind === "bedrock_sso";
  const routeThrough =
    draft.kind === "anthropic_api_key" || draft.kind === "openai_api_key" || draft.kind === "bedrock_bearer" || (sso && ssoGateway);
  const host = directHost(draft);
  // A key kind's gateway address cleared while identity is still on: the server refuses it, so say so first.
  const addressCleared = routeThrough && draft.gatewayOn && !draftGatewayAddress(draft).trim();
  const [before, after] = (sso ? PROVIDER_EDITOR.ROUTE_THROUGH_HINT_SSO(host) : PROVIDER_EDITOR.ROUTE_THROUGH_HINT(host)).split(host);
  const rows = Object.keys(draft.harnesses).map((id) => harnesses.find((h) => h.id === id) ?? { id, display: id });
  // E3's "How people sign in" toggle — the ONE field that reaches bedrock_bearer
  // (never a kind-step option of its own). A segmented radio group
  // (the shared RadioGroup with Button items, not a native radiogroup —
  // CONSOLE-RULES' precedent for a two-option choice with the mock's segmented
  // look).
  const operator = useOperator();
  // What saving the choice would delete, read under the choice and again in the confirmation.
  const switchNote = (() => {
    if (!editing || people === 0 || !endpoint) return undefined;
    const change = oidcChange(editing, providerFrom(draft, editing, []));
    const t = PROVIDER_EDITOR.OIDC;
    if (change === "to_sign_in") return people === 1 ? t.TO_SIGN_IN_ONE : t.TO_SIGN_IN(people);
    if (change === "to_paste") return people === 1 ? t.TO_PASTE_ONE : t.TO_PASTE(people);
    return undefined;
  })();

  if (isAzure(draft.kind)) return <AzureFields draft={draft} set={set} refused={refused} refusedAt={refusedAt} rows={rows} />;

  return (
    <>
      {bedrock && (
        <Field label={PROVIDER_EDITOR.HOW_PEOPLE_SIGN_IN}>
          <RadioGroup
            aria-label={PROVIDER_EDITOR.HOW_PEOPLE_SIGN_IN}
            value={sso ? "bedrock_sso" : "bedrock_bearer"}
            onValueChange={(v) => set({ kind: v as "bedrock_sso" | "bedrock_bearer" })}
            className="flex gap-2"
          >
            <RadioGroupItem variant="plain" value="bedrock_sso" asChild>
              <Button type="button" size="sm" variant={sso ? "secondary" : "outline"}>
                {AGENTS.MECHANISM_BEDROCK_SSO}
              </Button>
            </RadioGroupItem>
            <RadioGroupItem variant="plain" value="bedrock_bearer" asChild>
              <Button type="button" size="sm" variant={!sso ? "secondary" : "outline"}>
                {AGENTS.MECHANISM_BEDROCK_BEARER}
              </Button>
            </RadioGroupItem>
          </RadioGroup>
        </Field>
      )}

      {endpoint && !editing && (
        <GatewayPresets
          value={preset}
          onPick={(id) => {
            setPreset(id);
            setDraft((d) => d && applyPreset(d, id));
          }}
        />
      )}

      <Field label={PROVIDER_EDITOR.NAME} htmlFor="mp-name" hint={PROVIDER_EDITOR.NAME_HINT}>
        <Input id="mp-name" value={draft.name} onChange={(e) => set({ name: e.target.value })} />
      </Field>

      {bedrock && (
        <>
          {sso && <p className="text-xs font-medium text-foreground">{PROVIDER_EDITOR.IDC_GROUP}</p>}
          <Field label={sso ? PROVIDER_EDITOR.REGION : PROVIDER_EDITOR.REGION_BEARER} htmlFor="mp-region" required={bedrock}>
            <Input
              id="mp-region"
              required={bedrock}
              className="font-mono"
              placeholder="us-east-1"
              value={draft.region}
              onChange={(e) => set({ region: e.target.value })}
            />
          </Field>
          {sso && (
            <>
              <Field label={AGENTS.FIELD_SSO_START_URL} htmlFor="mp-sso-start-url" required={sso}>
                <Input
                  id="mp-sso-start-url"
                  required={sso}
                  className="font-mono"
                  placeholder="https://"
                  value={draft.ssoStartUrl}
                  onChange={(e) => set({ ssoStartUrl: e.target.value })}
                />
              </Field>
              <Field label={AGENTS_EXTRA.FIELD_SSO_ACCOUNT_ID} htmlFor="mp-sso-account-id">
                <Input
                  id="mp-sso-account-id"
                  className="font-mono"
                  value={draft.ssoAccountId}
                  onChange={(e) => set({ ssoAccountId: e.target.value })}
                />
              </Field>
              <Field label={AGENTS_EXTRA.FIELD_SSO_ROLE_NAME} htmlFor="mp-sso-role-name" hint={PROVIDER_EDITOR.SSO_SETUP_HINT}>
                <Input
                  id="mp-sso-role-name"
                  className="font-mono"
                  value={draft.ssoRoleName}
                  onChange={(e) => set({ ssoRoleName: e.target.value })}
                />
              </Field>
            </>
          )}
        </>
      )}

      {local && (
        <>
          <Field
            label={PROVIDER_EDITOR.BASE_URL}
            htmlFor="mp-base-url"
            hint={
              <>
                {laptopBad && <span className="mb-1 block text-danger">{LOCAL_MODEL_EDITOR.LAPTOP_BASE_URL}</span>}
                {LOCAL_MODEL_EDITOR.BASE_URL_HINT}
              </>
            }
          >
            <Input
              id="mp-base-url"
              className="font-mono"
              aria-invalid={badField === "base_url" || laptopBad || undefined}
              value={draft.baseUrl}
              onChange={(e) => set({ baseUrl: e.target.value })}
            />
          </Field>
          <div className="space-y-2">
            <div className="flex items-center gap-2.5">
              <Switch
                checked={draft.useToken}
                onChange={(useToken) => set({ useToken })}
                label={LOCAL_MODEL_EDITOR.TOKEN_SWITCH}
              />
              <span className="text-body">{LOCAL_MODEL_EDITOR.TOKEN_SWITCH}</span>
            </div>
            {draft.useToken ? (
              <>
                <div className="grid gap-4 sm:grid-cols-2">
                  <Field label={PROVIDER_EDITOR.AUTH_HEADER} htmlFor="mp-auth-header">
                    <Input id="mp-auth-header" className="font-mono" value={draft.authHeader} onChange={(e) => set({ authHeader: e.target.value })} />
                  </Field>
                  <Field label={PROVIDER_EDITOR.VALUE_FORMAT} htmlFor="mp-auth-format">
                    <Input id="mp-auth-format" className="font-mono" value={draft.authFormat} onChange={(e) => set({ authFormat: e.target.value })} />
                  </Field>
                </div>
                <p className="text-xs leading-snug text-muted-foreground">{PROVIDER_EDITOR.PROVIDES_TOKEN}</p>
              </>
            ) : (
              <p className="text-xs leading-snug text-muted-foreground">{LOCAL_MODEL_EDITOR.TOKEN_OFF_HINT}</p>
            )}
          </div>
          <LaptopRunnersSwitch on={draft.laptopRunners} onChange={(laptopRunners) => set({ laptopRunners })} />
          <Field label={LOCAL_MODEL_EDITOR.MODELS} htmlFor="mp-models">
            <ModelChips
              id="mp-models"
              value={draft.models}
              onChange={(models) => set({ models })}
              isBad={(name) => refusedModel(refused, name)}
              invalid={badField === "models"}
            />
          </Field>
          <fieldset className="space-y-2 border-t border-border pt-4">
            <legend className="text-sm font-medium">{LOCAL_MODEL_EDITOR.LIMITS}</legend>
            <div className="grid gap-3 sm:grid-cols-3">
              {(
                [
                  ["maxContext", "mp-max-context", LOCAL_MODEL_EDITOR.CONTEXT, LOCAL_MODEL_DEFAULTS.max_context, "max_context"],
                  ["maxOutput", "mp-max-output", LOCAL_MODEL_EDITOR.REPLY, LOCAL_MODEL_DEFAULTS.max_output, "max_output"],
                  ["keepAlive", "mp-keep-alive", LOCAL_MODEL_EDITOR.KEEP_ALIVE, LOCAL_MODEL_DEFAULTS.keep_alive_seconds, "keep_alive_seconds"],
                ] as const
              ).map(([key, id, label, placeholder, wire]) => (
                <Field key={id} label={label} htmlFor={id} className="space-y-1">
                  <Input
                    id={id}
                    type="number"
                    className="font-mono"
                    placeholder={String(placeholder)}
                    aria-invalid={badField === wire || undefined}
                    value={draft[key]}
                    onChange={(e) => set({ [key]: e.target.value })}
                  />
                </Field>
              ))}
            </div>
            <p className="text-xs leading-snug text-muted-foreground">{LOCAL_MODEL_EDITOR.LIMITS_HINT}</p>
          </fieldset>
        </>
      )}

      {endpoint ? (
        <>
          <Field label={PROVIDER_EDITOR.BASE_URL} htmlFor="mp-base-url" hint={PROVIDER_EDITOR.BASE_URL_HINT} required>
            <Input
              id="mp-base-url"
              required
              className="font-mono"
              placeholder="https://"
              aria-invalid={badField === "base_url" || undefined}
              value={draft.baseUrl}
              onChange={(e) => setBaseUrl(e.target.value)}
            />
          </Field>
          <OidcChoice draft={draft} set={set} operator={operator} note={switchNote} />
          {draft.oidcOn && <OidcFields draft={draft} set={set} refusedAt={refusedAt} />}
          <div className="grid gap-4 sm:grid-cols-2">
            <Field label={PROVIDER_EDITOR.AUTH_HEADER} htmlFor="mp-auth-header">
              <Input id="mp-auth-header" className="font-mono" value={draft.authHeader} onChange={(e) => set({ authHeader: e.target.value })} />
            </Field>
            <Field label={PROVIDER_EDITOR.VALUE_FORMAT} htmlFor="mp-auth-format">
              <Input id="mp-auth-format" className="font-mono" value={draft.authFormat} onChange={(e) => set({ authFormat: e.target.value })} />
            </Field>
          </div>
          <ExtraHeaders
            rows={draft.headers}
            onChange={(headers) => set({ headers })}
            valueHint={draft.headers.some((h) => h.placeholder && !h.value) ? PROVIDER_EDITOR.PORTKEY_SLUG_HINT : undefined}
          />
          <PathPrefixes
            rows={draft.prefixes}
            baseUrl={draft.baseUrl}
            onChange={(prefixes) => set({ prefixes })}
            invalid={refusedAt === "path_prefixes"}
          />
          {draft.baseUrl.trim() !== "" && (
            <AliasHosts
              rows={draft.aliasHosts}
              onChange={(aliasHosts) => set({ aliasHosts })}
              refused={refusedAt === "alias_hosts" ? refused : null}
              saved={editing?.alias_hosts}
              editing={!!editing}
            />
          )}
          {hasInferencePaths(draft) && (
            <InferencePaths rows={draft.inferencePaths} onChange={(inferencePaths) => set({ inferencePaths })} invalid={refusedAt === "inference_paths"} />
          )}
        </>
      ) : (
        routeThrough && (
          <Field
            label={PROVIDER_EDITOR.ROUTE_THROUGH}
            htmlFor="mp-base-url"
            hint={
              <>
                {before}
                <Mono>{host}</Mono>
                {after}
              </>
            }
          >
            <Input
              id="mp-base-url"
              className="font-mono"
              placeholder="https://"
              aria-invalid={badField === "base_url" || addressCleared || undefined}
              value={draftGatewayAddress(draft)}
              onChange={(e) => setBaseUrl(e.target.value)}
            />
          </Field>
        )
      )}
      {!endpoint && hasInferencePaths(draft) && (
        <InferencePaths rows={draft.inferencePaths} onChange={(inferencePaths) => set({ inferencePaths })} invalid={refusedAt === "inference_paths"} />
      )}

      <GatewayIdentity
        draft={draft}
        set={set}
        issuer={gatewayIssuer}
        jwksPath={gatewayJwksPath}
        ssoGateway={ssoGateway}
        addressCleared={addressCleared}
        invalid={badField === "gateway_audience"}
      />

      <ProviderModels draft={draft} harnesses={harnesses} onChange={(modelRows) => set({ modelRows })} />
      <ProviderDeployments draft={draft} onChange={(patch) => set(patch)} refused={refused} refusedAt={refusedAt} />

      <fieldset className="space-y-2">
        <legend className="text-sm font-medium">{PROVIDER_EDITOR.USE_WITH}</legend>
        {rows.map((h) => (
          <HarnessBlock
            key={h.id}
            harness={h}
            draft={draft}
            refused={refused}
            modelPlaceholder={preset === "openrouter" && h.id === "codex-cli" ? PROVIDER_EDITOR.OPENROUTER_MODEL_PLACEHOLDER : undefined}
            modelFieldHint={preset === "openrouter" && h.id === "codex-cli" ? PROVIDER_EDITOR.OPENROUTER_MODEL_HINT : undefined}
            onChange={(patch) =>
              setDraft((d) => d && { ...d, harnesses: { ...d.harnesses, [h.id]: { ...d.harnesses[h.id], ...patch } } })
            }
          />
        ))}
      </fieldset>
    </>
  );
}
