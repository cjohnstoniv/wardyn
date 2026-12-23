/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Step bodies in this file: CheckRow (shared), ReviewStep,
// useSiteConfigStep and WorkspacesStep. Mostly presentational — the caller owns
// SetupStatus and the fetched SiteConfig (the sole owner — see
// useSiteConfigStep below), while each body owns its own writes (the
// SiteConfig saves via the caller-owned saveSiteConfig; WorkspacesStep's own
// write is the one-shot POST inside AddWorkspaceDialog).
import * as React from "react";
import { Link } from "react-router-dom";
import { AlertTriangle, Info, Plus, CircleCheck } from "lucide-react";
import type { SetupCheck, SetupCheckStatus, SetupStatus, SiteConfig, Workspace } from "../../../lib/types";
import { getErrorMessage } from "../../../lib/format";
import { Chip, SectionCard, SectionLabel } from "../../wardyn/primitives";
import { OPERATOR_ONLY_REASON, PEOPLE_STEP as PT, SETUP } from "../../wardyn/copy";
import { PEOPLE_PAGE } from "../../wardyn/copy/people";
import { useOperator } from "../../wardyn/operator-context";
import { Button } from "../../ui/button";
import { AddWorkspaceDialog } from "../add-workspace-dialog";
import { sourceSubLine } from "../workspaces";
import { Readiness, deploymentMode } from "../../../lib/readiness";
import { toast } from "../../../lib/account-toasts";
import { CONFIG_STEPS, DEMO_EGRESS_IDS, DEMO_SECRETS_IDS, STEP_LABEL, stepOrder, type SetupStepId, type StepBadge } from "./steps";
import { statusTone, statusWord } from "../../../lib/workspace-status";
import { AwsSignInReach, isAwsReachRow } from "./aws-signin-reach";
import { AccessPanel, type AccessLoadState } from "./access-panel";
import { UserDrivesCard } from "./user-drives-card";
import { SignInHelpCard } from "./sign-in-help-card";
import type { AccessResponse } from "../../../lib/types";

// Shared check-row primitives (Review + the Corporate network step).
const CHECK_ICON: Record<SetupCheckStatus, React.ElementType> = {
  ok: CircleCheck,
  warn: AlertTriangle,
  fail: AlertTriangle,
  info: Info,
};
const CHECK_COLOR: Record<SetupCheckStatus, string> = {
  ok: "text-success",
  warn: "text-warning",
  fail: "text-danger",
  info: "text-muted-foreground",
};

export function CheckRow({ check }: { check: SetupCheck }) {
  const Icon = CHECK_ICON[check.status] ?? Info;
  const color = CHECK_COLOR[check.status] ?? "text-muted-foreground";
  const fix = check.fix;
  return (
    <li className="flex items-start gap-2.5 rounded-lg border border-border p-3">
      <Icon className={`mt-0.5 size-4 shrink-0 ${color}`} />
      <div className="min-w-0 flex-1 space-y-0.5">
        <p className="text-sm font-medium text-foreground">{check.label}</p>
        {check.detail && <p className="text-xs text-muted-foreground">{check.detail}</p>}
        {check.status !== "ok" && fix && (
          <p className="text-xs text-muted-foreground">
            <span className="font-medium text-foreground">Fix: </span>
            {fix}
          </p>
        )}
      </div>
    </li>
  );
}

// Review step — the consolidated readiness rollup (its own step, before Launch).
// Every cross-cutting check grouped by whether it BLOCKS the install first,
// then by status within that (grade stays visible as the row's own chip), plus
// the permanent "About this host" facts, spanning steps 2–7 as a single honest
// go/no-go view.

// Distinct from "Worth a look" (non-blocking fail
// or warn): nothing here is wrong, there's just a fix available for something
// that was never required.
const REVIEW_GROUP_OPTIONAL = "Optional — not blocking";

