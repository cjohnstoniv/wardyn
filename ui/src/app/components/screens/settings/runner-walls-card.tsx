/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Walls for the runs that start on one runner: a person's runner in My runner (its owner), an organisation's runner in
// the Runners drawer (an admin or a security admin). One document per runner, replaced whole and versioned. The form is
// the five sections a runner's walls enforce; the card draws nothing while the walls load and where the server serves
// none for this runner (404 runner_not_found, 501), so no empty heading shows.
import * as React from "react";
import { Check } from "lucide-react";
import { HttpError, waitEnded } from "../../../lib/api/core";
import { runnerWalls as api, runnerWallsAbsent } from "../../../lib/api/runner-walls";
import { sectionOfRefusal, type FormSection } from "../../../lib/wall-preset-words";
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "../../ui/alert-dialog";
import { Button, buttonVariants } from "../../ui/button";
import { YOUR_WALLS as T } from "../../wardyn/copy/personal-walls";
import { RUNNER_WALLS as R } from "../../wardyn/copy/runner-walls";
import { WALL_PRESETS } from "../../wardyn/copy/wall-presets";
import { formBlocked, toForm, toSpec, WallsForm, type Form } from "./walls-form";

// What a runner's walls enforce (internal/api/runner_walls.go): nothing else can be set, so nothing else is drawn.
const SECTIONS: readonly FormSection[] = ["never", "clipboard", "credentials", "pushes", "recording"];

