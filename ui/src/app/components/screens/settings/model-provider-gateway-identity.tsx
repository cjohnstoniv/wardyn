/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { Input } from "../../ui/input";
import { CopyButton } from "../../wardyn/copy-button";
import { OPERATOR_ONLY_REASON } from "../../wardyn/copy";
import { Field, Switch } from "../../wardyn/form-primitives";
import { useOperator } from "../../wardyn/operator-context";
import { Chip } from "../../wardyn/primitives";
import { GatewayInspection } from "./model-provider-gateway-inspection";
import {
  directHost,
  draftGatewayAddress,
  gatewayKind,
  type ProviderDraft,
} from "./model-provider-draft";
import { withSignerVar } from "./model-provider-signer-var";

// The kinds that may send run identity to a gateway (gatewayKind) each need an address, or the token would go to the vendor.
export const sameAddress = (a: string, b: string) => a.trim().replace(/\/$/, "") === b.trim().replace(/\/$/, "");
// The issuer an install gets when it never names its own trust domain.
export const DEFAULT_ISSUER = "spiffe://wardyn.local";

// "Send the person and run to this gateway" (gateway_identity), drawn by the gateway-identity boards M1 and M2.
// Kinds that can't use it show the switch off with the reason, as Use with does for an agent.
export function GatewayIdentity({
  draft,
  set,
  issuer,
  jwksPath,
  ssoGateway,
  addressCleared,
  invalid,
}: {
  draft: ProviderDraft;
  set: (patch: Partial<ProviderDraft>) => void;
  issuer?: string;
  jwksPath?: string;
  ssoGateway: boolean;
  addressCleared: boolean;
  invalid: boolean;
}) {
  const g = PROVIDER_EDITOR.GATEWAY;
  const operator = useOperator();
  const root = React.useRef<HTMLDivElement>(null);
  const noteId = React.useId();
  const reasonId = React.useId();
  const sso = draft.kind === "bedrock_sso";
  // A sign-in row is refused only where the install cannot sign AWS requests at its proxy.
  const refusedKind = !gatewayKind(draft.kind) || (sso && !ssoGateway);
  const needsAddress = !refusedKind && !draft.gatewayOn && !draftGatewayAddress(draft).trim() && draft.kind !== "custom_endpoint";
  const reason = refusedKind
    ? g.NOT_AVAILABLE[draft.kind as keyof typeof g.NOT_AVAILABLE]
    : needsAddress
      ? g.NEEDS_ADDRESS(directHost(draft))
      : undefined;
  // Turning identity off is always safe: a sign-in row already on where the install cannot sign can be switched off.
  const offOnly = sso && refusedKind && draft.gatewayOn;
  const disabled = !operator || (!!reason && !offOnly);
  // Switch takes no aria-describedby, so the sentence is attached to the control here, to be read with it.
  const describedBy = reason ? reasonId : [noteId, !operator && reasonId].filter(Boolean).join(" ");
  React.useEffect(() => {
    root.current?.querySelector('[role="switch"]')?.setAttribute("aria-describedby", describedBy);
  }, [describedBy]);
  const saved = draft.gatewaySaved;
  const moved = !!saved && !sameAddress(draftGatewayAddress(draft), saved.baseUrl);
  const keyAddress = jwksPath ? `${window.location.origin}${jwksPath}` : "";

  return (
    <div ref={root} className="space-y-2">
      <div className="flex items-center gap-2.5">
        <Switch checked={draft.gatewayOn && gatewayKind(draft.kind)} onChange={(gatewayOn) => set({ gatewayOn })} disabled={disabled} label={g.SWITCH} />
        <span className="text-body">{g.SWITCH}</span>
      </div>
      {reason ? (
        <p id={reasonId} className="text-xs leading-snug text-muted-foreground">
          {sso && refusedKind ? withSignerVar(reason ?? "", g.SIGNER_VAR) : reason}
        </p>
      ) : (
        <>
          {draft.gatewayOn && <Chip tone="warning">{g.CHIP}</Chip>}
          {addressCleared && (
            <p role="alert" className="text-xs leading-snug text-danger">
              {g.ADDRESS_CLEARED}
            </p>
          )}
          <p id={noteId} className="text-body">
            {sso ? g.DISCLOSURE_BEDROCK_SSO : g.DISCLOSURE}
          </p>
          <a href={g.CLAIMS_URL} target="_blank" rel="noreferrer" className="block text-xs text-info underline-offset-2 hover:underline">
            {g.CLAIMS_LINK}
          </a>
          {!operator && (
            <p id={reasonId} className="text-xs leading-snug text-muted-foreground">
              {OPERATOR_ONLY_REASON}
            </p>
          )}
          {!draft.gatewayOn && saved && <p className="text-xs leading-snug text-muted-foreground">{g.OFF_NOTE}</p>}
          {draft.gatewayOn && (
            <div className="space-y-4 rounded-lg border border-border p-3">
              <Field
                label={g.AUDIENCE}
                htmlFor="mp-gateway-audience"
                required
                hint={moved ? <span className="text-danger">{g.ADDRESS_CHANGED}</span> : g.AUDIENCE_HINT}
              >
                <Input
                  id="mp-gateway-audience"
                  required
                  className="font-mono"
                  aria-invalid={invalid || (moved && !draft.gatewayAudience.trim()) || undefined}
                  value={draft.gatewayAudience}
                  onChange={(e) => set({ gatewayAudience: e.target.value })}
                />
              </Field>
              {issuer && (
                <Field
                  label={g.ISSUER}
                  hint={
                    <>
                      {g.ISSUER_HINT}
                      {issuer === DEFAULT_ISSUER && <span className="mt-1 block text-warning">{g.ISSUER_DEFAULT}</span>}
                    </>
                  }
                >
                  <CopyValue text={issuer} label={g.COPY_ISSUER} />
                </Field>
              )}
              {keyAddress && (
                <Field label={g.KEY_ADDRESS} hint={`${g.KEY_ADDRESS_HINT} ${g.KEY_ADDRESS_OTHER}${saved ? "" : ` ${g.KEY_ADDRESS_UNSAVED}`}`}>
                  <CopyValue text={keyAddress} label={g.COPY_KEY_ADDRESS} />
                </Field>
              )}
              <GatewayInspection draft={draft} set={set} disabled={!operator} />
              <p className="text-xs leading-snug text-muted-foreground">{g.MAY_CHANGE}</p>
            </div>
          )}
        </>
      )}
    </div>
  );
}

// A value the admin copies into their gateway: shown whole, with a Copy control beside it.
function CopyValue({ text, label }: { text: string; label: string }) {
  return (
    <div className="flex items-center justify-between gap-2 rounded-md border border-border bg-input-background px-3 py-2">
      <code className="min-w-0 break-all font-mono text-xs">{text}</code>
      <CopyButton
        text={text}
        label={label}
        className="shrink-0 gap-1.5 rounded-md border border-border px-2.5 py-1 text-xs outline-none focus-visible:ring-[3px] focus-visible:ring-ring"
      >
        {PROVIDER_EDITOR.GATEWAY.COPY}
      </CopyButton>
    </div>
  );
}
