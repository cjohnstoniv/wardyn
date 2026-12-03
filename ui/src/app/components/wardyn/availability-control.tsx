/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// AvailabilityControl — the ONE "Available to" control every admin-set
// resource carries (user-types design §2.6; drawn once in
// docs/design/available-to-mock/states.html): Everyone (Admins only on an
// image), or Only these types/groups/people. Each caller supplies its own
// `kind`/`value`.
//
// Self-contained and independent of whatever draft/Save cycle the editor
// around it runs: availability is a securityOps fact even when drawn inside
// an operatorOnly editor (§7, "Available to edit rights"), so this control
// reads and writes /permissions/availability and /permissions/grants on its
// own, the moment a change is made — never queued into the editor's own
// draft, and never gated on the editor's own Save button. The one exception
// is a creation form (decision 4): AvailabilityDraft holds the choice until
// the resource exists, and writeAvailability writes it after.
//
// Never merely hidden in the console (§2.6's closing rule): this control is
// the WRITE side only. The read side — a picker's list already scoped to
// what the caller may use, and the server's own refusal when a restricted
// value is named anyway — is the server's job at the routes that already
// carry it; this file adds no client-side filtering of its own.
import * as React from "react";
import { Loader2, X } from "lucide-react";
import { getExpectedPrincipal, PendingChangeError } from "../../lib/api/core";
import { permissions as api } from "../../lib/api/permissions";
import { getErrorMessage } from "../../lib/format";
import { AVAILABILITY } from "../../lib/availability-copy";
import { AVAILABILITY_PEOPLE } from "../../lib/availability-people-copy";
import { useDeferredBusy } from "../../lib/use-deferred-busy";
import { SubmittedNote } from "../screens/governance/submitted-note";
import { SUBJECT_LABEL } from "../screens/permissions";
import { Segmented } from "./segmented";
import type { AvailabilityView, CapabilitySubjectType, GovernanceChange } from "../../lib/types";
import { useSecurityOperator } from "./operator-context";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { RadioGroup, RadioGroupItem } from "../ui/radio-group";
import { Field } from "./form-primitives";
import { Chip } from "./primitives";
import { PersonPicker, type PickedPerson } from "./availability-person-picker";

// The three audiences a resource's "Only…" list can name. Here the resource IS
// the audience picker, so all three are offered, each a plain typed value: a
// user type is a Wardyn-local id, not an external-directory claim.
type AudienceType = Exclude<CapabilitySubjectType, "all">;
// What an add came to: written, held for a second person's approval (202), kept in a creation form's draft until
// the form saves, or refused (false, the refusal shown under the adder).
type AddOutcome = "applied" | "held" | "draft" | false;
const AUDIENCES: { value: AudienceType; label: string; hint: string }[] = [
  { value: "user_type", label: SUBJECT_LABEL.user_type, hint: AVAILABILITY.HINT_USER_TYPE },
  { value: "group", label: SUBJECT_LABEL.group, hint: AVAILABILITY.HINT_GROUP },
  { value: "user", label: SUBJECT_LABEL.user, hint: AVAILABILITY.HINT_USER },
];

export type Audience = { subject_type: CapabilitySubjectType; subject: string };

// The family lines an editor passes (canon Table 2). adminsOnly is the image
// family: its first choice reads Admins only, its one line sits under the
// choice, and the locked last chip names Admins only.
type FamilyProps = {
  onlyHint?: string;
  note?: string;
  adminsOnly?: boolean;
  /** The org component family: a resource that starts restricted with nobody listed. `note` is
   *  drawn while that holds; `addFirst` answers a click on "Only these" with nobody listed
   *  without sending the PUT the server would refuse. */
  nobodyYet?: { note: string; addFirst: string };
  /** Drawn under "Only these" while it is chosen with nobody listed and nothing saved yet. */
  pendingNote?: string;
};

type AvailabilityControlProps = FamilyProps & { kind: string; value: string };

// Availability is a securityOps fact (§7), and so is its read: GET
// /permissions/availability refuses anyone else with a 403 and an
// authz.denied audit row. So the control is drawn, and read, only for a
// security admin or a super admin. Other callers who can open the same page
// get nothing, not an error line.
export function AvailabilityControl(props: AvailabilityControlProps) {
  return useSecurityOperator() ? <Control {...props} /> : null;
}

// User types are named on their chips (packet A), but a grant carries the id.
// A failed read falls back to the id rather than hiding the chip.
type TypeName = (id: string) => string;

