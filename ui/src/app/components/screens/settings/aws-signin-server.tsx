/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The AWS sign-in wardynd runs itself (WARDYN_AWS_SIGNIN=server): the approved
// mock's states 1 to 4d. The pane's POST answered the link and code as JSON, so
// there is no sandbox, no terminal and nothing scraped. This polls GET no
// faster than the server's interval_seconds, shows the account and role picker
// when the provider pins none, and ends on done, expired, denied or failed with
// the server's reason. Cancel only closes the door: the server keeps no run to
// stop, and the next sign-in replaces an unfinished one.
import * as React from "react";
import { ChevronDown, ChevronRight, CircleCheck, ExternalLink, Loader2, Search, TriangleAlert } from "lucide-react";
import { HttpError } from "../../../lib/api/core";
import {
  awsUnreachableHost,
  modelProviderSignIn,
  type AwsServerSignIn,
  type AwsSignInAccount,
} from "../../../lib/api/model-provider-signin";
import { useCopyToClipboard } from "../../../lib/use-copy-to-clipboard";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { CopyButton } from "../../wardyn/copy-button";
import { Chip } from "../../wardyn/primitives";
import { openSignInTab } from "./auth-tab-handle";
import { AWS_SIGNIN } from "./login-pane-copy";

const REASON_UNREACHABLE = "aws_signin_unreachable";
const REASON_REFUSED = "aws_refused";

// How often to ask when the server names no interval.
const DEFAULT_INTERVAL_S = 5;
// A 429 doubles the wait, up to this.
const MAX_INTERVAL_S = 60;
// AWS unreachable on this many reads in a row ends the sign-in on the final 4d.
const MAX_MISSES = 3;
// A failed read declares the code expired only when the read before it failed too, and the server's
// expires_at is this far behind the browser's clock.
const EXPIRY_GRACE_MS = 30_000;
const EXPIRY_FAILED_READS = 2;

const isEnded = (s: AwsServerSignIn["state"]) => s !== "waiting" && s !== "choose";