export function RunnerWallsCard({ runnerId, org }: { runnerId: string; org: boolean }) {
  const [state, setState] = React.useState<"loading" | "absent" | "error" | "ready">("loading");
  const [form, setForm] = React.useState<Form>(() => toForm({}));
  // The version the server holds (0: none saved): a write names it, and the server refuses it when it has moved on.
  const [version, setVersion] = React.useState(0);
  const [busy, setBusy] = React.useState(false);
  const [saved, setSaved] = React.useState(false);
  // A refusal the server words, in one alert line (the sentence only); a changed-since-read one also offers Reload.
  const [refusal, setRefusal] = React.useState<{ message: string; conflict: boolean } | null>(null);
  const [sectionErrors, setSectionErrors] = React.useState<Partial<Record<FormSection, string>>>({});
  const [confirmingRemove, setConfirmingRemove] = React.useState(false);
  const generation = React.useRef(0);

  // One read replaces the form, the version and every line the last answer left. A newer read supersedes an older one.
  const read = React.useCallback(() => {
    const mine = ++generation.current;
    api
      .get(runnerId, org)
      .then((doc) => {
        if (mine !== generation.current) return;
        setForm(toForm(doc.spec));
        setVersion(doc.version ?? 0);
        setRefusal(null);
        setSectionErrors({});
        setSaved(false);
        setState("ready");
      })
      .catch((e) => {
        if (mine === generation.current) setState(runnerWallsAbsent(e) ? "absent" : "error");
      });
  }, [runnerId, org]);
  // An answer that arrives after the card left, or after the runner changed, is nobody's to show.
  const supersede = React.useCallback(() => {
    generation.current++;
  }, []);
  React.useEffect(() => {
    setState("loading");
    read();
    return supersede;
  }, [read, supersede]);

  const edit = (patch: Partial<Form>) => {
    setForm((f) => ({ ...f, ...patch }));
    setSaved(false);
    setSectionErrors({});
  };
  const fail = (e: unknown) => {
    if (!(e instanceof HttpError) || waitEnded(e)) return setRefusal({ message: R.SAVE_FAILED, conflict: false });
    if (e.status === 409 && e.reason === "runner_walls_conflict") return setRefusal({ message: e.message, conflict: true });
    const { section, text } = sectionOfRefusal(e.message);
    if (e.reason === "walls_invalid" && section && section !== "name" && section !== "description" && SECTIONS.includes(section)) return setSectionErrors({ [section]: text });
    setRefusal({ message: e.reason === "walls_invalid" ? text : e.message, conflict: false });
  };
  const run = async (act: () => Promise<void>): Promise<boolean> => {
    setBusy(true);
    setRefusal(null);
    setSectionErrors({});
    try {
      await act();
      return true;
    } catch (e) {
      fail(e);
      return false;
    } finally {
      setBusy(false);
    }
  };
  const save = () =>
    run(async () => {
      const answer = await api.put(runnerId, org, toSpec(form), version);
      setForm(toForm(answer.spec));
      setVersion(answer.version ?? 0);
      setSaved(true);
    });
  const removeAll = () =>
    run(async () => {
      await api.clear(runnerId, org, version);
      setForm(toForm({}));
      setVersion(0);
      setSaved(false);
    });

  if (state === "loading" || state === "absent") return null;
  return (
    <section className="border-b border-border py-3" data-runner-walls>
      <h3 className="label-eyebrow mb-1">{R.TITLE}</h3>
      <p className="mb-3 text-xs text-muted-foreground">{R.LEDE}</p>
      {state === "error" && (
        <div className="flex items-center justify-between gap-3">
          <p className="text-sm text-danger">{R.LOAD_FAILED}</p>
          <Button variant="outline" size="sm" onClick={read}>
            {T.RETRY}
          </Button>
        </div>
      )}
      {state === "ready" && (
        <div className="flex flex-col gap-[18px]">
          {version === 0 && <p className="text-sm text-muted-foreground">{R.EMPTY}</p>}
          {/* Read-only while a save or remove is in flight: its answer replaces the form. */}
          <fieldset disabled={busy} className="m-0 min-w-0 border-0 p-0">
            <WallsForm
              form={form}
              onEdit={edit}
              errors={sectionErrors}
              sections={SECTIONS}
              voice={{ recordingUnset: R.RECORDING_UNSET }}
            />
          </fieldset>
          {refusal && !confirmingRemove && (
            <div className="flex flex-wrap items-center gap-3 text-sm text-danger">
              <p role="alert">{refusal.message}</p>
              {refusal.conflict && <Button type="button" variant="outline" size="sm" onClick={read}>{WALL_PRESETS.RELOAD}</Button>}
            </div>
          )}
          <div className="flex flex-wrap items-center gap-2">
            <Button size="sm" disabled={busy || formBlocked(form)} onClick={() => void save()}>
              {T.SAVE}
            </Button>
            {version > 0 && (
              <Button size="sm" variant="outline" disabled={busy} onClick={() => {
                  setRefusal(null);
                  setConfirmingRemove(true);
                }}>
                {T.REMOVE_ALL}
              </Button>
            )}
          </div>
          {saved && (
            <p role="status" className="flex items-center gap-2 rounded-md border border-success/25 bg-success-subtle px-3 py-2 text-xs text-success">
              <Check className="size-3.5" aria-hidden="true" />
              {R.SAVED}
            </p>
          )}
        </div>
      )}
      <AlertDialog open={confirmingRemove} onOpenChange={(o) => !o && !busy && setConfirmingRemove(false)}>
        <AlertDialogContent>
          <AlertDialogHeader>
            <AlertDialogTitle>{R.REMOVE_ALL_TITLE}</AlertDialogTitle>
            <AlertDialogDescription>{R.REMOVE_ALL_BODY}</AlertDialogDescription>
          </AlertDialogHeader>
          {refusal && (
            <div className="flex flex-wrap items-center gap-3 text-sm text-danger">
              <p role="alert">{refusal.message}</p>
              {refusal.conflict && <Button type="button" variant="outline" size="sm" onClick={() => { setConfirmingRemove(false); read(); }}>{WALL_PRESETS.RELOAD}</Button>}
            </div>
          )}
          <AlertDialogFooter>
            <AlertDialogCancel disabled={busy}>{T.CANCEL}</AlertDialogCancel>
            <AlertDialogAction
              className={buttonVariants({ variant: "destructive" })}
              disabled={busy}
              onClick={(e) => {
                e.preventDefault();
                void removeAll().then((ok) => ok && setConfirmingRemove(false));
              }}
            >
              {T.REMOVE_ALL}
            </AlertDialogAction>
          </AlertDialogFooter>
        </AlertDialogContent>
      </AlertDialog>
    </section>
  );
}