// #213 — the two optional lists Review names apart, per the approved
// prototype's reviewStep(): "Optional setup" (CONFIG_STEPS — real
// configuration that blocks nothing) and "Demos" (the catalog's egress +
// secrets sections — walk-throughs that change nothing). One shared running
// number across both, matching the mock's own `var n = 0` shared by both
// `list()` calls.
function OptionalWorkLists({ status, onJump }: { status: SetupStatus; onJump: (id: SetupStepId) => void }) {
  const walkable = new Set(stepOrder(status));
  const demoIds = [...DEMO_EGRESS_IDS, ...DEMO_SECRETS_IDS].filter((id) => walkable.has(id));
  let n = 0;
  const list = (title: string, note: string, items: SetupStepId[]) =>
    items.length > 0 && (
      <section className="space-y-2" key={title}>
        <h3 className="text-sm font-medium text-foreground">{title}</h3>
        <p className="text-xs text-muted-foreground">{note}</p>
        <ul className="space-y-1">
          {items.map((id) => {
            n += 1;
            return (
              <li key={id}>
                <button
                  type="button"
                  onClick={() => onJump(id)}
                  className="flex items-center gap-2 text-sm text-info hover:underline"
                >
                  <span className="w-4 shrink-0 text-xs text-muted-foreground">{n}</span>
                  {STEP_LABEL[id]}
                </button>
              </li>
            );
          })}
        </ul>
      </section>
    );
  return (
    <>
      {list("Optional setup", "Real configuration you may not need yet. None of it blocks a run.", CONFIG_STEPS)}
      {list(
        "Demos",
        `${demoIds.length} short walk-throughs that show a guarantee working. They change nothing.`,
        demoIds,
      )}
    </>
  );
}

export function ReviewStep({
  status,
  readiness,
  onJump,
  // M-6 (QM-8/§4.8): Finish's own offer (setup-screen.tsx's
  // finishSwitchToUser); this step stays presentational, same as every other
  // body in this file. Optional (defaulted to a no-op) so the other
  // step-bodies.test.tsx cases — which render this step without ever
  // touching Finish — need not pass it.
  onSwitchToUser = () => {},
  switchDisabled = false,
}: {
  status: SetupStatus;
  readiness: Readiness;
  onJump: (id: SetupStepId) => void;
  onSwitchToUser?: () => void;
  /** Finish is gated (#214): the switch completes onboarding too, so it waits on the same gate. */
  switchDisabled?: boolean;
}) {
  // Actionable checks (exclude permanent platform facts — those are reference).
  // The AWS sign-in reach rows have a table of their own (aws-signin-reach.tsx).
  const awsReach = status.checks.filter(isAwsReachRow);
  const actionable = status.checks.filter((c) => !c.platform && !isAwsReachRow(c));
  const infoNotes = status.checks.filter((c) => c.platform);
  // Partition on whether a check BLOCKS the install before its grade — a grade
  // alone never gates (setup-gate.ts's setupGateActive reads only `blocking`),
  // so a blocking warn belongs here, not under "Worth a look". Grade still
  // shows as the row's own chip.
  const blockers = actionable.filter((c) => c.blocking === true);
  const nonBlocking = actionable.filter((c) => !c.blocking);
  const warnings = nonBlocking.filter((c) => c.status === "fail" || c.status === "warn");
  // An `info` check with a fix (e.g. the image builder, off by default, with a
  // one-line env var to turn it on) is optional, not done — lumping it under
  // green "Ready" would claim nothing was left to do when there was. Only an
  // `info` check with no fix (a permanent fact about this host) belongs there.
  const optionalNotBlocking = nonBlocking.filter((c) => c.status === "info" && c.fix);
  const ready = nonBlocking.filter((c) => c.status === "ok" || (c.status === "info" && !c.fix));
  const group = (label: string, tone: StepBadge["tone"], checks: SetupCheck[]) =>
    checks.length > 0 && (
      <section className="space-y-2" key={label}>
        <div className="flex items-center gap-2">
          <SectionLabel>{label}</SectionLabel>
          <span
            className={`text-meta font-semibold tabular-nums ${
              tone === "warning" ? "text-warning" : tone === "success" ? "text-success" : "text-muted-foreground"
            }`}
          >
            {checks.length}
          </span>
        </div>
        <ul className="space-y-2">
          {checks.map((c) => (
            <CheckRow key={c.id} check={c} />
          ))}
        </ul>
      </section>
    );

  return (
    <div className="space-y-4">
      {/* M-6 (QM-8/§4.8, modes-b.html): the admin's own model connection and
          first run live in the User view, never here — Finish hands off
          instead of leaving the admin to find the switch themselves. Outline:
          the footer's "Finish setup" is this surface's one affirmative
          action. */}
      <SectionCard title={SETUP.FINISH_TITLE}>
        <p className="mb-3 text-sm text-muted-foreground">{SETUP.FINISH_SWITCH_NOTE}</p>
        <Button variant="outline" size="sm" onClick={onSwitchToUser} disabled={switchDisabled}>
          {SETUP.FINISH_SWITCH}
        </Button>
      </SectionCard>

      {/* #2847: the step's one Re-check is in the layout's header row. */}
      <p className="text-sm leading-relaxed text-muted-foreground">
        Every setup check, in one place.{" "}
        {readiness.ready && readiness.llmReady
          ? "The essentials are ready — you can launch."
          : readiness.ready
            ? "Runs can launch: the barrier is ready. Agent runs also need a model provider; see Optional setup below."
            : "Not everything a first run needs is ready yet — review what's left."}
      </p>

      {group("Blocking", "warning", blockers)}
      {group("Worth a look", "neutral", warnings)}
      {group(REVIEW_GROUP_OPTIONAL, "neutral", optionalNotBlocking)}
      {group("Ready", "success", ready)}
      <AwsSignInReach rows={awsReach} />

      {/* #213 — the optional work, named as optional and listed after the
          required steps rather than counted alongside them: three real
          configuration steps that block nothing. Numbered continuously
          (1..N), matching the prototype's reviewStep(). M-6 (D5) retired the
          second, "Demos" list here — OptionalWorkLists' own demoIds always
          reads empty now (stepOrder walks none), left in place rather than
          deleted so a future demo that genuinely belongs in the funnel again
          doesn't have to reinvent this list. */}
      <OptionalWorkLists status={status} onJump={onJump} />

      {infoNotes.length > 0 && (
        <section className="space-y-2">
          <SectionLabel>About this host</SectionLabel>
          {/* A platform note that also carries a fix is not "nothing to
              set up" — CheckRow renders its Fix line regardless of this
              sentence, so the sentence must not contradict it. */}
          {!infoNotes.some((c) => c.fix) && (
            <p className="text-xs text-muted-foreground">
              Permanent facts about this machine — nothing to set up, just good to know.
            </p>
          )}
          <ul className="space-y-2">
            {infoNotes.map((c) => (
              <CheckRow key={c.id} check={c} />
            ))}
          </ul>
        </section>
      )}

      <p className="text-xs text-muted-foreground">
        Something needs a fix?{" "}
        <button
          type="button"
          onClick={() => onJump("environment")}
          className="font-medium text-primary hover:underline"
        >
          Back to the first step
        </button>
        , or jump straight to any step from the phase rail — Review only summarizes; each
        item is fixed on its own step.
      </p>
    </div>
  );
}

