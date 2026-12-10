/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The assistant for the person reading a change, on its page. It asks whether the assistant is ready for the review
// purpose and shows what would be sent, and nothing else leaves until they ask: a session, its run and its stream
// start on the first question. Its text is theirs alone and never feeds the verdict, the risk or the approvals the
// page shows. It has no tool of its own to decide, change or draft anything; the chat is plain text.
import * as React from "react";
import { Link } from "react-router-dom";
import { useQuery } from "@tanstack/react-query";
import { SendHorizontal, Sparkles } from "lucide-react";
import { assistant, type AssistantPreview, type AssistantSessionView, type AssistantTarget } from "../../../lib/api/assistant";
import { HttpError } from "../../../lib/api/core";
import { getErrorMessage } from "../../../lib/format";
import { queryClient } from "../../../lib/query-client";
import type { GovernanceChange } from "../../../lib/types";
import { Button } from "../../ui/button";
import { AssistantAvailability, type AvailabilityState } from "../../wardyn/assistant-availability";
import { ASSISTANT as T } from "../../wardyn/copy/assistant";
import { useSecurityOperator } from "../../wardyn/operator-context";
import { Chip } from "../../wardyn/primitives";
import { kindLabel } from "../composer/composer-preview";
import { isTerminalAnswer, SessionLifecycle } from "../composer/composer-session";
import { EMPTY_COMPOSER, foldEvents, openComposerStream, restoreLetters, type ComposerState } from "../composer/composer-stream";
import { ToolLine, usageAfter } from "../composer/composer-trail";
import { answerTime, ReviewAssistantStamp, type TurnEnd } from "./review-assistant-stamp";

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
}

const unavailableFrom = (e: unknown): Unavailable | null => {
  if (!(e instanceof HttpError)) return null;
  const state = REASON_STATE[e.reason];
  return state ? { state, providerName: e.provider } : null;
};

type Phase =
  | { name: "loading" }
  | { name: "unavailable"; why: Unavailable }
  | { name: "failed"; message: string }
  | { name: "ready"; preview: AssistantPreview; changed: boolean }
  | { name: "session"; session: AssistantSessionView };

// What the conversation may send, through the first message or through the read tools, in words. Run history is the one
// line the server can switch off: with the switch off it adds no section to the first message and both tools refuse. So
// that line shows only when the preview carries a run history section (the label in internal/assistant/context.go:23-28,
// a wire word and not copy, hence a pattern).
const HISTORY_LABEL = /^run history/;

function sentLines(preview: AssistantPreview): string[] {
  return [
    T.REVIEW_SENT_TYPED,
    T.REVIEW_SENT_CHECKS,
    T.REVIEW_SENT_POLICY,
    T.REVIEW_SENT_CHANGE,
    ...(preview.sections.some((sec) => HISTORY_LABEL.test(sec.label)) ? [T.REVIEW_SENT_HISTORY] : []),
  ];
}

// The suggested questions that fit the change: the run counts and the barrier floor only make sense for a change
// that carries hosts or a barrier floor.
function questionsFor(change: GovernanceChange): string[] {
  const paths = change.diff.changed;
  const hosts = change.target_kind === "egress_baseline" || paths.some((p) => p.endsWith("allowed_domains"));
  const floor = paths.some((p) => p.endsWith("min_confinement_class"));
  return [...(hosts ? [T.REVIEW_Q_REFUSED] : []), ...(floor ? [T.REVIEW_Q_VAULT] : []), T.REVIEW_Q_NARROWER];
}

