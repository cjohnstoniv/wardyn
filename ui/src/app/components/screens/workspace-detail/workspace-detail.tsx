/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The addressable hub at /workspaces/:id. Three cards: Recorded sessions
// (RecordPane — Record Mode, untouched), Allowed hosts, and Denied hosts
// (the only console surface for undoing a `deny · always` decision). A
// workspace is usable the instant it's created (POST /workspaces already
// accepts {name, sources[], base_image?}), so this page no longer surfaces
// scan/build machinery at all — Stage 2 stops calling those endpoints.
import * as React from "react";
import { useQuery } from "@tanstack/react-query";
import { Link, useNavigate, useParams } from "react-router-dom";
import { AlertTriangle, ChevronRight, Laptop, Trash2 } from "lucide-react";
import { accountToast, signInGeneration } from "../../../lib/account-toasts";
import type { ConfinementClass, Workspace } from "../../../lib/types";
import { workspaces as workspacesApi } from "../../../lib/api/workspaces";
import { getExpectedPrincipal, waitEnded } from "../../../lib/api/core";
import { END_RESULT_UNKNOWN } from "../../wardyn/copy/run-lifetime";
import { setup as setupApi } from "../../../lib/api/setup";
import { runs as runsApi } from "../../../lib/api/runs";
import { getErrorMessage } from "../../../lib/format";
import { EGRESS } from "../../wardyn/copy";
import { queryClient } from "../../../lib/query-client";
import { usePoll } from "../../../lib/use-poll";
import { hasLlmPath } from "../../../lib/readiness";
import { FOLDER_RUNNER, WORKSPACE_DETAIL_EXTRA as WORKSPACE_COPY_EXTRA } from "../../../lib/workspace-copy";
import { AVAILABILITY } from "../../../lib/availability-copy";
import { useMyCapabilities } from "../../../lib/capabilities";
import { DENIED } from "../../../lib/permissions-copy";
import { Button } from "../../ui/button";
import { AvailabilityControl } from "../../wardyn/availability-control";
import { CopyButton } from "../../wardyn/copy-button";
import { ConfirmEgressDialog } from "../../wardyn/confirm-egress-dialog";
import { useShellSetupStatus } from "../../wardyn/model-access-context";
import { OPERATOR_ONLY_REASON } from "../../wardyn/copy";
import { DeleteConfirmDialog } from "../../wardyn/delete-confirm-dialog";
import { EmptyState, ErrorState, failureSentence, TableSkeleton } from "../../wardyn/states";
import { useCanMutate, useOperator, useSecurityOperator } from "../../wardyn/operator-context";
import { KIND_META, kindMetaOf, workspaceImage } from "../workspaces";
import { compositionSummary, resolvedModelProviders, sourceRunnerLabel, staleRunnerSource, workspaceModelProviderUnavailable, workspaceRunnerRefusal, workspaceUnavailableToCaller } from "../new-run-flow/checks/workspace-availability";
import { ProfileReview } from "../profile-review";
import { llmCredLabel, WorkspaceLLMCredDialog } from "../workspace-llm-cred";
import { DetailSectionCard } from "./section-card";
import { AllowedHostsCard } from "./allowed-hosts-card";
import { DeniedHostsCard } from "./denied-hosts-card";
import { RecordPane } from "./record-pane";
import { cleanVerdictMayMove, isRecording, newEgressHosts, sessionKeyOf } from "./session-helpers";
import { PageContainer } from "../../wardyn/page-container";
import { Notice } from "../../wardyn/notice";

const POLL_MS = 2500;

// The header's muted mono line — kind · source[ · ref], e.g. "repo ·
// github.com/acme/api · main". Distinct from sourceSubLine (the list's own
// Source column): this line always names the kind up front, matching the
// approved mock verbatim for a repo (`repo · github.com/acme/api · main`).
function detailSourceLine(ws: Workspace): string {
  // A multi-source workspace leaves the derived kind/source mirror empty; the list's own summary names it.
  const multi = compositionSummary(ws);
  if (multi) return multi;
  if (!ws.source) return "empty — discarded after the run";
  const kindLabel = kindMetaOf(ws.kind)?.label ?? ws.kind;
  return ws.kind === "repo" && ws.ref ? `${kindLabel} · ${ws.source} · ${ws.ref}` : `${kindLabel} · ${ws.source}`;
}