function useFetchedUserTypeNames(enabled: boolean): TypeName {
  const [names, setNames] = React.useState<Record<string, string>>({});
  React.useEffect(() => {
    if (!enabled) return;
    let live = true;
    api
      .listUserTypes()
      .then((ts) => live && setNames(Object.fromEntries(ts.map((t) => [t.id, t.name]))))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, [enabled]);
  return React.useCallback((id) => names[id] ?? id, [names]);
}

// A screen that draws many controls (an Images tab with a row each) wraps them
// in AvailabilityUserTypes so they share ONE GET /user-types instead of one
// each. A control outside it reads for itself, as it always did.
const UserTypeNamesContext = React.createContext<TypeName | null>(null);

export function AvailabilityUserTypes({ children }: { children: React.ReactNode }) {
  // Only a security operator may read the list (GET /user-types is securityOps),
  // and only a security operator is shown a control to name a type on.
  const names = useFetchedUserTypeNames(useSecurityOperator());
  return <UserTypeNamesContext.Provider value={names}>{children}</UserTypeNamesContext.Provider>;
}

function useUserTypeNames(): TypeName {
  const shared = React.useContext(UserTypeNamesContext);
  const own = useFetchedUserTypeNames(shared === null);
  return shared ?? own;
}

function chipText(a: Audience, typeName: (id: string) => string): string {
  if (a.subject_type === "user_type") return AVAILABILITY.CHIP_TYPE(typeName(a.subject));
  if (a.subject_type === "group") return AVAILABILITY.CHIP_GROUP(a.subject);
  if (a.subject_type === "all") return AVAILABILITY.CHIP_ALL;
  return AVAILABILITY.CHIP_USER(a.subject);
}

function Control({ kind, value, ...family }: AvailabilityControlProps) {
  const [view, setView] = React.useState<AvailabilityView | null>(null);
  const [status, setStatus] = React.useState<"loading" | "ready" | "error">("loading");
  const [busy, setBusy] = React.useState<"choice" | "add" | "remove" | null>(null);
  // A refusal is shown as sent, inline, where it happened (CONSOLE-RULES §9):
  // the choice's under the choice, an add's or a remove's under the adder.
  const [choiceError, setChoiceError] = React.useState<string | null>(null);
  const [listError, setListError] = React.useState<string | null>(null);
  // A write the server held for a second person (202), said where it was made.
  const [submitted, setSubmitted] = React.useState<GovernanceChange | null>(null);
  const typeName = useUserTypeNames();
  // "Only these" picked with nobody listed: held here, never sent, because the server refuses an
  // empty Only list. The first Add writes the allow row, then restricts.
  const [pendingOnly, setPendingOnly] = React.useState(false);

  const load = React.useCallback(async () => {
    try {
      setView(await api.getAvailability(kind, value));
      setStatus("ready");
    } catch {
      setStatus("error");
    }
  }, [kind, value]);
  React.useEffect(() => {
    setStatus("loading");
    void load();
  }, [load]);

  // What a write came to: applied, or held for a second person (202), or refused (false).
  const run = async (what: "choice" | "add" | "remove", fn: () => Promise<void>): Promise<AddOutcome> => {
    setBusy(what);
    setChoiceError(null);
    setListError(null);
    setSubmitted(null);
    try {
      await fn();
      return "applied";
    } catch (e) {
      if (e instanceof PendingChangeError) {
        // Held for a second person (202): nothing changed, so `view` stays and the list is read again.
        setSubmitted(e.change);
        await load();
        return "held";
      }
      (what === "choice" ? setChoiceError : setListError)(getErrorMessage(e));
      return false;
    } finally {
      setBusy(null);
    }
  };

  if (status === "error") return <p className="text-meta text-muted-foreground">{AVAILABILITY.LOAD_FAILED}</p>;
  // No skeleton: this is one block inside an editor already carrying its own
  // loading state.
  if (status === "loading" || !view) return null;

  const grants = view.allowed_by;
  return (
    <>
      {submitted && <SubmittedNote change={submitted} />}
      <AvailabilityFields
        {...family}
        restricted={view.restricted}
        pendingOnly={pendingOnly && !view.restricted}
        audiences={grants}
        coveredBy={view.covered_by}
        warnings={view.warnings}
        typeName={typeName}
        busy={busy}
        choiceError={choiceError}
        listError={listError}
        // `view` only ever reflects a call that landed, so a refused PUT leaves
        // the choice where the server has it.
        onRestrictedChange={(restricted) => {
          if (restricted && grants.length === 0 && family.nobodyYet) {
            setChoiceError(family.nobodyYet.addFirst);
            return;
          }
          setChoiceError(null);
          if (restricted && grants.length === 0 && !view.restricted) {
            setPendingOnly(true);
            return;
          }
          if (!restricted && pendingOnly && !view.restricted) {
            setPendingOnly(false);
            return;
          }
          void run("choice", async () => setView(await api.putAvailability(kind, value, restricted)));
        }}
        // person is who clicked Add, read at the click: every write of this add is made as them.
        // keep_deny: this list shows no denies, so an add must never lift one (409 capability_grant_deny_held).
        onAdd={(subject_type, subject, person) =>
          run("add", async () => {
            await api.upsertGrant({ subject_type, subject, capability: kind, value, effect: "allow", keep_deny: true }, person);
            if (pendingOnly && !view.restricted) {
              setView(await api.putAvailability(kind, value, true, person));
              setPendingOnly(false);
              return;
            }
            await load();
          })
        }
        onRemove={(i) => {
          const person = getExpectedPrincipal();
          void run("remove", async () => {
            await api.deleteGrant(grants[i].id, person);
            await load();
          });
        }}
      />
    </>
  );
}

// AvailabilityDraft is the control on a creation form (decision 4): the same
// fields, held locally until the resource exists. writeAvailability writes it.
// pending: "Only these" picked with nobody listed yet. The form must not save while it is set (#2593).
export type AvailabilityDraftValue = { restricted: boolean; audiences: Audience[]; pending?: boolean };

export function AvailabilityDraft({
  draft,
  onChange,
  disabled,
  ...family
}: FamilyProps & { draft: AvailabilityDraftValue; onChange: (d: AvailabilityDraftValue) => void; disabled?: boolean }) {
  const typeName = useUserTypeNames();
  // "Only these" picked with nobody listed is held as draft.pending, never as restricted, because the
  // server refuses an empty Only list and a creation form writes it after the resource exists. The
  // first Add commits the audience and Only these together (#2593); the form's Save waits for it.
  const { pending, ...settled } = draft;
  return (
    <AvailabilityFields
      {...family}
      restricted={draft.restricted}
      pendingOnly={!!pending && !draft.restricted}
      audiences={draft.audiences}
      typeName={typeName}
      busy={disabled ? "choice" : null}
      onRestrictedChange={(restricted) => {
        if (restricted && draft.audiences.length === 0) {
          if (!pending && !draft.restricted) onChange({ ...settled, pending: true });
          return;
        }
        if (pending || restricted !== draft.restricted) onChange({ ...settled, restricted });
      }}
      onAdd={async (subject_type, subject) => {
        const listed = draft.audiences.some((a) => a.subject_type === subject_type && a.subject === subject);
        const audiences = listed ? draft.audiences : [...draft.audiences, { subject_type, subject }];
        onChange({ ...settled, audiences, restricted: draft.restricted || !!pending });
        return "draft";
      }}
      onRemove={(i) => onChange({ ...settled, audiences: draft.audiences.filter((_, j) => j !== i) })}
    />
  );
}

// Thrown by writeAvailability when audiences were held for a second person's approval (202): the resource is
// saved, every audience was sent, and the held ones join its list once approved.
export class AvailabilityHeldError extends Error {
  held: string[];
  constructor(held: string[]) {
    super(AVAILABILITY.CREATE_HELD_LIST(held.join(", ")));
    this.name = "AvailabilityHeldError";
    this.held = held;
  }
}

// writeAvailability writes a creation form's choice once the resource has its
// value, in the mock's order: the list, then Only these. Throws the first
// refusal; what landed before it stays. A held audience does not stop the others: they are all sent, then
// AvailabilityHeldError names the held ones. `person` is getExpectedPrincipal() as
// read before the form's first request, so every write names the person who
// saved, never whoever signed in while the resource was being created.
// createdRestricted: the create already restricted the value (?restricted=true), so only the list is written.
export async function writeAvailability(
  kind: string,
  value: string,
  draft: AvailabilityDraftValue,
  person: string,
  createdRestricted = false,
): Promise<void> {
  const held: string[] = [];
  for (const a of draft.audiences) {
    try {
      await api.upsertGrant({ subject_type: a.subject_type, subject: a.subject, capability: kind, value, effect: "allow", keep_deny: true }, person);
    } catch (e) {
      if (!(e instanceof PendingChangeError)) throw e;
      held.push(a.subject);
    }
  }
  if (draft.restricted && !createdRestricted) await api.putAvailability(kind, value, true, person);
  if (held.length > 0) throw new AvailabilityHeldError(held);
}

function AvailabilityFields({
  restricted,
  pendingOnly,
  audiences,
  coveredBy,
  warnings,
  typeName,
  busy,
  choiceError,
  listError,
  onRestrictedChange,
  onAdd,
  onRemove,
  onlyHint,
  note,
  adminsOnly,
  nobodyYet,
  pendingNote,
}: FamilyProps & {
  restricted: boolean;
  pendingOnly?: boolean;
  audiences: Audience[];
  coveredBy?: AvailabilityView["covered_by"];
  warnings?: AvailabilityView["warnings"];
  typeName: (id: string) => string;
  busy: "choice" | "add" | "remove" | null;
  choiceError?: string | null;
  listError?: string | null;
  onRestrictedChange: (restricted: boolean) => void;
  // person: getExpectedPrincipal() read at the Add click, for every write the add makes.
  onAdd: (subject_type: AudienceType, subject: string, person: string) => Promise<AddOutcome>;
  onRemove: (index: number) => void;
}) {
  const [audienceType, setAudienceType] = React.useState<AudienceType>("user_type");
  const [audience, setAudience] = React.useState("");
  const id = React.useId();
  const disabled = busy !== null;
  const onlyChosen = restricted || !!pendingOnly;
  // The spinner is Add's alone, and only after ~200ms (CONSOLE-RULES §7); a
  // choice or a remove shows the disabled state only.
  const { showSpinner } = useDeferredBusy(busy === "add");

  // DELETE /permissions/grants has no restriction check, so removing the last
  // listed audience while Only these is on would leave the resource for
  // nobody. Its × stays disabled until the first choice is back.
  const lastLocked = restricted && audiences.length === 1;
  const lockedReason = adminsOnly ? AVAILABILITY.LAST_AUDIENCE_LOCKED_IMAGE : AVAILABILITY.LAST_AUDIENCE_LOCKED;

  // The person picked from People for a User entry: Add saves their principal. With none picked, Add saves
  // exactly what was typed; nothing typed is ever resolved to someone on its own.
  const [picked, setPicked] = React.useState<PickedPerson | null>(null);
  const [outcome, setOutcome] = React.useState<AddOutcome | null>(null);
  const inputRef = React.useRef<HTMLInputElement>(null);
  const typeAudience = (text: string) => {
    setAudience(text);
    setPicked(null);
  };
  const add = async () => {
    const person = getExpectedPrincipal();
    const subject = audienceType === "user" && picked ? picked.principal : audience.trim();
    if (!subject) return;
    setOutcome(null);
    const result = await onAdd(audienceType, subject, person);
    if (result) {
      typeAudience("");
      setOutcome(result);
    }
  };
  // A warning's action: the adder on User, searching People for what the entry says.
  const findPerson = (subject: string) => {
    setAudienceType("user");
    typeAudience(subject);
    inputRef.current?.focus();
  };

  return (
    <Field label={AVAILABILITY.LABEL}>
      <RadioGroup
        aria-label={AVAILABILITY.LABEL}
        aria-describedby={choiceError ? `${id}-choice-error` : undefined}
        value={onlyChosen ? "only" : "first"}
        onValueChange={(v) => onRestrictedChange(v === "only")}
        disabled={disabled}
        className="gap-2"
      >
        <div className="flex items-start gap-2 text-body">
          <RadioGroupItem id={`${id}-first`} value="first" className="mt-0.5" />
          <label htmlFor={`${id}-first`}>{adminsOnly ? AVAILABILITY.ADMINS_ONLY : AVAILABILITY.EVERYONE}</label>
        </div>
        {/* The family's "Only these" line continues the label, as the mock
            sets it; the rendered text is the canon string whole. */}
        <div className="flex items-start gap-2 text-body" data-testid="availability-only">
          <RadioGroupItem
            id={`${id}-only`}
            value="only"
            className="mt-0.5"
            aria-describedby={onlyHint ? `${id}-only-hint` : undefined}
          />
          <span>
            <label htmlFor={`${id}-only`}>{AVAILABILITY.ONLY}</label>
            {onlyHint && (
              <span id={`${id}-only-hint`} className="text-meta text-muted-foreground">
                {onlyHint.slice(AVAILABILITY.ONLY.length)}
              </span>
            )}
          </span>
        </div>
      </RadioGroup>
      {adminsOnly && <p className="text-meta text-muted-foreground">{AVAILABILITY.IMAGE_HINT}</p>}
      {coveredBy?.map((c) => (
        <p key={`${c.prefix}:${c.who.subject_type}:${c.who.subject}`} className="text-meta text-muted-foreground" data-testid="availability-covered-by">
          {AVAILABILITY.COVERED_BY_PREFIX(c.prefix, chipText(c.who, typeName))}
        </p>
      ))}
      {choiceError && (
        <p id={`${id}-choice-error`} role="alert" className="text-xs leading-snug text-danger">
          {choiceError}
        </p>
      )}
      {onlyChosen && (
        <div className="ml-6 space-y-2" data-testid="availability-audience">
          {pendingOnly && audiences.length === 0 && (
            <p className="text-meta text-muted-foreground" data-testid="availability-pending">
              {pendingNote ?? (adminsOnly ? AVAILABILITY.PENDING_NOTE_IMAGE : AVAILABILITY.PENDING_NOTE)}
            </p>
          )}
          {nobodyYet && restricted && audiences.length === 0 && (
            <p className="text-meta text-muted-foreground" data-testid="availability-nobody">
              {nobodyYet.note}
            </p>
          )}

          {audiences.length > 0 && (
            <div className="flex flex-wrap items-center gap-2">
              {audiences.map((a, i) => {
                const text = chipText(a, typeName);
                return (
                  <Chip key={`${a.subject_type}:${a.subject}`} tone="info">
                    <span className="flex items-center gap-1">
                      {text}
                      <button
                        type="button"
                        aria-label={AVAILABILITY.REMOVE_ARIA(text)}
                        title={lastLocked ? lockedReason : undefined}
                        disabled={disabled || lastLocked}
                        onClick={() => onRemove(i)}
                        className="ml-0.5 disabled:cursor-not-allowed disabled:opacity-50"
                      >
                        <X className="size-3" />
                      </button>
                    </span>
                  </Chip>
                );
              })}
            </div>
          )}
          {lastLocked && <p className="text-meta text-muted-foreground">{lockedReason}</p>}
          {warnings?.map((w) => (
            <div key={w.grant_id} className="flex flex-wrap items-center gap-2" data-testid="availability-warning">
              <p className="text-xs leading-snug text-warning">
                {AVAILABILITY_PEOPLE.WARN[w.kind](w.subject)}
              </p>
              <Button type="button" variant="outline" size="sm" disabled={disabled} onClick={() => findPerson(w.subject)}>
                {AVAILABILITY_PEOPLE.FIND}
              </Button>
            </div>
          ))}
          {outcome === "draft" && (
            <p role="status" className="text-meta text-muted-foreground">
              {AVAILABILITY_PEOPLE.DRAFT_ADDED}
            </p>
          )}

          <div className="flex flex-wrap items-center gap-2">
            <Segmented
              value={audienceType}
              onChange={(t) => {
                setAudienceType(t);
                setPicked(null);
              }}
              disabled={disabled}
              options={AUDIENCES.map((a) => ({ value: a.value, label: a.label }))}
            />
            <Input
              ref={inputRef}
              aria-label={AUDIENCES.find((a) => a.value === audienceType)?.hint}
              placeholder={AVAILABILITY.ADD_PLACEHOLDER}
              aria-invalid={listError ? true : undefined}
              aria-describedby={listError ? `${id}-list-error` : undefined}
              value={audience}
              onChange={(e) => typeAudience(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === "Enter") {
                  e.preventDefault();
                  void add();
                }
              }}
              disabled={disabled}
              className="h-8 max-w-[280px] font-mono placeholder:font-sans"
            />
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={disabled || !audience.trim()}
              onClick={() => void add()}
            >
              {showSpinner && <Loader2 className="size-3.5 animate-spin" />}
              {AVAILABILITY.ADD_CTA}
            </Button>
          </div>
          {audienceType === "user" && <PersonPicker query={audience} picked={picked} onPick={setPicked} disabled={disabled} />}
          {listError && (
            <p id={`${id}-list-error`} role="alert" className="text-xs leading-snug text-danger">
              {listError}
            </p>
          )}

        </div>
      )}

      {note && <p className="text-meta text-muted-foreground">{note}</p>}
    </Field>
  );
}