function mmss(ms: number): string {
  const s = Math.max(0, Math.ceil(ms / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

// 4821 0937 1156: an account id is twelve digits, read in fours.
function groupAccountId(id: string): string {
  return /^\d{12}$/.test(id) ? id.replace(/(\d{4})(?=\d)/g, "$1 ") : id;
}

/** An RFC3339 time as the person's own clock reads it; "" for none. */
export function localTime(iso: string): string {
  const t = Date.parse(iso);
  return t ? new Date(t).toLocaleString(undefined, { month: "short", day: "numeric", hour: "numeric", minute: "2-digit" }) : "";
}

type Choice = { accountId: string; accountName: string; role: string };

/** One of the ended states: what happened, and that nothing was signed in. */
function Outcome({
  tone,
  chip,
  title,
  body,
  foot,
  detail,
  onRetry,
  onClose,
  copyDetails,
}: {
  tone: "warning" | "danger";
  chip: string;
  title: string;
  body?: React.ReactNode;
  foot?: string;
  // The server's own words, shown in the wire-value style the sandbox's refusals use.
  detail?: string;
  onRetry: () => void;
  onClose: () => void;
  // 4c and 4d offer the details instead of Close.
  copyDetails?: string;
}) {
  const { copied, copy } = useCopyToClipboard();
  return (
    <div className="space-y-3" data-testid="aws-signin-outcome">
      <div
        role="alert"
        className={`space-y-1.5 rounded-lg border p-3 text-body ${tone === "warning" ? "border-warning/30 bg-warning-subtle" : "border-danger/30 bg-danger-subtle"}`}
      >
        <div className="flex items-start gap-2">
          <TriangleAlert className={`mt-0.5 size-4 shrink-0 ${tone === "warning" ? "text-warning" : "text-danger"}`} aria-hidden />
          <p className="flex-1 font-semibold text-foreground">{title}</p>
          <Chip tone={tone}>{chip}</Chip>
        </div>
        {body && <p className="text-foreground">{body}</p>}
        {detail && <p className="break-words font-mono text-xs text-foreground">{detail}</p>}
        {foot && <p className="text-xs text-muted-foreground">{foot}</p>}
      </div>
      <div className="flex flex-wrap gap-2">
        <Button size="sm" onClick={onRetry}>
          {AWS_SIGNIN.TRY_AGAIN}
        </Button>
        {copyDetails === undefined ? (
          <Button size="sm" variant="ghost" onClick={onClose}>
            {AWS_SIGNIN.CLOSE}
          </Button>
        ) : (
          <Button size="sm" variant="ghost" onClick={() => void copy(copyDetails)}>
            {copied ? "Copied" : AWS_SIGNIN.COPY_DETAILS}
          </Button>
        )}
      </div>
    </div>
  );
}

/** The POST is in flight: the answer is the link and code, or the run a sign-in sandbox started in. */
export function AwsSignInLaunching({ onCancel }: { onCancel: () => void }) {
  return (
    <div className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-4" data-testid="aws-signin-launching">
      <p role="status" className="flex items-center gap-2 text-body text-foreground">
        <Loader2 className="size-3.5 animate-spin text-primary" aria-hidden /> {AWS_SIGNIN.LAUNCHING}
      </p>
      <Button size="sm" variant="ghost" onClick={onCancel}>
        {AWS_SIGNIN.CANCEL}
      </Button>
    </div>
  );
}

/** 4d: AWS gave Wardyn no answer. The server names the host it tried when it knows it. */
function Unreachable({ host, details, onRetry, onClose }: { host: string; details: string; onRetry: () => void; onClose: () => void }) {
  return (
    <Outcome
      tone="danger"
      chip={AWS_SIGNIN.CHIP_UNREACHABLE}
      title={AWS_SIGNIN.UNREACHABLE_TITLE}
      body={
        host ? (
          <>
            {AWS_SIGNIN.UNREACHABLE_LEAD_HOST} <span className="font-mono text-xs">{host}</span>
            {AWS_SIGNIN.UNREACHABLE_TAIL}
          </>
        ) : (
          AWS_SIGNIN.UNREACHABLE_BODY
        )
      }
      foot={AWS_SIGNIN.UNREACHABLE_FOOT}
      copyDetails={details}
      onRetry={onRetry}
      onClose={onClose}
    />
  );
}

/** The POST itself refused: AWS refused the sign-in (4c) or Wardyn could not reach AWS (4d). */
export function AwsSignInStartRefused({
  reason,
  message,
  awsCode = "",
  host = "",
  onRetry,
  onCancel,
}: {
  reason: string;
  message: string;
  // The code AWS answered, from the envelope's detail.
  awsCode?: string;
  host?: string;
  onRetry: () => void;
  onCancel: () => void;
}) {
  const details = [reason, awsCode && `AWS said: ${awsCode}`, message].filter(Boolean).join(": ");
  return (
    <div className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-4" data-testid="aws-signin-server">
      {reason === REASON_UNREACHABLE ? (
        <Unreachable host={host} details={details} onRetry={onRetry} onClose={onCancel} />
      ) : (
        <Outcome
          tone="danger"
          chip={AWS_SIGNIN.CHIP_REFUSED}
          title={AWS_SIGNIN.REFUSED_TITLE}
          body={message}
          detail={awsCode ? AWS_SIGNIN.AWS_SAID(awsCode) : undefined}
          foot={AWS_SIGNIN.REFUSED_FOOT}
          copyDetails={details}
          onRetry={onRetry}
          onClose={onCancel}
        />
      )}
    </div>
  );
}

function ReadingCode({
  view,
  expiresMs,
  totalMs,
  notice,
  onCancel,
}: {
  view: AwsServerSignIn;
  expiresMs: number;
  totalMs: number;
  // AWS could not be reached on the last read; the sign-in is kept and the code still works.
  notice: boolean;
  onCancel: () => void;
}) {
  const [now, setNow] = React.useState(() => Date.now());
  React.useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  const left = expiresMs ? Math.max(0, expiresMs - now) : 0;
  const pct = expiresMs && totalMs > 0 ? Math.min(100, (left / totalMs) * 100) : 0;
  return (
    <div className="space-y-3" data-testid="aws-signin-waiting">
      {notice && <MissedRead />}
      <p className="text-body text-foreground">{AWS_SIGNIN.LEAD}</p>
      <Button size="default" className="w-full" onClick={() => openSignInTab(view.verificationUrl)}>
        {AWS_SIGNIN.OPEN} <ExternalLink className="size-3.5" aria-hidden />
      </Button>
      <div className="flex items-center gap-2">
        <span
          className="min-w-0 flex-1 truncate rounded-md border border-border bg-background/70 px-2.5 py-2 font-mono text-xs"
          data-testid="aws-signin-link"
        >
          {view.verificationUrl}
        </span>
        <CopyButton
          text={view.verificationUrl}
          label={AWS_SIGNIN.COPY_LINK}
          className="size-9 shrink-0 justify-center rounded-md border border-border-strong bg-surface-2 text-foreground"
          iconClassName="size-3.5"
        />
      </div>
      <div className="space-y-1.5">
        <p className="label-eyebrow">{AWS_SIGNIN.CODE_LABEL}</p>
        <div className="flex items-center gap-2">
          <code
            className="flex-1 rounded-lg border border-border-strong bg-background px-4 py-3 text-center font-mono text-2xl font-semibold tracking-[0.12em]"
            data-testid="aws-signin-code"
          >
            {view.userCode}
          </code>
          <CopyButton
            text={view.userCode}
            label={AWS_SIGNIN.COPY_CODE}
            className="h-14 w-11 shrink-0 justify-center rounded-md border border-border-strong bg-surface-2 text-foreground"
            iconClassName="size-3.5"
          />
        </div>
      </div>
      <div className="space-y-1.5">
        <div className="flex items-center gap-2 text-body">
          <Loader2 className="size-3.5 animate-spin text-primary" aria-hidden />
          <p role="status" className="flex-1">
            {AWS_SIGNIN.WAITING}
          </p>
          {expiresMs > 0 && <span className="font-mono text-xs text-muted-foreground">{AWS_SIGNIN.EXPIRES_IN(mmss(left))}</span>}
        </div>
        {expiresMs > 0 && (
          <div className="h-1 overflow-hidden rounded-full bg-muted" aria-hidden>
            <div className="h-full bg-primary" style={{ width: `${pct}%` }} />
          </div>
        )}
      </div>
      <p className="flex items-start gap-2 rounded-lg border border-border bg-background/70 px-3 py-2 text-xs text-foreground">
        <TriangleAlert className="mt-0.5 size-3.5 shrink-0 text-warning" aria-hidden />
        <span>{AWS_SIGNIN.CHECK_NOTE}</span>
      </p>
      <div className="flex justify-end">
        <Button size="sm" variant="ghost" onClick={onCancel}>
          {AWS_SIGNIN.CANCEL}
        </Button>
      </div>
    </div>
  );
}

function Picker({
  accounts,
  busy,
  error,
  onChoose,
  onCancel,
}: {
  accounts: AwsSignInAccount[];
  busy: boolean;
  error: string;
  onChoose: (c: Choice) => void;
  onCancel: () => void;
}) {
  const [query, setQuery] = React.useState("");
  const [open, setOpen] = React.useState<Set<string>>(() => new Set(accounts.slice(0, 1).map((a) => a.accountId)));
  const [picked, setPicked] = React.useState<Choice | null>(null);
  const q = query.trim().toLowerCase();
  const shown = React.useMemo(
    () =>
      accounts
        .map((a) => {
          const named = `${a.accountName} ${a.accountId}`.toLowerCase().includes(q);
          return { a, roles: named ? a.roles : a.roles.filter((r) => r.toLowerCase().includes(q)), named };
        })
        .filter((x) => !q || x.named || x.roles.length > 0),
    [accounts, q],
  );
  const keyOf = (accountId: string, role: string) => `${accountId}:${role}`;
  const toggle = (id: string) =>
    setOpen((prev) => {
      const next = new Set(prev);
      if (!next.delete(id)) next.add(id);
      return next;
    });
  return (
    <div className="space-y-3" data-testid="aws-signin-choose">
      <p className="text-body text-foreground">{AWS_SIGNIN.CHOOSE_LEAD}</p>
      <label className="flex h-9 items-center gap-2 rounded-md border border-border bg-surface-2 px-2.5 text-body text-muted-foreground">
        <Search className="size-3.5 shrink-0" aria-hidden />
        <Input
          aria-label={AWS_SIGNIN.SEARCH_LABEL}
          placeholder={AWS_SIGNIN.SEARCH_PLACEHOLDER(accounts.length)}
          value={query}
          onChange={(e) => setQuery(e.target.value)}
          className="h-7 flex-1 border-0 bg-transparent px-0 shadow-none focus-visible:ring-0"
        />
      </label>
      <RadioGroup
        aria-label={AWS_SIGNIN.CHOOSE_GROUP}
        className="max-h-72 gap-0 overflow-y-auto rounded-lg border border-border"
        value={picked ? keyOf(picked.accountId, picked.role) : ""}
        onValueChange={(v) => {
          for (const a of accounts) {
            const role = a.roles.find((r) => keyOf(a.accountId, r) === v);
            if (role !== undefined) setPicked({ accountId: a.accountId, accountName: a.accountName, role });
          }
        }}
      >
        {shown.length === 0 && <p className="px-3 py-3 text-body text-muted-foreground">{AWS_SIGNIN.NO_MATCH}</p>}
        {shown.map(({ a, roles }) => {
          const expanded = !!q || open.has(a.accountId);
          return (
            <div key={a.accountId} className="border-b border-border last:border-b-0">
              <button
                type="button"
                aria-expanded={expanded}
                onClick={() => toggle(a.accountId)}
                className="flex w-full items-center gap-2.5 px-3 py-2.5 text-left text-body"
              >
                {expanded ? <ChevronDown className="size-3" aria-hidden /> : <ChevronRight className="size-3" aria-hidden />}
                <span className="flex-1 font-medium">{a.accountName}</span>
                <span className="font-mono text-xs text-muted-foreground">{groupAccountId(a.accountId)}</span>
              </button>
              {expanded &&
                roles.map((r) => (
                  <RadioGroupItem
                    key={r}
                    variant="plain"
                    value={keyOf(a.accountId, r)}
                    aria-label={`${a.accountName}, ${r}`}
                    className="group flex w-full items-center gap-2.5 py-2 pr-3 pl-9 text-left text-body hover:bg-accent focus-visible:ring-[3px] focus-visible:ring-ring"
                  >
                    <span
                      aria-hidden
                      className="size-3.5 shrink-0 rounded-full border border-border-strong group-data-[state=checked]:border-primary group-data-[state=checked]:bg-primary/60"
                    />
                    <span className="flex-1">{r}</span>
                  </RadioGroupItem>
                ))}
            </div>
          );
        })}
      </RadioGroup>
      {error && (
        <p role="alert" className="text-xs text-danger">
          {error}
        </p>
      )}
      <div className="flex justify-end gap-2">
        <Button size="sm" variant="ghost" onClick={onCancel}>
          {AWS_SIGNIN.CANCEL}
        </Button>
        <Button size="sm" disabled={!picked || busy} onClick={() => picked && onChoose(picked)}>
          {busy && <Loader2 className="size-3.5 animate-spin" aria-hidden />}
          {busy ? AWS_SIGNIN.CHOOSING : AWS_SIGNIN.CHOOSE_BUTTON}
        </Button>
      </div>
    </div>
  );
}

/** The last read could not reach AWS: the link, code or list stays and Wardyn asks again. */
function MissedRead() {
  return (
    <p role="status" className="flex items-start gap-2 rounded-lg border border-warning/30 bg-warning-subtle px-3 py-2 text-xs text-foreground" data-testid="aws-signin-missed">
      <TriangleAlert className="mt-0.5 size-3.5 shrink-0 text-warning" aria-hidden />
      <span>{AWS_SIGNIN.MISSED_READ}</span>
    </p>
  );
}

function SignedIn({ view, chosen, onDone }: { view: AwsServerSignIn; chosen: Choice | null; onDone: () => void }) {
  // The done reply names what was stored; the person's own pick fills what it does not say yet.
  const accountId = view.accountId || chosen?.accountId || "";
  const account = view.accountName || chosen?.accountName || accountId;
  const role = view.roleName || chosen?.role || "";
  const renews = localTime(view.renewsUntil);
  return (
    <div className="space-y-3" data-testid="aws-signin-done">
      {(account || role || renews) && (
        <dl className="grid grid-cols-[6.5rem_minmax(0,1fr)] gap-x-3.5 gap-y-2 text-body">
          {role && account && (
            <>
              <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_AS}</dt>
              <dd>{AWS_SIGNIN.DONE_AS_VALUE(role, account)}</dd>
            </>
          )}
          {account && (
            <>
              <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_ACCOUNT}</dt>
              <dd>
                {account}
                {accountId && account !== accountId && (
                  <span className="ml-1.5 font-mono text-xs text-muted-foreground">{groupAccountId(accountId)}</span>
                )}
              </dd>
            </>
          )}
          {role && (
            <>
              <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_ROLE}</dt>
              <dd>{role}</dd>
            </>
          )}
          {renews && (
            <>
              <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_RENEWS}</dt>
              <dd>{AWS_SIGNIN.DONE_RENEWS_VALUE(renews)}</dd>
            </>
          )}
        </dl>
      )}
      <p className="text-xs text-muted-foreground">{AWS_SIGNIN.DONE_NOTE}</p>
      <div className="flex justify-end">
        <Button size="sm" onClick={onDone}>
          {AWS_SIGNIN.DONE_BUTTON}
        </Button>
      </div>
    </div>
  );
}

