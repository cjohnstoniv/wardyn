/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The AI composer. The order is fixed: read the target from the URL, ask whether the assistant is ready, show exactly
// what will be sent, and only on Start make a session. Then the assistant starts as a run under the person's name, the
// chat opens beside its proposals, and the screen says plainly when the assistant cannot work or has ended.
import * as React from "react";
import { Loader2, Sparkles } from "lucide-react";
import { useLocation, useNavigate } from "react-router-dom";
import { assistant, type AssistantAvailability as AvailabilityAnswer, type AssistantConfirmedView, type AssistantPreview, type AssistantSessionView, type AssistantTarget } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { composerPurpose, composerTarget } from "../../../lib/composer-url";
import { getErrorMessage } from "../../../lib/format";
import { Button } from "../../ui/button";
import { AssistantAvailability, type AvailabilityState } from "../../wardyn/assistant-availability";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { Notice } from "../../wardyn/notice";
import { Chip } from "../../wardyn/primitives";
import { usePrincipal } from "../../wardyn/operator-context";
import { ComposerChat } from "./composer-chat";
import { ComposerDraftPanel, draftEditable, draftLines } from "./composer-draft-panel";
import { afterEdits, flushEdits, onEditsEnded, releaseEdits } from "./editor/edit-queue";
import { RepoConfirm, RepoPicker, repoSessionRequest, type RepoPick } from "./editor/repo-confirm";
import { carryKept, releaseKept } from "./editor/run-editor";
import { startedFor, templateSaveSettled, UNSAVED_TEMPLATE } from "./editor/stored-base";
import { PhoneDraftBar, PhoneDraftSheet, useIsPhone } from "./composer-phone";
import { ComposerPreview, kindLabel } from "./composer-preview";
import { isTerminalAnswer, SessionLifecycle } from "./composer-session";
import { ComposerStarting } from "./composer-starting";
import { EMPTY_COMPOSER, foldEvents, openComposerStream, type ComposerState, type ToolItem } from "./composer-stream";
import { ComposerTrail } from "./composer-trail";

// The server's reasons for a refusal that is one of the assistant's own unavailable states.
const REASON_STATE: Record<string, AvailabilityState> = {
  assistant_off: "off",
  assistant_no_provider: "no_provider",
  assistant_unit_denies: "unit_denies",
  assistant_not_connected: "not_connected",
  assistant_kind_never_sent: "kind_never_sent",
  assistant_at_run_limit: "at_run_limit",
};

interface Unavailable {
  state: AvailabilityState;
  providerId?: string;
  providerName?: string;
  kindLabel?: string;
}

const unavailableFrom = (e: unknown, target: AssistantTarget): Unavailable | null => {
  if (!(e instanceof HttpError)) return null;
  const state = REASON_STATE[e.reason];
  if (!state) return null;
  return { state, providerId: undefined, providerName: e.provider, kindLabel: kindLabel(target.kind === "unit" ? "governance_unit" : target.kind) };
};

// The record kind a unit draft is about, as the organisation's never-sent list names it.
const NEVER_SENT_UNIT = "governance_unit";

// Why a session ended, as an answer from one of its routes said: the assistant's own unavailable state, else the
// server's sentence. An answer for a session that is simply over says neither, and the chat shows the ended wording.
interface EndedWhy {
  endedBy: Unavailable | null;
  note: string | null;
}

type Phase =
  | { name: "loading" }
  | { name: "unavailable"; why: Unavailable }
  | { name: "failed"; message: string }
  // `pick` is the repository the last Start named, so a takeover asks for the same one.
  | { name: "preview"; preview: AssistantPreview; changed: boolean; busy: boolean; error: string | null; live: string | null; pick?: RepoPick }
  // `previewDigest` is the digest of the preview the Start was made from, which Send files names.
  | { name: "session"; session: AssistantSessionView; previewDigest: string };

