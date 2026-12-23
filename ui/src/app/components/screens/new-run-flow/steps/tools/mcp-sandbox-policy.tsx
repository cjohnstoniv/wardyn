/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The policy of an MCP server's own sandbox: Same as the run, Narrower than the run (pick from the server's
// hosts, open egress off, methods) or Its own policy (hosts, methods and size). One editor for the Add an MCP
// server dialog and the organisation's component editor; the value it builds is the component's
// mcp.sandbox.policy, which the server validates and judges again (a widening is its refusal, not this one).

import type { ComponentMCPSandboxPolicy } from "../../../../../lib/types/components";
import { Input } from "../../../../ui/input";
import { RadioGroup, RadioGroupItem } from "../../../../ui/radio-group";
import { NR_RUN } from "../../../../wardyn/copy/new-run/run";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import { Switch } from "../../../../wardyn/form-primitives";

export type McpPolicyMode = ComponentMCPSandboxPolicy["mode"];

export const METHODS = ["GET", "POST", "PUT", "PATCH", "DELETE"] as const;

/** The default size of an MCP server's sandbox (0.5 CPU, 512 MiB). */
export const DEFAULT_CPU = "0.5";
export const DEFAULT_MEMORY_MIB = 512;

export interface McpPolicyDraft {
  mode: McpPolicyMode;
  /** Narrower: the server's hosts it keeps. */
  picked: string[];
  /** Narrower: open egress; on is an attempt to reach more than the run, which the editor refuses. */
  anyHost: boolean;
  methods: string[];
  cpu: string;
  memoryMiB: string;
}

export const DEFAULT_POLICY: McpPolicyDraft = { mode: "same", picked: [], anyHost: false, methods: [...METHODS], cpu: DEFAULT_CPU, memoryMiB: String(DEFAULT_MEMORY_MIB) };

/** The editor's state for a stored policy; none stored reads Same as the run. */
export function policyDraftOf(stored: ComponentMCPSandboxPolicy | undefined, hosts: readonly string[]): McpPolicyDraft {
  if (!stored || stored.mode === "same") return { ...DEFAULT_POLICY };
  if (stored.mode === "narrower") {
    const o = stored.overlay;
    return { ...DEFAULT_POLICY, mode: "narrower", picked: (o?.allowed_domains ?? hosts).filter((h) => hosts.includes(h)), anyHost: o?.allow_all_egress === true, methods: o?.allowed_methods ? [...o.allowed_methods] : [...METHODS] };
  }
  const spec = stored.spec;
  return {
    ...DEFAULT_POLICY,
    mode: "own",
    // Empty is every method in a spec of its own; an overlay's empty list (above) is refused, so it opens with none ticked.
    methods: spec?.allowed_methods?.length ? [...spec.allowed_methods] : [...METHODS],
    cpu: spec?.resources?.cpu_millis ? cpuWords(spec.resources.cpu_millis) : DEFAULT_CPU,
    memoryMiB: spec?.resources?.memory_mib ? String(spec.resources.memory_mib) : String(DEFAULT_MEMORY_MIB),
  };
}

/** The limits of the person's organisation for one sandbox's size, when the caller knows them. */
export interface McpSizeLimits {
  cpuMillis?: number;
  memoryMiB?: number;
}

const cpuMillisOf = (cpu: string): number => Math.round(Number.parseFloat(cpu) * 1000);
const cpuWords = (millis: number): string => String(millis / 1000);

/** True when the Narrower choice asks for more than the run reaches: nothing can be added to the run's access. */
export const widens = (d: McpPolicyDraft): boolean => d.mode === "narrower" && d.anyHost;

/** True when Narrower or Its own policy has no method ticked: absent would read every method (or the run's), so none saves. */
export const noMethods = (d: McpPolicyDraft): boolean => d.mode !== "same" && d.methods.length === 0;

const VISIBLE: readonly string[] = METHODS;