// The image row's mono value + blurb, per CANON-STRINGS.md's three variants.
// Only the devcontainer copy is captured verbatim there ("Built as written —
// we don't modify it."); the other two are written to match its tone since
// the mock didn't capture them.
function imageRow(ws: Workspace): { mono: string; blurb: string; rebuildable: boolean } {
  const image = workspaceImage(ws);
  if (image.kind === "devcontainer") {
    const repoSuffix = ws.kind === "repo" ? ` (this repo${ws.ref ? `, @${ws.ref}` : ""})` : "";
    return { mono: `.devcontainer/devcontainer.json${repoSuffix}`, blurb: "Built as written — we don't modify it.", rebuildable: true };
  }
  if (image.kind === "ref") {
    return { mono: image.label, blurb: "Pinned — Wardyn pulls this image exactly as given.", rebuildable: false };
  }
  return { mono: "standard sandbox image", blurb: "Wardyn's baseline container — no project-specific build.", rebuildable: false };
}

// The screen's whole lifetime (an open confirmation, a write still outstanding, the loaded row) belongs to one
// workspace: the router reuses this element when only the :id changes, so the key remounts it per workspace.
export function WorkspaceDetailScreen() {
  const { id = "" } = useParams();
  return <WorkspaceDetail key={id} id={id} />;
}

