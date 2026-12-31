/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Review with its Launch wired: Launch opens the Name dialog, and a create lands
// on Launched, carrying the run it made so the screen can show it at once.

import * as React from "react";
import { useNavigate } from "react-router-dom";
import { toast } from "../../../../lib/account-toasts";
import { useRequestLeave } from "../../../../lib/use-unsaved-guard";
import type { CreateRunResult } from "../../../../lib/types/run-create";
import { RUN_SCHEDULE } from "../../../wardyn/copy/run-schedules";
import { useRequestIdentity } from "../../../wardyn/operator-context";
import { newRunHref } from "../draft/new-run-url";
import { useNewRunDispatch, useNewRunDraft, useNewRunPendingLaunch, type LaunchedState, type NewRunScreenProps } from "../new-run-route";
import { useDriveCatalogue } from "../steps/files/file-sources";
import { ReviewScreen } from "../review/review-screen";
import { NameRunDialog } from "./name-run-dialog";

export function ReviewWithLaunch(props: NewRunScreenProps) {
  const [naming, setNaming] = React.useState(false);
  const navigate = useNavigate();
  const pending = useNewRunPendingLaunch();
  const { principal } = useRequestIdentity();
  const draft = useNewRunDraft();
  const dispatch = useNewRunDispatch();
  const { catalogue } = useDriveCatalogue(draft.intent.runner_pool_id);
  // A schedule answers the Review that sent it, which may be gone: the dialog to close is the one on screen now.
  React.useEffect(() => {
    pending.dismiss.current = () => setNaming(false);
    return () => void (pending.dismiss.current = null);
  }, [pending.dismiss]);
  // A catalogue still loading, or that failed, is unknown, not "no drives": pass nothing then.
  const ownDriveIds = React.useMemo(() => (catalogue ? new Set(catalogue.drives.filter((d) => d.owned).map((d) => d.id)) : undefined), [catalogue]);
  const requestLeave = useRequestLeave();
  const created = (result: CreateRunResult, edited: boolean) => {
    const state: LaunchedState = { created: result, owner: principal, ...(edited && { keepDraft: true }) };
    void navigate(newRunHref({ screen: "launched", runId: result.id }), { state });
  };
  // A schedule is done with the draft, as a launch is: what was typed does not come back. Edits made while it was
  // out are asked about before they go. The schedule is announced first and the dialog closed, so staying neither
  // reads as "nothing was made" nor leaves Create schedule ready to make a second one.
  const scheduled = (edited: boolean) => {
    const leave = () => {
      dispatch({ type: "reset", owner: draft.owner });
      void navigate("/runs/schedules");
    };
    if (!edited) return leave();
    pending.dismiss.current?.();
    toast.success(RUN_SCHEDULE.CREATED, { duration: Infinity, closeButton: true, action: { label: RUN_SCHEDULE.LINK, onClick: () => requestLeave(leave) } });
    requestLeave(leave);
  };
  return (
    <>
      <ReviewScreen {...props} ownDriveIds={ownDriveIds} driveCatalogue={catalogue} onLaunch={() => setNaming(true)} />
      {naming && <NameRunDialog open onOpenChange={setNaming} onCreated={created} onScheduled={scheduled} pending={pending} go={props.go} />}
    </>
  );
}
