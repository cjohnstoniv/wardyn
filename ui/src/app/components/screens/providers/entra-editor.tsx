/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Azure DevOps row's Entra section: tenant and client, the REST toggle,
// the capability ceiling and the default profile. It edits only the row's
// `entra` block and hands the next row to git-tab.tsx's onUpdate, so the
// screen's one whole-document Save is still the only write.
//
// Grouping and the High-risk flag come from lib/ado-capabilities.ts; every
// string from workspace-providers-copy.ts. One group per Azure DevOps area; a
// High-risk row sits inside its area with the badge and a red left edge (the
// approved per-area mock).
import { useId, type ReactNode } from "react";
import type { ADOEntraConfig, GitProvider } from "../../../lib/api/providers";
import { ADO_CAPABILITIES, ADO_CAPABILITY_GROUPS, ADO_DEFAULT_PROFILE } from "../../../lib/ado-capabilities";
import { adoAllows } from "../../../lib/ado-ceilings";
import { ADO_CAP_COPY, ADO_ENTRA_EDITOR as E, ADO_GROUP_COPY } from "../../../lib/workspace-providers-copy";
import { Checkbox } from "../../ui/checkbox";
import { Input } from "../../ui/input";
import { Field, Switch } from "../../wardyn/form-primitives";
import { adoTokenMode } from "../../../lib/ado-pat-display";
import { useAdoOrgCheck } from "../../../lib/hooks/use-ado-org-check";
import { AdoTokenMode } from "./ado-token-mode";
// clsx, not cn: tailwind-merge doesn't know the text-meta/text-body size
// tokens, so cn() drops them whenever a text colour class is merged in.
import { clsx } from "clsx";
import { Notice } from "../../wardyn/notice";

// An empty default_profile reads as ADO_DEFAULT_PROFILE on the server
// (ADOEntraConfig.Profile), so the checklist shows that.
function effectiveDefault(cfg: ADOEntraConfig): string[] {
  return cfg.default_profile && cfg.default_profile.length > 0 ? cfg.default_profile : [...ADO_DEFAULT_PROFILE];
}

// The defaults that sit outside the ceiling — the one thing the server refuses
// this section for that the section itself can create. gitRowInvalid withholds
// Save on any.
export function entraDefaultsOffCeiling(cfg: ADOEntraConfig | undefined): string[] {
  if (!cfg) return [];
  const ceiling = cfg.capability_ceiling ?? [];
  return effectiveDefault(cfg).filter((c) => !adoAllows(ceiling, c));
}

// The list with `cap` toggled, in catalogue order.
function toggled(list: string[], cap: string, on: boolean): string[] {
  const next = new Set(list);
  if (on) next.add(cap);
  else next.delete(cap);
  return ADO_CAPABILITIES.map((c) => c.cap).filter((c) => next.has(c));
}

export const nameOf = (cap: string) => ADO_CAP_COPY[cap]?.name ?? cap;

function RiskBadge({ className = "ml-1.5" }: { className?: string }) {
  return (
    <span
      className={clsx(
        "inline-flex items-center rounded-full bg-danger-subtle px-1.5 py-px text-[10px] font-bold uppercase tracking-wide text-danger",
        className,
      )}
    >
      {E.HIGH_RISK_BADGE}
    </span>
  );
}

