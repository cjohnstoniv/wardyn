/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The admin Permissions screen (0.6 pillar 2) — the seventh sidebar entry,
// beside Policies, admin-only. One page, three blocks, in the
// order the reviewed mock draws them (docs/design/permissioning-mock/index.html):
// header facts → per-kind enforcement → the grant table + add form.
//
// EVERY user-visible string here comes from lib/permissions-copy.ts. That module
// is the frozen canon (docs/design/permissioning-prompt.md §7); this file adds no
// copy of its own, so the shipped wording cannot drift from the reviewed mock.
//
// Two honesty rules are structural, not styling:
//   1. A grant is AMBER, never green. An allow row is a widened blast radius —
//      there is no success tone anywhere on this screen, and no success toast
//      when a grant lands.
//   2. Never render enforcement that isn't happening. A kind that is off says
//      "Not enforced" next to every grant it governs, and its grants say
//      "Advisory until enforced".
import * as React from "react";
import { Info, Loader2, ShieldCheck } from "lucide-react";
import { toast } from "../../lib/account-toasts";
import { HttpError, PendingChangeError } from "../../lib/api/core";
import { permissions as api } from "../../lib/api/permissions";
import { people as peopleApi } from "../../lib/api/people";
import { absoluteTime, getErrorMessage, relativeTime } from "../../lib/format";
import {
  CAPABILITY_KINDS,
  INBOUND_ACCESS,
  KIND,
  PERM,
  PERM_EXTRA,
  type CapabilityKind,
} from "../../lib/permissions-copy";
import type { CapabilityGrant, GovernanceChange, PermissionsSnapshot } from "../../lib/types";
import { Button } from "../ui/button";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../ui/table";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../ui/alert-dialog";
import { cn } from "../ui/utils";
import { Switch } from "../wardyn/form-primitives";
import { Mono } from "../wardyn/code-block";
import { SubmittedNote } from "./governance/submitted-note";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { PreviewAsNewUser } from "../wardyn/user-preview";
import { DefineOwnComponentsRow } from "./components/define-own-row";
import { SelfHostRunnerRow } from "./self-host-runner-row";
import { INBOUND_VALUE, InboundAccessRow, serviceName } from "./inbound-access-row";
import { Chip } from "../wardyn/primitives";
import {
  EmptyState,
  ErrorState,
  TableSkeleton,
  failureSentence,
  loadFailStatus,
  type ScreenStatus,
} from "../wardyn/states";
import { SECURITY_ONLY_REASON } from "../wardyn/copy";
import { usePrincipal, useSecurityOperator } from "../wardyn/operator-context";
import { useUserTypeName } from "../../lib/use-user-types";
import { useGrantItems, type GrantItem } from "../../lib/use-grant-items";
import {
  SUBJECT_LABEL,
  kindLabel,
  subjectText,
  SubjectName,
  Fact,
  Note,
} from "./permissions-subjects";
import { AddGrantForm } from "./permissions-add-grant";

export { AddGrantForm, type FixedGrantSubject } from "./permissions-add-grant";

export { SUBJECTS, SUBJECT_LABEL, UserTypeSubjectSelect, subjectText, SubjectName, type PickableSubjectType } from "./permissions-subjects";

// The audit actor a bare admin-bearer caller is recorded as (actorFromRequest,
// internal/api/runs_policy.go) — a machine lane, never a member.
const ADMIN_TOKEN_PRINCIPAL = "admin-token";