/** The ended states of a sign-in the server ran: what the server said, in the mock's words. */
function EndedOutcome({ view, sawChoose, onRetry, onClose }: { view: AwsServerSignIn; sawChoose: boolean; onRetry: () => void; onClose: () => void }) {
  const common = { onRetry, onClose };
  if (view.state === "expired") {
    return (
      <Outcome
        tone="warning"
        chip={AWS_SIGNIN.CHIP_EXPIRED}
        title={sawChoose ? AWS_SIGNIN.EXPIRED_CHOOSING_TITLE : AWS_SIGNIN.EXPIRED_TITLE}
        body={sawChoose ? AWS_SIGNIN.EXPIRED_CHOOSING_BODY : AWS_SIGNIN.EXPIRED_BODY}
        {...common}
      />
    );
  }
  if (view.state === "denied") {
    return <Outcome tone="danger" chip={AWS_SIGNIN.CHIP_DENIED} title={AWS_SIGNIN.DENIED_TITLE} body={AWS_SIGNIN.DENIED_BODY} {...common} />;
  }
  if (view.state === "none") {
    // The server no longer holds this sign-in: it may have finished, so the sentence does not say nothing was stored.
    return <Outcome tone="warning" chip={AWS_SIGNIN.CHIP_ENDED} title={AWS_SIGNIN.NONE_TITLE} body={AWS_SIGNIN.NONE_BODY} {...common} />;
  }
  if (view.reason === REASON_REFUSED) {
    return (
      <Outcome
        tone="danger"
        chip={AWS_SIGNIN.CHIP_REFUSED}
        title={AWS_SIGNIN.REFUSED_TITLE}
        detail={view.awsCode ? AWS_SIGNIN.AWS_SAID(view.awsCode) : undefined}
        foot={AWS_SIGNIN.REFUSED_FOOT}
        copyDetails={[view.reason, view.awsCode].filter(Boolean).join(": ")}
        {...common}
      />
    );
  }
  return (
    <Outcome
      tone="danger"
      chip={AWS_SIGNIN.CHIP_FAILED}
      title={AWS_SIGNIN.FAILED_TITLE}
      body={AWS_SIGNIN.FAILED_REASONS[view.reason] ?? AWS_SIGNIN.FAILED_BODY}
      copyDetails={view.reason || view.state}
      {...common}
    />
  );
}

