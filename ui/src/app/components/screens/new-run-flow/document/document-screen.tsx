/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run document editor: the draft's intent as YAML or JSON, checked by the
// server's import door. Open in Guided and Continue to review commit the
// door's answer to the draft whole, so nothing the editor held is dropped.

import * as React from "react";
import { parsePolicySource } from "../../../../lib/policy-document";
import { loadRoster } from "../steps/harnesses/roster";
import type { SetupHarnessTool } from "../../../../lib/types/setup";
import type { TemplateDocument } from "../../../../lib/types/templates";
import { Button } from "../../../ui/button";
import { DocumentEditor, type DocumentDiagnostic } from "../../../wardyn/policy-document/document-editor";
import { specToSource } from "../../../wardyn/policy-document/policy-source";
import { Segmented } from "../../../wardyn/segmented";
import type { NewRunLocation } from "../draft/new-run-url";
import type { DocBuffer, RunIntent } from "../draft/run-intent";
import { useNewRunDispatch, useNewRunDraft, type NewRunScreenProps } from "../new-run-route";
import { StepShell, useAnnounce } from "../steps/step-shell";
import { NR_DOCUMENT } from "../../../wardyn/copy/new-run/document";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { keepModelPick } from "../lenses/tools-lens";
import { importRunDocument, type ImportDocument } from "./import-door";
import { withLegacyRunModeInCarriers } from "./legacy-run-mode";
import { documentIntent, exampleDocumentText, MAX_DOCUMENT_BYTES, placeDiagnostics, runDocumentText, tooLarge, type DocumentFormat } from "./run-document";
import { ValidationPanel, type DocumentStatus } from "./validation-panel";

export interface DocumentDeps {
  importDocument: ImportDocument;
  /** The harness roster; the example uses the first one that is enabled. */
  loadHarnesses: () => Promise<SetupHarnessTool[]>;
}

// The checked loader: a setup status that could not be read rejects here, so the example button stays off with
// no reason, and never claims there is no harness to choose.
const defaultLoadHarnesses = async () => (await loadRoster()).harnesses;

const EDITOR_ID = "run-document";
const STATUS_ID = `${EDITOR_ID}-status`;
const NO_HARNESS_ID = `${EDITOR_ID}-no-harness`;

/** Drops a file read in flight and returns the next, empty one: the text it holds is about a choice made before whatever came after. */
function cancelRead(r: { id: number; reader?: FileReader }): { id: number } {
  r.reader?.abort();
  return { id: r.id + 1 };
}

