/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useInRouterContext } from "react-router-dom";
import {
  UserCog,
  Plus,
  MoreHorizontal,
  Eye,
  Pencil,
  Trash2,
  RotateCw,
  Loader2,
  ShieldCheck,
  Globe,
  Timer,
  TriangleAlert,
  ChevronRight,
} from "lucide-react";
import type { RunPolicy, RunPolicySpec, SetupModelProvider } from "../../lib/types";
import { policies as api } from "../../lib/api/policies";
import { getExpectedPrincipal, HttpError, LIST_LIMIT } from "../../lib/api/core";
import { absoluteTime, getErrorMessage, relativeTime } from "../../lib/format";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "../ui/table";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "../ui/dropdown-menu";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import {
  Sheet,
  SheetContent,
  SheetHeader,
  SheetTitle,
} from "../ui/sheet";
import { ConfinementChip, Chip, OperatorOnlyHint } from "../wardyn/primitives";
import { AgentRulesSection } from "./policies/agent-rules-section";
import { Field } from "../wardyn/form-primitives";
import { PolicyPanel, egressSummary, lifecycleSummary, minimalSpec, parseSpec } from "../wardyn/policy-panel";
import { PolicyDocumentView } from "../wardyn/policy-document/policy-document";
import { specToSource, type PolicySourceFormat } from "../wardyn/policy-document/policy-source";
import { Mono } from "../wardyn/code-block";
import { EmptyState, ErrorState, failureSentence, TableSkeleton, TruncatedNote } from "../wardyn/states";
import { useSearchDraft, useUrlFilters } from "../../lib/use-url-filters";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { CC_META } from "../wardyn/cc-meta";
import { OPERATOR_ONLY_REASON, POLICY_UI_APPS, RESIDUAL_PREFIX } from "../wardyn/copy";
import { POLICIES_PAGE, POLICY_DIALOG } from "../wardyn/copy/policy-dialog";
import { useOperator, useSecurityOperator } from "../wardyn/operator-context";
import { BOUNDARY } from "../../lib/boundary-copy";
import {
  AvailabilityControl,
  AvailabilityDraft,
  AvailabilityHeldError,
  writeAvailability,
  type AvailabilityDraftValue,
} from "../wardyn/availability-control";
import { AVAILABILITY } from "../../lib/availability-copy";
import { DeleteConfirmDialog } from "../wardyn/delete-confirm-dialog";
import { SavedElsewhereBanner } from "../wardyn/saved-elsewhere-banner";
import { ADOAccessSummary } from "../wardyn/ado-access-summary";
import { setup as setupApi } from "../../lib/api/setup";
import { queryClient } from "../../lib/query-client";
import { scmAccess as scmAccessApi } from "../../lib/api/scm-access";
import { orgCeilings, unionCeiling, type OrgCeiling } from "../../lib/ado-ceilings";

// The starter spec that prefills the "create" editor IS the panel's Minimal
// template — one const, no hand-maintained twin to drift.
const STARTER_SPEC: RunPolicySpec = minimalSpec();

// egressSummary/lifecycleSummary (used by the table rows below) now live in
// policy-panel.tsx — one copy, shared with the panel's own derivations.