export function PermissionsScreen() {
  // useSecurityOperator, not useOperator (0.7 §B): all four /permissions routes
  // register on securityOps (routes.go's mountPermissionRoutes) — this IS the
  // org allow/denylist primitive, and handing it to the security admin is safe
  // because capAllowed/capGranted stay on isOperator (capabilities.go), so no
  // capability kind can ever widen the admin tier. A security admin may write
  // their own grants; they are audited, and they reach nothing that exemption
  // would give them.
  const securityOperator = useSecurityOperator();
  const typeName = useUserTypeName();
  // `null` is the UNKNOWN state, and it exists on purpose: PermissionsSnapshot's
  // `enforcement` map encodes an absent key as "not enforced" (types/permissions.ts),
  // so a seed object of `{ grants: [], enforcement: {} }` is byte-identical to a
  // real zero-config answer — a failed fetch would paint every kind "Not enforced"
  // with its member-powers prose as fact. There is no seed; there is no snapshot
  // until one arrives.
  const [snap, setSnap] = React.useState<PermissionsSnapshot | null>(null);
  // Names for the ids the grants table holds, for the kinds that have a list.
  const grantItems = useGrantItems((snap?.grants ?? []).map((g) => g.capability as CapabilityKind));
  // X3-F5: FORBIDDEN is its own arm. /permissions is a securityOps route hidden
  // from a member's nav, so a member only arrives by typing the URL — and the
  // 403 that answers them is the daemon's verdict on their tier, not an outage
  // to retry.
  const [status, setStatus] = React.useState<ScreenStatus>("loading");
  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();
  const [confirm, setConfirm] = React.useState<{ kind: CapabilityKind; next: boolean } | null>(null);
  const [presetKind, setPresetKind] = React.useState<CapabilityKind | undefined>(undefined);
  const [presetValue, setPresetValue] = React.useState<{ value: string } | undefined>(undefined);
  const [toRemove, setToRemove] = React.useState<CapabilityGrant | null>(null);
  const [busy, setBusy] = React.useState(false);
  // A write the server held for a second person (202): nothing has changed yet.
  const [submitted, setSubmitted] = React.useState<GovernanceChange | null>(null);

  const load = React.useCallback(() => {
    setStatus("loading");
    api
      .getPermissions()
      .then((s) => {
        setSnap(s);
        setStatus("ready");
      })
      .catch((e) => {
        setSnap(null);
        setLoadMessage(failureSentence(e));
        setStatus(loadFailStatus(e));
      });
  }, []);
  React.useEffect(load, [load]);

  const memberCount = useAffectedMemberCount();

  const grantsFor = React.useCallback(
    (kind: CapabilityKind) => (snap?.grants ?? []).filter((g) => g.capability === kind),
    [snap],
  );

  const writeEnforcement = async (kind: CapabilityKind, next: boolean) => {
    if (busy || !snap || status !== "ready") return; // no loaded map (reload failed or in flight): a full-map replace is never built from nothing
    setBusy(true);
    try {
      // From the loaded map, so a kind a newer server enforces and this page does not know stays on.
      const body = { ...Object.fromEntries(CAPABILITY_KINDS.map((k) => [k, false])), ...snap.enforcement, [kind]: next };
      const saved = await api.putEnforcement(body, snap.etag);
      setSnap((s) => ({ grants: s?.grants ?? [], ...saved }));
      setConfirm(null);
      setSubmitted(null);
    } catch (e) {
      if (e instanceof PendingChangeError) {
        setConfirm(null);
        setSubmitted(e.change);
        load();
        return;
      }
      const stale = e instanceof HttpError && e.reason === "capability_enforcement_stale";
      if (stale) load(); // changed since it loaded: reload, keep the dialog open
      toast.error("Failed to save enforcement", { description: stale ? PERM.ENFORCE_STALE : getErrorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const removeGrant = async (g: CapabilityGrant) => {
    setBusy(true);
    try {
      await api.deleteGrant(g.id);
      setSnap((s) => (s ? { ...s, grants: s.grants.filter((x) => x.id !== g.id) } : s));
      setToRemove(null);
      setSubmitted(null);
    } catch (e) {
      if (e instanceof PendingChangeError) {
        setToRemove(null);
        setSubmitted(e.change);
        load();
        return;
      }
      toast.error("Failed to remove grant", { description: getErrorMessage(e) });
    } finally {
      setBusy(false);
    }
  };

  const nothingEnforced = !!snap && CAPABILITY_KINDS.every((k) => !snap.enforcement[k]);

  return (
    <PageContainer width="list">
      <PageHeader title={PERM.TITLE} description={PERM.LEAD} actions={<PreviewAsNewUser />} />

      {submitted && <SubmittedNote change={submitted} />}

      {/* The upgrade-from-0.5 posture: every kind off and no grants at all. */}
      {status === "ready" && nothingEnforced && snap!.grants.length === 0 && (
        <Note>{PERM.DEFAULT_POSTURE}</Note>
      )}

      <section className="mt-6 overflow-hidden rounded-xl border border-border bg-card">
        <div className="px-6 pt-5">
          <h2 className="text-sm font-medium text-foreground">{PERM.ENFORCEMENT_TITLE}</h2>
          <p className="mt-0.5 text-body text-muted-foreground">{PERM.ENFORCEMENT_LEAD}</p>
        </div>
        <div className="mt-4">
          {/* Same three-way as the grant table below: a kind's state is a claim
              about what the daemon is refusing right now, so it is drawn only
              from a snapshot that actually arrived. */}
          {status === "loading" ? (
            <TableSkeleton rows={CAPABILITY_KINDS.length} cols={2} />
          ) : status === "forbidden" ? (
            <p className="px-6 pb-6 text-sm text-muted-foreground">{SECURITY_ONLY_REASON}</p>
          ) : status === "error" || !snap ? (
            <ErrorState message={loadMessage} onRetry={load} />
          ) : (
            <>
              {CAPABILITY_KINDS.map((kind) => (
                <KindRow
                  key={kind}
                  kind={kind}
                  enforced={!!snap.enforcement[kind]}
                  grants={grantsFor(kind)}
                  disabled={!securityOperator}
                  onToggle={(next) => setConfirm({ kind, next })}
                  onAddGrant={() => {
                    setPresetKind(kind);
                    setPresetValue(undefined);
                    document.getElementById("permissions-add-grant")?.scrollIntoView({ block: "center" });
                  }}
                />
              ))}
              {/* The `custom_component` feature value: default on, so its switch is "no deny row". */}
              <DefineOwnComponentsRow
                grants={snap.grants}
                featureEnforced={!!snap.enforcement.feature}
                disabled={!securityOperator}
                onGrants={(grants) => {
                  setSnap((s) => (s ? { ...s, grants } : s));
                  setSubmitted(null);
                }}
                onSubmitted={(change) => {
                  setSubmitted(change);
                  load();
                }}
              />
              {/* The `self_host_runner` feature value: restricted, so its switch is the one `all` allow row. */}
              <SelfHostRunnerRow
                grants={snap.grants}
                disabled={!securityOperator}
                onGrants={(grants) => {
                  setSnap((s) => (s ? { ...s, grants } : s));
                  setSubmitted(null);
                }}
                onSubmitted={(change) => {
                  setSubmitted(change);
                  load();
                }}
              />
              {/* The `inbound` feature value: restricted, so it lists its allows and opens the add-grant form with it filled in. */}
              <InboundAccessRow
                grants={snap.grants}
                disabled={!securityOperator}
                typeName={typeName}
                labels={SUBJECT_LABEL}
                onAddGrant={() => {
                  setPresetKind("feature");
                  setPresetValue({ value: INBOUND_VALUE });
                  document.getElementById("permissions-add-grant")?.scrollIntoView({ block: "center" });
                }}
              />
            </>
          )}
        </div>
      </section>

      {/* The doctrine is the most common misread of the feature, so it stays one click away right under the rows. */}
      <details data-testid="how-permissions-work" className="mt-2 rounded-xl border border-border bg-card px-6 py-3">
        <summary className="cursor-pointer text-body text-foreground">{PERM.HOW_TITLE}</summary>
        <div className="mt-3 space-y-2">
          <Fact icon={ShieldCheck}>{PERM.DOCTRINE}</Fact>
          <Fact icon={Info}>{PERM.EXEMPT}</Fact>
        </div>
      </details>

      <section className="mt-6 overflow-hidden rounded-xl border border-border bg-card">
        <div className="px-6 pt-5">
          <h2 className="text-sm font-medium text-foreground">{PERM.GRANTS_TITLE}</h2>
          <p className="mt-1 text-body text-muted-foreground">{PERM.GRANT_IS_NOT_SUCCESS}</p>
          <Note>{PERM.PRECEDENCE}</Note>
        </div>
        <div className="mt-4">
          {status === "loading" ? (
            <TableSkeleton rows={4} cols={5} />
          ) : status === "forbidden" ? (
            <p className="px-6 pb-6 text-sm text-muted-foreground">{SECURITY_ONLY_REASON}</p>
          ) : status === "error" || !snap ? (
            <ErrorState message={loadMessage} onRetry={load} />
          ) : snap.grants.length === 0 ? (
            <EmptyState size="compact" icon={ShieldCheck} title={PERM.EMPTY_TITLE} description={PERM.EMPTY_BODY} />
          ) : (
            <Table>
              <TableHeader>
                <TableRow className="hover:bg-transparent">
                  <TableHead>{PERM.COL_WHO}</TableHead>
                  <TableHead>{PERM.COL_CAPABILITY}</TableHead>
                  <TableHead>{PERM.COL_VALUE}</TableHead>
                  <TableHead>{PERM.COL_EFFECT}</TableHead>
                  <TableHead>{PERM.COL_ADDED}</TableHead>
                  <TableHead className="w-[80px]">
                    <span className="sr-only">Actions</span>
                  </TableHead>
                </TableRow>
              </TableHeader>
              <TableBody>
                {snap.grants.map((g) => (
                  <TableRow key={g.id} className={cn(g.effect === "deny" && "bg-danger-subtle")}>
                    <TableCell>
                      <span className="flex flex-wrap items-center gap-2">
                        <Chip tone="neutral">{serviceName(g) !== null ? INBOUND_ACCESS.SUBJECT_SERVICE : SUBJECT_LABEL[g.subject_type] ?? g.subject_type}</Chip>
                        {serviceName(g) !== null ? <Mono>{serviceName(g)}</Mono> : <SubjectName g={g} typeName={typeName} />}
                      </span>
                    </TableCell>
                    <TableCell>{kindLabel(g.capability, g.value)}</TableCell>
                    <TableCell>
                      <GrantValue g={g} items={grantItems[g.capability as CapabilityKind]} />
                    </TableCell>
                    <TableCell>
                      {/* F4-F5/F6-F5: a row markInertGrants flagged can never
                          match anything the resolver compares — a red Deny
                          chip for a rule that has never fired, and never
                          will until re-saved, is the misread this guards.
                          Neutral, in place of the amber/red effect chip
                          (never alongside it — the row's real effect is
                          moot while the value can't canonicalize). */}
                      {g.inert ? (
                        <Chip tone="neutral" title={PERM_EXTRA.INERT_REMEDY}>
                          {PERM_EXTRA.INERT_CHIP}
                        </Chip>
                      ) : (
                        // Amber for allow — a widened blast radius, never a
                        // success tone. Red for deny, the strongest row here.
                        <Chip tone={g.effect === "deny" ? "danger" : "warning"}>
                          {g.effect === "deny" ? PERM.EFFECT_DENY : PERM.EFFECT_ALLOW}
                        </Chip>
                      )}
                    </TableCell>
                    <TableCell className="whitespace-nowrap text-muted-foreground" title={absoluteTime(g.created_at)}>
                      {relativeTime(g.created_at)}
                    </TableCell>
                    <TableCell>
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={!securityOperator}
                        onClick={() => setToRemove(g)}
                        aria-label={`${PERM.REMOVE} ${kindLabel(g.capability, g.value)} ${g.value}`}
                      >
                        {PERM.REMOVE}
                      </Button>
                    </TableCell>
                  </TableRow>
                ))}
              </TableBody>
            </Table>
          )}
        </div>
      </section>

      <AddGrantForm
        disabled={!securityOperator}
        onAdded={() => {
          setSubmitted(null);
          load();
        }}
        onSubmitted={load}
        presetKind={presetKind}
        presetValue={presetValue}
      />

      <section className="mt-6 rounded-xl border border-border bg-card px-6 py-5">
        <h2 className="text-sm font-medium text-foreground">{PERM.SNAPSHOT_TITLE}</h2>
        <p className="mt-1 max-w-[80ch] text-body text-muted-foreground">
          {PERM.SNAPSHOT_BODY} {PERM.SNAPSHOT_EFFECT}
        </p>
      </section>

      <ConfirmEnforcement
        state={confirm}
        memberCount={memberCount}
        hasAllow={confirm ? grantsFor(confirm.kind).some((g) => g.effect === "allow") : false}
        busy={busy}
        onCancel={() => setConfirm(null)}
        onConfirm={() => confirm && writeEnforcement(confirm.kind, confirm.next)}
      />

      <AlertDialog open={!!toRemove} onOpenChange={(o) => !o && setToRemove(null)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{PERM.REMOVE}</AlertDialogTitle>
            <AlertDialogDescription>
              {PERM.REMOVE_CONFIRM(toRemove ? subjectText(toRemove, typeName) : "")}
            </AlertDialogDescription>
          </AlertDialogHeader>
          <AlertDialogFooter>
            <AlertDialogCancel>Cancel</AlertDialogCancel>
            <AlertDialogAction
              variant="destructive"
              onClick={(e) => {
                e.preventDefault();
                if (toRemove) void removeGrant(toRemove);
              }}
            >
              {busy ? <Loader2 className="size-4 animate-spin" /> : null}
              {PERM.REMOVE}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </PageContainer>
  );
}

// One enforcement row: the state chip, the consequence sentence for the state
// the kind is CURRENTLY in, and the switch. The sentence is the point of the
// block; the switch is the smaller half.
function KindRow({
  kind,
  enforced,
  grants,
  disabled,
  onToggle,
  onAddGrant,
}: {
  kind: CapabilityKind;
  enforced: boolean;
  grants: CapabilityGrant[];
  disabled: boolean;
  onToggle: (next: boolean) => void;
  /** Jumps to the add form with this capability already chosen. */
  onAddGrant: () => void;
}) {
  const copy = KIND[kind];
  const hasDeny = grants.some((g) => g.effect === "deny");
  const hasAllow = grants.some((g) => g.effect === "allow");
  return (
    <div
      data-testid={`capability-row-${kind}`}
      className={cn(
        "grid grid-cols-[1fr_auto] items-start gap-4 border-t border-border px-6 py-4 first:border-t-0",
        !hasAllow && "bg-warning-subtle",
      )}
    >
      <div>
        <div className="flex flex-wrap items-center gap-2">
          <h3 className="text-body font-medium text-foreground">{copy.label}</h3>
          <Chip tone={enforced ? "success" : "neutral"} dot>
            {enforced ? PERM.CHIP_ON : PERM.CHIP_OFF}
          </Chip>
        </div>
        <p className="mt-0.5 text-xs text-muted-foreground">{copy.blurb}</p>
        {/* Nothing granted (no allow grant; a deny-only list counts as none, as in the confirm dialog) is the risky
            cell, so it says why in the row before the switch is touched. */}
        <p className={cn("mt-1 text-body", !hasAllow ? "text-warning" : "text-foreground")}>
          {hasAllow ? PERM.ROW_GRANTS(grants.length) : grants.length === 0 ? PERM.ROW_ZERO : PERM.ROW_DENY_ONLY(grants.length)}
        </p>
        <p className={cn("mt-2 max-w-[76ch] text-body", enforced ? "text-foreground" : "text-muted-foreground")}>
          {enforced ? copy.enforced : copy.unenforced}
        </p>
        {/* Grants exist but the switch is off: they are recorded, not live. */}
        {!enforced && grants.length > 0 && <Note>{PERM.ADVISORY}</Note>}
        {/* The one thing that bites with the switch off. */}
        {!enforced && hasDeny && <Note tone="red">{PERM.DENY_BEFORE_ENFORCE}</Note>}
        {/* The dangerous cell: enforced with nothing granted. A widening kind was refused before the switch, so nothing changes there. */}
        {enforced && !hasAllow && copy.direction === "narrows" && <Note tone="red">{PERM.ENFORCE_ON_ZERO}</Note>}
      </div>
      <div className="flex items-center gap-3">
        <Button
          size="sm"
          variant={grants.length === 0 ? "default" : "outline"}
          disabled={disabled}
          onClick={onAddGrant}
          aria-label={`${PERM.ADD_CTA} ${copy.label}`}
        >
          {PERM.ADD_CTA}
        </Button>
        <Switch
          checked={enforced}
          disabled={disabled}
          onChange={onToggle}
          label={`${PERM.ENFORCEMENT_TITLE} ${copy.label}`}
        />
      </div>
    </div>
  );
}

// The switch-on / switch-off confirmation. The zero-grant form is the lockout
// guard — the top risk in this whole workstream — so it is impossible to walk
// past: the note is red and the confirm button turns destructive.
function ConfirmEnforcement({
  state,
  memberCount,
  hasAllow,
  busy,
  onCancel,
  onConfirm,
}: {
  state: { kind: CapabilityKind; next: boolean } | null;
  memberCount: number | null;
  hasAllow: boolean;
  busy: boolean;
  onCancel: () => void;
  onConfirm: () => void;
}) {
  const turningOn = !!state?.next;
  const lockout = turningOn && !hasAllow && !!state && KIND[state.kind].direction === "narrows";
  return (
    <AlertDialog open={!!state} onOpenChange={(o) => !o && onCancel()}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle>
            {(turningOn ? PERM.ENFORCE_ON_TITLE : PERM.ENFORCE_OFF_TITLE)(state ? KIND[state.kind].label : "")}
          </AlertDialogTitle>
          <AlertDialogDescription>
            {turningOn
              ? memberCount === null
                ? PERM.ENFORCE_ON_BODY_UNKNOWN
                : PERM.ENFORCE_ON_BODY(memberCount)
              : PERM.ENFORCE_OFF_BODY}
          </AlertDialogDescription>
        </AlertDialogHeader>
        {lockout && (
          <Note tone="red">{PERM.ENFORCE_ZERO_CONFIRM}</Note>
        )}
        <AlertDialogFooter>
          <AlertDialogCancel>Cancel</AlertDialogCancel>
          <AlertDialogAction
            variant={lockout ? "destructive" : undefined}
            className={turningOn && !lockout ? "bg-warning text-background hover:bg-warning/90" : undefined}
            onClick={(e) => {
              e.preventDefault();
              onConfirm();
            }}
          >
            {busy ? <Loader2 className="size-4 animate-spin" /> : null}
            {turningOn ? PERM.ENFORCE_CONFIRM : PERM.ENFORCE_STOP}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  );
}


// A grant's Value cell: the item's name with its id on hover when the kind's list knows it,
// else the raw value (a wildcard, an id since deleted, a kind with no list).
function GrantValue({ g, items }: { g: CapabilityGrant; items?: GrantItem[] | null }) {
  const item = items?.find((i) => i.value === g.value);
  if (!item) return <Mono>{g.value}</Mono>;
  return (
    <span title={g.value}>{item.label}</span>
  );
}

// How many members the enforcement confirm says are about to be bounded: the People directory's active
// entries (GET /people, the same security tier as /permissions), minus super admins (the one role capAllowed
// exempts: a security admin is bounded like a member), the signed-in admin and the admin-token machine lane. The directory holds people who never launched a run, which the
// runs list cannot see (#2515). A person whose role is "unknown" (their sign-in's groups were truncated) is
// counted: an over-count only makes the warning louder.
// `null` is UNKNOWN, not zero: the read can be refused (403) or fail, and a dialog that then reads "0 members
// are bounded" states the opposite of the lockout risk it exists to communicate.

function useAffectedMemberCount(): number | null {
  const principal = usePrincipal();
  const [count, setCount] = React.useState<number | null>(null);
  React.useEffect(() => {
    let live = true;
    (async () => {
      const members = new Set<string>();
      let cursor: string | undefined;
      do {
        const page = await peopleApi.list({ limit: 200, cursor, state: "active" });
        for (const p of page.people) {
          if (p.deactivated_at || p.role === "admin") continue;
          if (p.principal !== principal && p.principal !== ADMIN_TOKEN_PRINCIPAL) members.add(p.principal);
        }
        cursor = page.next_cursor;
      } while (cursor);
      return members.size;
    })()
      .then((n) => live && setCount(n))
      .catch(() => {
        // The dialog still states the consequence; the count stays null, and
        // ConfirmEnforcement says so instead of printing a number it never read.
        if (live) setCount(null);
      });
    return () => {
      live = false;
    };
  }, [principal]);
  return count;
}