function SentPreview({ preview }: { preview: AssistantPreview }) {
  return (
    <details open data-testid="review-assistant-preview" className="min-w-0 rounded-lg border border-border bg-muted/40 p-3">
      <summary className="label-eyebrow cursor-pointer">{T.PREVIEW_TITLE}</summary>
      <ul className="mt-1 list-disc space-y-1 pl-4.5 text-meta text-foreground">
        {sentLines(preview).map((line) => (
          <li key={line}>{line}</li>
        ))}
      </ul>
      {preview.sections.map((s, i) => (
        <div key={`${s.label}-${i}`} className="mt-2 min-w-0 rounded-md border border-border p-2">
          <div className="flex items-center justify-between gap-2">
            <span className="label-eyebrow">{s.label}</span>
            {s.untrusted && <Chip tone="warning">{T.UNTRUSTED}</Chip>}
          </div>
          <pre className="mono mt-1 whitespace-pre-wrap break-words text-meta">{s.text}</pre>
        </div>
      ))}
      <p className="label-eyebrow mt-2">{T.NEVER_SENT_HEADING}</p>
      <ul className="mt-1 list-disc space-y-1 pl-4.5 text-meta text-foreground">
        <li>{T.REVIEW_NEVER_LIST}</li>
        {preview.never_sent.length > 0 && <li>{T.KINDS_KEPT_AWAY(preview.never_sent.map(kindLabel).join(", "))}</li>}
      </ul>
    </details>
  );
}