export function PoliciesScreen() {
  const operator = useOperator();
  const securityOperator = useSecurityOperator();
  const routed = useInRouterContext();
  const [policies, setPolicies] = React.useState<RunPolicy[]>([]);
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();
  const [filters, setFilters] = useUrlFilters();
  const query = filters.get("q") ?? "";
  const [draft, setQuery] = useSearchDraft(query, (q) => setFilters({ q }));
  const [selected, setSelected] = React.useState<string | null>(null);
  const [editor, setEditor] = React.useState<{ mode: "create" | "edit"; policy?: RunPolicy } | null>(null);
  const [toDelete, setToDelete] = React.useState<RunPolicy | null>(null);
  // The default (ceiling) policy — best-effort, never blocks the
  // main list on failure (an old daemon without the route, a transient
  // error). undefined = not loaded yet / unavailable, distinct from an
  // empty-but-loaded RunPolicySpec.
  const [defaultPolicy, setDefaultPolicy] = React.useState<RunPolicySpec | undefined>(undefined);
  React.useEffect(() => {
    api.getDefaultPolicy().then(setDefaultPolicy).catch(() => setDefaultPolicy(undefined));
  }, []);

  const load = React.useCallback(() => {
    setStatus("loading");
    api
      .listPolicies()
      .then((p) => {
        setPolicies(p);
        setStatus("ready");
      })
      .catch((e) => {
        setLoadMessage(failureSentence(e));
        setStatus("error");
      });
  }, []);
  React.useEffect(load, [load]);

  const filtered = policies.filter((p) => {
    const q = query.toLowerCase();
    return !q || p.name.toLowerCase().includes(q) || p.id.toLowerCase().includes(q);
  });


  return (
    <PageContainer width="list">
      <PageHeader
        title="Policies"
        description="Policies set a run's barrier, egress allowlist, credential grants, and lifecycle. A run names a stored policy or carries its own."
        actions={
          <>
            {!operator && <Chip tone="neutral">{OPERATOR_ONLY_REASON}</Chip>}
            <Button onClick={() => setEditor({ mode: "create" })} disabled={!operator}>
              <Plus className="size-4" /> New policy
            </Button>
          </>
        }
      />

      {/* In the body, not the header: the header keeps one action, so at 390 it stays on the title's row (#2831). */}
      {securityOperator && routed && (
        <p className="mb-4 text-sm">
          <Link
            to="/admin/policies/boundary"
            className="inline-flex items-center gap-1 font-medium text-primary hover:underline"
          >
            {BOUNDARY.TITLE}
            <ChevronRight className="size-3.5" aria-hidden />
          </Link>
        </p>
      )}

      {/* GET /api/v1/policies/default now exposes the ceiling — a
          run created without a policy_id falls back to it, and it's the same
          ceiling composer.Clamp bounds a member's inline policy against.
          Best-effort: an old daemon or a transient fetch failure just falls
          back to the honest "not shown" line rather than blocking the page. */}
      {defaultPolicy ? (
        <details className="group mb-4 rounded-lg border border-border">
          <summary className="flex cursor-pointer select-none items-center gap-1.5 px-3 py-2 text-xs font-medium text-muted-foreground hover:text-foreground">
            <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" />
            {POLICIES_PAGE.CEILING_CAPTION}
          </summary>
          <PolicyDocumentView className="m-3 mt-1" spec={defaultPolicy} />
        </details>
      ) : (
        <p className="mb-4 text-xs text-muted-foreground">
          A run that names no policy falls back to the control plane's configured default.
        </p>
      )}

      {/* ui-secretsPolicies-5: gated the same way secrets.tsx/workspaces.tsx
          gate their own toolbar — loading and error both fall through to
          this being absent, so an error state shows ONLY ErrorState's own
          Retry, not a second, non-functional Refresh floating above it. */}
      {status === "ready" && policies.length > 0 && (
        <div className="mb-4 flex items-center gap-3">
          <Input
            placeholder="Search policies by name or id…"
            aria-label="Search policies"
            value={draft}
            onChange={(e) => setQuery(e.target.value)}
            className="max-w-sm"
          />
          <span className="ml-auto text-sm text-muted-foreground">
            {filtered.length} of {policies.length} polic{policies.length === 1 ? "y" : "ies"}
          </span>
          <Button variant="outline" size="icon" onClick={load} aria-label="Refresh">
            <RotateCw className="size-4" />
          </Button>
        </div>
      )}

      {/* Past the cap the count and search above cover only the fetched window. */}
      <TruncatedNote count={policies.length} cap={LIST_LIMIT} />

      <div className="overflow-hidden rounded-xl border border-border bg-card">
        {status === "loading" ? (
          <TableSkeleton rows={5} cols={7} />
        ) : status === "error" ? (
          <ErrorState message={loadMessage} onRetry={load} />
        ) : filtered.length === 0 ? (
          <EmptyState
            icon={UserCog}
            title={query ? "No matching policies" : "No policies yet"}
            description={
              query
                ? "Try a different search term."
                : operator
                  ? "A stored policy is a starting point people can pick when they create a run. For anyone under a governance profile it is clamped to that profile's ceiling, so it can narrow it but never widen it."
                  : `A stored policy is a starting point people can pick when they create a run. For anyone under a governance profile it is clamped to that profile's ceiling, so it can narrow it but never widen it. ${OPERATOR_ONLY_REASON}`
            }
            action={
              query ? (
                <Button variant="outline" onClick={() => setQuery("")}>
                  Clear filters
                </Button>
              ) : (
                <Button variant="outline" onClick={() => setEditor({ mode: "create" })} disabled={!operator}>
                  <Plus className="size-4" /> Create your first policy
                </Button>
              )
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead className="w-[180px]">Name</TableHead>
                <TableHead className="w-[120px]">ID</TableHead>
                <TableHead className="w-[90px]">Barrier</TableHead>
                <TableHead>Egress</TableHead>
                <TableHead className="w-[160px]">Attributes</TableHead>
                <TableHead className="w-[100px]">Updated</TableHead>
                <TableHead className="w-[44px]">
                  <span className="sr-only">Actions</span>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((p) => {
                const egress = egressSummary(p.spec);
                const grants = p.spec.eligible_grants ?? [];
                return (
                  <TableRow
                    key={p.id}
                    // ui-secretsPolicies-1: no role="button" override — a <tr>
                    // inside a real <table> already carries the implicit "row"
                    // role, which getByRole("row", …)/screen-reader table
                    // navigation depends on (see workspaces.tsx's own row for
                    // the same rule). tabIndex + the Enter/Space handler below
                    // is enough to make the row a real keyboard target without
                    // giving up its row semantics.
                    tabIndex={0}
                    onClick={() => setSelected(p.id)}
                    onKeyDown={(e) => {
                      if (e.key === "Enter" || e.key === " ") {
                        e.preventDefault();
                        setSelected(p.id);
                      }
                    }}
                    className="cursor-pointer"
                  >
                    <TableCell>
                      <span className="font-medium text-foreground">{p.name}</span>
                      <ADOAccessSummary caps={p.spec.azure_devops_capabilities} className="mt-0.5" />
                    </TableCell>
                    <TableCell>
                      <Mono>{p.id}</Mono>
                    </TableCell>
                    <TableCell>
                      <ConfinementChip value={p.spec.min_confinement_class} />
                    </TableCell>
                    <TableCell>
                      <Chip tone={egress.tone} className="gap-1">
                        <Globe className="size-3" />
                        {egress.label}
                      </Chip>
                    </TableCell>
                    <TableCell>
                      <div className="flex flex-wrap gap-1">
                        {/* D2: capability GRANTS render amber — never a reassuring
                            green check. */}
                        {grants.length > 0 && (
                          <Chip
                            tone="warning"
                            className="gap-1"
                            title={grants
                              .map((g) => `${g.kind}${g.requires_approval ? " (needs approval)" : " (auto-granted)"}`)
                              .join("; ")}
                          >
                            <TriangleAlert className="size-3" />
                            {grants.length} grant{grants.length === 1 ? "" : "s"}
                          </Chip>
                        )}
                        <Chip tone="neutral" className="gap-1">
                          <Timer className="size-3" />
                          {lifecycleSummary(p.spec)}
                        </Chip>
                      </div>
                    </TableCell>
                    <TableCell>
                      <span className="text-sm text-muted-foreground" title={absoluteTime(p.updated_at)}>
                        {relativeTime(p.updated_at)}
                      </span>
                    </TableCell>
                    <TableCell onClick={(e) => e.stopPropagation()} onKeyDown={(e) => e.stopPropagation()}>
                      <DropdownMenu>
                        <DropdownMenuTrigger asChild>
                          <Button variant="ghost" size="icon" className="size-8" aria-label={`Policy actions: ${p.name}`}>
                            <MoreHorizontal className="size-4" />
                          </Button>
                        </DropdownMenuTrigger>
                        <DropdownMenuContent align="end">
                          <DropdownMenuItem onClick={() => setSelected(p.id)}>
                            <Eye className="size-4" /> View details
                          </DropdownMenuItem>
                          <DropdownMenuItem
                            onClick={() => setEditor({ mode: "edit", policy: p })}
                            disabled={!operator}
                          >
                            <Pencil className="size-4" /> Edit
                            {!operator && <OperatorOnlyHint />}
                          </DropdownMenuItem>
                          <DropdownMenuSeparator />
                          <DropdownMenuItem
                            onClick={() => setToDelete(p)}
                            disabled={!operator}
                            className="text-danger focus:text-danger"
                          >
                            <Trash2 className="size-4" /> Delete
                            {!operator && <OperatorOnlyHint />}
                          </DropdownMenuItem>
                        </DropdownMenuContent>
                      </DropdownMenu>
                    </TableCell>
                  </TableRow>
                );
              })}
            </TableBody>
          </Table>
        )}
      </div>

      {securityOperator && <AgentRulesSection />}

      <PolicyDetail
        policy={policies.find((p) => p.id === selected) ?? null}
        onClose={() => setSelected(null)}
        onEdit={(p) => {
          setSelected(null);
          setEditor({ mode: "edit", policy: p });
        }}
      />

      <PolicyEditor
        editor={editor}
        onClose={() => setEditor(null)}
        onSaved={() => {
          setEditor(null);
          load();
        }}
      />

      <DeleteConfirmDialog
        name={toDelete?.name ?? null}
        entity="policy"
        description="This removes the policy from the control plane. Runs already created under it are unaffected, but new runs can no longer reference it. This cannot be undone."
        onOpenChange={(o) => !o && setToDelete(null)}
        onDelete={() => api.deletePolicy(toDelete!.id)}
        onDeleted={() => {
          if (selected === toDelete?.id) setSelected(null);
          setToDelete(null);
          load();
        }}
      />
    </PageContainer>
  );
}

