/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { SCENARIO_HARNESSES } from "../../../../lib/new-run-fixtures/scenarios/harnesses";
import { RUN_DOCUMENT_CANON } from "../../../../lib/run-document-canon";
import type { TemplateDiagnostic, TemplateImportResult } from "../../../../lib/types/templates";
import { OperatorProvider } from "../../../wardyn/operator-context";
import { NEW_RUN_SCREENS, NewRunRoute, useNewRunDispatch, useNewRunDraft, type NewRunScreenName, type NewRunScreenProps } from "../new-run-route";
import { NR_DOCUMENT as C } from "../../../wardyn/copy/new-run/document";
import { NR_SHARED } from "../../../wardyn/copy/new-run/shared";
import { LEGACY_RUN_MODE_FIELDS } from "../../../../lib/run-mode-map";
import { intentToWire } from "../draft/intent-to-wire";
import type { RunIntent } from "../draft/run-intent";
import { DocumentScreen, type DocumentDeps } from "./document-screen";
import { MAX_DOCUMENT_BYTES } from "./run-document";

const ROSTER = SCENARIO_HARNESSES.member;

const EXCLUDED = "template_field_excluded";
const CONFLICT = "run_end_conflicting_fields";
const MOCK_YAML = `api_version: wardyn/v1
kind: Run
title: Carry this title
intent:
  agent: claude-code
  ends_after_sec: 28800
  no_end: true
`;

function Probe() {
  const draft = useNewRunDraft();
  const where = useLocation();
  return (
    <>
      <p data-testid="path">{where.pathname + where.search}</p>
      <p data-testid="origin">{draft.origin.kind}</p>
      <p data-testid="intent">{JSON.stringify(draft.intent)}</p>
      <p data-testid="doc">{JSON.stringify(draft.doc ?? null)}</p>
    </>
  );
}

const answers = (diagnostics: TemplateDiagnostic[], intent: Record<string, unknown> = { agent: "claude-code" }): TemplateImportResult =>
  diagnostics.length ? { diagnostics } : { diagnostics, document: { api_version: "wardyn/v1", kind: "Run", intent } };

function Seed({ intent }: { intent: RunIntent }) {
  const dispatch = useNewRunDispatch();
  React.useEffect(() => dispatch({ type: "edit", apply: () => intent }), [dispatch, intent]);
  return null;
}

function open(deps: Partial<DocumentDeps> = {}, entry = "/runs/new?step=document&format=yaml", seed?: RunIntent) {
  const importDocument = vi.fn(deps.importDocument ?? (async () => answers([])));
  const loadHarnesses = deps.loadHarnesses ?? (async () => ROSTER);
  const Screen = (props: NewRunScreenProps) => <>{seed && <Seed intent={seed} />}<DocumentScreen {...props} deps={{ importDocument, loadHarnesses }} /><Probe /></>;
  // Every other screen is only a probe of where the flow went and what the draft holds.
  const screens = Object.fromEntries(
    (Object.keys(NEW_RUN_SCREENS) as NewRunScreenName[]).map((name) => [name, name === "document" ? Screen : Probe]),
  ) as Record<NewRunScreenName, React.ComponentType<NewRunScreenProps>>;
  render(
    <MemoryRouter initialEntries={[entry]}>
      <OperatorProvider operator={false} principal="alice">
        <Routes><Route path="/runs/new" element={<NewRunRoute screens={screens} />} /></Routes>
      </OperatorProvider>
    </MemoryRouter>,
  );
  return { importDocument };
}

const editor = () => screen.getByRole("textbox", { name: C.EDITOR_ARIA("YAML") }) as HTMLTextAreaElement;
const type = (value: string) => fireEvent.change(screen.getByRole("textbox"), { target: { value } });
const press = (name: string) => fireEvent.click(screen.getByRole("button", { name }));
const text = (id: string) => screen.getByTestId(id).textContent;
const markedLines = () => Array.from(screen.getByTestId("document-gutter").querySelectorAll("[data-error]")).map((n) => n.getAttribute("data-line"));
const file = (name: string, body: string) => new File([body], name);
const upload = (f: File) => fireEvent.change(screen.getByTestId("document-file"), { target: { files: [f] } });

