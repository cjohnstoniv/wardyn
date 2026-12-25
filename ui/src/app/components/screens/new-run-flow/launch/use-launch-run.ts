/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Create from the Name dialog: one request, held to the person who pressed
// Launch. A refusal comes back as its sentence, with the policy it names when it
// names one, for the dialog to show, and goes to `onRefused` so the credential
// doors can open; the dialog and its typed text stay as they were.

import * as React from "react";
import { getAuthGeneration, HttpError, isSignedOutHold } from "../../../../lib/api/core";
import { assistantSessionHeader } from "../../../../lib/api/assistant";
import { runs } from "../../../../lib/api/runs";
import { runSchedules, type NewRunSchedule } from "../../../../lib/api/run-schedules";
import type { CreateRunResult } from "../../../../lib/types/run-create";
import { useDeferredBusy } from "../../../../lib/use-deferred-busy";
import type { DraftIdentity } from "../draft/use-intent-checks";
import type { CreateRunWire } from "../draft/intent-to-wire";
import type { NewRunDraft } from "../draft/run-intent";
import { refusalText } from "./refusal-text";

/**
 * Whether a create is out. It is held by the route, not the dialog or its form: Cancel unmounts the form with
 * the request still pending, and a form that began again, or a Review that was left and came back to, would let a second Launch make a second run.
 */
export interface PendingLaunch {
  inFlight: React.MutableRefObject<boolean>;
  creating: boolean;
  setCreating: (creating: boolean) => void;
  /** The route's draft as it is now (null once it has closed), so an answer can tell whether it was edited after its request left. */
  draft: React.MutableRefObject<NewRunDraft | null>;
  /** Closes the Name dialog of the Review on screen now. */
  dismiss: React.MutableRefObject<(() => void) | null>;
}

/** True while nothing a create sends has changed: the answer may then clear the draft. */
export const unchangedSince = (now: NewRunDraft, sent: NewRunDraft): boolean =>
  now.revision === sent.revision && now.launch === sent.launch && now.schedule === sent.schedule && now.doc === sent.doc &&
  // A size still being typed was not sent either.
  !now.guided.mainDriveEdit;

export function usePendingLaunch(): PendingLaunch {
  const inFlight = React.useRef(false);
  const [creating, setCreating] = React.useState(false);
  const draft = React.useRef<NewRunDraft | null>(null);
  const dismiss = React.useRef<(() => void) | null>(null);
  return { inFlight, creating, setCreating, draft, dismiss };
}

export function useLaunchRun(identity: DraftIdentity, onCreated: (created: CreateRunResult) => void, onRefused: (e: unknown) => void, held?: PendingLaunch) {
  const own = usePendingLaunch();
  const { inFlight, creating, setCreating } = held ?? own;
  const [refusal, setRefusal] = React.useState<string | null>(null);
  const [policy, setPolicy] = React.useState<HttpError["policy"]>();
  const { showSpinner: spinning } = useDeferredBusy(creating);
  const latest = React.useRef({ identity, onCreated, onRefused });
  latest.current = { identity, onCreated, onRefused };
  const mounted = React.useRef(true);
  React.useEffect(() => {
    mounted.current = true;
    return () => {
      mounted.current = false;
    };
  }, []);

  // One request at a time, held to the person who pressed Launch: post answers through `still`, which is false
  // once another person has signed in since.
  const send = async (post: (still: () => boolean) => Promise<void>) => {
    const { principal, resolved, authGeneration } = latest.current.identity;
    if (inFlight.current || !resolved || !principal || authGeneration !== getAuthGeneration() || isSignedOutHold()) return;
    const auth = getAuthGeneration();
    const still = () => latest.current.identity.principal === principal && auth === getAuthGeneration();
    inFlight.current = true;
    setRefusal(null);
    setPolicy(undefined);
    setCreating(true);
    try {
      await post(still);
    } catch (e) {
      if (!still() || !mounted.current) return;
      setRefusal(refusalText(e));
      setPolicy(e instanceof HttpError ? e.policy : undefined);
      latest.current.onRefused(e);
    } finally {
      inFlight.current = false;
      setCreating(false);
    }
  };

  // `assistantSession` is the assistant session the draft came from; with none, the request carries no header.
  const launch = (body: CreateRunWire, assistantSession?: string) =>
    send(async (still) => {
      const session = assistantSession?.trim();
      const created = session ? await runs.createRunWire(body, assistantSessionHeader(session)) : await runs.createRunWire(body);
      // A run that was created is shown even when the dialog is gone; one made for another person never is.
      if (still()) latest.current.onCreated(created);
    });
  // A repeating start: the schedule is made, and the caller moves to the Schedules screen. `assistantSession` names
  // the assistant session the draft came from, so the schedule's create row is marked as drafted.
  const schedule = (body: NewRunSchedule, onScheduled: () => void, assistantSession?: string) =>
    send(async (still) => {
      const session = assistantSession?.trim();
      await (session ? runSchedules.create(body, assistantSessionHeader(session)) : runSchedules.create(body));
      if (still()) onScheduled();
    });

  return { launch, schedule, creating, spinning, refusal, policy };
}