// SiteConfig writes: one owner (V2). The orchestrator (setup-screen) holds the
// fetched doc and hands each writing surface `siteConfig` + `reloadSiteConfig`/
// `saveSiteConfig`. Every such surface must re-GET (reloadSiteConfig()) in a
// mount effect, on entry, before any save — the PUT is a shallow merge on top
// of the current doc, so a copy that's gone stale since another step's edit
// would otherwise silently clobber it.
//
// This hook is that prologue plus a `saving` flag around each write, written
// once so the guard can't drift between copies. `mutate` PUTs via the
// orchestrator-owned saveSiteConfig and reports failure as `false` — toasting
// the server's reason — so a caller only commits its own local field state once
// the PUT actually lands. Sole remaining consumer: corp-network-step.tsx.
export function useSiteConfigStep(
  reloadSiteConfig: () => Promise<void>,
  saveSiteConfig: (next: SiteConfig) => Promise<void>,
) {
  const [saving, setSaving] = React.useState(false);

  React.useEffect(() => {
    void reloadSiteConfig();
    // eslint-disable-next-line react-hooks/exhaustive-deps -- mount-once prologue by design (see doc comment above); reloadSiteConfig's identity rides adminReads and must not re-fire this on that account
  }, []);

  const mutate = async (next: SiteConfig, errorMessage: string): Promise<boolean> => {
    setSaving(true);
    try {
      await saveSiteConfig(next);
      return true;
    } catch (e) {
      toast.error(errorMessage, { description: getErrorMessage(e) });
      return false;
    } finally {
      setSaving(false);
    }
  };

  return { saving, mutate };
}