export function DocumentScreen({ location, go, copy = NR_DOCUMENT, deps }: NewRunScreenProps & { copy?: typeof NR_DOCUMENT; deps?: Partial<DocumentDeps> }) {
  const draft = useNewRunDraft();
  const dispatch = useNewRunDispatch();
  const announce = useAnnounce();
  const importDocument = deps?.importDocument ?? importRunDocument;
  const loadHarnesses = deps?.loadHarnesses ?? defaultLoadHarnesses;

  const format: DocumentFormat = draft.doc?.format ?? (location.screen === "document" ? location.format : "yaml");
  const text = draft.doc?.text ?? runDocumentText(draft.intent, format);
  const latest = React.useRef({ text, format, intent: draft.intent });
  latest.current = { text, format, intent: draft.intent };

  const [lines, setLines] = React.useState<string[]>([]);
  const [valid, setValid] = React.useState(false);
  const [busy, setBusy] = React.useState(false);
  // True while a picked file is being read: the editor's text is about to be replaced, so nothing checks or commits it.
  const [reading, setReading] = React.useState(false);
  // undefined while the roster loads (or could not be read), null when it holds no enabled harness.
  const [harness, setHarness] = React.useState<string | null | undefined>(undefined);
  const check = React.useRef<{ id: number; abort?: AbortController }>({ id: 0 });
  const fileInput = React.useRef<HTMLInputElement>(null);
  // The file being read, if any. Its text is about a choice made earlier than whatever came after.
  const read = React.useRef<{ id: number; reader?: FileReader }>({ id: 0 });

  React.useEffect(() => {
    let off = false;
    loadHarnesses().then(
      (roster) => !off && setHarness(roster.find((h) => h.enabled !== false)?.id ?? null),
      // A roster that could not be read says nothing about the harnesses: the button stays off with no reason given.
      () => undefined,
    );
    return () => { off = true; };
  }, [loadHarnesses]);
  React.useEffect(() => () => check.current.abort?.abort(), []);
  React.useEffect(() => () => void (read.current = cancelRead(read.current)), []);

  /** Drops any check in flight: its answer is about text that is no longer there. */
  const supersede = () => {
    check.current.abort?.abort();
    check.current = { id: check.current.id + 1 };
    setBusy(false);
    setValid(false);
    setLines([]);
  };

  const dropRead = () => {
    read.current = cancelRead(read.current);
    setReading(false);
  };

  /** The editor buffer exists only while the text differs from the serialised intent. */
  const buffer = (next: string, as: DocumentFormat, rest: Pick<DocBuffer, "diagnostics" | "validated">): DocBuffer | undefined =>
    next === runDocumentText(latest.current.intent, as) ? undefined : { format: as, text: next, ...rest };
  const setSource = (next: string, as: DocumentFormat) => {
    dropRead();
    supersede();
    dispatch({ type: "doc", doc: buffer(next, as, { diagnostics: [], validated: false }) });
    if (as !== format) go({ screen: "document", format: as }, { replace: true });
  };

  /** Make's switch: immediate, no confirm. Text that does not parse stays put and says why. */
  const switchFormat = (as: DocumentFormat) => {
    if (as === format) return;
    const parsed = parsePolicySource(text, format);
    if (!parsed.ok) {
      supersede();
      return refuse(check.current.id, [format === "json" ? copy.JSON_INVALID : copy.YAML_INVALID]);
    }
    setSource(specToSource(parsed.value as Record<string, unknown>, as), as);
  };

  const errorsFound = (n: number) => (n === 1 ? copy.ANNOUNCE_ERRORS_ONE : copy.ANNOUNCE_ERRORS(n));

  const refuse = (id: number, reasons: string[]) => {
    if (id !== check.current.id) return;
    setLines(reasons);
    announce(errorsFound(reasons.length));
  };

  /** Checks the text through the server's door; the document it accepted, or undefined. */
  const validate = async (): Promise<TemplateDocument | undefined> => {
    const { text: source, format: as } = latest.current;
    supersede();
    const mine = { id: check.current.id, abort: new AbortController() };
    check.current = mine;
    setBusy(true);
    try {
      if (tooLarge(source)) return void refuse(mine.id, [copy.TOO_LARGE]);
      // A document that does not parse is refused here, without a request.
      if (!parsePolicySource(source, as).ok) return void refuse(mine.id, [as === "json" ? copy.JSON_INVALID : copy.YAML_INVALID]);
      const answer = await importDocument(as, source, mine.abort.signal);
      if (mine.id !== check.current.id) return undefined;
      if (answer.diagnostics.length > 0) {
        const placed = placeDiagnostics(source, as, answer.diagnostics);
        dispatch({ type: "doc", doc: { format: as, text: source, diagnostics: placed, validated: false } });
        announce(errorsFound(new Set(placed.map((d) => d.text)).size));
        return undefined;
      }
      dispatch({ type: "doc", doc: buffer(source, as, { diagnostics: [], validated: true }) });
      setValid(true);
      announce(copy.ANNOUNCE_VALID);
      return answer.document;
    } catch (error) {
      if (mine.id === check.current.id) refuse(mine.id, [error instanceof Error ? error.message : String(error)]);
      return undefined;
    } finally {
      if (mine.id === check.current.id) setBusy(false);
    }
  };

  const proceed = async (to: NewRunLocation) => {
    const document = await validate();
    if (!document) return;
    // A document in the older run-mode fields is committed in the carriers when it says the same run there.
    // The launch choices no document holds stay as chosen; a model pick goes if its agent or provider changed.
    const before = latest.current.intent;
    const committed = { ...withLegacyRunModeInCarriers(document.intent as RunIntent), ...documentIntent(before).launchOnly };
    dispatch({ type: "commitDoc", intent: keepModelPick(before, committed) });
    go(to);
  };

  const importFile = (file: File | undefined) => {
    if (!file) return;
    dropRead();
    // A check in flight is about the text this file replaces: its answer must not commit it.
    supersede();
    if (file.size > MAX_DOCUMENT_BYTES) {
      return refuse(check.current.id, [copy.TOO_LARGE]);
    }
    const reader = new FileReader();
    const mine = { id: read.current.id, reader };
    read.current = mine;
    reader.onload = () => mine.id === read.current.id && setSource(String(reader.result), /\.json$/i.test(file.name) ? "json" : "yaml");
    reader.onerror = () => {
      if (mine.id !== read.current.id) return;
      setReading(false);
      refuse(check.current.id, [copy.FILE_UNREADABLE]);
    };
    setReading(true);
    reader.readAsText(file);
  };

  const notWritten = Object.keys(documentIntent(draft.intent).launchOnly);
  const diagnostics: DocumentDiagnostic[] = (draft.doc?.diagnostics ?? []).map((d) => ({ line: d.line ?? 1, column: d.column ?? 1, text: d.text }));
  // Make lists every problem once in the panel; a problem marked on two lines (the end conflict) is still one.
  const problems = [...new Set(diagnostics.map((d) => d.text)), ...lines];
  const status: DocumentStatus = problems.length > 0 ? { kind: "issues", count: problems.length, lines: problems } : valid ? { kind: "valid" } : { kind: "ready" };

  const held = busy || reading;

  return (
    <StepShell
      eyebrow={copy.EYEBROW}
      title={copy.TITLE}
      lede={copy.LEDE}
      headingAside={<Button type="button" variant="outline" disabled={held} onClick={() => void proceed({ screen: "step", step: "shape" })}>{copy.OPEN_IN_GUIDED}</Button>}
      headingAsideAlign="end"
      footerExtras={{
        // With extras StepShell's own Back is replaced, so Back comes here: Make's order is Back · Validate + Continue.
        start: <Button type="button" variant="ghost" onClick={() => go({ screen: "start" })}>{NR_SHARED.BACK}</Button>,
        end: <Button type="button" variant="outline" disabled={held} onClick={() => void validate()}>{copy.VALIDATE}</Button>,
      }}
      primary={{ label: copy.CONTINUE_REVIEW, onActivate: () => void proceed({ screen: "review", view: "pretty" }), disabled: held }}
    >
      <div className="flex flex-col gap-3">
        <div className="flex flex-wrap items-center justify-between gap-3">
          <div role="group" aria-label={copy.FORMAT_ARIA}>
            <Segmented
              size="compact"
              value={format}
              options={[{ value: "yaml", label: copy.FORMAT_YAML }, { value: "json", label: copy.FORMAT_JSON }]}
              onChange={switchFormat}
            />
          </div>
          <div className="flex flex-wrap items-center gap-2">
            <Button type="button" variant="outline" onClick={() => fileInput.current?.click()}>{copy.IMPORT_FILE}</Button>
            <input
              ref={fileInput}
              type="file"
              accept=".yaml,.yml,.json"
              data-testid="document-file"
              aria-label={copy.IMPORT_FILE}
              tabIndex={-1}
              className="sr-only"
              onChange={(e) => {
                const file = e.target.files?.[0];
                e.target.value = "";
                importFile(file);
              }}
            />
            <Button type="button" variant="outline" disabled={!harness} aria-describedby={harness === null ? NO_HARNESS_ID : undefined}
              onClick={() => harness && setSource(exampleDocumentText(harness, format), format)}>
              {copy.LOAD_EXAMPLE}
            </Button>
          </div>
        </div>
        {harness === null && <p id={NO_HARNESS_ID} className="text-xs text-muted-foreground">{copy.NO_HARNESS}</p>}
        <DocumentEditor
          id={EDITOR_ID}
          value={text}
          format={format}
          onChange={(next) => setSource(next, format)}
          diagnostics={diagnostics}
          invalid={problems.length > 0}
          label={copy.EDITOR_ARIA(format.toUpperCase())}
          describedBy={STATUS_ID}
          rows={23}
        />
        {notWritten.length > 0 && <p className="text-xs text-muted-foreground">{copy.NOT_WRITTEN(notWritten.join(", "))}</p>}
        <ValidationPanel id={STATUS_ID} status={status} copy={copy} />
      </div>
    </StepShell>
  );
}
