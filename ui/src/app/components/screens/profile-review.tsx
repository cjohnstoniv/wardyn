/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Recording-Mode profile review — a drawer that calls POST /runs/{id}/profile/synthesize and
// renders the synthesized least-privilege proposal. The layout CLONES
// compose-review.tsx (overall-risk header, summary grid, deterministic risk rows,
// warnings, verbatim inline_policy) and ADDS the raw observations block (egress
// domains with methods + decision tallies, exec argv0s, file writes, connects,
// and a highlighted anomalies section). A "Save as policy" action persists the
// proposed inline_policy via POST /policies.
import * as React from "react";
import {
  AlertTriangle,
  ArrowRightLeft,
  FilePen,
  Globe,
  KeyRound,
  Loader2,
  Save,
  Sparkles,
  TerminalSquare,
} from "lucide-react";
import { toast } from "../../lib/account-toasts";
import type { ProfileProposal, RiskItem, RunPolicy, RunPolicySpec } from "../../lib/types";
import { firstUseLabel } from "../../lib/types";
import { getExpectedPrincipal } from "../../lib/api/core";
import { policies as api } from "../../lib/api/policies";
import { runs as runsApi } from "../../lib/api/runs";
import { getErrorMessage } from "../../lib/format";
import {
  Sheet,
  SheetContent,
  SheetHeader,
  SheetTitle,
} from "../ui/sheet";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "../ui/dialog";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Label } from "../ui/label";
import { Mono } from "../wardyn/code-block";
import { YamlBlock } from "../wardyn/yaml-block";
import { Chip, ConfinementChip, OperatorOnlyHint, RiskBadge } from "../wardyn/primitives";
import {
  AvailabilityControl,
  AvailabilityDraft,
  AvailabilityHeldError,
  writeAvailability,
  type AvailabilityDraftValue,
} from "../wardyn/availability-control";
import { AVAILABILITY } from "../../lib/availability-copy";
import { useOperator } from "../wardyn/operator-context";
import { ErrorState, TableSkeleton } from "../wardyn/states";
import { RUN_MODE } from "../wardyn/copy";

export function ProfileReview({
  runId,
  suggestedName,
  onClose,
}: {
  runId: string | null;
  // Pre-filled policy name (e.g. workspace-recording) for the Save as policy dialog.
  suggestedName?: string;
  onClose: () => void;
}) {
  const [proposal, setProposal] = React.useState<ProfileProposal | null>(null);
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  const [saveOpen, setSaveOpen] = React.useState(false);
  // The run the status and proposal belong to. Shown for another run, the sheet is loading from its first frame;
  // closing (no run) keeps what is shown while the sheet slides out.
  const [loadedFor, setLoadedFor] = React.useState<string | null>(null);
  const shown = runId && runId !== loadedFor ? "loading" : status;

  // This sheet stays mounted while the run it shows changes. Only the newest synthesis may land: a slower answer for
  // the run shown before would replace the proposal under review, and with it the policy Save policy creates.
  const asked = React.useRef(0);
  const load = React.useCallback(() => {
    if (!runId) return;
    const mine = ++asked.current;
    setStatus("loading");
    setProposal(null);
    setLoadedFor(runId);
    runsApi
      .profileRun(runId)
      .then((p) => {
        if (mine !== asked.current) return;
        setProposal(p);
        setStatus("ready");
      })
      .catch(() => {
        if (mine === asked.current) setStatus("error");
      });
  }, [runId]);

  React.useEffect(() => {
    if (runId) load();
  }, [runId, load]);

  return (
    <>
      <Sheet open={!!runId} onOpenChange={(o) => !o && onClose()}>
        <SheetContent
          className="scroll-thin w-full gap-0 overflow-y-auto p-0 sm:max-w-[680px]"
        >
          <SheetHeader className="border-b border-border p-5 pr-10">
            <SheetTitle className="flex min-w-0 items-center gap-2 break-words">
              <Sparkles className="size-4 text-primary" />
              Synthesized profile
            </SheetTitle>
            <p className="text-sm text-muted-foreground">
              Wardyn replayed this run's observed behaviour into a proposed least-privilege policy.
              Advisory and read-only — nothing is created until you save it.
            </p>
            {runId && <Mono className="text-foreground">{runId}</Mono>}
          </SheetHeader>

          {shown === "loading" ? (
            <div className="p-5">
              <TableSkeleton rows={5} cols={3} />
            </div>
          ) : shown === "error" ? (
            <div className="p-5">
              <ErrorState
                message="Couldn't synthesize a profile for this run."
                onRetry={load}
              />
            </div>
          ) : proposal ? (
            <ProfileBody
              proposal={proposal}
              onSave={() => setSaveOpen(true)}
            />
          ) : null}
        </SheetContent>
      </Sheet>

      {proposal && (
        <SavePolicyDialog
          open={saveOpen}
          onOpenChange={setSaveOpen}
          spec={proposal.proposed.inline_policy}
          defaultName={suggestedName}
          onSaved={() => {
            // The policy now EXISTS, so the sheet must stop claiming "nothing is created
            // until you save it". Dismiss the dialog first (its open-state is ours, not the
            // parent's, so onClose can't clear it) and then hand the drawer back to the parent.
            setSaveOpen(false);
            onClose();
          }}
        />
      )}
    </>
  );
}