// Workspaces step — "Your work". Onboarding a workspace is recommended, not
// required: a run's ephemeral path still launches with none. A simple list of
// what's onboarded already, plus the same one-shot AddWorkspaceDialog
// /workspaces uses (workspaces.tsx) — no wizard, no resume/edit flow:
// "onboarding is a convenience, not a gate" (add-workspace-dialog.tsx).
export function WorkspacesStep({
  workspaces,
  loading,
  error = false,
  onReload,
}: {
  workspaces: Workspace[];
  loading: boolean;
  /** The list read failed: say so, instead of reading as "none onboarded yet". */
  error?: boolean;
  onReload: () => void;
}) {
  // Onboarding is a workspace write — operator-only (see http.go).
  const operator = useOperator();
  const [addOpen, setAddOpen] = React.useState(false);

  return (
    <div className="space-y-4">
      <p className="text-sm leading-relaxed text-muted-foreground">
        A workspace brings your directories &amp; repos and a base image together — that combination is
        what a run attaches, never a raw host path (ephemeral scratch works too, so a task that needs
        no repo can still run).
        {!operator && ` ${OPERATOR_ONLY_REASON}`}
      </p>

      {loading ? (
        <p className="text-sm text-muted-foreground">Loading workspaces…</p>
      ) : error ? (
        <div className="rounded-xl border border-dashed border-border p-6 text-center">
          <p className="text-sm text-muted-foreground">Couldn&apos;t load workspaces.</p>
          <div className="mt-3 flex flex-wrap items-center justify-center gap-2">
            <Button variant="outline" onClick={() => onReload()}>
              Retry
            </Button>
            <Button onClick={() => setAddOpen(true)} disabled={!operator}>
              <Plus className="size-4" /> Add workspace
            </Button>
          </div>
        </div>
      ) : workspaces.length === 0 ? (
        <div className="rounded-xl border border-dashed border-border p-6 text-center">
          <p className="text-sm text-muted-foreground">No workspaces onboarded yet.</p>
          <Button className="mt-3" onClick={() => setAddOpen(true)} disabled={!operator}>
            <Plus className="size-4" /> Onboard your first workspace
          </Button>
        </div>
      ) : (
        <>
          <ul className="space-y-2">
            {workspaces.map((w) => (
              <li key={w.id} className="flex items-center gap-3 rounded-lg border border-border p-3">
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-sm font-medium text-foreground">{w.name}</span>
                  <span className="block truncate font-mono text-xs text-muted-foreground">
                    {sourceSubLine(w)}
                  </span>
                </span>
                <Chip tone={statusTone(w.status).tone} dot>
                  {statusWord(w.status)}
                </Chip>
              </li>
            ))}
          </ul>
          <Button variant="outline" size="sm" onClick={() => setAddOpen(true)} disabled={!operator}>
            <Plus className="size-4" /> Add workspace
          </Button>
        </>
      )}

      {/* Persistent storage is not a workspace and gets no step of its own
          (nothing later in the funnel fails without one) — it gets this card,
          under the list, super-only. Same component as Settings' fifth card. */}
      <UserDrivesCard />

      {addOpen && (
        <AddWorkspaceDialog
          existingNames={workspaces.map((w) => w.name)}
          onClose={() => setAddOpen(false)}
          onCreated={onReload}
        />
      )}
    </div>
  );
}