// One capability row. `locked` is the off-ceiling default: a red crossed box
// and a struck-through name, the reason in the hover tooltip, and a disabled
// checkbox kept for assistive tech.
function CapRow({
  id,
  cap,
  checked,
  disabled,
  locked,
  bad,
  tip,
  consequence,
  adoLine,
  onChange,
}: {
  id: string;
  cap: string;
  checked: boolean;
  disabled: boolean;
  locked?: boolean;
  bad?: boolean;
  tip?: string;
  consequence?: boolean;
  adoLine?: boolean;
  onChange: (on: boolean) => void;
}) {
  const info = ADO_CAPABILITIES.find((c) => c.cap === cap);
  // The testid stays the bare `id`; the DOM id also carries this editor's own
  // prefix, so two Azure DevOps rows on one screen never share a label target.
  const domId = `${useId()}${id}`;
  return (
    <div
      className={clsx(
        "grid grid-cols-[20px_1fr] gap-2 py-1.5",
        info?.highRisk && "-ml-3 border-l-[3px] border-l-danger pl-[9px]",
        locked && "cursor-not-allowed",
        bad && "rounded-md bg-danger-subtle",
      )}
      title={tip}
      data-testid={id}
    >
      {locked ? (
        <span className="relative mt-0.5 inline-flex size-4 items-center justify-center rounded border-[1.5px] border-danger bg-danger-subtle text-meta font-bold leading-none text-danger">
          <span aria-hidden="true">✕</span>
          <input type="checkbox" id={domId} className="sr-only" aria-label={nameOf(cap)} checked={false} disabled readOnly />
        </span>
      ) : (
        <Checkbox
          id={domId}
          className="mt-0.5"
          aria-label={nameOf(cap)}
          checked={checked}
          disabled={disabled}
          onCheckedChange={(v) => onChange(v === true)}
        />
      )}
      <label htmlFor={domId} className="min-w-0 leading-snug">
        <span
          className={clsx(
            "text-body font-medium",
            bad ? "text-danger" : checked ? "text-foreground" : "text-muted-foreground",
            locked && "line-through decoration-danger/70",
          )}
        >
          {nameOf(cap)}
          {info?.highRisk && <RiskBadge />}
        </span>
        {consequence && ADO_CAP_COPY[cap] && (
          <span className="block text-meta text-muted-foreground">{ADO_CAP_COPY[cap].consequence}</span>
        )}
        {adoLine && ADO_CAP_COPY[cap] && (
          <span className="mt-0.5 block font-mono text-[10.5px] text-muted-foreground" data-testid={`${id}-ado`}>
            {ADO_CAP_COPY[cap].ado}
          </span>
        )}
      </label>
    </div>
  );
}

function Groups({
  label,
  withLead,
  children,
}: {
  label: string;
  withLead: boolean;
  children: (groupId: string) => ReactNode;
}) {
  return (
    <div role="group" aria-label={label} className="mt-2 space-y-2.5">
      {ADO_CAPABILITY_GROUPS.map((g) => {
        const copy = ADO_GROUP_COPY[g.id];
        return (
          <div key={g.id} className="overflow-hidden rounded-lg border border-border">
            <div className="flex flex-wrap items-baseline gap-2 bg-muted/40 px-3 py-2">
              <span className="text-body font-semibold">{copy.name}</span>
              {withLead && <span className="text-meta text-muted-foreground">{copy.lead}</span>}
            </div>
            <div className="divide-y divide-border px-3">{children(g.id)}</div>
          </div>
        );
      })}
    </div>
  );
}

// The High-risk legend: the badge, then what it means.
function RiskLegend() {
  return (
    <Notice tone="danger" compact className="mt-2.5">
      <p className="flex flex-wrap items-baseline gap-2">
        <RiskBadge className="" />
        <span>{E.HIGH_RISK_WARN}</span>
      </p>
    </Notice>
  );
}