function ProfileBody({
  proposal,
  onSave,
}: {
  proposal: ProfileProposal;
  onSave: () => void;
}) {
  const { proposed, risk_assessment, overall_risk, observations, warnings } = proposal;
  const { run, inline_policy } = proposed;
  // R-03: allowed_domains is `null` on the wire for a synthesized profile with
  // no observed egress (recordmode.go's no-egress arm) — the key is always
  // present, only the value is nullable.
  const allowedDomains = inline_policy.allowed_domains ?? [];
  // 0.7 §B: both save paths below POST /policies, which stays operatorOnly
  // (routes.go:294) — stored run_policies are selectable CONTENT, and a
  // security-tier write path there re-opens the PF-22 mint through a side
  // door. The REVIEW itself (POST /runs/{id}/profile/synthesize) is member-tier and stays
  // open to them; this drawer became reachable by a security admin when
  // record-pane.tsx moved to useSecurityOperator, so the gate belongs here,
  // beside the call it actually guards, rather than on the button that opens
  // the drawer.
  const operator = useOperator();

  return (
    <div className="space-y-5 p-5">
      <div className="flex items-center gap-2">
        <span className="text-sm font-medium text-foreground">Overall risk</span>
        <RiskBadge level={overall_risk} />
      </div>

      {/* --- proposed run + policy summary (mirrors the compose Review grid) --- */}
      <div className="grid grid-cols-2 gap-x-4 gap-y-3 rounded-lg border border-border p-3 text-sm">
        <Summary label="Agent" value={<Mono className="text-foreground">{run.agent}</Mono>} />
        <Summary
          label="Mode"
          value={run.interactive ? RUN_MODE.interactive.label : RUN_MODE.autonomous.label}
        />
        <Summary label="Repo" value={<Mono className="text-foreground">{run.repo || "—"}</Mono>} />
        <Summary
          label="Barrier floor"
          value={<ConfinementChip value={inline_policy.min_confinement_class} />}
        />
        <Summary
          label="Allowed domains"
          value={
            inline_policy.allow_all_egress
              ? "Allow all (deny-list only)"
              : `${allowedDomains.length} allowed`
          }
        />
        <Summary
          label="Eligible grants"
          value={
            (inline_policy.eligible_grants?.length ?? 0) === 0 ? (
              "none"
            ) : (
              <div className="flex flex-wrap gap-1">
                {inline_policy.eligible_grants!.map((g, i) => (
                  <Chip key={i} tone="info" mono className="px-1.5 py-0 text-meta">
                    {String(g.kind)}
                  </Chip>
                ))}
              </div>
            )
          }
        />
        <Summary
          label="First-use approval"
          value={firstUseLabel(inline_policy.first_use_approval, inline_policy.allow_all_egress)}
        />
      </div>

      {/* --- allowed_domains, listed --- */}
      {!inline_policy.allow_all_egress && allowedDomains.length > 0 && (
        <div>
          <SectionLabel>Proposed allowed domains</SectionLabel>
          <div className="flex flex-wrap gap-1.5">
            {allowedDomains.map((d) => (
              <span
                key={d}
                className="inline-flex items-center gap-1 rounded-md border border-border bg-surface-2 px-2 py-0.5 font-mono text-meta text-foreground"
              >
                {d}
              </span>
            ))}
          </div>
        </div>
      )}

      {/* --- deterministic risk assessment, one badged row per choice --- */}
      <div>
        <SectionLabel>Risk assessment</SectionLabel>
        <ul className="divide-y divide-border rounded-lg border border-border" aria-label="Risk assessment">
          {risk_assessment.map((item, i) => (
            <RiskRow key={`${item.field}-${i}`} item={item} />
          ))}
          {risk_assessment.length === 0 && (
            <li className="px-3 py-2 text-xs text-muted-foreground">No graded items.</li>
          )}
        </ul>
      </div>

      {/* --- observations: the raw, deterministic record the proposal is from --- */}
      <Observations observations={observations} />

      {/* --- analyzer / clamp warnings --- */}
      {warnings && warnings.length > 0 && (
        <div className="rounded-lg border border-warning/30 bg-warning-subtle p-3">
          <div className="mb-1 text-meta font-medium uppercase tracking-wide text-warning">
            Warnings
          </div>
          <ul className="list-disc space-y-0.5 pl-4 text-xs text-warning">
            {warnings.map((w, i) => (
              <li key={i}>{w}</li>
            ))}
          </ul>
        </div>
      )}

      {/* --- proposed inline_policy, verbatim --- */}
      <div>
        <SectionLabel>inline_policy (proposed)</SectionLabel>
        <YamlBlock value={inline_policy} className="mt-1.5" />
      </div>

      {/* --- actions --- */}
      <div className="flex flex-wrap items-center justify-end gap-2 border-t border-border pt-4">
        {!operator && <OperatorOnlyHint />}
        <Button disabled={!operator} onClick={onSave}>
          <Save className="size-4" /> Save as policy
        </Button>
      </div>
    </div>
  );
}