function WorkspaceDetail({ id }: { id: string }) {
  const navigate = useNavigate();
  // False once this workspace's screen is gone, so a write that was already out reports where it landed and
  // starts nothing further (the confirmed replay) against a workspace the operator has left.
  const onScreen = React.useRef(true);
  React.useEffect(() => {
    onScreen.current = true;
    return () => {
      onScreen.current = false;
    };
  }, []);

  // One key per workspace: a new id is a new read, so the screen shows loading and never the previous workspace.
  const queryKey = ["workspace", id];
  const key = JSON.stringify(queryKey);
  const q = useQuery({ queryKey, queryFn: async () => (await workspacesApi.getWorkspace(id)) ?? null, enabled: !!id }, queryClient);
  const ws = q.data;
  // A mutation's answer is the workspace as it is now: it replaces the cached read with no second request.
  const setWs = React.useCallback((w: Workspace | null) => queryClient.setQueryData(["workspace", id], w), [id]);
  // The last failure stays on screen while a re-read of the same workspace is in flight; only an answer replaces it.
  const [held, setHeld] = React.useState<{ key: string; error: unknown } | null>(null);
  const [heldFor, setHeldFor] = React.useState(key);
  if (heldFor !== key) {
    setHeldFor(key);
    setHeld(null);
  }
  React.useEffect(() => {
    if (q.isSuccess) setHeld(null);
    else if (q.isError) setHeld({ key, error: q.error });
  }, [q.isSuccess, q.isError, q.error, key]);
  const err = q.isError ? q.error : held?.key === key ? held.error : null;
  const [retrying, setRetrying] = React.useState<string | null>(null);
  const { refetch } = q;
  const retry = React.useCallback(() => {
    setRetrying(key);
    void queryClient
      .cancelQueries({ queryKey: ["workspace", id], exact: true })
      .then(() => refetch())
      .finally(() => setRetrying(null));
  }, [key, id, refetch]);
  // X3-F2 / F5-F1: Delete (DELETE /workspaces/{id}) and Rebuild (POST
  // /workspaces/{id}/build) are classOwner server-side — a member may act on a
  // workspace THEY created. The predicate is the row's owner, not the caller's
  // tier, and it fails closed on an absent owner or an unresolved /me. Every
  // OTHER control on this page keeps its own (security/operator) gate.
  const canMutate = useCanMutate(ws?.owned_by);
  const securityOperator = useSecurityOperator();
  // #922 (UT-7c), the person side: an admin is exempt from every capability
  // (capabilities.ts's own fail-open doctrine), so this never asks for one —
  // useMyCapabilities' own `enabled` gate.
  const operator = useOperator();
  const caps = useMyCapabilities(!operator);
  const { status: shellStatus } = useShellSetupStatus();
  const status: "loading" | "error" | "ready" = retrying === key ? "loading" : q.data !== undefined ? "ready" : err !== null ? "error" : "loading";
  const loadMessage = err !== null ? failureSentence(err) : undefined;
  // F6-F3 (site 2): `null` means "don't know yet" (setup status unreachable),
  // distinct from a REAL false — the member-getting-started.tsx idiom.
  const [llmReady, setLlmReady] = React.useState<boolean | null>(null);
  // The runner's declared confinement classes — RecordPane keys its open-egress
  // banner's tier line off the STRONGEST of these (what a recording actually
  // launches under, workspace_run.go's bestClass) rather than the operator's
  // New-Run default, which once printed "Fence" under a Vault capture.
  const [hostClasses, setHostClasses] = React.useState<ConfinementClass[] | null>(null);
  const [rebuilding, setRebuilding] = React.useState(false);
  const [confirmDelete, setConfirmDelete] = React.useState(false);
  const [changingProvider, setChangingProvider] = React.useState(false);

  React.useEffect(() => {
    setupApi
      .getSetupStatus()
      .then((s) => {
        // F6-F3 (site 2): getSetupStatus() degrades to the synthetic
        // READY_FALLBACK (unreachable:true) on any non-401 failure, and
        // hasLlmPath(READY_FALLBACK) is always false — `unreachable` is
        // checked first so a daemon that simply never answered doesn't read
        // as "no model provider configured".
        //
        // M-6/QM-10 known gap (not verified at runtime): hasLlmPath(s) is the
        // DEPLOYMENT's model path, not this caller's own connection.
        // ModelAccessNote's Admin-view branch (record-pane-chips.tsx) reads
        // this same value as `modelReady`, i.e. "is MY connection
        // configured" — so it can show the "connect your own" line when the
        // real gap is a missing deployment provider, and stay silent when
        // only the admin's own connection (status.model_access, the field
        // member-getting-started.tsx's "Your model key" section keys on) is
        // what's missing. Stays deployment-level until MP wires the admin's
        // own model_access into this pane — do not "fix" this by swapping in
        // status.model_access without first confirming it answers the
        // ADMIN's own state, not a member's, for an Admin-view caller.
        setLlmReady(s.unreachable ? null : hasLlmPath(s));
        setHostClasses(s.runner?.confinement_classes ?? null);
      })
      .catch(() => {
        /* unknown stays unknown — never claim a missing model path on a blip */
      });
  }, []);

  // Poll while a session (open record / confined replay) is in-flight
  // server-side, so the page reflects it without a manual refresh, and for a
  // while after a confined replay is stamped clean, which the server can still
  // take back (cleanVerdictMayMove) — paused otherwise so a settled workspace
  // isn't polled forever.
  const inFlight = !!ws && (isRecording(ws) || cleanVerdictMayMove(ws, Date.now()));
  usePoll(() => q.refetch({ cancelRefetch: false }), POLL_MS, !(id && inFlight));

  // A build the server reports as running is followed to its end, so the page can say how it ended and a second
  // click cannot read as a second start. Unreadable is its own state: the build's outcome is not known.
  const [following, setFollowing] = React.useState(false);
  // When the build being followed started: "Rebuilt" is said only for an image built at or after it.
  const [followStart, setFollowStart] = React.useState<string | undefined>();
  const [statusUnreadable, setStatusUnreadable] = React.useState(false);
  // The sign-in the followed build belongs to, taken when the follow starts: its notices are that sign-in's, so a
  // poll that lands after sign-out (the page stays mounted while the sign-out waits) posts nothing.
  const followUnder = React.useRef(signInGeneration());
  const followBuild = () =>
    workspacesApi
      .getWorkspaceBuild(id)
      .then((b) => {
        if (!onScreen.current) return;
        setStatusUnreadable(false);
        if (b.state === "building") return;
        setFollowing(false);
        const name = ws?.name ?? id;
        const under = followUnder.current;
        if (b.state === "failed") accountToast("error", WORKSPACE_COPY_EXTRA.REBUILD_FAILED(name), under, { description: b.detail });
        else if (b.state === "done") {
          if (followStart && b.record?.built_at && Date.parse(b.record.built_at) >= Date.parse(followStart)) accountToast("success", WORKSPACE_COPY_EXTRA.REBUILT(name), under);
          else accountToast("info", WORKSPACE_COPY_EXTRA.REBUILD_ENDED_UNMATCHED(name), under);
        }
        else accountToast("warning", `"${name}" was not rebuilt.`, under, { description: b.detail });
        void q.refetch();
      })
      .catch(() => {
        if (onScreen.current) setStatusUnreadable(true);
      });
  usePoll(followBuild, POLL_MS, !following);
  // A page opened while a build runs follows it too: the click that started it may be on an earlier page. A failed
  // read changes nothing; the page's own query reports an unreachable server.
  React.useEffect(() => {
    const startedUnder = signInGeneration();
    void (async () => {
      try {
        const b = await workspacesApi.getWorkspaceBuild(id);
        if (!onScreen.current || b.state !== "building" || startedUnder !== signInGeneration()) return;
        followUnder.current = startedUnder;
        setFollowStart(b.started_at);
        setFollowing(true);
      } catch {
        // unchanged
      }
    })();
  }, [id]);

  // A notice about a write that was out for this workspace names it once the operator has moved to another, so a
  // failure on one is never read as the other's.
  const forWorkspace = (said: string): string => (onScreen.current || !ws ? said : `${said} on "${ws.name}"`);

  const rebuild = async () => {
    if (!ws) return;
    const startedUnder = signInGeneration();
    setRebuilding(true);
    try {
      // The toast says what the server did: a 200 done or nothing_to_build
      // built nothing, and none means this server has no image builder.
      const res = await workspacesApi.buildWorkspace(ws.id, true);
      if (res.state === "building") {
        accountToast("info", WORKSPACE_COPY_EXTRA.REBUILD_IN_PROGRESS + ` for "${ws.name}"`, startedUnder);
        setFollowStart(res.started_at);
        followUnder.current = startedUnder;
        setFollowing(true);
      } else if (res.state === "done" || res.state === "nothing_to_build") accountToast("info", `Nothing to rebuild for "${ws.name}".`, startedUnder, { description: res.detail });
      else if (res.state === "none") accountToast("warning", `"${ws.name}" was not rebuilt.`, startedUnder, { description: res.detail });
      else accountToast("error", forWorkspace("Failed to start the rebuild"), startedUnder, { description: res.detail });
      void q.refetch();
    } catch (e) {
      accountToast("error", forWorkspace("Failed to start the rebuild"), startedUnder, { description: getErrorMessage(e) });
    } finally {
      setRebuilding(false);
    }
  };

  // ---------------- sessions (record / confined replay) ----------------
  const [recordBusyTask, setRecordBusyTask] = React.useState<string | null>(null);
  const [recordNotice, setRecordNotice] = React.useState<{ status: number; detail?: string; reason?: string } | null>(null);
  // The launch's own warnings (open-egress exfiltration window on weak
  // confinement, the masking caveat) + its REAL confinement class — the
  // server's own facts about THIS launch, never dropped and never guessed
  // from the operator's persisted default tier.
  const [recordLaunch, setRecordLaunch] = React.useState<{ warnings?: string[]; confinementClass?: string } | null>(null);
  const [profileRunId, setProfileRunId] = React.useState<string | null>(null);
  const [profileName, setProfileName] = React.useState<string | undefined>(undefined);
  const [pendingConfirm, setPendingConfirm] = React.useState<{
    hosts: string[];
    selectable?: boolean;
    // Receives what the dialog actually approved (the checked subset when
    // selectable), never the full list it was opened with.
    run: (approved: string[]) => void;
  } | null>(null);

  const doRecord = async (name: string, confined: boolean, startedUnder = signInGeneration()) => {
    if (!ws) return;
    setRecordBusyTask((confined ? "verify:" : "") + sessionKeyOf(name));
    setRecordNotice(null);
    setRecordLaunch(null);
    try {
      const r = await workspacesApi.recordTask(ws.id, name, confined);
      if (!r.ok) {
        setRecordNotice({ status: r.status, detail: r.detail, reason: r.reason });
      } else {
        setRecordLaunch({ warnings: r.warnings, confinementClass: r.confinement_class });
      }
      void q.refetch();
    } catch (e) {
      accountToast("error", forWorkspace(confined ? "Confined replay failed to start" : "Recording failed to start"), startedUnder, {
        description: getErrorMessage(e),
      });
    } finally {
      setRecordBusyTask(null);
    }
  };

  // "Done" on either an open recording or a confined replay — the backend
  // captures on termination either way; the poll above picks up the result.
  // No unmount-time kill anywhere in this screen: a session survives
  // navigation — stop it explicitly from here or Runs.
  const doneRecording = async (runId: string) => {
    const startedUnder = signInGeneration();
    try {
      await runsApi.killRun(runId);
      void q.refetch();
    } catch (e) {
      // No answer is not a failure: the session may be stopping. Say so and read again.
      if (waitEnded(e)) {
        accountToast("info", forWorkspace(END_RESULT_UNKNOWN), startedUnder);
        void q.refetch();
      } else accountToast("error", forWorkspace("Failed to stop the session"), startedUnder, { description: getErrorMessage(e) });
    }
  };

  // `hosts` is the subset the confirm dialog's checkboxes actually approved —
  // the server validates every one against the recording's promotable set
  // (record.go's handlePromoteRecordEgress): a model provider row's host is
  // skipped (and named back in the toast), any other host outside it is rejected. No 404
  // fallback: the console ships baked into the server image, so there is no
  // version-skew window, and the retired fallback re-approved the FULL
  // observed union — every host the operator just unchecked included.
  const promoteEgress = async (taskKey: string, hosts: string[]) => {
    if (!ws) return;
    const startedUnder = signInGeneration();
    try {
      const { skipped_hosts: skipped, ...updated } = await workspacesApi.promoteRecordEgress(ws.id, taskKey, hosts);
      setWs(updated as Workspace);
      const said = skipped?.length ? EGRESS.PROMOTED_SKIPPED(hosts.length - skipped.length, skipped) : "Approved observed egress";
      accountToast("success", forWorkspace(said), startedUnder);
    } catch (e) {
      accountToast("error", forWorkspace("Failed to promote egress"), startedUnder, { description: getErrorMessage(e) });
    }
  };
  // ONE write for N hosts, onto the REQUIREMENTS lane — the same lane promote
  // itself writes (egress:<host> · required · operator_set), retiring the last
  // ADDITIVE ApprovedEgress writer. Read-modify-write of the workspace's OWN
  // overlay (the PUT is a full replacement); last-write-wins is accepted, same
  // as the lane it replaces.
  //
  // PUT /workspaces/{id}/requirements is registered on operatorOnly, while
  // the pane that offers these controls is gated on the securityOps tier —
  // a different tier. The Approve controls therefore carry their own
  // useOperator gate, in CaughtHosts where they live (F031) — anything that
  // grows a new caller of approveHosts owes the same gate.
  const approveHosts = async (hosts: string[], startedUnder = signInGeneration()) => {
    if (!ws || hosts.length === 0) return;
    // Read before the fresh read below: the write names this person, not whoever signs in while it is out.
    const person = getExpectedPrincipal();
    try {
      // Merge onto the FRESHEST overlay, not the one captured at click time —
      // the confirm dialog can sit open for minutes, and the PUT is a full
      // replacement. Inside the try: a rejected fetch here must not reject
      // the whole call — the guided approve→replay chain void-discards the
      // rejection, so an unhandled one would leave the replay silently never
      // firing, with no toast to say why.
      const fresh = (await workspacesApi.getWorkspace(ws.id).catch(() => null)) ?? ws;
      const next = { ...(fresh.requirements ?? {}) };
      for (const host of hosts) next[`egress:${host}`] = { level: "required", provenance: "operator_set" };
      setWs(await workspacesApi.setRequirements(ws.id, next, person));
      const said = hosts.length === 1 ? `Approved egress to ${hosts[0]}` : `Approved egress to ${hosts.length} hosts`;
      accountToast("success", forWorkspace(said), startedUnder);
      return true;
    } catch (e) {
      accountToast("error", forWorkspace("Failed to approve host"), startedUnder, { description: getErrorMessage(e) });
      return false;
    }
  };
  // Both routed through the SAME untrusted-content confirm the rest of the
  // app uses for egress approval — the host names came from a session's
  // observed traffic, not something the operator typed. `replayName` is the
  // guided loop: once the approval has LANDED, replay that session confined
  // again, so the fresh verdict is measured against the widened set.
  const requestApproveHosts = (hosts: string[], replayName?: string) =>
    setPendingConfirm({
      hosts,
      run: (approved) => {
        // The replay belongs to the sign-in that approved: one that ended since (the page stays mounted while a
        // sign-out waits) starts nothing and posts nothing.
        const startedUnder = signInGeneration();
        void approveHosts(approved, startedUnder).then((ok) => {
          if (ok && replayName && onScreen.current && startedUnder === signInGeneration()) void doRecord(replayName, true, startedUnder);
        });
      },
    });
  const requestPromoteEgress = (taskKey: string) => {
    if (!ws) return;
    setPendingConfirm({
      hosts: newEgressHosts(ws, taskKey, window.location.hostname),
      // Bulk promote is the one flow where the operator picks a SUBSET of what
      // a recording observed — the server's own optional {"hosts":[…]} field.
      selectable: true,
      run: (approved) => void promoteEgress(taskKey, approved),
    });
  };

  // ---------------- render ----------------
  if (status === "loading") {
    return (
      <PageContainer width="form">
        <div className="space-y-4">
          <div className="rounded-xl border border-border bg-card p-5">
            <div className="h-6 w-72 animate-pulse rounded bg-muted" />
            <div className="mt-3 h-4 w-96 animate-pulse rounded bg-muted" />
          </div>
          <div className="rounded-xl border border-border bg-card">
            <TableSkeleton rows={4} cols={2} />
          </div>
        </div>
      </PageContainer>
    );
  }
  if (status === "error") {
    return (
      <PageContainer width="form">
        <div className="rounded-xl border border-border bg-card">
          <ErrorState message={loadMessage} onRetry={retry} />
        </div>
      </PageContainer>
    );
  }
  if (!ws) {
    return (
      <PageContainer width="form">
        <div className="rounded-xl border border-border bg-card">
          <EmptyState
            icon={AlertTriangle}
            title="Workspace not found"
            description="It may have been deleted, or the link is stale."
            action={
              <Button variant="outline" onClick={() => navigate("/workspaces")}>
                Back to Workspaces
              </Button>
            }
          />
        </div>
      </PageContainer>
    );
  }

  const kindMeta = kindMetaOf(ws.kind) ?? KIND_META.local_dir;
  const image = imageRow(ws);
  // #922 (UT-7c, widened by #1267): "Start a run" only NAVIGATES to New Run
  // (it launches nothing itself), so disabling it here costs nothing a member
  // could not already reach a different way — but it is the one place on
  // this page that ever pointed at launching AGAINST this workspace
  // specifically, so it is where the person-side "isn't available to you"
  // consequence belongs. Every arm folds into the SAME generic sentence (see
  // DENIED.WORKSPACE_NOT_AVAILABLE's own doc comment for why none of them
  // ever names the resource): a plain ungranted workspace, a per-value
  // "Available to" restriction, a git-provider pin the caller lacks
  // (available_to_you, #1267/#1250), or a model-provider pin the caller's own
  // filtered list doesn't carry. This page never isAgent-gated the
  // model-provider arm (unlike New Run, it has no run-type context of its
  // own), so `isAgent=true` keeps that unconditional.
  const workspaceUnavailable = workspaceUnavailableToCaller(ws, caps, resolvedModelProviders(shellStatus), true);
  // A folder on a runner that can't run it: shown beside the path, and said once in full under the header.
  const boundSource = (ws.sources ?? []).find((s) => s.type === "local_dir" && s.runner_id);
  const runnerRefusal = workspaceRunnerRefusal(ws);
  const staleState = staleRunnerSource(ws)?.runner_state;
  // The pinned provider's id is not this caller's to see: the server sent provider_unavailable in its place, or (for
  // a non-admin) their own list lacks it. An admin always sees the stored id, so a dead binding can be cleared.
  const providerHidden =
    !!ws.llm_cred?.provider_unavailable || (!operator && workspaceModelProviderUnavailable(ws, resolvedModelProviders(shellStatus)));

  return (
    <PageContainer width="form">
      <div className="mb-4 flex items-center gap-2 text-sm">
        <Link to="/workspaces" className="text-muted-foreground hover:text-foreground hover:underline">
          Workspaces
        </Link>
        <ChevronRight className="size-3.5 text-muted-foreground" aria-hidden />
        <span className="text-foreground">{ws.name}</span>
      </div>

      <div className="rounded-xl border border-border bg-card p-5">
        <div className="flex flex-wrap items-start gap-3">
          <span className="inline-flex size-9 shrink-0 items-center justify-center rounded-lg border border-border text-muted-foreground">
            <kindMeta.Icon className="size-4" />
          </span>
          <div className="min-w-0 flex-1">
            <h1 className="text-page text-foreground">{ws.name}</h1>
            <div className="mt-1 flex flex-wrap items-center gap-1.5">
              <span className="font-mono text-xs text-muted-foreground">{detailSourceLine(ws)}</span>
              {ws.source && (
                <CopyButton
                  text={ws.source}
                  label="Copy source path"
                  iconClassName="size-3"
                  className="size-6 justify-center rounded-md border border-border text-muted-foreground hover:text-foreground"
                />
              )}
              {boundSource?.runner_id && (
                <span className="inline-flex items-center gap-1 rounded-md border border-border px-1.5 py-0.5 text-meta text-muted-foreground">
                  <Laptop className="size-3" aria-hidden />
                  {FOLDER_RUNNER.CHIP(sourceRunnerLabel({ runner_id: boundSource.runner_id, runner_name: boundSource.runner_name }))}
                </span>
              )}
              {staleState && (
                <span className="inline-flex items-center gap-1 rounded-md border border-warning/30 bg-warning-subtle px-1.5 py-0.5 text-meta text-warning">
                  <AlertTriangle className="size-3" aria-hidden />
                  {FOLDER_RUNNER.STATE_CHIP[staleState]}
                </span>
              )}
            </div>
          </div>
          <Button
            size="sm"
            disabled={workspaceUnavailable || !!runnerRefusal}
            title={workspaceUnavailable ? DENIED.WORKSPACE_NOT_AVAILABLE : runnerRefusal}
            onClick={() => navigate("/runs", { state: { openNewRun: true } })}
          >
            Start a run
          </Button>
          <Button
            size="sm"
            variant="ghost"
            className="size-8 p-0 text-danger hover:text-danger"
            disabled={!canMutate}
            title={canMutate ? "Delete this workspace" : undefined}
            aria-label="Delete this workspace"
            onClick={() => setConfirmDelete(true)}
          >
            <Trash2 className="size-4" />
          </Button>
        </div>

        {runnerRefusal && (
          <Notice tone="danger" compact role="alert" className="mt-3">
            {runnerRefusal}
          </Notice>
        )}
        {/* A disabled button that doesn't say why is a dead end (M-ux-6) —
            the same rule New Run's own Launch button follows for its
            `problem` line. */}
        {workspaceUnavailable && (
          <p className="mt-2 text-xs text-muted-foreground">{DENIED.WORKSPACE_NOT_AVAILABLE}</p>
        )}
        {/* The reason is visible text beside the control, never inside the 32px icon button (#2885). */}
        {!canMutate && <p className="mt-2 text-xs text-muted-foreground">{OPERATOR_ONLY_REASON}</p>}

        <div className="mt-3 flex flex-wrap items-center gap-3 rounded-lg border border-border bg-surface-2/60 px-3 py-2.5">
          <div className="min-w-0 flex-1">
            <p className="text-xs text-foreground">
              Image <span className="font-mono">{image.mono}</span>
            </p>
            <p className="mt-0.5 text-meta text-muted-foreground">{image.blurb}</p>
          </div>
          {image.rebuildable && (
            <div className="flex flex-col items-end gap-1">
              <Button size="sm" variant="outline" disabled={!canMutate || rebuilding || following} onClick={() => void rebuild()}>
                Rebuild
              </Button>
              {following && (
                <span role="status" className="text-meta text-muted-foreground">
                  {statusUnreadable ? WORKSPACE_COPY_EXTRA.REBUILD_STATUS_UNREADABLE : WORKSPACE_COPY_EXTRA.REBUILD_IN_PROGRESS}
                </span>
              )}
            </div>
          )}
        </div>

        {/* #2588: the binding is a provider reference, never a credential. Change is the admin flag the dialog
            reads (the server's write is admin-only), not canMutate, which also admits the workspace's owner. */}
        <div className="mt-3 flex flex-wrap items-center gap-3 rounded-lg border border-border bg-surface-2/60 px-3 py-2.5">
          <div className="min-w-0 flex-1">
            <p className="text-xs text-foreground">
              Model provider{" "}
              <span className="font-mono">{providerHidden ? "—" : llmCredLabel(ws.llm_cred, resolvedModelProviders(shellStatus))}</span>
            </p>
            <p className="mt-0.5 text-meta text-muted-foreground">
              {providerHidden
                ? DENIED.WORKSPACE_NOT_AVAILABLE
                : "A run that picks this workspace/container uses this model provider unless it chooses one itself."}
            </p>
          </div>
          <Button size="sm" variant="outline" disabled={!operator} onClick={() => setChangingProvider(true)}>
            Change
          </Button>
        </div>
        {!operator && <p className="mt-1.5 text-xs text-muted-foreground">{OPERATOR_ONLY_REASON}</p>}
      </div>

      <div className="mt-4 flex flex-col gap-4">
        <DetailSectionCard title="Recorded sessions" subtitle={WORKSPACE_COPY_EXTRA.SESSIONS_SUBTITLE}>
          <RecordPane
            ws={ws}
            notice={recordNotice}
            launch={recordLaunch}
            busyTask={recordBusyTask}
            // RecordPane's modelReady is a plain boolean (no "unknown" state
            // of its own) — an unreachable/unknown setup status (llmReady ===
            // null) must not read as a confirmed "no model provider", so only
            // an EXPLICIT false trips the warning.
            modelReady={llmReady !== false}
            hostClasses={hostClasses}
            onRecord={(name) => void doRecord(name, false)}
            onReplayConfined={(name) => void doRecord(name, true)}
            onDoneRecording={(runId) => void doneRecording(runId)}
            onPromoteEgress={requestPromoteEgress}
            onApproveHosts={requestApproveHosts}
            onOpenProfile={(runId, suggested) => {
              setProfileRunId(runId);
              setProfileName(suggested);
            }}
          />
        </DetailSectionCard>

        {/* UT-7b: kind workspace, value = the workspace's own id — one more
            resource editor carrying the §2.6 "Available to" control, wired
            here rather than into the /workspaces list row (a table row has
            no room for it; this detail page is the workspace's editor).
            Security admins and super admins only, like the control itself:
            a person opening their own workspace gets no empty card. */}
        {securityOperator && (
          <DetailSectionCard title={AVAILABILITY.WORKSPACE_CARD_TITLE} subtitle={AVAILABILITY.WORKSPACE_CARD_SUBTITLE}>
            <AvailabilityControl kind="workspace" value={ws.id} />
          </DetailSectionCard>
        )}

        <AllowedHostsCard ws={ws} onWorkspaceUpdated={setWs} />
        <DeniedHostsCard ws={ws} onWorkspaceUpdated={setWs} />
      </div>

      <DeleteConfirmDialog
        name={confirmDelete ? ws.name : null}
        allowed={canMutate}
        entity="workspace"
        description={WORKSPACE_COPY_EXTRA.DELETE_BODY}
        onOpenChange={(o) => !o && setConfirmDelete(false)}
        onDelete={() => workspacesApi.deleteWorkspace(ws.id)}
        // A delete still out when the operator moved to another workspace must not pull them off it.
        onDeleted={() => {
          if (onScreen.current) void navigate("/workspaces");
        }}
      />

      <WorkspaceLLMCredDialog
        workspace={changingProvider ? ws : null}
        onOpenChange={(o) => !o && setChangingProvider(false)}
        onSaved={(w) => {
          setWs(w);
          setChangingProvider(false);
        }}
      />

      <ProfileReview runId={profileRunId} suggestedName={profileName} onClose={() => setProfileRunId(null)} />

      <ConfirmEgressDialog
        workspaceName={ws.name}
        hosts={pendingConfirm?.hosts?.length ? pendingConfirm.hosts : null}
        selectable={pendingConfirm?.selectable}
        onOpenChange={(o) => !o && setPendingConfirm(null)}
        onConfirm={(approved) => {
          const run = pendingConfirm?.run;
          setPendingConfirm(null);
          run?.(approved);
        }}
      />
    </PageContainer>
  );
}