function PolicyDetail({
  policy,
  onClose,
  onEdit,
}: {
  policy: RunPolicy | null;
  onClose: () => void;
  onEdit: (p: RunPolicy) => void;
}) {
  const meta = policy ? CC_META[policy.spec.min_confinement_class] : undefined;
  const operator = useOperator();

  return (
    <Sheet open={!!policy} onOpenChange={(o) => !o && onClose()}>
      <SheetContent className="scroll-thin w-full gap-0 overflow-y-auto sm:max-w-[560px]">
        <SheetHeader className="border-b border-border pb-4">
          <SheetTitle className="flex min-w-0 items-center gap-2 break-words">
            <ShieldCheck className="size-4 shrink-0 text-primary" />
            {/* A flex item of its own: min-width:0 on the title does not reach an anonymous text item, so a long
                unbroken name would run under Close. */}
            <span className="min-w-0 [overflow-wrap:anywhere]">{policy?.name}</span>
          </SheetTitle>
        </SheetHeader>
        {policy && (
          <div className="space-y-4 py-4">
            <div className="grid grid-cols-2 gap-3 text-sm">
              <DetailField label="Policy ID" value={<Mono>{policy.id}</Mono>} />
              <DetailField label="Barrier" value={<ConfinementChip value={policy.spec.min_confinement_class} />} />
              <DetailField label="Created" value={relativeTime(policy.created_at)} />
              <DetailField label="Updated" value={relativeTime(policy.updated_at)} />
            </div>

            {meta && (
              <p className="rounded-md bg-surface-2 px-3 py-2 text-xs leading-snug text-muted-foreground">
                <span className="font-medium text-foreground/80">{RESIDUAL_PREFIX}</span> {meta.doesntProtect}
              </p>
            )}

            {(policy.spec.allowed_methods?.length ?? 0) > 0 && (
              <DetailField
                label="Allowed methods"
                value={<Mono>{policy.spec.allowed_methods!.join(", ")}</Mono>}
              />
            )}

            {/* D3.2: read-only — ui_apps is operator-authored (API/YAML), no
                editor here in 0.6 (docs/design/ui-sandboxes-prompt.md §5). */}
            <DetailField
              label={POLICY_UI_APPS.label}
              value={
                (policy.spec.ui_apps?.length ?? 0) > 0 ? (
                  <Mono>
                    {policy
                      .spec.ui_apps!.map((a) => POLICY_UI_APPS.value(a.name, a.port, a.path || "/", a.kind === "desktop"))
                      .join(", ")}
                  </Mono>
                ) : (
                  POLICY_UI_APPS.none
                )
              }
            />

            {/* #923: after the facts, before the raw JSON. Drawn for a security
                admin or a super admin only; anyone else gets the sheet without it. */}
            <AvailabilityControl
              kind="policy"
              value={policy.id}
              onlyHint={AVAILABILITY.POLICY_ONLY_HINT}
              note={AVAILABILITY.POLICY_NOTE}
            />

            {/* One click away (C7): the shared read-only document. Viewing never writes. */}
            <details className="group rounded-lg border border-border">
              <summary className="flex cursor-pointer select-none items-center gap-1.5 px-3 py-2 text-xs font-medium text-muted-foreground hover:text-foreground">
                <ChevronRight className="size-3.5 transition-transform group-open:rotate-90" />
                View raw JSON
              </summary>
              <PolicyDocumentView className="m-3 mt-1" spec={policy.spec} />
            </details>

            <div className="flex items-center justify-end gap-2">
              {!operator && <Chip tone="neutral">{OPERATOR_ONLY_REASON}</Chip>}
              <Button variant="outline" size="sm" onClick={() => onEdit(policy)} disabled={!operator}>
                <Pencil className="size-4" /> Edit policy
              </Button>
            </div>
          </div>
        )}
      </SheetContent>
    </Sheet>
  );
}