/**
 * The allowed_methods a choice stands for: the five shown, and nothing else, is the field left out. A stored list can
 * name a method not shown here (HEAD, say), which the person's ticks keep, so the list is sent as it stands.
 */
const methodsOf = (methods: readonly string[]) =>
  methods.length === 0 || (VISIBLE.every((m) => methods.includes(m)) && methods.every((m) => VISIBLE.includes(m))) ? {} : { allowed_methods: [...methods] };

/** The mcp.sandbox.policy the choice stands for; `hosts` are the server's declared hosts. */
export function policyOf(d: McpPolicyDraft, hosts: readonly string[]): ComponentMCPSandboxPolicy {
  const methods = methodsOf(d.methods);
  if (d.mode === "narrower") {
    return { mode: "narrower", overlay: { allowed_domains: d.picked.filter((h) => hosts.includes(h)), allow_all_egress: false, ...methods } };
  }
  if (d.mode === "own") {
    const millis = cpuMillisOf(d.cpu);
    const mib = Number.parseInt(d.memoryMiB, 10);
    return {
      mode: "own",
      spec: {
        allowed_domains: [...hosts],
        first_use_approval: "always_deny",
        // The weakest class: the server raises it to the run's own, never lowers it.
        min_confinement_class: "CC1",
        ...methods,
        resources: { ...(millis > 0 && { cpu_millis: millis }), ...(mib > 0 && { memory_mib: mib }) },
      },
    };
  }
  return { mode: "same" };
}

/** The same members, whatever the order or repeats: a stored list can name a host or method twice. */
const sameSet = (a: readonly string[], b: readonly string[]): boolean => {
  const x = new Set(a);
  const y = new Set(b);
  return x.size === y.size && [...x].every((m) => y.has(m));
};

/**
 * The stored policy with only what the person changed in this editor laid over it, or undefined when nothing
 * changed (the stored policy goes back exactly as it was). The editor shows part of a policy; denied domains,
 * host rules, a class, a narrower host set or anything else the API wrote stays as stored unless its own field
 * here was edited. `opened` is the draft and hosts the editor opened with.
 */
export function policyEdit(stored: ComponentMCPSandboxPolicy | undefined, opened: { draft: McpPolicyDraft; hosts: readonly string[] }, d: McpPolicyDraft, hosts: readonly string[]): ComponentMCPSandboxPolicy | undefined {
  const o = opened.draft;
  const methods = !sameSet(d.methods, o.methods);
  const picked = !sameSet(d.picked, o.picked);
  const anyHost = d.anyHost !== o.anyHost;
  const cpu = d.cpu !== o.cpu;
  const memory = d.memoryMiB !== o.memoryMiB;
  // Its own policy reaches the server's declared hosts, so editing those can edit its reach.
  const reach = d.mode === "own" && !sameSet(hosts, opened.hosts);
  if (d.mode === o.mode && !methods && !picked && !anyHost && !cpu && !memory && !reach) return undefined;
  if (!stored || stored.mode !== d.mode || d.mode === "same") return policyOf(d, hosts);
  if (d.mode === "narrower") {
    const overlay = { ...stored.overlay };
    if (picked) overlay.allowed_domains = d.picked.filter((h) => hosts.includes(h));
    if (anyHost) overlay.allow_all_egress = false; // on is a widening, which keeps Save off
    if (methods) {
      delete overlay.allowed_methods;
      Object.assign(overlay, methodsOf(d.methods));
    }
    return { ...stored, overlay };
  }
  if (!stored.spec) return policyOf(d, hosts);
  const spec = { ...stored.spec };
  if (reach) {
    // A reach that followed the declared hosts follows them still; one set apart from them only loses the hosts the
    // person removed, so a removal never grants a declared host it left out.
    const was = stored.spec.allowed_domains;
    if (sameSet(was ?? [], opened.hosts)) spec.allowed_domains = [...hosts];
    else if (was) spec.allowed_domains = was.filter((h) => hosts.includes(h) || !opened.hosts.includes(h));
  }
  if (methods) {
    delete spec.allowed_methods;
    Object.assign(spec, methodsOf(d.methods));
  }
  if (cpu || memory) {
    const resources = { ...spec.resources };
    const millis = cpuMillisOf(d.cpu);
    const mib = Number.parseInt(d.memoryMiB, 10);
    if (cpu) {
      delete resources.cpu_millis;
      if (millis > 0) resources.cpu_millis = millis;
    }
    if (memory) {
      delete resources.memory_mib;
      if (mib > 0) resources.memory_mib = mib;
    }
    spec.resources = resources;
  }
  return { ...stored, spec };
}