afterEach(cleanup);

describe("run document editor", () => {
  it("says the four canon errors in the mock's words, each on its line, and the server's sentence for the rest", async () => {
    const { importDocument } = open({
      importDocument: async () =>
        answers([
          { path: "title", reason: EXCLUDED, message: "title is never part of a template" },
          { path: "intent", reason: CONFLICT, message: "server end sentence" },
          { path: "api_version", reason: "template_version_unsupported", message: "server version sentence" },
          { path: "intent.agent", reason: "template_field_unknown", message: "agent is not a field the server reads" },
        ]),
    });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.VALIDATE);
    expect(await screen.findByText(RUN_DOCUMENT_CANON.TITLE_OR_DESCRIPTION)).toBeInTheDocument();
    // the end conflict marks both keys but is one problem, said once
    expect(screen.getAllByText(RUN_DOCUMENT_CANON.END_CONFLICT)).toHaveLength(1);
    expect(screen.getByText(RUN_DOCUMENT_CANON.API_VERSION)).toBeInTheDocument();
    expect(screen.getByText("agent is not a field the server reads")).toBeInTheDocument();
    expect(screen.queryByText("server end sentence")).toBeNull();
    // title, api_version, the agent key, and both end keys
    expect(markedLines()).toEqual(["1", "3", "5", "6", "7"]);
    expect(screen.getByText(C.ISSUES(4))).toBeInTheDocument();
    expect(editor()).toHaveAttribute("aria-invalid", "true");
    // Make's panel: the headline, then each problem once, and no pending-copy line
    expect(screen.getByTestId("validation-panel").querySelectorAll("p")).toHaveLength(5);
    expect(importDocument).toHaveBeenCalledWith("yaml", MOCK_YAML, expect.any(AbortSignal));
  });

  it("refuses JSON that does not parse before any request, with the canon line once", async () => {
    const { importDocument } = open({}, "/runs/new?step=document&format=json");
    await screen.findByRole("textbox");
    type('{"api_version":"wardyn/v1","kind":"Run","intent":{');
    press(C.VALIDATE);
    expect(await screen.findByText(RUN_DOCUMENT_CANON.JSON_INVALID)).toBeInTheDocument();
    expect(screen.getAllByText(RUN_DOCUMENT_CANON.JSON_INVALID)).toHaveLength(1);
    expect(importDocument).not.toHaveBeenCalled();
    // the editor adds no second line of its own
    expect(screen.queryByTestId("document-gutter")?.querySelector("[data-error]")).toBeNull();
  });

  it("refuses YAML that does not parse before any request", async () => {
    const { importDocument } = open();
    await screen.findByRole("textbox");
    type("intent: [unclosed");
    press(C.VALIDATE);
    expect(await screen.findByText(C.YAML_INVALID)).toBeInTheDocument();
    expect(importDocument).not.toHaveBeenCalled();
  });

  it("Import file refuses a file over 1 MiB before reading it or asking the server", async () => {
    const { importDocument } = open();
    await screen.findByRole("textbox");
    const before = editor().value;
    const big = file("big.yaml", "a: 1");
    Object.defineProperty(big, "size", { value: MAX_DOCUMENT_BYTES + 1 });
    upload(big);
    await waitFor(() => expect(screen.getByTestId("validation-panel")).toHaveAttribute("data-status", "issues"));
    expect(editor().value).toBe(before);
    expect(importDocument).not.toHaveBeenCalled();
    expect(screen.getByTestId("validation-panel")).toHaveTextContent(C.TOO_LARGE);
  });

  it("holds Validate and Continue while a picked file is read, and a check in flight commits nothing", async () => {
    let answer!: (r: TemplateImportResult) => void;
    open({ importDocument: () => new Promise<TemplateImportResult>((yes) => { answer = yes; }) });
    await screen.findByRole("textbox");
    type("api_version: wardyn/v1\nkind: Run\nintent: {}\n");
    press(C.CONTINUE_REVIEW);
    const real = globalThis.FileReader;
    class Slow {
      readAsText() {}
      abort() {}
    }
    vi.stubGlobal("FileReader", Slow);
    try {
      upload(file("run.yaml", "a: 1"));
      for (const name of [C.VALIDATE, C.CONTINUE_REVIEW, C.OPEN_IN_GUIDED]) expect(screen.getByRole("button", { name })).toBeDisabled();
      await act(async () => answer(answers([])));
      expect(text("path")).toContain("step=document");
      // Typing drops the read, and the buttons come back.
      type("a: 2");
      expect(screen.getByRole("button", { name: C.VALIDATE })).toBeEnabled();
    } finally {
      vi.stubGlobal("FileReader", real);
    }
  });

  it("Import file says so when the browser cannot read the file (FR-0098)", async () => {
    open();
    await screen.findByRole("textbox");
    const real = globalThis.FileReader;
    class Unreadable {
      onerror: (() => void) | null = null;
      readAsText() { queueMicrotask(() => this.onerror?.()); }
      abort() {}
    }
    vi.stubGlobal("FileReader", Unreadable);
    try {
      upload(file("run.yaml", "a: 1"));
      await waitFor(() => expect(screen.getByTestId("validation-panel")).toHaveTextContent(C.FILE_UNREADABLE));
    } finally {
      vi.stubGlobal("FileReader", real);
    }
  });

  it("Import file loads a .json file as JSON and moves the URL to it", async () => {
    open();
    await screen.findByRole("textbox");
    upload(file("run.json", '{"api_version":"wardyn/v1","kind":"Run","intent":{"agent":"codex-cli"}}'));
    await waitFor(() => expect(text("path")).toContain("format=json"));
    expect((screen.getByRole("textbox", { name: C.EDITOR_ARIA("JSON") }) as HTMLTextAreaElement).value).toContain('"agent":"codex-cli"');
    expect(JSON.parse(text("doc")!).format).toBe("json");
  });

  it("Load example writes a run of the roster's first enabled harness", async () => {
    open({ loadHarnesses: async () => [{ ...ROSTER[0], enabled: false }, { ...ROSTER[1], id: "second", enabled: true }] });
    await waitFor(() => expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).toBeEnabled());
    press(C.LOAD_EXAMPLE);
    expect(editor().value).toContain("kind: harness");
    expect(editor().value).toContain("id: second");
    expect(editor().value).not.toContain(ROSTER[0].id);
  });

  // DR-0217: a file read lands whenever the browser finishes it. These readers finish only when told, and still
  // call onload after abort, so the screen's own guard (not the browser's abort) is what is pinned.
  describe("a file read that finishes late", () => {
    class SlowReader {
      static all: SlowReader[] = [];
      result: string | null = null;
      aborted = false;
      onload: (() => void) | null = null;
      onerror: (() => void) | null = null;
      constructor() {
        SlowReader.all.push(this);
      }
      readAsText() {}
      abort() {
        this.aborted = true;
      }
      finish(body: string) {
        this.result = body;
        act(() => this.onload?.());
      }
    }
    const YAML_A = "api_version: wardyn/v1\nkind: Run\nintent:\n  agent: from-file-a\n";
    const YAML_B = "api_version: wardyn/v1\nkind: Run\nintent:\n  agent: from-file-b\n";

    beforeEach(() => {
      SlowReader.all = [];
      vi.stubGlobal("FileReader", SlowReader);
    });
    afterEach(() => vi.unstubAllGlobals());

    it("does not overwrite what was typed after the file was chosen", async () => {
      open();
      await screen.findByRole("textbox");
      upload(file("a.yaml", YAML_A));
      type("intent: typed-later");
      SlowReader.all[0].finish(YAML_A);
      expect(editor().value).toBe("intent: typed-later");
      expect(SlowReader.all[0].aborted).toBe(true);
    });

    it("does not overwrite a Load example pressed after the file was chosen", async () => {
      open();
      await waitFor(() => expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).toBeEnabled());
      upload(file("a.yaml", YAML_A));
      press(C.LOAD_EXAMPLE);
      const example = editor().value;
      SlowReader.all[0].finish(YAML_A);
      expect(editor().value).toBe(example);
    });

    it("lets only the newest of two chosen files land", async () => {
      open();
      await screen.findByRole("textbox");
      upload(file("a.yaml", YAML_A));
      upload(file("b.yaml", YAML_B));
      SlowReader.all[1].finish(YAML_B);
      SlowReader.all[0].finish(YAML_A);
      expect(editor().value).toBe(YAML_B);
    });

    it("is aborted when the screen is left, and a callback that still arrives changes nothing", async () => {
      open();
      await screen.findByRole("textbox");
      upload(file("a.yaml", YAML_A));
      cleanup();
      expect(SlowReader.all[0].aborted).toBe(true);
      expect(() => SlowReader.all[0].finish(YAML_A)).not.toThrow();
    });
  });

  it("holds Load example without a reason when the roster could not be read", async () => {
    open({ loadHarnesses: async () => { throw new Error("setup is offline"); } });
    await waitFor(() => expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).toBeDisabled());
    expect(screen.queryByText(C.NO_HARNESS)).toBeNull();
    expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).not.toHaveAttribute("aria-describedby");
  });

  it("holds Load example when no harness is enabled", async () => {
    open({ loadHarnesses: async () => [{ ...ROSTER[0], enabled: false }] });
    await waitFor(() => expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).toBeDisabled());
    // FR-0098: the reason is written where the button is off, and the button points at it.
    expect(screen.getByText("Choose a harness to load its example.")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: C.LOAD_EXAMPLE })).toHaveAccessibleDescription("Choose a harness to load its example.");
  });

  it("announces one error in the singular", async () => {
    open({}, "/runs/new?step=document&format=json");
    await screen.findByRole("textbox");
    type('{"api_version":"wardyn/v1","kind":"Run","intent":{');
    press(C.VALIDATE);
    await waitFor(() => expect(screen.getByRole("status")).toHaveTextContent("1 error found."));
    expect(screen.getByText("1 issue must be fixed")).toBeInTheDocument();
  });

  it("Validate alone marks a clean document valid, announces it, and stays put", async () => {
    open();
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.VALIDATE);
    await waitFor(() => expect(screen.getByTestId("validation-panel")).toHaveAttribute("data-status", "valid"));
    expect(JSON.parse(text("doc")!).validated).toBe(true);
    expect(text("origin")).toBe("scratch");
    expect(screen.getByRole("status")).toHaveTextContent(C.ANNOUNCE_VALID);
    expect(text("path")).toContain("step=document");
  });

  it("Open in Guided commits the door's whole intent, document-only keys included, and opens the first step", async () => {
    const intent = { shape: "agent_task", experience: "interactive", image: "registry.example/tools:1", inline_policy: { auto_stop_after_sec: 600 } };
    open({ importDocument: async () => answers([], intent) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.OPEN_IN_GUIDED);
    await waitFor(() => expect(text("path")).toContain("step=shape"));
    expect(JSON.parse(text("intent")!)).toEqual(intent);
    expect(text("origin")).toBe("import");
    expect(text("doc")).toBe("null");
  });

  it("Continue without an edit keeps the VM choices the document cannot hold", async () => {
    const vm: RunIntent = { shape: "environment", experience: "interactive", machine_kind: "linux_vm", run_in: "u1" };
    const written = { shape: "environment", experience: "interactive" };
    const { importDocument } = open({ importDocument: async () => answers([], written) }, undefined, vm);
    await screen.findByText(C.NOT_WRITTEN("machine_kind, run_in"));
    expect(editor().value).not.toContain("machine_kind");
    press(C.CONTINUE_REVIEW);
    await waitFor(() => expect(text("path")).toContain("step=review"));
    expect(importDocument.mock.calls[0][1]).not.toContain("run_in");
    // Review is a probe of the committed draft.
    expect(JSON.parse(text("intent")!)).toEqual(vm);
  });

  it("Continue to review commits and opens Review", async () => {
    open({ importDocument: async () => answers([], { agent: "claude-code" }) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.CONTINUE_REVIEW);
    await waitFor(() => expect(text("path")).toContain("step=review"));
    expect(text("intent")).toBe('{"agent":"claude-code"}');
  });

  // A document that says its run mode in the older fields (agent, task, interactive) is valid at the import door,
  // but the console sends the contract marker, beside which the server refuses those fields and no Guided step
  // removes them. Catches a commit that leaves them in the draft, so Review can never send the run.
  it.each([
    ["a background agent task", { agent: "codex-cli", task: "fix the flaky test", interactive: false, image: "registry.example/tools:1" },
      { shape: "agent_task", experience: "background", workload: { kind: "agent_task", agent: "codex-cli", task: "fix the flaky test" },
        tools: [{ id: "codex-cli", kind: "harness" }], image: "registry.example/tools:1" }],
    ["an interactive environment with no agent", { interactive: true }, { shape: "environment", experience: "interactive" }],
    ["a harness started with its first message", { agent: "claude-code", task: "review the diff", interactive: true, interactive_start: "agent" },
      { shape: "agent_task", experience: "interactive", tools: [{ id: "claude-code", kind: "harness" }],
        startup: { kind: "harness", tool: "claude-code", prompt: "review the diff" } }],
    // No interactive key is a background run: as `wardyn run --file` reads the document, and as the SDK writes a
    // request (a false interactive left out, agent and repo written even when empty).
    ["a `wardyn run --file` agent task with no interactive key", { agent: "codex-cli", task: "fix the flaky test" },
      { shape: "agent_task", experience: "background", workload: { kind: "agent_task", agent: "codex-cli", task: "fix the flaky test" },
        tools: [{ id: "codex-cli", kind: "harness" }] }],
    ["an SDK-written command with no interactive key", { agent: "", repo: "", task: "make test", task_mode: "exec" },
      { shape: "application", experience: "background", workload: { kind: "command", command: "make test" }, repo: "" }],
  ])("Open in Guided commits %s from the older run-mode fields in the carriers, which Review sends", async (_name, legacy, carried) => {
    open({ importDocument: async () => answers([], legacy) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.OPEN_IN_GUIDED);
    await waitFor(() => expect(text("path")).toContain("step=shape"));
    const intent = JSON.parse(text("intent")!);
    expect(intent).toEqual(carried);
    const { body, unsupported } = intentToWire(intent);
    expect(unsupported).toEqual([]);
    expect(body.experience).toBe(carried.experience);
    for (const field of LEGACY_RUN_MODE_FIELDS) expect(body).not.toHaveProperty(field);
  });

  it.each([
    // An interactive task with no interactive_start may be a first prompt or a startup command: it is never turned
    // into a shell command, so the draft keeps the document's words and Review names the field to change.
    ["only the person can say what the task is", { agent: "claude-code", task: "npm ci", interactive: true }],
    // A background agent with no task is not yet a whole run.
    ["the run has no task yet", { agent: "codex-cli" }],
  ])("keeps the older run-mode fields when %s", async (_name, legacy) => {
    open({ importDocument: async () => answers([], legacy) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.OPEN_IN_GUIDED);
    await waitFor(() => expect(text("path")).toContain("step=shape"));
    expect(JSON.parse(text("intent")!)).toEqual(legacy);
  });

  it("Ctrl+Enter validates and continues", async () => {
    open();
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    fireEvent.keyDown(document, { key: "Enter", ctrlKey: true });
    await waitFor(() => expect(text("path")).toContain("step=review"));
  });

  it("does not commit or move on while the door reports problems", async () => {
    open({ importDocument: async () => answers([{ path: "title", reason: EXCLUDED, message: "x" }]) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.OPEN_IN_GUIDED);
    expect(await screen.findByText(RUN_DOCUMENT_CANON.TITLE_OR_DESCRIPTION)).toBeInTheDocument();
    expect(text("path")).toContain("step=document");
    expect(text("intent")).toBe("{}");
    expect(JSON.parse(text("doc")!).validated).toBe(false);
  });

  it("shows a failed request as its own text and commits nothing", async () => {
    open({ importDocument: async () => { throw new Error("The server did not answer."); } });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.CONTINUE_REVIEW);
    expect(await screen.findByText("The server did not answer.")).toBeInTheDocument();
    expect(text("path")).toContain("step=document");
    expect(text("intent")).toBe("{}");
  });

  it("drops an answer about text that has since changed", async () => {
    let release: (r: TemplateImportResult) => void = () => {};
    open({ importDocument: () => new Promise<TemplateImportResult>((resolve) => { release = resolve; }) });
    await screen.findByRole("textbox");
    type(MOCK_YAML);
    press(C.CONTINUE_REVIEW);
    type(`${MOCK_YAML}# edited\n`);
    await act(async () => release(answers([])));
    expect(text("path")).toContain("step=document");
    expect(text("intent")).toBe("{}");
    expect(screen.getByTestId("validation-panel")).toHaveAttribute("data-status", "ready");
  });

  it("switches format at once, with no confirm, and keeps the URL on the format shown", async () => {
    open();
    await screen.findByRole("textbox");
    type("agent: claude-code\n");
    fireEvent.click(within(screen.getByRole("group", { name: C.FORMAT_ARIA })).getByRole("button", { name: C.FORMAT_JSON }));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    await waitFor(() => expect(text("path")).toContain("format=json"));
    expect((screen.getByRole("textbox", { name: C.EDITOR_ARIA("JSON") }) as HTMLTextAreaElement).value).toBe('{\n  "agent": "claude-code"\n}');
  });

  it("leaves text that does not parse in its format and says why", async () => {
    const { importDocument } = open();
    await screen.findByRole("textbox");
    type("a: [1,\n");
    fireEvent.click(screen.getByRole("button", { name: C.FORMAT_JSON }));
    expect(editor().value).toBe("a: [1,\n");
    expect(text("path")).toContain("format=yaml");
    expect(screen.getByTestId("validation-panel")).toHaveTextContent(C.YAML_INVALID);
    expect(importDocument).not.toHaveBeenCalled();
  });

  it("lays out Make's heading, toolbar and footer", async () => {
    open();
    await screen.findByRole("textbox");
    const footer = screen.getByRole("contentinfo");
    expect(within(footer).getAllByRole("button").map((b) => b.textContent)).toEqual([NR_SHARED.BACK, C.VALIDATE, `${C.CONTINUE_REVIEW}→`]);
    const guided = screen.getByRole("button", { name: C.OPEN_IN_GUIDED });
    expect(footer.contains(guided)).toBe(false);
    expect(guided.compareDocumentPosition(screen.getByRole("group", { name: C.FORMAT_ARIA })) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("Back returns to Start", async () => {
    open();
    await screen.findByRole("textbox");
    press(NR_SHARED.BACK);
    await waitFor(() => expect(text("path")).not.toContain("step="));
  });

  it("the FR-0098 sentences are the approved words", () => {
    expect([C.TOO_LARGE, C.FILE_UNREADABLE, C.NO_HARNESS]).toEqual(["This file is over 1 MiB, the most the editor reads.", "The browser could not read this file.", "Choose a harness to load its example."]);
  });

  it("starts from the draft's intent written as a kind Run document", async () => {
    open();
    expect(editor().value).toBe("api_version: wardyn/v1\nkind: Run\nintent: {}\n");
    expect(text("doc")).toBe("null");
  });
});
