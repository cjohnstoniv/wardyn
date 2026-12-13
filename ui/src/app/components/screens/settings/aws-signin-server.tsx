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

const isEnded = (s: AwsServerSignIn["state"]) => s !== "waiting" && s !== "choose";

function mmss(ms: number): string {
  const s = Math.max(0, Math.ceil(ms / 1000));
  return `${Math.floor(s / 60)}:${String(s % 60).padStart(2, "0")}`;
}

// 4821 0937 1156: an account id is twelve digits, read in fours.
function groupAccountId(id: string): string {
  return /^\d{12}$/.test(id) ? id.replace(/(\d{4})(?=\d)/g, "$1 ") : id;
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
  body?: string;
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

/** The POST itself refused: AWS refused the sign-in (4c) or Wardyn could not reach AWS (4d). */
export function AwsSignInStartRefused({
  reason,
  message,
  onRetry,
  onCancel,
}: {
  reason: string;
  message: string;
  onRetry: () => void;
  onCancel: () => void;
}) {
  return (
    <div className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-4" data-testid="aws-signin-server">
      {reason === REASON_UNREACHABLE ? (
        <Outcome
          tone="danger"
          chip={AWS_SIGNIN.CHIP_UNREACHABLE}
          title={AWS_SIGNIN.UNREACHABLE_TITLE}
          body={AWS_SIGNIN.UNREACHABLE_BODY}
          foot={AWS_SIGNIN.UNREACHABLE_FOOT}
          copyDetails={`${reason}: ${message}`}
          onRetry={onRetry}
          onClose={onCancel}
        />
      ) : (
        <Outcome
          tone="danger"
          chip={AWS_SIGNIN.CHIP_REFUSED}
          title={AWS_SIGNIN.REFUSED_TITLE}
          detail={message}
          foot={AWS_SIGNIN.REFUSED_FOOT}
          copyDetails={`${reason}: ${message}`}
          onRetry={onRetry}
          onClose={onCancel}
        />
      )}
    </div>
  );
}

function ReadingCode({ view, expiresMs, totalMs, onCancel }: { view: AwsServerSignIn; expiresMs: number; totalMs: number; onCancel: () => void }) {
  const [now, setNow] = React.useState(() => Date.now());
  React.useEffect(() => {
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, []);
  const left = expiresMs ? Math.max(0, expiresMs - now) : 0;
  const pct = expiresMs && totalMs > 0 ? Math.min(100, (left / totalMs) * 100) : 0;
  return (
    <div className="space-y-3" data-testid="aws-signin-waiting">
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

function SignedIn({ chosen, onDone }: { chosen: Choice | null; onDone: () => void }) {
  return (
    <div className="space-y-3" data-testid="aws-signin-done">
      {chosen && (
        <dl className="grid grid-cols-[6.5rem_minmax(0,1fr)] gap-x-3.5 gap-y-2 text-body">
          <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_ACCOUNT}</dt>
          <dd>
            {chosen.accountName} <span className="font-mono text-xs text-muted-foreground">{groupAccountId(chosen.accountId)}</span>
          </dd>
          <dt className="text-muted-foreground">{AWS_SIGNIN.DONE_ROLE}</dt>
          <dd>{chosen.role}</dd>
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
  if (view.reason === REASON_REFUSED) {
    return (
      <Outcome
        tone="danger"
        chip={AWS_SIGNIN.CHIP_REFUSED}
        title={AWS_SIGNIN.REFUSED_TITLE}
        foot={AWS_SIGNIN.REFUSED_FOOT}
        copyDetails={view.reason}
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
  start,
  onDone,
  onCancel,
  onRetry,
}: {
  modelProvider: string;
  // The POST's answer: waiting, with the link and code.
  start: AwsServerSignIn;
  onDone: () => void;
  onCancel: () => void;
  // Starts a new sign-in (the pane's own launch): this one is over.
  onRetry: () => void;
}) {
  const [view, setView] = React.useState(start);
  const [unreachable, setUnreachable] = React.useState(false);
  const [chosen, setChosen] = React.useState<Choice | null>(null);
  const [choosing, setChoosing] = React.useState(false);
  const [choiceError, setChoiceError] = React.useState("");
  // Bumped to ask now, after a choice the server says it can no longer take.
  const [kick, setKick] = React.useState(0);
  const sawChoose = React.useRef(false);
  const startedMs = React.useRef(Date.now());
  const intervalS = React.useRef(start.intervalSeconds || DEFAULT_INTERVAL_S);
  if (view.state === "choose") sawChoose.current = true;

  const id = start.signInId;
  const ended = isEnded(view.state);
  React.useEffect(() => {
    if (ended) return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const schedule = () => {
      timer = setTimeout(() => void tick(), Math.max(1, intervalS.current) * 1000);
    };
    const tick = async () => {
      try {
        const next = await modelProviderSignIn.pollSignIn(modelProvider, id);
        if (cancelled) return;
        setUnreachable(false);
        if (next.intervalSeconds > 0) intervalS.current = next.intervalSeconds;
        setView((prev) => ({ ...prev, ...next, accounts: next.accounts, verificationUrl: next.verificationUrl || prev.verificationUrl, userCode: next.userCode || prev.userCode, expiresAt: next.expiresAt || prev.expiresAt }));
        if (isEnded(next.state)) return;
      } catch (e) {
        if (cancelled) return;
        if (e instanceof HttpError && e.reason === REASON_UNREACHABLE) {
          setUnreachable(true);
        } else if (e instanceof HttpError && e.status >= 400 && e.status < 500) {
          // The server will not answer this read (a roster edit, a sign-out): asking again earns the same.
          setView((prev) => ({ ...prev, state: "failed", reason: "" }));
          return;
        }
        // A dropped connection or a 5xx is not an outcome: the sign-in is kept, so ask again.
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
  }, [modelProvider, id, ended, kick]);

  const choose = async (c: Choice) => {
    setChoosing(true);
    setChoiceError("");
    try {
      await modelProviderSignIn.chooseSignIn(modelProvider, id, c.accountId, c.role);
      setChosen(c);
      setView((prev) => ({ ...prev, state: "done", accounts: [] }));
    } catch (e) {
      const refused = e instanceof HttpError && e.reason === "signin_choice_not_listed";
      setChoiceError(refused ? AWS_SIGNIN.CHOICE_REFUSED : e instanceof Error ? e.message : String(e));
      if (e instanceof HttpError && e.status === 409) setKick((k) => k + 1);
    } finally {
      setChoosing(false);
    }
  };

  const expiresMs = view.expiresAt ? Date.parse(view.expiresAt) || 0 : 0;
  const chip =
    view.state === "done" ? { tone: "success" as const, label: AWS_SIGNIN.CHIP_SIGNED_IN }
    : view.state === "choose" ? { tone: "success" as const, label: AWS_SIGNIN.CHIP_APPROVED }
    : view.state === "waiting" ? { tone: "info" as const, label: AWS_SIGNIN.CHIP_WAITING }
    : null;
  const title = view.state === "done" ? AWS_SIGNIN.DONE_TITLE : view.state === "choose" ? AWS_SIGNIN.CHOOSE_TITLE : AWS_SIGNIN.TITLE;

  return (
    <section aria-label={title} className="space-y-3 rounded-lg border border-border bg-surface-2/40 p-4" data-testid="aws-signin-server">
      {chip && (
        <div className="flex items-center gap-2">
          {view.state === "done" && <CircleCheck className="size-5 text-success" aria-hidden />}
          <h3 className="flex-1 text-base font-semibold">{title}</h3>
          {view.state !== "done" && <span className="text-xs text-muted-foreground">{modelProvider}</span>}
          <Chip tone={chip.tone}>{chip.label}</Chip>
        </div>
      )}
      {unreachable && !ended ? (
        <Outcome
          tone="danger"
          chip={AWS_SIGNIN.CHIP_UNREACHABLE}
          title={AWS_SIGNIN.UNREACHABLE_TITLE}
          body={AWS_SIGNIN.UNREACHABLE_BODY}
          foot={AWS_SIGNIN.UNREACHABLE_FOOT}
          copyDetails={REASON_UNREACHABLE}
          onRetry={onRetry}
          onClose={onCancel}
        />
      ) : view.state === "waiting" ? (
        <ReadingCode view={view} expiresMs={expiresMs} totalMs={expiresMs - startedMs.current} onCancel={onCancel} />
      ) : view.state === "choose" ? (
        <Picker accounts={view.accounts} busy={choosing} error={choiceError} onChoose={(c) => void choose(c)} onCancel={onCancel} />
      ) : view.state === "done" ? (
        <SignedIn chosen={chosen} onDone={onDone} />
      ) : (
        <EndedOutcome view={view} sawChoose={sawChoose.current} onRetry={onRetry} onClose={onCancel} />
      )}
    </section>
  );
}