// Exported so the import Record step's per-task review card renders the SAME
// observations block (egress domains + tallies, minted grants, execs, writes,
// connects, anomalies) profile-review renders — one block, no drift.
export function Observations({ observations }: { observations: ProfileProposal["observations"] }) {
  // The backend drops EMPTY arrays (Go omitempty), so any of these can be absent on a
  // real capture (e.g. a recording that only reached egress → no exec/writes/connects).
  // Default each to [] so the .length/.map render can't crash ("reading 'length' of
  // undefined"). Applies to both the record review card and the compose proposal.
  const {
    domains = [],
    minted_grant_ids = [],
    exec_argv0s = [],
    file_writes = [],
    connects = [],
    anomalies = [],
  } = observations ?? {};
  return (
    <div className="space-y-3" aria-label="Observations">
      <SectionLabel>Observations</SectionLabel>

      {/* egress domains with the HTTP methods seen + decision tallies */}
      <div className="rounded-lg border border-border">
        <div className="flex items-center gap-2 border-b border-border px-3 py-2 text-xs text-muted-foreground">
          <Globe className="size-3.5" /> Egress domains
          <span className="rounded-full bg-muted px-1.5 text-meta">{domains.length}</span>
        </div>
        {domains.length === 0 ? (
          <EmptyMini text="No egress was observed." />
        ) : (
          <ul className="divide-y divide-border">
            {domains.map((d) => (
              <li key={d.host} className="px-3 py-2">
                <div className="flex flex-wrap items-center justify-between gap-2">
                  <span className="font-mono text-xs text-foreground">{d.host}</span>
                  <div className="flex items-center gap-1.5">
                    {d.allow_count > 0 && (
                      <Chip tone="success" className="px-1.5 py-0 text-meta">
                        {d.allow_count} allow
                      </Chip>
                    )}
                    {d.deny_count > 0 && (
                      <Chip tone="danger" className="px-1.5 py-0 text-meta">
                        {d.deny_count} deny
                      </Chip>
                    )}
                    {d.pending_count > 0 && (
                      <Chip tone="warning" className="px-1.5 py-0 text-meta">
                        {d.pending_count} pending
                      </Chip>
                    )}
                  </div>
                </div>
                {d.methods && d.methods.length > 0 && (
                  <div className="mt-1 flex flex-wrap gap-1">
                    {d.methods.map((m) => (
                      <span
                        key={m}
                        className="rounded border border-border bg-surface-2 px-1 font-mono text-meta text-muted-foreground"
                      >
                        {m}
                      </span>
                    ))}
                  </div>
                )}
              </li>
            ))}
          </ul>
        )}
      </div>

      <ObsList icon={KeyRound} title="Minted grants" items={minted_grant_ids} />
      <ObsList icon={TerminalSquare} title="Executed (argv0)" items={exec_argv0s} />
      <ObsList icon={FilePen} title="File writes" items={file_writes} />
      <ObsList icon={ArrowRightLeft} title="Connects" items={connects} />

      {/* anomalies — the highlighted "unexpected" channel */}
      <div
        className="rounded-lg border border-danger/40 bg-danger-subtle p-3"
        data-testid="profile-anomalies"
      >
        <div className="flex items-center gap-2 text-danger">
          <AlertTriangle className="size-4" />
          <span className="text-sm font-semibold">Anomalies</span>
          <span className="rounded-full bg-danger/15 px-1.5 text-meta text-danger">
            {anomalies.length}
          </span>
        </div>
        {anomalies.length === 0 ? (
          <p className="mt-2 text-xs text-muted-foreground">
            No anomalies detected during the recording.
          </p>
        ) : (
          <ul className="mt-2 list-disc space-y-0.5 pl-4 text-xs text-danger">
            {anomalies.map((a, i) => (
              <li key={i} className="font-mono">
                {a}
              </li>
            ))}
          </ul>
        )}
      </div>
    </div>
  );
}