function DetailField({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div>
      <div className="label-eyebrow">{label}</div>
      <div className="mt-0.5">{value}</div>
    </div>
  );
}

// PolicyEditor is a minimal create/edit form: a name field plus the shared
// source editor for the spec (YAML unless JSON is chosen). The server is the
// source of truth for validation — it rejects a bad spec with HTTP 400, which we
// surface verbatim. We only parse client-side so a broken document never reaches
// the API; what is saved is the parsed object, so comments are not stored.
// Counts how many times the editor has been opened, so each opening has its own reads.
let editorOpenings = 0;

function PolicyEditor({
  editor,
  onClose,
  onSaved,
}: {
  editor: { mode: "create" | "edit"; policy?: RunPolicy } | null;
  onClose: () => void;
  onSaved: () => void;
}) {
  // Every entry point that opens this editor is already gated (New policy /
  // row Edit / PolicyDetail's Edit policy), but Save is gated too — the same
  // defense-in-depth as AddSecretDialog and the workspace wizard.
  const operator = useOperator();
  const [name, setName] = React.useState("");
  const [specText, setSpecText] = React.useState("");
  const [format, setFormat] = React.useState<PolicySourceFormat>("yaml");
  const [error, setError] = React.useState<string | null>(null);
  const [saving, setSaving] = React.useState(false);
  // F5-F9: what the editor opened WITH — the dirty check below compares
  // against this, not against empty/starter values.
  const initial = React.useRef({ name: "", specText: "" });
  // A create landed, so the spec on screen is the saved policy's: a late setup status must not re-seed it.
  const landed = React.useRef(false);
  // A new policy asks who gets it (#923 decision 4). Create writes the policy,
  // then the list, then Only these; a refused list write keeps the editor open
  // on the saved policy, which stays available to everyone meanwhile.
  const [audience, setAudience] = React.useState<AvailabilityDraftValue>({ restricted: false, audiences: [] });
  const [partial, setPartial] = React.useState<{ policy: RunPolicy; message: string; held: boolean } | null>(null);
  // A save refused because the policy was saved since it opened (409 policy_stale): the draft stays in the
  // editor, the shared saved-elsewhere banner offers a copy of it, and Discard reloads the stored policy.
  const [stale, setStale] = React.useState(false);
  const [reloaded, setReloaded] = React.useState<RunPolicy | null>(null);
  // Discard's GET can answer late: a close, an open or a newer Discard moves the generation on, and an answer that
  // finds it moved is dropped, so it never replaces another policy's draft or retargets its save. The editor body
  // and Save stay frozen while the reload is pending, so nothing typed meanwhile is lost to it.
  const reloadGeneration = React.useRef(0);
  const [reloading, setReloading] = React.useState(false);
  const dialogRef = React.useRef<HTMLDivElement>(null);
  const editing = reloaded ?? partial?.policy ?? (editor?.mode === "edit" ? editor.policy : undefined);
  // Once the create landed, closing must re-read even without another save.
  const close = partial ? onSaved : onClose;

  React.useEffect(() => {
    reloadGeneration.current += 1;
    setReloading(false);
    if (!editor) return;
    landed.current = false;
    setError(null);
    setSaving(false);
    setPartial(null);
    setStale(false);
    setReloaded(null);
    setAudience({ restricted: false, audiences: [] });
    const seedName = editor.mode === "edit" && editor.policy ? editor.policy.name : "";
    const seedSpec = specToSource(editor.mode === "edit" && editor.policy ? editor.policy.spec : STARTER_SPEC);
    setName(seedName);
    setSpecText(seedSpec);
    setFormat("yaml");
    initial.current = { name: seedName, specText: seedSpec };
  }, [editor]);

  // The Azure DevOps row's ceiling, so the editor locks what a run could never
  // be granted. Unknown (no row, unreachable) locks nothing.
  // Each opening of the editor reads for itself: the key moves with the opening, so a read for an editor the person has
  // left is dropped with it and never seeds, or locks, the one now open.
  const opening = React.useMemo(() => (editor ? ++editorOpenings : 0), [editor]);
  const setupRead = useQuery(
    { queryKey: ["policy-editor", opening, "setup-status"], enabled: !!editor, queryFn: () => setupApi.getSetupStatus() },
    queryClient,
  );
  // The person's own rows name their ceilings, even with one organisation, so the lock follows their row and not
  // the first row on the provider (#2146); unreadable, or no row naming one, leaves the first row's.
  const mineRead = useQuery(
    { queryKey: ["policy-editor", opening, "scm-access"], enabled: !!editor, queryFn: () => scmAccessApi.getMine() },
    queryClient,
  );
  const setupStatus = setupRead.data;
  // The Azure DevOps row's ceiling, so the editor locks what a run could never
  // be granted. Unknown (no row, unreachable) locks nothing.
  // With several organisations (#2146) each carries its own ceiling: a capability locks only when none allows it.
  const ownCeilings = React.useMemo(() => (mineRead.data ? orgCeilings(Array.isArray(mineRead.data) ? mineRead.data : []) : []), [mineRead.data]);
  const adoOrgCeilings: OrgCeiling[] | undefined = ownCeilings.length >= 1 ? ownCeilings : undefined;
  // The first row's ceiling, unless the person's own rows already answered.
  const adoCeiling = adoOrgCeilings ? unionCeiling(adoOrgCeilings) : setupStatus?.scm_access?.capability_ceiling;
  const modelProviders: SetupModelProvider[] | undefined = setupStatus && !setupStatus.unreachable ? setupStatus.model_providers : undefined;
  React.useEffect(() => {
    // A new, untouched policy re-opens on the starter that follows the providers.
    if (!setupStatus || !editor || editor.mode === "edit" || landed.current) return;
    const seeded = specToSource(minimalSpec(setupStatus.unreachable ? undefined : setupStatus.model_providers));
    const was = initial.current.specText;
    setSpecText((prev) => (prev === was ? seeded : prev));
    initial.current = { ...initial.current, specText: seeded };
  }, [setupStatus, editor]);

  const dirty = name !== initial.current.name || specText !== initial.current.specText;
  // What Save would send: the source as it parses NOW, never an earlier valid one.
  const parsed = React.useMemo(() => parseSpec(specText, format), [specText, format]);

  const save = async () => {
    setError(null);
    if (!name.trim()) {
      setError("Name is required.");
      return;
    }
    if (!parsed.ok) return;
    const spec = parsed.spec;
    const person = getExpectedPrincipal();
    setSaving(true);
    try {
      if (editing) {
        await api.updatePolicy(editing.id, name.trim(), spec, editing.updated_at);
      } else {
        // Sent: from here no setup status may replace the person's spec, answered or refused.
        landed.current = true;
        const created = await api.createPolicy(name.trim(), spec, { restricted: audience.restricted });
        try {
          await writeAvailability("policy", created.id, audience, person, audience.restricted);
        } catch (e) {
          initial.current = { name, specText };
          setPartial({ policy: created, message: getErrorMessage(e), held: e instanceof AvailabilityHeldError });
          setSaving(false);
          return;
        }
      }
      onSaved();
    } catch (e) {
      setSaving(false);
      if (e instanceof HttpError && e.status === 409 && e.reason === "policy_stale") {
        setStale(true);
        return;
      }
      // Surface the server's validation message (HttpError carries the body).
      setError(getErrorMessage(e, "Failed to save policy."));
    }
  };

  // Discard mine and reload: the stored policy replaces the draft, and the next save is made against it.
  const reload = async () => {
    if (!editing) return;
    const requestedId = editing.id;
    const generation = ++reloadGeneration.current;
    // Discard holds focus and is about to be disabled, and the dialog's focus trap cannot hand focus back to a
    // disabled control: park focus on the dialog itself first.
    dialogRef.current?.focus();
    setReloading(true);
    try {
      const fresh = await api.getPolicy(requestedId);
      if (generation !== reloadGeneration.current) return;
      setReloading(false);
      if (fresh.id !== requestedId) return;
      const seedSpec = specToSource(fresh.spec);
      setReloaded(fresh);
      setName(fresh.name);
      setSpecText(seedSpec);
      setFormat("yaml");
      initial.current = { name: fresh.name, specText: seedSpec };
      setStale(false);
      setError(null);
    } catch (e) {
      if (generation !== reloadGeneration.current) return;
      setReloading(false);
      setError(getErrorMessage(e));
    }
  };

  const isEdit = !!editing;

  return (
    <Dialog open={!!editor} onOpenChange={(o) => !o && !saving && close()}>
      {/* F3-F8: the primitive (ui/dialog.tsx) now carries the max-height/
          overflow/scroll-thin floor itself — this local patch, narrower than
          the primitive's (85vh vs 100dvh-2rem), is deleted. */}
      {/* F5-F9: a hand-written spec was discarded on Escape/overlay click,
          no draft, no confirm. In-repo precedent (a91b3529, "the wizard is
          now the one edit surface, and can't be dismissed by accident"):
          block dismissal outright rather than confirming, scoped to THIS
          dialog only. ponytail: block, don't confirm — same call as that
          precedent. */}
      <DialogContent
        ref={dialogRef}
        className="sm:max-w-2xl"
        onPointerDownOutside={(e) => dirty && e.preventDefault()}
        onEscapeKeyDown={(e) => dirty && e.preventDefault()}
      >
        <DialogHeader>
          <DialogTitle>{isEdit ? "Edit policy" : "New policy"}</DialogTitle>
          <DialogDescription>{POLICY_DIALOG.LEDE}</DialogDescription>
        </DialogHeader>

        <fieldset disabled={reloading} inert={reloading} className="m-0 min-w-0 space-y-4 border-0 px-0 py-1">
          {partial && (
            <div role="alert" className="flex flex-col gap-1 rounded-lg bg-danger-subtle p-3 text-body text-danger">
              <b className="font-semibold">{partial.held ? AVAILABILITY.CREATE_HELD_TITLE : AVAILABILITY.CREATE_PARTIAL_TITLE}</b>
              <span>{partial.message}</span>
              <span>
                {partial.held
                  ? audience.restricted
                    ? AVAILABILITY.CREATE_HELD_RESTRICTED
                    : AVAILABILITY.CREATE_HELD_EVERYONE
                  : audience.restricted
                    ? AVAILABILITY.CREATE_PARTIAL_RESTRICTED
                    : AVAILABILITY.CREATE_PARTIAL_EVERYONE}
              </span>
            </div>
          )}
          {/* ui-secretsPolicies-3: required Name/Spec, marked via the shared
              Field's asterisk convention (same as secrets.tsx's AddSecretDialog)
              instead of a bare Label + Input with no requirement signal. */}
          <Field label="Name" htmlFor="policy-name" required>
            <Input
              id="policy-name"
              placeholder="payments-strict"
              value={name}
              onChange={(e) => setName(e.target.value)}
              required
            />
          </Field>
          <PolicyPanel
            instance="policies"
            value={specText}
            onChange={setSpecText}
            format={format}
            onFormatChange={setFormat}
            adoCeiling={adoCeiling}
            adoOrgCeilings={adoOrgCeilings}
            modelProviders={modelProviders}
            serverError={error}
          />
          {/* The creation form asks; an existing policy's list lives on its
              sheet, except right after a refused list write. */}
          {(!editing || partial) && (
            <div className="border-t border-border pt-4">
              {partial ? (
                <AvailabilityControl
                  kind="policy"
                  value={partial.policy.id}
                  onlyHint={AVAILABILITY.POLICY_ONLY_HINT}
                  note={AVAILABILITY.POLICY_NOTE}
                />
              ) : (
                <AvailabilityDraft
                  draft={audience}
                  onChange={setAudience}
                  disabled={saving}
                  onlyHint={AVAILABILITY.POLICY_ONLY_HINT}
                  note={AVAILABILITY.POLICY_NOTE}
                />
              )}
            </div>
          )}
          {stale && <SavedElsewhereBanner documentText={specText} onDiscard={() => void reload()} disabled={reloading || saving} />}
          {/* ui-secretsPolicies-2: role="alert" (an implicit aria-live region)
              plus wiring into the Save button's aria-describedby below — a
              rejected save previously only ever showed visually. */}
          {error && (
            <div
              id="policy-editor-error"
              role="alert"
              className="rounded-lg border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger"
            >
              {error}
            </div>
          )}
          {!operator && (
            <p id="policy-editor-operator-reason" className="text-xs font-medium text-warning">
              {OPERATOR_ONLY_REASON}
            </p>
          )}
        </fieldset>

        <DialogFooter>
          <Button variant="ghost" onClick={close} disabled={saving}>
            Cancel
          </Button>
          <Button
            onClick={save}
            disabled={!operator || saving || reloading || !name.trim() || !parsed.ok || audience.pending}
            aria-describedby={
              [error ? "policy-editor-error" : undefined, !operator ? "policy-editor-operator-reason" : undefined]
                .filter(Boolean)
                .join(" ") || undefined
            }
          >
            {saving || reloading ? <Loader2 className="size-4 animate-spin" /> : <ShieldCheck className="size-4" />}
            {isEdit ? "Save changes" : "Create policy"}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