export function ComposerScreen() {
  const location = useLocation();
  const navigate = useNavigate();
  const person = usePrincipal();
  const phone = useIsPhone();
  const target = React.useMemo(() => composerTarget(location.search), [location.search]);
  const purpose = composerPurpose(target);
  // A new template a session's save made (stored-base keeps its id). The server moved that session onto it, so a
  // session that takes over (Try again) is previewed and opened on that template, and its saves are tied to it.
  const [savedAs, setSavedAs] = React.useState<string | null>(null);
  const working = React.useMemo<AssistantTarget>(() => (savedAs && target.kind === "template" && !target.id ? { ...target, id: savedAs } : target), [savedAs, target]);

  const [phase, setPhase] = React.useState<Phase>({ name: "loading" });
  const [fold, setFold] = React.useState<ComposerState>(EMPTY_COMPOSER);
  const [letters, setLetters] = React.useState<Readonly<Record<string, string>>>({});
  // The reads gave up (not a session that is gone): what to say, and the way to read on from where they stopped.
  const [streamFailed, setStreamFailed] = React.useState<{ message: string; reconnect: () => void } | null>(null);
  const [chatError, setChatError] = React.useState<string | null>(null);
  const [sheet, setSheet] = React.useState(false);
  // What was typed and not sent, and the session it was typed in. A Try again carries it into the next chat; a Send
  // that is taken clears it only while it still holds what that Send sent, as typed in that Send's session, so a
  // late answer for an old session never clears what the person typed in the chat that replaced it.
  const [typed, setTyped] = React.useState<{ by: string | null; text: string }>({ by: null, text: "" });
  // A session's lifecycle (composer-session.ts) is not React state: a change must be seen in the handler that made it.
  // This re-renders the screen after one.
  const [, lifecycleChanged] = React.useReducer((n: number) => n + 1, 0);

  // The session on screen, from Start until the screen lets it go; it stays after it is over, so a late answer for it
  // (End) can still be said. Every way it ends goes through its `signal`:
  //   - an end event on the stream, or a poll page that says ended (full or not)  -> ended   (onEnding)
  //   - the poll read the last page of a session the server answers ended            -> drained (onEnded)
  //   - the poll answered as for a session that is gone                             -> ended, drained (onFailed)
  //   - an edit post given a terminal answer (edit-queue)                            -> ended   (onEditsEnded)
  //   - a message or End given a terminal answer, or End taken                      -> ended   (send, end)
  //   - Try again, Start again, another address, leaving the screen                  -> left    (letGo)
  const current = React.useRef<SessionLifecycle<EndedWhy> | null>(null);
  // The session a Try again or Start again took over from: the next one inherits what the person accepted.
  const takesOver = React.useRef<string | null>(null);
  // The sessions this visit to the Composer made: what their drafts kept goes when the person leaves (releaseKept).
  const made = React.useRef(new Set<string>());
  // The last session this screen created since the URL loaded: the only one a Start may replace, so a Start of a page
  // the person has left never ends one started since. None: the Start expects none.
  const lastMade = React.useRef<string | null>(null);
  // A Try again waiting for a template save under way: a second press does not start a second takeover.
  const waitingForSave = React.useRef(false);
  // Bumped when the screen is left or the URL changes: an answer that arrives after that belongs to nobody.
  const gen = React.useRef(0);
  const supersede = () => {
    gen.current++;
  };

  // The server's reason in a terminal answer, read the way a refused Start is.
  const whyOf = React.useCallback(
    (e: unknown): EndedWhy | null => {
      if (!(e instanceof HttpError)) return null;
      const endedBy = unavailableFrom(e, target);
      const note = endedBy || e.reason === "assistant_session_not_found" ? null : e.message || null;
      return endedBy || note ? { endedBy, note } : null;
    },
    [target],
  );
  React.useEffect(
    () =>
      onEditsEnded((id, answer) => {
        if (current.current?.id === id) current.current.signal("ended", whyOf(answer));
      }),
    [whyOf],
  );

  // The screen lets the session on screen go. Its reads and writes stop, and one the server may still run is ended:
  // a live one, or one whose End has not been taken, since a repeated End is how the server retries the stop. It is
  // asked until a DELETE is taken (SessionLifecycle.end).
  const letGo = React.useCallback(() => {
    const s = current.current;
    current.current = null;
    if (!s) return;
    const owed = s.writable || s.endOwed;
    s.signal("left");
    if (owed) void s.end();
  }, []);

  // `error` is said above the preview: a refused Send files returns here with the server's sentence.
  const loadPreview = React.useCallback(
    async (changed: boolean, error: string | null = null, on: AssistantTarget = working) => {
      const mine = gen.current;
      try {
        const preview = await assistant.postPreview(purpose, on);
        if (gen.current !== mine) return;
        setLetters(preview.letters ?? {});
        setPhase({ name: "preview", preview, changed, busy: false, error, live: null });
      } catch (e) {
        if (gen.current !== mine) return;
        const why = unavailableFrom(e, target);
        setPhase(why ? { name: "unavailable", why } : { name: "failed", message: getErrorMessage(e) });
      }
    },
    [purpose, target, working],
  );

  // Step 1: is the assistant ready for this purpose? Not ready: the reason, and nothing else.
  const begin = React.useCallback(
    async (carry: ComposerState, on: AssistantTarget = working) => {
      const mine = gen.current;
      letGo();
      setFold(carry);
      setStreamFailed(null);
      setChatError(null);
      setPhase({ name: "loading" });
      let answer: AvailabilityAnswer;
      try {
        answer = await assistant.getMyAssistant(purpose);
      } catch (e) {
        if (gen.current === mine) setPhase({ name: "failed", message: getErrorMessage(e) });
        return;
      }
      if (gen.current !== mine) return;
      if (answer.state !== "ready") {
        setPhase({ name: "unavailable", why: { state: answer.state, providerId: answer.provider_id, providerName: answer.provider_name } });
        return;
      }
      if (target.kind === "unit" && answer.never_sent_kinds?.includes(NEVER_SENT_UNIT)) {
        setPhase({ name: "unavailable", why: { state: "kind_never_sent", kindLabel: kindLabel(NEVER_SENT_UNIT) } });
        return;
      }
      await loadPreview(false, null, on);
    },
    [letGo, loadPreview, purpose, target.kind, working],
  );

  React.useEffect(() => {
    const sessions = made.current;
    takesOver.current = null;
    lastMade.current = null;
    setTyped({ by: null, text: "" });
    setSavedAs(null);
    void begin(EMPTY_COMPOSER, target);
    return () => {
      supersede();
      // Leaving the screen ends the session when the server may still run it (letGo).
      letGo();
      // After letGo, so the session it retires is let go with the rest and leaves no mark behind.
      for (const id of sessions) releaseKept(id);
      sessions.clear();
    };
    // The route reads its target once per URL.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [location.search]);

  // Puts a session the server made on screen and reads its events from its start: a Start's, or the one a confirm of
  // build files answered with in place of the fetching one. One made after the person left belongs to nobody, so it
  // ends; a null `mine` says that outright. `fallback` is the letters to show when the answer carries none.
  const attach = (session: AssistantSessionView, mine: number | null, previewDigest: string, fallback: Readonly<Record<string, string>>) => {
    let closeReads: () => void = () => undefined;
    const s = new SessionLifecycle<EndedWhy>(session.id, {
      retire: () => releaseEdits(session.id),
      stopReads: () => closeReads(),
      changed: lifecycleChanged,
      askEnd: () => assistant.endSession(session.id),
    });
    if (mine === null || gen.current !== mine) {
      // The person left, or the address changed, while the session was being made: nobody owns it, so it ends.
      s.signal("left");
      void s.end();
      releaseKept(session.id);
      return;
    }
    current.current = s;
    made.current.add(session.id);
    lastMade.current = session.id;
    // A session that took over from another (Try again) keeps what the person accepted and edited.
    const from = takesOver.current;
    takesOver.current = null;
    if (from) {
      carryKept(from, session.id);
      // What is carried has moved, so the session taken over keeps nothing here, and a retry chain no ids or clocks.
      releaseKept(from);
      made.current.delete(from);
    }
    setLetters(session.letters ?? fallback);
    setPhase({ name: "session", session, previewDigest });
    const read = (after: number) => {
      closeReads = openComposerStream({
        sessionId: session.id,
        after,
        onEvents: (events) => setFold((f) => foldEvents(f, events)),
        onEnding: () => s.signal("ended"),
        onEnded: () => s.signal("drained"),
        onLetters: (l) => Object.keys(l ?? {}).length > 0 && setLetters(l),
        onFailed: (e, at) => {
          if (isTerminalAnswer(e)) {
            s.signal("ended", whyOf(e));
            s.signal("drained");
          } else if (current.current === s) {
            // Without its reads the chat, or the starting view, would wait for updates that never come.
            const reconnect = () => {
              setStreamFailed(null);
              if (s.life !== "over") read(at);
            };
            setStreamFailed({ message: getErrorMessage(e), reconnect });
          }
        },
      });
    };
    read(0);
  };

  // `takeOver` is the live session a stale answer named, sent only when the person chose to end it and start. `pick` is
  // a repository draft's workspace and repository: the server fetches its build files before the assistant starts.
  const start = async (takeOver?: string, pick?: RepoPick) => {
    if (phase.name !== "preview" || phase.busy) return;
    const { preview } = phase;
    const was = { ...phase, pick };
    const mine = gen.current;
    setPhase({ ...was, busy: true, error: null, live: null });
    try {
      const base = { purpose, target: working, preview_digest: preview.digest, expected_previous: takeOver ?? lastMade.current ?? "" };
      attach(await assistant.createSession(pick ? repoSessionRequest(base, pick) : base), mine, preview.digest, preview.letters ?? {});
    } catch (e) {
      if (gen.current !== mine) return;
      if (e instanceof HttpError && e.reason === "assistant_session_start_stale") {
        // Another session is live: nothing was ended and nothing is asked again on its own. Start retries as before;
        // a named live session is taken over only by the person's own choice.
        setPhase({ ...was, busy: false, error: getErrorMessage(e), live: e.liveSessionId ?? null });
        return;
      }
      if (e instanceof HttpError && e.reason === "assistant_preview_stale") {
        // Nothing starts until the person has read the new preview and pressed Start again.
        await loadPreview(true);
        return;
      }
      const why = unavailableFrom(e, target);
      if (why) setPhase({ name: "unavailable", why });
      else setPhase({ ...was, busy: false, error: getErrorMessage(e), live: null });
    }
  };

  // Send files was taken for the fetching session `from`. The answer is the session that now starts: the same one, or
  // a new one that replaced it, which the server has ended. That one is let go with nothing to end, and the new one is
  // read from its start, keeping what the person accepted and the chat, as a Try again does. An answer that comes after
  // the screen let `from` go belongs to nobody.
  const filesSent = (from: string, confirmed: AssistantConfirmedView) => {
    const s = current.current;
    if (!s || s.id !== from) {
      // Nobody reads a new session it names, so it ends as a Start's does once the person has left: asked until taken.
      if (confirmed.id !== from) attach(confirmed, null, confirmed.preview_digest, letters);
      return;
    }
    if (confirmed.id === from) {
      setPhase((p) => (p.name === "session" && p.session.id === from ? { ...p, session: confirmed } : p));
      // A draft Try again carried in was refused while the files waited (409 assistant_build_files_pending): it goes now.
      void flushEdits(from);
      return;
    }
    current.current = null;
    s.signal("left");
    takesOver.current = from;
    setFold((f) => ({ ...EMPTY_COMPOSER, gen: f.gen + 1, proposal: f.proposal, items: f.items, turns: f.turns }));
    setStreamFailed(null);
    // The new session's letters are its own: an answer with none names nobody, never the replaced session's people.
    attach(confirmed, gen.current, confirmed.preview_digest, {});
  };

  // Any other refusal of Send files: the fetching session is let go, and the entry shows again with the server's sentence.
  // The next Start carries what the person accepted, as a Try again does.
  const filesReturned = (from: string, message: string) => {
    if (current.current?.id !== from) return;
    takesOver.current = from;
    letGo();
    // The next session's seqs start at 1 again and these files wait no longer: the fold keeps only what was carried in.
    setFold((f) => ({ ...EMPTY_COMPOSER, gen: f.gen + 1, proposal: f.proposal, items: f.items, turns: f.turns }));
    setStreamFailed(null);
    // The session is let go: the screen waits for the entry, and no longer says that session's files are fetched.
    setPhase({ name: "loading" });
    void loadPreview(false, message);
  };

  const send = async (text: string) => {
    // The session this message was written for: whatever happens while it waits, it is only ever this one's.
    const s = current.current;
    if (!s?.writable) throw new Error("");
    // Sent from this chat, the text is this session's, carried or not; the box holds it unchanged while it is sent.
    setTyped({ by: s.id, text });
    setChatError(null);
    try {
      // The person's edits to the draft go first, so the assistant's next turn reads the draft they are looking at; a
      // draft the session could not take (after one more try) is said, and the message stays in the box.
      const sent = await afterEdits(s.id, async () => {
        if (!s.writable) throw new Error("");
        await assistant.postMessage(s.id, text);
      });
      if ("failure" in sent) throw new Error(sent.failure);
    } catch (e) {
      // A terminal answer ends the chat the way an end does, with the assistant's own reason when it has one, else the
      // server's sentence, in place of the ended wording; the draft stays as it was. A session that ended or was
      // replaced while the message waited says nothing: nothing here belongs to the one now on screen.
      if (isTerminalAnswer(e)) s.signal("ended", whyOf(e));
      else if (current.current === s && s.writable) setChatError(getErrorMessage(e));
      throw e;
    }
    setTyped((t) => (t.by === s.id && t.text === text ? { by: s.id, text: "" } : t));
  };

  const end = async () => {
    const s = current.current;
    if (!s) return;
    setChatError(null);
    const failure = await s.end();
    // Taken, the chat ends. The answer can come late: a session that was replaced meanwhile is over already, and the
    // one on screen is not it.
    if (failure === null) s.signal("ended");
    // The session is gone (erased): asking again cannot succeed, so the chat ends with nothing to repeat.
    else if (isTerminalAnswer(failure)) s.signal("ended", whyOf(failure));
    // Any other failure leaves the run maybe running: the lifecycle keeps what the server said, and End, which asks
    // again, even once the session is over. A session no longer on screen is not shown, so its late failure says nothing.
  };

  // The new session's seqs start at 1 again, so what is carried over keeps its own generation.
  const again = async (keepChat: boolean) => {
    // A template save already sent finishes first: what it made (or refused) is what the session that takes over
    // starts from, and its answer is never kept under a session already retired.
    const pending = phase.name === "session" ? templateSaveSettled(phase.session.id) : null;
    if (pending) {
      if (waitingForSave.current) return;
      waitingForSave.current = true;
      const mine = gen.current;
      await pending;
      waitingForSave.current = false;
      if (gen.current !== mine) return;
    }
    let on = working;
    if (phase.name === "session") {
      takesOver.current = phase.session.id;
      const id = target.kind === "template" && !target.id ? startedFor(phase.session.id, UNSAVED_TEMPLATE)?.id : undefined;
      if (id) {
        setSavedAs(id);
        on = { ...target, id };
      }
    }
    if (!keepChat) setTyped({ by: null, text: "" });
    // A carried call keeps its own turn's token use: turns are matched by gen, so the new session's seqs cannot take it.
    void begin({ ...EMPTY_COMPOSER, gen: fold.gen + 1, proposal: fold.proposal, items: keepChat ? fold.items : [], turns: keepChat ? fold.turns : [] }, on);
  };

  // The lifecycle of the session on screen, and what it allows.
  const life = phase.name === "session" && current.current?.id === phase.session.id ? current.current : null;
  const showEnd = life !== null && (life.writable || life.endFailed !== null);
  const endAlert = life?.endFailed ? (
    <p role="alert" className="text-body text-danger">
      {life.endFailed}
    </p>
  ) : null;
  const readsAlert = streamFailed ? (
    <>
      <p role="alert" className="text-body text-danger">
        {T.UPDATES_STOPPED(streamFailed.message)}
      </p>
      <div>
        <Button type="button" variant="outline" onClick={streamFailed.reconnect}>
          {T.RECONNECT}
        </Button>
      </div>
    </>
  ) : null;
  const title = (
    <header className="flex flex-wrap items-center justify-between gap-2.5">
      <h1 className="text-display">{T.COMPOSER_TITLE}</h1>
      {phase.name === "session" && (
        <div className="flex items-center gap-2">
          <Chip tone="primary">
            <Sparkles aria-hidden="true" className="size-3" />
            {T.PROVIDER_CHIP(`${phase.session.provider} · ${phase.session.model}`)}
          </Chip>
          {showEnd && (
            <Button type="button" variant="outline" size="sm" onClick={() => void end()}>
              {T.END}
            </Button>
          )}
        </div>
      )}
    </header>
  );

  let body: React.ReactNode;
  if (phase.name === "loading") {
    body = <Loader2 aria-busy="true" className="size-5 animate-spin text-muted-foreground" />;
  } else if (phase.name === "failed") {
    body = <Notice tone="danger">{phase.message}</Notice>;
  } else if (phase.name === "unavailable") {
    const { why } = phase;
    body = <AssistantAvailability state={why.state} providerId={why.providerId} providerName={why.providerName} kindLabel={why.kindLabel} onRetry={() => void begin(EMPTY_COMPOSER)} />;
  } else if (phase.name === "preview") {
    const { live, pick } = phase;
    body = (
      <>
        <ComposerPreview
          preview={phase.preview}
          changed={phase.changed}
          busy={phase.busy}
          error={phase.error}
          onStart={() => void start()}
          onCancel={() => navigate(-1)}
        />
        {live && (
          <div>
            <Button type="button" variant="outline" disabled={phase.busy} onClick={() => void start(live, pick)}>
              {T.TAKE_OVER}
            </Button>
          </div>
        )}
        {/* A new draft may start from a repository: the server fetches its build files, and the person confirms them. */}
        {purpose === "compose" && <RepoPicker busy={phase.busy} onFetch={(p) => void start(undefined, p)} />}
      </>
    );
  } else {
    const { session } = phase;
    const ready = fold.ready;
    // The audit card is this session's: a carried call stays in the chat, never beside this session's run.
    const tools = fold.items.filter((i): i is ToolItem => i.kind === "tool" && i.gen === fold.gen);
    const why = life?.why ?? null;
    // What ended the chat, most specific first: the tools line wins over the ordinary ended event that follows it,
    // and a provider error has its own line with Try again.
    const ending: "tools" | "reason" | "note" | "ended" | null = fold.toolsUnavailable
      ? "tools"
      : why?.endedBy
        ? "reason"
        : why?.note
          ? "note"
          : life && !life.writable && !fold.providerError
            ? "ended"
            : null;
    if (!ready && ending === null && !fold.providerError && (session.state === "fetching" || !fold.items.length)) {
      body = (
        <>
          <ComposerStarting provider={session.provider} runId={session.run_id} fetching={session.state === "fetching"} />
          {session.state === "fetching" && fold.buildFiles && (
            <RepoConfirm
              key={session.id}
              sessionId={session.id}
              provider={`${session.provider} · ${session.model}`}
              files={fold.buildFiles}
              previewDigest={phase.previewDigest}
              purpose={purpose}
              target={target}
              onSent={(confirmed) => filesSent(session.id, confirmed)}
              onReturn={(message) => filesReturned(session.id, message)}
            />
          )}
          {endAlert}
          {readsAlert}
        </>
      );
    } else {
      const draft = <ComposerDraftPanel proposal={fold.proposal} sessionId={session.id} target={working} shownElsewhere={chatError} />;
      const sideBySide = (
        <>
          {phone ? (
            <>
              <PhoneDraftBar lines={draftLines(fold.proposal, draftEditable(target) ? { sessionId: session.id } : undefined)} left={fold.proposal?.dropped.length ?? 0} onShow={() => setSheet(true)} />
              <PhoneDraftSheet open={sheet} onClose={() => setSheet(false)}>
                {draft}
              </PhoneDraftSheet>
            </>
          ) : null}
          <div className="grid min-w-0 gap-4 min-[760px]:grid-cols-[minmax(0,420px)_minmax(0,1fr)]">
            <ComposerChat
              items={fold.items}
              letters={letters}
              gen={fold.gen}
              turns={fold.turns}
              canSend={ready && !!life?.writable}
              onSend={send}
              text={typed.text}
              onTextChange={(t) => setTyped({ by: session.id, text: t })}
              sessionId={session.id}
            >
              {fold.providerError && ending === null && <AssistantAvailability state="provider_error" providerName={session.provider} onRetry={() => void again(true)} />}
              {ending === "tools" && <Notice tone="warning">{T.TOOLS_UNAVAILABLE}</Notice>}
              {ending === "reason" && why?.endedBy && (
                <AssistantAvailability state={why.endedBy.state} providerId={why.endedBy.providerId} providerName={why.endedBy.providerName} kindLabel={why.endedBy.kindLabel} />
              )}
              {ending === "note" && <Notice tone="info">{why?.note}</Notice>}
              {ending === "ended" && <Notice tone="info">{T.ENDED}</Notice>}
              {(ending === "ended" || ending === "reason" || ending === "note") && (
                <div>
                  <Button type="button" variant="outline" onClick={() => void again(false)}>
                    {T.START_AGAIN}
                  </Button>
                </div>
              )}
              {endAlert}
              {chatError && <p role="alert" className="text-body text-danger">{chatError}</p>}
              {readsAlert}
            </ComposerChat>
            {!phone && (
              <div className="min-w-0 space-y-4">
                {draft}
                <ComposerTrail
                  tools={tools}
                  suggestion={fold.suggestion}
                  audit={{
                    person,
                    purpose: purpose === "review" ? T.REVIEW : T.COMPOSE,
                    provider: session.provider,
                    model: session.model,
                    // Only a change is a linked change: a unit or template id is the draft's own target, not an approved change.
                    linked: target.kind === "change" ? (target.id ?? "") : "",
                    runHref: session.run_id ? `/runs/${session.run_id}` : null,
                  }}
                />
              </div>
            )}
          </div>
        </>
      );
      body = sideBySide;
    }
  }

  return (
    <div className="mx-auto flex w-full max-w-[1240px] flex-col gap-4 px-4 py-6">
      {title}
      {body}
    </div>
  );
}

export default ComposerScreen;