export function EntraEditor({
  row,
  operator,
  onUpdate,
}: {
  row: GitProvider;
  operator: boolean;
  onUpdate: (next: GitProvider) => void;
}) {
  const uid = useId();
  const cfg: ADOEntraConfig = row.entra ?? { tenant_id: "", client_id: "" };
  const tokenMode = adoTokenMode(row);
  const { result: orgCheck, checking, check } = useAdoOrgCheck(row.id);
  const set = (patch: Partial<ADOEntraConfig>) => onUpdate({ ...row, entra: { ...cfg, ...patch } });
  const ceiling = cfg.capability_ceiling ?? [];
  const defaults = effectiveDefault(cfg);
  const offCeiling = entraDefaultsOffCeiling(cfg);
  const inGroup = (groupId: string) => ADO_CAPABILITIES.filter((c) => c.group === groupId);

  return (
    <div className="space-y-5 border-t border-border pt-4" data-testid="entra-editor">
      <AdoTokenMode row={row} operator={operator} onUpdate={onUpdate} check={orgCheck} checking={checking} onCheck={check} />

      <div>
        {/* A token the person pastes in involves no sign-in: no tenant, no client. */}
        {tokenMode !== "own_pat" && (
          <>
            <h4 className="text-sm font-medium text-foreground">{E.SECTION_TITLE}</h4>
            <p className="mt-0.5 text-body text-muted-foreground">{E.SECTION_LEAD}</p>
          </>
        )}
        {tokenMode !== "own_pat" && (
          <div className="mt-3 grid gap-4 sm:grid-cols-2">
            <Field label={E.FIELD_TENANT} hint={operator ? E.FIELD_TENANT_HINT : undefined} htmlFor={`${uid}entra-tenant`}>
              <Input
                id={`${uid}entra-tenant`}
                className="font-mono"
                disabled={!operator}
                value={cfg.tenant_id}
                onChange={(e) => set({ tenant_id: e.target.value.trim() })}
              />
            </Field>
            <Field label={E.FIELD_CLIENT} hint={operator ? E.FIELD_CLIENT_HINT : undefined} htmlFor={`${uid}entra-client`}>
              <Input
                id={`${uid}entra-client`}
                className="font-mono"
                disabled={!operator}
                value={cfg.client_id}
                onChange={(e) => set({ client_id: e.target.value.trim() })}
              />
            </Field>
          </div>
        )}
        <div className="mt-4 flex items-start gap-2.5">
          {/* Absent means on (ADOEntraConfig.rest_api). */}
          <Switch checked={cfg.rest_api !== false} disabled={!operator} label={E.REST_TOGGLE} onChange={(on) => set({ rest_api: on })} />
          <span>
            <span className="block text-body font-medium text-foreground">{E.REST_TOGGLE}</span>
            {operator && <span className="block text-meta text-muted-foreground">{E.REST_TOGGLE_HINT}</span>}
          </span>
        </div>
        {/* Only a minted token can be held on a runner or sent through the server; the server ignores both on the other modes. */}
        {tokenMode === "minted_pat" && (
          <>
            <div className="mt-4 flex items-start gap-2.5">
              <Switch
                checked={cfg.runner_resident === true}
                disabled={!operator}
                label={E.RUNNER_TOGGLE}
                // Off takes the sandbox switch with it (the server refuses the sandbox without the runner), and writes
                // nothing rather than false: the stored document leaves both out, so an on-then-off stays clean.
                onChange={(on) => set(on ? { runner_resident: true } : { runner_resident: undefined, runner_resident_sandbox: undefined })}
              />
              <span>
                <span className="block text-body font-medium text-foreground">{E.RUNNER_TOGGLE}</span>
                {operator && <span className="block text-meta text-muted-foreground">{E.RUNNER_TOGGLE_HINT}</span>}
              </span>
            </div>
            {/* It has no effect, and the server refuses to turn it on: shown only where it was stored on, to turn it off. */}
            {cfg.runner_resident_sandbox === true && (
              <div className="mt-4 flex items-start gap-2.5">
                <Switch
                  checked
                  disabled={!operator}
                  label={E.SANDBOX_TOGGLE}
                  onChange={() => set({ runner_resident_sandbox: undefined })}
                />
                <span>
                  <span className="block text-body font-medium text-foreground">{E.SANDBOX_TOGGLE}</span>
                  {operator && <span className="block text-meta text-muted-foreground">{E.SANDBOX_TOGGLE_HINT}</span>}
                </span>
              </div>
            )}
            {/* The server honours it only on a minted row (localADOGrantOrigin); a bearer row would save it and ignore it. */}
            {tokenMode === "minted_pat" && (
              <div className="mt-4 flex items-start gap-2.5">
                <Switch
                  checked={cfg.runner_via_org === true}
                  disabled={!operator}
                  label={E.VIA_ORG_TOGGLE}
                  // Writes nothing rather than false, like the switches above, so an on-then-off stays clean.
                  onChange={(on) => set({ runner_via_org: on ? true : undefined })}
                />
                <span>
                  <span className="block text-body font-medium text-foreground">{E.VIA_ORG_TOGGLE}</span>
                  {operator && <span className="block text-meta text-muted-foreground">{E.VIA_ORG_TOGGLE_HINT}</span>}
                </span>
              </div>
            )}
          </>
        )}
      </div>

      <div>
        <h4 className="text-sm font-medium text-foreground">{E.CEILING_TITLE}</h4>
        {operator && (
          <>
            <p className="mt-0.5 text-body text-muted-foreground">{E.CEILING_LEAD}</p>
            <p className="mt-1 text-body text-muted-foreground">{E.CEILING_LEAD_ADO}</p>
            <RiskLegend />
          </>
        )}
        <Groups label={E.CEILING_TITLE} withLead={operator}>
          {(groupId) =>
            inGroup(groupId).map(({ cap }) => (
              <CapRow
                key={cap}
                id={`entra-ceiling-${cap}`}
                cap={cap}
                checked={ceiling.includes(cap)}
                disabled={!operator}
                consequence={operator}
                adoLine
                onChange={(on) => set({ capability_ceiling: toggled(ceiling, cap, on) })}
              />
            ))
          }
        </Groups>
      </div>

      <div>
        <h4 className="text-sm font-medium text-foreground">{E.DEFAULT_TITLE}</h4>
        {operator && (
          <>
            <p className="mt-0.5 text-body text-muted-foreground">{E.DEFAULT_LEAD}</p>
            <p className="mt-1.5 text-meta text-muted-foreground">{E.DEFAULT_EMPTY_HINT}</p>
          </>
        )}
        <Groups label={E.DEFAULT_TITLE} withLead={false}>
          {(groupId) =>
            inGroup(groupId).map(({ cap, highRisk }) => {
              const onCeiling = adoAllows(ceiling, cap);
              const isDefault = defaults.includes(cap);
              // Off the ceiling and not a default: locked. Off the ceiling but
              // still a default (the ceiling was just narrowed): left
              // uncheckable and flagged, so the admin can clear it.
              const locked = !onCeiling && !isDefault;
              const bad = !onCeiling && isDefault;
              return (
                <CapRow
                  key={cap}
                  id={`entra-default-${cap}`}
                  cap={cap}
                  checked={isDefault}
                  disabled={!operator || locked}
                  locked={locked}
                  bad={bad}
                  tip={locked ? E.DEFAULT_OFF_CEILING_TIP : highRisk && !isDefault ? E.DEFAULT_HIGH_RISK_TIP : undefined}
                  onChange={(on) => set({ default_profile: toggled(defaults, cap, on) })}
                />
              );
            })
          }
        </Groups>
        {offCeiling.length > 0 && (
          <Notice tone="danger" role="alert" title={E.ERROR_TITLE} className="mt-2.5">
            {offCeiling.map((cap) => (
              <p key={cap}>{E.ERROR_DEFAULT_OFF_CEILING(nameOf(cap))}</p>
            ))}
          </Notice>
        )}
        {operator && (
          <p className="mt-2.5 rounded-lg bg-muted/40 px-3 py-2 text-body text-muted-foreground">
            <b className="font-semibold">{E.PER_RUN_POINTER_LEAD}</b> {E.PER_RUN_POINTER}
          </p>
        )}
      </div>

      {!operator && <p className="rounded-lg bg-muted/40 px-3 py-2 text-body text-muted-foreground">{E.READ_ONLY_NOTE}</p>}
    </div>
  );
}