export function ReviewAssistantPanel({ change }: { change: GovernanceChange }) {
  const securityOperator = useSecurityOperator();
  const target = React.useMemo<AssistantTarget>(() => ({ kind: "change", id: change.id }), [change.id]);
  // Once a session exists the panel shows it, whatever the reads below last said.
  const [session, setSession] = React.useState<AssistantSessionView | null>(null);
  // Starting the session was refused with one of the assistant's own unavailable states.
  const [refused, setRefused] = React.useState<Unavailable | null>(null);
  // The preview was read again because what is sent changed since it was shown.
  const [changed, setChanged] = React.useState(false);
  const [fold, setFold] = React.useState<ComposerState>(EMPTY_COMPOSER);
  const [turnEnds, setTurnEnds] = React.useState<readonly TurnEnd[]>([]);
  // The letters a started session answers with; before that the preview's own.
  const [sessionLetters, setSessionLetters] = React.useState<Readonly<Record<string, string>> | null>(null);
  const [text, setText] = React.useState("");
  const [starting, setStarting] = React.useState(false);
  const [chatError, setChatError] = React.useState<string | null>(null);
  // The person pressed End: the conversation is over by their own choice, and no sentence says otherwise.
  const [endedByPerson, setEndedByPerson] = React.useState(false);
  const [streamFailed, setStreamFailed] = React.useState<{ message: string; reconnect: () => void } | null>(null);
  const [, lifecycleChanged] = React.useReducer((n: number) => n + 1, 0);
  const current = React.useRef<SessionLifecycle<null> | null>(null);
  // The first question, held until the assistant says it is ready for a message.
  const pending = React.useRef<string | null>(null);
  // Bumped when the change on screen or the panel itself goes: the session made after that belongs to nobody.
  const gen = React.useRef(0);

  // The two reads before the first question go through the shared query layer, keyed by the change: an answer for a
  // change the panel has left is never shown, and a restart replaces a read still in flight. The preview spends from the
  // person's message allowance, so a restart reads availability again and gives the preview a new key: it is asked
  // once, and only after availability answers ready.
  const [attempt, setAttempt] = React.useState(0);
  const availabilityKey = React.useMemo(() => ["review-assistant", change.id, "availability"], [change.id]);
  const availability = useQuery({ queryKey: availabilityKey, queryFn: () => assistant.getMyAssistant("review") }, queryClient);
  const availabilityReady = availability.data?.state === "ready";
  const previewRead = useQuery(
    {
      queryKey: ["review-assistant", change.id, "preview", attempt],
      enabled: availabilityReady,
      queryFn: () => assistant.postPreview("review", target),
    },
    queryClient,
  );
  const previewAnswer = previewRead.data;
  const phase = ((): Phase => {
    if (session) return { name: "session", session };
    if (refused) return { name: "unavailable", why: refused };
    if (availability.isError) return { name: "failed", message: getErrorMessage(availability.error) };
    const answer = availability.data;
    if (!answer) return { name: "loading" };
    if (answer.state !== "ready") {
      return { name: "unavailable", why: { state: answer.state, providerId: answer.provider_id, providerName: answer.provider_name } };
    }
    if (previewRead.isError) {
      const why = unavailableFrom(previewRead.error);
      return why ? { name: "unavailable", why } : { name: "failed", message: getErrorMessage(previewRead.error) };
    }
    return previewAnswer ? { name: "ready", preview: previewAnswer, changed } : { name: "loading" };
  })();
  const letters = sessionLetters ?? previewAnswer?.letters ?? {};

  const letGo = React.useCallback(() => {
    const s = current.current;
    current.current = null;
    pending.current = null;
    if (!s) return;
    const owed = s.writable || s.endOwed;
    s.signal("left");
    if (owed) void s.end();
  }, []);

  // What the person sees of the conversation is reset when the change on screen goes, and by a new start.
  const resetConversation = React.useCallback(() => {
    setFold(EMPTY_COMPOSER);
    setTurnEnds([]);
    setStreamFailed(null);
    setChatError(null);
    setEndedByPerson(false);
    setSession(null);
    setSessionLetters(null);
    setRefused(null);
    setChanged(false);
  }, []);

  const begin = React.useCallback(() => {
    letGo();
    resetConversation();
    setAttempt((n) => n + 1);
    void queryClient.resetQueries({ queryKey: availabilityKey, exact: true });
  }, [letGo, resetConversation, availabilityKey]);

  const supersede = React.useCallback(() => {
    gen.current++;
  }, []);

  React.useEffect(() => {
    resetConversation();
    return () => {
      supersede();
      letGo();
    };
  }, [resetConversation, letGo, supersede, change.id]);

  const post = React.useCallback(async (s: SessionLifecycle<null>, question: string) => {
    setChatError(null);
    try {
      await assistant.postMessage(s.id, question);
    } catch (e) {
      if (isTerminalAnswer(e)) s.signal("ended");
      else if (current.current === s && s.writable) setChatError(getErrorMessage(e));
    }
  }, []);

  // The first question goes once the assistant says it is ready for it.
  React.useEffect(() => {
    const s = current.current;
    const question = pending.current;
    if (!s || !question || !fold.ready || !s.writable) return;
    pending.current = null;
    void post(s, question);
  }, [fold.ready, post]);

  const startSession = async (preview: AssistantPreview, question: string) => {
    const mine = gen.current;
    setStarting(true);
    try {
      const created = await assistant.createSession({ purpose: "review", target, preview_digest: preview.digest });
      let closeReads: () => void = () => undefined;
      const s = new SessionLifecycle<null>(created.id, {
        retire: () => undefined,
        stopReads: () => closeReads(),
        changed: lifecycleChanged,
        askEnd: () => assistant.endSession(created.id),
      });
      if (gen.current !== mine) {
        // The person left while the session was being made: nobody owns it, so it ends.
        s.signal("left");
        void s.end();
        return;
      }
      current.current = s;
      pending.current = question;
      setText("");
      setSessionLetters(created.letters ?? preview.letters ?? {});
      setSession(created);
      const read = (after: number) => {
        closeReads = openComposerStream({
          sessionId: created.id,
          after,
          onEvents: (events) => {
            setFold((f) => foldEvents(f, events));
            const ends = events.filter((e) => e.kind === "turn_end").map((e) => ({ seq: e.seq, created_at: e.created_at }));
            if (ends.length > 0) setTurnEnds((t) => [...t, ...ends]);
          },
          onEnding: () => s.signal("ended"),
          onEnded: () => s.signal("drained"),
          onLetters: (l) => Object.keys(l ?? {}).length > 0 && setSessionLetters(l),
          onFailed: (e, at) => {
            if (isTerminalAnswer(e)) {
              s.signal("ended");
              s.signal("drained");
            } else if (current.current === s) {
              setStreamFailed({
                message: getErrorMessage(e),
                reconnect: () => {
                  setStreamFailed(null);
                  if (s.life !== "over") read(at);
                },
              });
            }
          },
        });
      };
      read(0);
    } catch (e) {
      if (gen.current !== mine) return;
      // What is sent changed since the preview: nothing starts until they have read it again and asked again.
      if (e instanceof HttpError && e.reason === "assistant_preview_stale") {
        setText(question);
        await previewRead.refetch();
        if (gen.current === mine) setChanged(true);
        return;
      }
      const why = unavailableFrom(e);
      if (why) setRefused(why);
      else setChatError(getErrorMessage(e));
    } finally {
      if (gen.current === mine) setStarting(false);
    }
  };

  const life = phase.name === "session" ? current.current : null;
  const stopped = fold.providerError || fold.toolsUnavailable;
  const over = phase.name === "session" && (!life || !life.writable || fold.ended || stopped);
  const canSend = phase.name === "ready" ? !starting : !over && fold.ready;

  const ask = (question: string) => {
    // What is sent is exactly what was typed.
    if (question.trim() === "" || !canSend) return;
    if (phase.name === "ready") {
      void startSession(phase.preview, question);
    } else if (life) {
      setText("");
      void post(life, question);
    }
  };

  const auditHref = session ? (session.run_id ? `/admin/audit?run_id=${encodeURIComponent(session.run_id)}` : `/admin/audit?q=${encodeURIComponent(session.id)}`) : null;

  return (
    <aside data-testid="review-assistant-panel" className="flex min-w-0 flex-col overflow-hidden rounded-xl border border-border bg-card">
      <div className="flex items-center justify-between gap-2 border-b border-border px-3.5 py-3">
        <div className="flex items-center gap-2">
          <Sparkles aria-hidden="true" className="size-4 text-primary" />
          <h3 className="text-base font-medium text-foreground">{T.REVIEW_TITLE}</h3>
        </div>
        {life?.writable && (
          <Button type="button" variant="ghost" size="sm" onClick={() => {
              setEndedByPerson(true);
              void life.end().then((failure) => failure === null && life.signal("ended"));
            }}>
            {T.END}
          </Button>
        )}
      </div>
      <div role="note" className="mx-3.5 mt-3 rounded-lg border border-info/25 bg-info-subtle px-3 py-2 text-meta text-foreground">
        <b>{T.REVIEW_NOTE}</b> {T.REVIEW_AUDIT}
        {auditHref && securityOperator && (
          <>
            {" "}
            <Link className="text-info underline" to={auditHref}>
              {T.REVIEW_AUDIT_LINK}
            </Link>
          </>
        )}
      </div>
      <div className="flex min-w-0 flex-col gap-3 p-3.5">
        {phase.name === "unavailable" && <AssistantAvailability state={phase.why.state} providerId={phase.why.providerId} providerName={phase.why.providerName} kindLabel={kindLabel(change.target_kind)} onRetry={begin} />}
        {phase.name === "failed" && (
          <div className="flex flex-wrap items-center gap-2">
            <p role="alert" className="text-body text-danger">
              {phase.message}
            </p>
            <Button type="button" size="sm" variant="outline" onClick={begin}>
              {T.TRY_AGAIN}
            </Button>
          </div>
        )}
        {phase.name === "ready" && (
          <>
            {phase.changed && (
              <p role="status" className="rounded-lg border border-warning/35 bg-warning-subtle px-3 py-2 text-body text-foreground">
                {T.PREVIEW_CHANGED}
              </p>
            )}
            <p className="text-body text-muted-foreground">{T.REVIEW_EMPTY}</p>
            <SentPreview preview={phase.preview} />
          </>
        )}
        {phase.name === "session" && (
          <ol data-testid="review-assistant-chat" className="flex flex-col gap-2.5">
            {fold.items.map((it) => {
              if (it.kind === "tool") {
                return (
                  <li key={`${it.gen}-tool-${it.seq}`}>
                    <ToolLine item={it} usage={usageAfter(fold.turns, it)} />
                  </li>
                );
              }
              if (it.kind === "system") return null;
              const at = it.kind === "assistant" ? answerTime(it.seq, turnEnds) : null;
              return (
                <li key={`${it.gen}-${it.kind}-${it.seq}`} className={it.kind === "user" ? "self-end" : undefined}>
                  <p
                    data-testid={`review-assistant-${it.kind}`}
                    className={`max-w-[60ch] whitespace-pre-wrap break-words rounded-lg px-3 py-2 text-body text-foreground ${it.kind === "user" ? "bg-primary/12" : "bg-muted"}`}
                  >
                    {restoreLetters(it.text, letters)}
                  </p>
                  {at && <ReviewAssistantStamp provider={phase.session.provider} at={at} />}
                </li>
              );
            })}
          </ol>
        )}
        {phase.name === "session" && !fold.ready && !over && <p className="text-meta text-muted-foreground">{T.STARTING}</p>}
        {streamFailed && (
          <p role="alert" className="flex flex-wrap items-center gap-2 text-body text-danger">
            {T.UPDATES_STOPPED(streamFailed.message)}
            <Button type="button" size="sm" variant="outline" onClick={streamFailed.reconnect}>
              {T.RECONNECT}
            </Button>
          </p>
        )}
        {chatError && (
          <p role="alert" className="text-body text-danger">
            {chatError}
          </p>
        )}
        {over && (
          <div className="flex flex-wrap items-center gap-2">
            {!endedByPerson && (
              <p className="text-body text-muted-foreground">
                {fold.providerError && session ? T.PROVIDER_ERROR(session.provider) : fold.toolsUnavailable ? T.TOOLS_UNAVAILABLE : T.REVIEW_ENDED}
              </p>
            )}
            <Button type="button" size="sm" variant="outline" onClick={begin}>
              {T.START_AGAIN}
            </Button>
          </div>
        )}
        {(phase.name === "ready" || phase.name === "session") && !over && (
          <>
            <div className="flex flex-wrap gap-1.5">
              <Button type="button" size="sm" variant="outline" disabled={!canSend} onClick={() => ask(T.REVIEW_EXPLAIN)}>
                {T.REVIEW_EXPLAIN}
              </Button>
            </div>
            <div>
              <p className="label-eyebrow">{T.REVIEW_TRY_ASKING}</p>
              <div className="mt-1.5 flex flex-wrap gap-1.5">
                {questionsFor(change).map((q) => (
                  <button
                    key={q}
                    type="button"
                    disabled={!canSend}
                    onClick={() => ask(q)}
                    className="max-w-full whitespace-normal rounded-full border border-border px-2.5 py-1 text-left text-meta text-foreground disabled:opacity-50"
                  >
                    {q}
                  </button>
                ))}
              </div>
            </div>
            <form
              className="flex items-end gap-2 rounded-xl border border-input px-2 py-1.5"
              onSubmit={(e) => {
                e.preventDefault();
                ask(text);
              }}
            >
              <textarea
                aria-label={T.REVIEW_ASK_PLACEHOLDER}
                placeholder={T.REVIEW_ASK_PLACEHOLDER}
                rows={2}
                value={text}
                disabled={!canSend}
                onChange={(e) => setText(e.target.value)}
                onKeyDown={(e) => {
                  if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
                    e.preventDefault();
                    ask(text);
                  }
                }}
                className="min-h-9 min-w-0 flex-1 resize-none bg-transparent text-sm outline-none disabled:opacity-50"
              />
              <Button type="submit" size="icon" aria-label={T.SEND} disabled={!canSend || text.trim() === ""}>
                <SendHorizontal aria-hidden="true" className="size-4" />
              </Button>
            </form>
          </>
        )}
        <p className="text-meta text-muted-foreground">
          {T.REVIEW_READS} {T.REVIEW_CAN_BE_WRONG}
        </p>
      </div>
    </aside>
  );
}