function ObsList({
  icon: Icon,
  title,
  items,
}: {
  icon: React.ElementType;
  title: string;
  items: string[];
}) {
  return (
    <div className="rounded-lg border border-border">
      <div className="flex items-center gap-2 border-b border-border px-3 py-2 text-xs text-muted-foreground">
        <Icon className="size-3.5" /> {title}
        <span className="rounded-full bg-muted px-1.5 text-meta">{items.length}</span>
      </div>
      {items.length === 0 ? (
        <EmptyMini text="None observed." />
      ) : (
        <ul className="space-y-1 px-3 py-2">
          {items.map((it, i) => (
            <li key={`${it}-${i}`} className="break-all font-mono text-xs text-foreground">
              {it}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

// SavePolicyDialog — names the proposed inline_policy and persists it via
// POST /policies, then asks who can pick it, as Policies → New policy does: a new policy is
// open to everyone until a list is written. The server validates the spec; a 400 surfaces inline.
function SavePolicyDialog({
  open,
  onOpenChange,
  spec,
  defaultName,
  onSaved,
}: {
  open: boolean;
  onOpenChange: (o: boolean) => void;
  spec: RunPolicySpec;
  // Pre-fill the name field (workspace + recording); editable before saving.
  defaultName?: string;
  onSaved: () => void;
}) {
  const [name, setName] = React.useState(defaultName || "recorded-profile");
  const [saving, setSaving] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const [audience, setAudience] = React.useState<AvailabilityDraftValue>({ restricted: false, audiences: [] });
  // The policy exists but its list write was refused: it stays available to everyone meanwhile.
  const [partial, setPartial] = React.useState<{ policy: RunPolicy; message: string; held: boolean } | null>(null);

  React.useEffect(() => {
    if (open) {
      setName(defaultName || "recorded-profile");
      setError(null);
      setSaving(false);
      setAudience({ restricted: false, audiences: [] });
      setPartial(null);
    }
  }, [open, defaultName]);

  const save = async () => {
    setError(null);
    if (!name.trim()) {
      setError("Name is required.");
      return;
    }
    setSaving(true);
    const person = getExpectedPrincipal();
    try {
      const created = await api.createPolicy(name.trim(), spec, { restricted: audience.restricted });
      try {
        await writeAvailability("policy", created.id, audience, person, audience.restricted);
      } catch (e) {
        setPartial({ policy: created, message: getErrorMessage(e), held: e instanceof AvailabilityHeldError });
        setSaving(false);
        return;
      }
      toast.success(`Saved policy “${name.trim()}”`);
      onSaved();
    } catch (e) {
      setError(getErrorMessage(e, "Failed to save policy."));
      setSaving(false);
    }
  };

  // Once the create landed, closing must hand the sheet back even without another save.
  const close = partial ? onSaved : () => onOpenChange(false);

  return (
    <Dialog open={open} onOpenChange={(o) => !o && close()}>
      <DialogContent className="sm:max-w-md">
        <DialogHeader>
          <DialogTitle>Save as policy</DialogTitle>
          <DialogDescription>
            Persist the synthesized inline_policy as a named, reusable run policy. The spec is
            validated server-side before it is saved.
          </DialogDescription>
        </DialogHeader>

        <div className="space-y-2 py-1">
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
          <Label htmlFor="profile-policy-name">Policy name</Label>
          <Input
            id="profile-policy-name"
            placeholder="recorded-profile"
            value={name}
            disabled={!!partial}
            onChange={(e) => setName(e.target.value)}
          />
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
          {error && (
            <div className="rounded-lg border border-danger/30 bg-danger-subtle px-3 py-2 text-xs text-danger">
              {error}
            </div>
          )}
        </div>

        <DialogFooter>
          <Button variant="ghost" onClick={close} disabled={saving}>
            Cancel
          </Button>
          {!partial && (
            <Button onClick={save} disabled={saving || !name.trim() || audience.pending}>
              {saving ? <Loader2 className="size-4 animate-spin" /> : <Save className="size-4" />}
              Save policy
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}

function RiskRow({ item }: { item: RiskItem }) {
  return (
    <li className="flex items-start gap-3 px-3 py-2">
      <div className="mt-0.5 shrink-0">
        <RiskBadge level={item.risk_level} />
      </div>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-baseline gap-x-2">
          <span className="font-mono text-xs text-foreground">{item.field}</span>
          <span className="font-mono text-meta text-muted-foreground">= {item.value}</span>
          {item.invariant_ref && (
            <span className="text-meta text-muted-foreground">
              (invariant {item.invariant_ref})
            </span>
          )}
        </div>
        <p className="mt-0.5 text-meta leading-snug text-muted-foreground">{item.rationale}</p>
      </div>
    </li>
  );
}

function Summary({ label, value }: { label: string; value: React.ReactNode }) {
  return (
    <div>
      <div className="label-eyebrow">{label}</div>
      <div className="mt-0.5 text-foreground">{value}</div>
    </div>
  );
}

function SectionLabel({ children }: { children: React.ReactNode }) {
  return (
    <div className="mb-1.5 label-eyebrow">{children}</div>
  );
}

function EmptyMini({ text }: { text: string }) {
  return <div className="px-3 py-4 text-center text-xs text-muted-foreground">{text}</div>;
}