/** The warnings under Its own policy: a host outside the organisation's limits, and a size above them. */
export function clampWarnings(d: McpPolicyDraft, outsideHosts: readonly string[] = [], limits: McpSizeLimits = {}): string[] {
  if (d.mode !== "own") return [];
  const out = outsideHosts.map((h) => NR_TOOLS.MCP_CLAMP_HOST(h));
  const millis = cpuMillisOf(d.cpu);
  if (limits.cpuMillis && millis > limits.cpuMillis) out.push(NR_TOOLS.MCP_CLAMP_CPU(cpuWords(limits.cpuMillis)));
  const mib = Number.parseInt(d.memoryMiB, 10);
  if (limits.memoryMiB && mib > limits.memoryMiB) out.push(NR_TOOLS.MCP_CLAMP_MEMORY(limits.memoryMiB));
  return out;
}

const CHOICES: { value: McpPolicyMode; label: string; hint: string }[] = [
  { value: "same", label: NR_TOOLS.MCP_POLICY_SAME, hint: NR_TOOLS.MCP_POLICY_SAME_HINT },
  { value: "narrower", label: NR_TOOLS.MCP_POLICY_NARROWER, hint: NR_TOOLS.MCP_POLICY_NARROWER_HINT },
  { value: "own", label: NR_TOOLS.MCP_POLICY_OWN, hint: NR_TOOLS.MCP_POLICY_OWN_HINT },
];

const toggle = (list: readonly string[], item: string): string[] => (list.includes(item) ? list.filter((x) => x !== item) : [...list, item]);

export interface McpSandboxPolicyProps {
  idPrefix: string;
  value: McpPolicyDraft;
  onChange: (next: McpPolicyDraft) => void;
  /** The server's declared hosts: what Narrower picks from and Its own policy reaches. */
  hosts: readonly string[];
  /** Declared hosts the organisation's limits would remove (Its own policy). */
  outsideHosts?: readonly string[];
  limits?: McpSizeLimits;
}