// People step — "Who can sign in". A pure explainer, done on arrival
// (steps.ts's stepDone.people): single-user (one admin credential, no
// per-person identity) vs multi-user (SSO, role-mapped admins/members). Zero
// teal here — the footer's Next is the surface's one affirmative action, so
// every button in this body is `outline`.
export function DeploymentStep({
  status,
  access,
  accessState,
  onReloadAccess,
}: {
  status: SetupStatus;
  // The role-mappings acting surface's data (0.7 SSO Phase 3) — undefined on
  // the single-user branch, which never reads them. See AccessPanel's own
  // header comment for why the orchestrator, not this component, owns the
  // GET /access fetch.
  access?: AccessResponse | null;
  accessState?: AccessLoadState;
  onReloadAccess?: () => void;
}) {
  // 0.8.6 ppl-p2: the one-line pointer to the admin People page, in both modes.
  const managePeopleLink = (
    <p className="mt-2 text-xs">
      <Link to="/admin/people" className="text-info hover:underline">
        {PEOPLE_PAGE.SETUP_LINK}
      </Link>
    </p>
  );
  if (deploymentMode(status) === "single-user") {
    // Only token mode has "the token the installer printed"; local AND the
    // (currently unreachable) disabled mode are both no-sign-in consoles.
    const lede = status.auth.mode === "token" ? PT.SINGLE_USER_LEDE_TOKEN : PT.SINGLE_USER_LEDE_LOCAL;
    return (
      <div className="space-y-4">
        <div className="flex items-start gap-2">
          <Chip tone="neutral">{PT.SINGLE_USER_CHIP}</Chip>
          <p className="text-sm text-muted-foreground">{lede}</p>
        </div>
        {/* No card title: the step heading above already reads "Who can sign in". */}
        <SectionCard>
          <p className="text-sm text-muted-foreground">{PT.SINGLE_USER_BODY}</p>
          <p className="mt-3 text-xs text-muted-foreground">
            {PT.SINGLE_USER_SSO_NOTE_PREFIX}
            <a
              href={PT.SINGLE_USER_SSO_NOTE_URL}
              target="_blank"
              rel="noopener noreferrer"
              className="text-info hover:underline"
            >
              {PT.SINGLE_USER_SSO_NOTE_DOC}
            </a>
            {PT.SINGLE_USER_SSO_NOTE_SUFFIX}
          </p>
          {managePeopleLink}
        </SectionCard>
      </div>
    );
  }

  return (
    <div className="space-y-4">
      <div className="flex items-start gap-2">
        <Chip tone="neutral">{PT.MULTI_USER_CHIP}</Chip>
        <p className="text-sm text-muted-foreground">{PT.MULTI_USER_LEDE}</p>
      </div>
      <SectionCard>
        <div className="flex flex-wrap items-center justify-between gap-2">
          <p className="text-sm text-muted-foreground">
            {PT.MULTI_USER_ROLES_PREFIX}
            <span className="font-mono">{PT.MULTI_USER_ROLES_VAR}</span>
            {PT.MULTI_USER_ROLES_SUFFIX}
          </p>
          {accessState === "sso_unavailable" ? (
            <Chip tone="warning" dot>
              {PT.MULTI_USER_SSO_DOWN_CHIP}
            </Chip>
          ) : (
            <Chip tone="success" dot>
              {access?.provider ? `${PT.MULTI_USER_SSO_CHIP} · ${access.provider}` : PT.MULTI_USER_SSO_CHIP}
            </Chip>
          )}
        </div>
        <div className="my-3 border-t border-border" />
        <p className="text-sm text-muted-foreground">
          <span className="font-medium text-foreground">{PT.MULTI_USER_ADMINS_LABEL}</span>
          {PT.MULTI_USER_ADMINS_BODY}
        </p>
        <p className="mt-2 text-sm text-muted-foreground">
          <span className="font-medium text-foreground">{PT.MULTI_USER_MEMBERS_LABEL}</span>
          {PT.MULTI_USER_MEMBERS_BODY}
        </p>
        <div className="mt-3 flex items-center gap-2">
          <Button asChild variant="outline" size="sm">
            <Link to="/admin/permissions">{PT.MULTI_USER_PERMISSIONS_ACTION}</Link>
          </Button>
          <span className="text-xs text-muted-foreground">{PT.MULTI_USER_PERMISSIONS_HINT}</span>
        </div>
        {managePeopleLink}
      </SectionCard>

      {/* §6: role mappings table + add form + Defaults, then the preview panel,
          then the IdP-duties note — all inside AccessPanel, mounted AFTER the
          existing Admins/Members card above (unchanged). accessState/onReloadAccess
          are only undefined for a caller that hasn't wired the fetch yet (e.g. an
          older test render) — default to a benign loading state rather than crash. */}
      <AccessPanel
        access={access ?? null}
        state={accessState ?? "loading"}
        onReload={onReloadAccess ?? (() => {})}
      />
      {/* #484 — under Role mappings: what a refused person is told to do. */}
      <SignInHelpCard />
    </div>
  );
}

// Review is the last step; the top bar's New run button is the one real
// launch point. A step showing an example task against an unspecified
// workspace would be fiction, not guidance.