export function AwsSignInServer({
  modelProvider,
  providerName,
  start,
  onDone,
  onCancel,
  onRetry,
}: {
  modelProvider: string;
  // The provider's own name; the id when none is known.
  providerName?: string;
  // The POST's answer: waiting, with the link and code.
  start: AwsServerSignIn;
  onDone: () => void;
  onCancel: () => void;
  // Starts a new sign-in (the pane's own launch): this one is over.
  onRetry: () => void;
}) {
  const [view, setView] = React.useState(start);
  // AWS could not be reached on this many reads in a row, and the host the last one named.
  const [misses, setMisses] = React.useState(0);
  const [missedHost, setMissedHost] = React.useState("");
  const [chosen, setChosen] = React.useState<Choice | null>(null);
  const [choosing, setChoosing] = React.useState(false);
  const [choiceError, setChoiceError] = React.useState("");
  // Bumped to ask now, after a choice the server says it can no longer take.
  const [kick, setKick] = React.useState(0);
  const sawChoose = React.useRef(false);
  const startedMs = React.useRef(Date.now());
  const intervalS = React.useRef(start.intervalSeconds || DEFAULT_INTERVAL_S);
  const baseIntervalS = React.useRef(intervalS.current);
  const expiresMs = view.expiresAt ? Date.parse(view.expiresAt) || 0 : 0;
  const expiresRef = React.useRef(expiresMs);
  expiresRef.current = expiresMs;
  const failedReads = React.useRef(0);
  const stateRef = React.useRef(view.state);
  stateRef.current = view.state;
  if (view.state === "choose") sawChoose.current = true;

  const id = start.signInId;
  const ended = isEnded(view.state);
  // The final 4d: AWS missed MAX_MISSES reads in a row, or the code ran out with AWS still unreachable.
  const pastExpiry = view.state === "waiting" && expiresMs > 0 && Date.now() > expiresMs;
  const finalUnreachable = !ended && misses > 0 && (misses >= MAX_MISSES || pastExpiry);
  const polling = !ended && !finalUnreachable;
  React.useEffect(() => {
    if (!polling) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const schedule = () => {
      timer = setTimeout(() => void tick(), Math.max(1, intervalS.current) * 1000);
    };
    // A read that failed for a reason that is not AWS's: ask again, unless reads keep failing and the
    // server's expires_at, with a grace for clock skew, has passed.
    const retry = () => {
      failedReads.current += 1;
      if (
        stateRef.current === "waiting" &&
        failedReads.current >= EXPIRY_FAILED_READS &&
        expiresRef.current > 0 &&
        Date.now() > expiresRef.current + EXPIRY_GRACE_MS
      ) {
        setView((prev) => (isEnded(prev.state) ? prev : { ...prev, state: "expired", reason: "device_code_expired" }));
        return;
      }
      schedule();
    };
    const tick = async () => {
      try {
        const next = await modelProviderSignIn.pollSignIn(modelProvider, id);
        if (cancelled) return;
        failedReads.current = 0;
        setMisses(0);
        intervalS.current = next.intervalSeconds > 0 ? next.intervalSeconds : baseIntervalS.current;
        baseIntervalS.current = intervalS.current;
        // An answer that lands after the sign-in ended (a choice stored while this read was in flight) is stale.
        setView((prev) =>
          isEnded(prev.state)
            ? prev
            : {
                ...prev,
                ...next,
                verificationUrl: next.verificationUrl || prev.verificationUrl,
                userCode: next.userCode || prev.userCode,
                expiresAt: next.expiresAt || prev.expiresAt,
              },
        );
        if (isEnded(next.state)) return;
      } catch (e) {
        if (cancelled) return;
        if (e instanceof HttpError && e.reason === REASON_UNREACHABLE) {
          setMisses((m) => m + 1);
          setMissedHost(awsUnreachableHost(e));
          // The effect re-runs when misses reaches the cap; until then keep asking.
          schedule();
          return;
        }
        if (e instanceof HttpError && e.status === 429) {
          intervalS.current = Math.min(MAX_INTERVAL_S, intervalS.current * 2);
        } else if (e instanceof HttpError && e.status >= 400 && e.status < 500) {
          // The server will not answer this read (a roster edit, a sign-out): asking again earns the same.
          setView((prev) => (isEnded(prev.state) ? prev : { ...prev, state: "failed", reason: "" }));
          return;
        }
        // A 429, a dropped connection or a 5xx is not an outcome: the sign-in is kept, so ask again.
        retry();
        return;
      }
      schedule();
    };
    // The first read comes an interval after the POST, never sooner.
    if (kick > 0) void tick();
    else schedule();
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [modelProvider, id, polling, kick]);

  // A choice stores the session without a reply body: one read after it fetches what was stored.
  // It counts as made only once it answered, so a StrictMode re-run of the effect still makes it.
  const fetchedAfterChoice = React.useRef(false);
  React.useEffect(() => {
    if (view.state !== "done" || !chosen || view.renewsUntil || fetchedAfterChoice.current) return;
    let cancelled = false;
    void modelProviderSignIn.pollSignIn(modelProvider, id).then(
      (next) => {
        if (cancelled) return;
        fetchedAfterChoice.current = true;
        if (next.state === "done") setView((prev) => ({ ...prev, ...next, accounts: [] }));
      },
      () => {},
    );
    return () => {
      cancelled = true;
    };
  }, [view.state, view.renewsUntil, chosen, modelProvider, id]);

  const choose = async (c: Choice) => {
    setChoosing(true);
    setChoiceError("");
    try {
      const reply = await modelProviderSignIn.chooseSignIn(modelProvider, id, c.accountId, c.role);
      if (reply && reply.state !== "done") {
        // A 200 that is not done stored nothing (the provider changed, the store refused, the sign-in is gone):
        // it ends through the same outcome a poll would show, never as signed in.
        setView((prev) => ({ ...prev, state: reply.state, reason: reply.reason, awsCode: reply.awsCode, accounts: [] }));
        return;
      }
      setChosen(c);
      // Stored: that wins over anything a read in flight says.
      setView((prev) => ({ ...prev, state: "done", accounts: [] }));
    } catch (e) {
      const refused = e instanceof HttpError && e.reason === "signin_choice_not_listed";
      setChoiceError(refused ? AWS_SIGNIN.CHOICE_REFUSED : e instanceof Error ? e.message : String(e));
      if (e instanceof HttpError && e.status === 409) setKick((k) => k + 1);
    } finally {
      setChoosing(false);
    }
  };

  const name = providerName || modelProvider;
  const chip =
    view.state === "done" ? { tone: "success" as const, label: AWS_SIGNIN.CHIP_SIGNED_IN }
    : view.state === "choose" ? { tone: "success" as const, label: AWS_SIGNIN.CHIP_APPROVED }
    : view.state === "waiting" ? { tone: "info" as const, label: AWS_SIGNIN.CHIP_WAITING }
    : null;
  // The dialog already titles a waiting sign-in; the other states name where it has got to.
  const title = view.state === "done" ? AWS_SIGNIN.DONE_TITLE : view.state === "choose" ? AWS_SIGNIN.CHOOSE_TITLE : "";
  const details = [REASON_UNREACHABLE, missedHost].filter(Boolean).join(": ");

  return (
    <section aria-label={title || AWS_SIGNIN.TITLE} className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-4" data-testid="aws-signin-server">
      {chip && !finalUnreachable && (
        <div className="flex items-center gap-2">
          {view.state === "done" && <CircleCheck className="size-5 text-success" aria-hidden />}
          {title ? <h3 className="flex-1 text-base font-semibold">{title}</h3> : <span className="flex-1 text-body font-medium">{name}</span>}
          {title && view.state !== "done" && <span className="text-xs text-muted-foreground">{name}</span>}
          <Chip tone={chip.tone}>{chip.label}</Chip>
        </div>
      )}
      {finalUnreachable ? (
        <Unreachable host={missedHost} details={details} onRetry={onRetry} onClose={onCancel} />
      ) : view.state === "waiting" ? (
        <ReadingCode view={view} expiresMs={expiresMs} totalMs={expiresMs - startedMs.current} notice={misses > 0} onCancel={onCancel} />
      ) : view.state === "choose" ? (
        <>
          {misses > 0 && <MissedRead />}
          <Picker accounts={view.accounts} busy={choosing} error={choiceError} onChoose={(c) => void choose(c)} onCancel={onCancel} />
        </>
      ) : view.state === "done" ? (
        <SignedIn view={view} chosen={chosen} onDone={onDone} />
      ) : (
        <EndedOutcome view={view} sawChoose={sawChoose.current} onRetry={onRetry} onClose={onCancel} />
      )}
    </section>
  );
}