export function McpSandboxPolicy({ idPrefix, value, onChange, hosts, outsideHosts, limits }: McpSandboxPolicyProps) {
  const set = (patch: Partial<McpPolicyDraft>) => onChange({ ...value, ...patch });
  const warnings = clampWarnings(value, outsideHosts, limits);
  const widening = widens(value);
  const errorId = `${idPrefix}-widens`;
  const methodsErrorId = `${idPrefix}-methods-err`;
  const methodsMissing = noMethods(value);
  const methodBoxes = (
    <fieldset className="flex flex-col gap-2" aria-describedby={methodsMissing ? methodsErrorId : undefined}>
      <legend className="mb-1 text-sm font-medium">{NR_TOOLS.MCP_METHODS}</legend>
      <div className="flex flex-wrap gap-x-4 gap-y-1">
        {METHODS.map((m) => (
          <label key={m} className="flex items-center gap-2 font-mono text-sm">
            <input type="checkbox" checked={value.methods.includes(m)} aria-invalid={methodsMissing || undefined} onChange={() => set({ methods: toggle(value.methods, m) })} />
            {m}
          </label>
        ))}
      </div>
      {methodsMissing && <p id={methodsErrorId} role="alert" className="text-sm text-danger">{NR_TOOLS.MCP_METHODS_NONE}</p>}
    </fieldset>
  );
  return (
    <div className="flex flex-col gap-3">
      <fieldset className="flex flex-col gap-2">
        <legend id={`${idPrefix}-mode-legend`} className="mb-2 text-sm font-medium">{NR_TOOLS.MCP_POLICY_LEGEND}</legend>
        <RadioGroup
          name={`${idPrefix}-mode`}
          aria-labelledby={`${idPrefix}-mode-legend`}
          value={value.mode}
          onValueChange={(v) => set({ mode: v as McpPolicyMode })}
          className="gap-2"
        >
        {CHOICES.map((c) => {
          const checked = value.mode === c.value;
          return (
            <div key={c.value} className={checked ? "flex flex-col gap-1.5 rounded-lg border border-primary bg-primary/10 px-3 py-2.5" : "flex flex-col gap-1.5 rounded-lg border border-border px-3 py-2.5"}>
              <label className="flex items-center gap-2 text-sm font-medium">
                <RadioGroupItem id={`${idPrefix}-mode-${c.value}`} value={c.value} aria-describedby={`${idPrefix}-mode-${c.value}-hint`} />
                {c.label}
              </label>
              <p id={`${idPrefix}-mode-${c.value}-hint`} className="pl-6 text-sm text-muted-foreground">{c.hint}</p>
            </div>
          );
        })}
        </RadioGroup>
      </fieldset>

      {value.mode === "narrower" && (
        <>
          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1 text-sm font-medium">{NR_TOOLS.MCP_NARROW_HOSTS}</legend>
            {hosts.map((h) => (
              <label key={h} className="flex items-center gap-2 font-mono text-sm">
                <input type="checkbox" checked={value.picked.includes(h)} onChange={() => set({ picked: toggle(value.picked, h) })} />
                {h}
              </label>
            ))}
          </fieldset>
          <div className="flex items-start justify-between gap-4">
            <div>
              <p className="text-sm font-medium">{NR_TOOLS.MCP_NARROW_ANY}</p>
              <p className="text-xs text-muted-foreground">{NR_TOOLS.MCP_NARROW_ANY_HINT}</p>
            </div>
            <Switch checked={value.anyHost} onChange={(v) => set({ anyHost: v })} label={NR_TOOLS.MCP_NARROW_ANY} describedBy={widening ? errorId : undefined} />
          </div>
          {widening && <p id={errorId} role="alert" className="text-sm text-danger">{NR_TOOLS.MCP_NARROW_WIDENS}</p>}
          {methodBoxes}
        </>
      )}

      {value.mode === "own" && (
        <>
          {methodBoxes}
          <fieldset className="flex flex-col gap-2">
            <legend className="mb-1 text-sm font-medium">{NR_TOOLS.MCP_SIZE}</legend>
            <div className="flex flex-wrap gap-4">
              <label className="flex flex-col gap-1 text-sm" htmlFor={`${idPrefix}-cpu`}>
                {NR_RUN.LIMIT_CPU}
                <Input id={`${idPrefix}-cpu`} inputMode="decimal" value={value.cpu} autoComplete="off" onChange={(e) => set({ cpu: e.target.value })} />
              </label>
              <label className="flex flex-col gap-1 text-sm" htmlFor={`${idPrefix}-memory`}>
                {NR_RUN.LIMIT_MEMORY}
                <Input id={`${idPrefix}-memory`} inputMode="numeric" value={value.memoryMiB} autoComplete="off" onChange={(e) => set({ memoryMiB: e.target.value })} />
              </label>
            </div>
          </fieldset>
          {warnings.map((w) => (
            <p key={w} role="status" className="text-sm text-warning">{w}</p>
          ))}
        </>
      )}
    </div>
  );
}
