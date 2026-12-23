/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { setField } from "../../../../../test/set-field";
import { TEMPLATE_REASON, TEMPLATE_REFUSAL } from "../../../../lib/template-refusals";
import type { Template, TemplatePublish, TemplateSaveRequest } from "../../../../lib/types/templates";
import type { RunIntent } from "../draft/run-intent";
import { TemplateSaveError } from "./save-as-dialog.api";
import { setExpectedPrincipal } from "../../../../lib/api/core";
import { SAVE_AS_COPY, SaveAsDialog, type SaveAsDialogProps } from "./save-as-dialog";
import { NR_SAVE } from "../../../wardyn/copy/new-run/save";

afterEach(cleanup);

const MEMBER: TemplatePublish = { org: true, groups: [], groups_unverified: false };
const MANAGER: TemplatePublish = { org: false, groups: ["g-1"], group_labels: { "g-1": "Platform" }, groups_unverified: false };
const INTENT = {
  experience: "background", runner_pool_id: "p1", no_end: false,
  inline_policy: { allowed_domains: ["pypi.org"], eligible_grants: [], tool_rules: [] },
} as unknown as RunIntent;
// The two sentences the canon lacks: fixtures here, empty strings in the module.
const SEAM_COPY = { ...SAVE_AS_COPY, nothingPicked: "Fixture: pick a part.", ownDrivesLeftOut: "Fixture: own drives are left out." };
const SAVED = { id: "t1" } as Template;

function setup(over: Partial<SaveAsDialogProps> = {}) {
  const save = vi.fn<(r: TemplateSaveRequest, person?: string) => Promise<Template>>().mockResolvedValue(SAVED);
  const props: SaveAsDialogProps = {
    open: true, onOpenChange: vi.fn(), kind: "template", intent: INTENT, hasBlockers: false, publish: MEMBER, save, onSaved: vi.fn(), ...over,
  };
  const user = userEvent.setup();
  render(<SaveAsDialog {...props} />);
  return { user, props, save };
}
const saveButton = (kind = "template") => screen.getByRole("button", { name: SAVE_AS_COPY.save(kind as "template") });
const sent = (save: ReturnType<typeof setup>["save"], call = 0) => save.mock.calls[call][0];

describe("SaveAsDialog", () => {
  // The seed leaves a harness start out of a VM draft: the dialog says a template of it has neither that start nor its
  // first message, while the draft still has no place for them.
  it("says a harness start the draft was opened without is not saved, only while it has no place in the draft", () => {
    const vm = { shape: "agent_task", experience: "interactive", machine_kind: "linux_vm" } as RunIntent;
    const shown = (over: Partial<SaveAsDialogProps>) => {
      setup({ intent: vm, startLeftOut: true, ...over });
      const there = screen.queryByText(NR_SAVE.START_NOT_SAVED) !== null;
      cleanup();
      return there;
    };
    expect(SAVE_AS_COPY.startNotSaved).toBe(NR_SAVE.START_NOT_SAVED);
    expect(shown({})).toBe(true);
    expect(shown({ intent: { ...vm, machine_kind: "macos_vm", experience: undefined } })).toBe(true);
    expect(shown({ startLeftOut: undefined })).toBe(false);
    expect(shown({ kind: "policy" })).toBe(false);
    expect(shown({ intent: { ...vm, machine_kind: undefined } })).toBe(false);
    expect(shown({ intent: { ...vm, startup: { kind: "command", command: "make dev" } } })).toBe(false);
    // Autonomous has no start either: it is told too, until its task carries a message, which is saved.
    expect(shown({ intent: { ...vm, experience: "background" } })).toBe(true);
    expect(shown({ intent: { ...vm, experience: "background", workload: { kind: "agent_task", agent: "codex-cli", task: " " } } })).toBe(true);
    expect(shown({ intent: { ...vm, experience: "background", workload: { kind: "agent_task", agent: "codex-cli", task: "fix it" } } })).toBe(false);
    // A harness's own task is not saved, so a first message that became one is still told.
    const second = (task: string) => ({ ...vm, experience: "background" as const, tools: [{ id: "claude-code", kind: "harness" as const }, { id: "codex-cli", kind: "harness" as const, task }] });
    expect(shown({ intent: second("fix it") })).toBe(true);
    expect(shown({ intent: second(" ") })).toBe(true);
  });

  it("leaves a second agent and its task out of a template, says so, and saves it as partial", async () => {
    const intent: RunIntent = {
      shape: "agent_task", experience: "background", no_repositories_or_drives: true,
      workload: { kind: "agent_task", agent: "claude-code", task: "review" },
      tools: [{ id: "claude-code", kind: "harness" }, { id: "codex-cli", kind: "harness", task: "test" }],
    };
    const { user, save } = setup({ intent, hasBlockers: false });
    expect(screen.getByText(NR_SAVE.OTHER_AGENTS_LEFT_OUT)).toBeVisible();
    setField(screen.getByLabelText("Name"), "Two agents");
    await user.click(saveButton());
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(sent(save).document.coverage).toBe("partial");
    expect(sent(save).document.intent).toEqual({ ...intent, tools: [{ id: "claude-code", kind: "harness" }] });
  });

  it("opens with the focus on Name (U20)", async () => {
    setup();
    await waitFor(() => expect(screen.getByLabelText("Name")).toHaveFocus());
  });

  it("keeps Save off until the name is typed, and says the name is required", async () => {
    setup();
    expect(screen.getByText("Required")).toBeVisible();
    expect(saveButton()).toBeDisabled();
    setField(screen.getByLabelText("Name"), "Nightly");
    expect(saveButton()).toBeEnabled();
  });

  it("shows template_name_taken under Name, tied to the field, and clears it on the next keystroke", async () => {
    const { user, save } = setup();
    save.mockRejectedValueOnce(new TemplateSaveError(409, TEMPLATE_REFUSAL.NAME_TAKEN(), TEMPLATE_REASON.NAME_TAKEN, []));
    const name = screen.getByLabelText("Name");
    setField(name, "Nightly");
    await user.click(saveButton());
    const alert = await screen.findByText(TEMPLATE_REFUSAL.NAME_TAKEN());
    expect(name).toHaveAttribute("aria-invalid", "true");
    expect(name).toHaveAccessibleDescription(TEMPLATE_REFUSAL.NAME_TAKEN());
    expect(alert).toBe(name.closest("div")?.querySelector("#save-as-name-error"));
    setField(name, "Nightly2");
    expect(screen.queryByText(TEMPLATE_REFUSAL.NAME_TAKEN())).toBeNull();
    expect(saveButton()).toBeEnabled();
  });

  it("shows any other refusal as an alert and keeps the dialog open", async () => {
    const { user, save, props } = setup();
    save.mockRejectedValueOnce(new TemplateSaveError(409, TEMPLATE_REFUSAL.LIMIT_REACHED("100"), TEMPLATE_REASON.LIMIT_REACHED, []));
    setField(screen.getByLabelText("Name"), "Nightly");
    await user.click(saveButton());
    expect(await screen.findByRole("alert")).toHaveTextContent(TEMPLATE_REFUSAL.LIMIT_REACHED("100"));
    expect(props.onOpenChange).not.toHaveBeenCalled();
  });

  it("says a wall preset is chosen at each launch and is not saved, and saves none of it", async () => {
    const { user, save } = setup({ intent: { ...INTENT, wall_preset: "sealed" } as RunIntent });
    expect(screen.getByText("A wall preset is chosen at each launch, so it is not saved with the template.")).toBeVisible();
    setField(screen.getByLabelText("Name"), "Nightly");
    await user.click(saveButton());
    await waitFor(() => expect(save).toHaveBeenCalled());
    expect(JSON.stringify(sent(save))).not.toContain("wall_preset");
  });

  it("says nothing of a wall preset when the draft has none", () => {
    setup();
    expect(screen.queryByText(/wall preset/i)).toBeNull();
  });

  it("offers Only me alone, with the plain helper, to a person who manages no group", () => {
    setup();
    const options = screen.getAllByRole("option").map((o) => o.textContent);
    expect(options).toEqual([SAVE_AS_COPY.onlyMe]);
    expect(screen.getByText(SAVE_AS_COPY.helperPlain)).toBeVisible();
  });

  it("offers the managed groups, never the organisation, and saves to the chosen group", async () => {
    const { user, save, props } = setup({ publish: { ...MANAGER, org: true } });
    expect(screen.getAllByRole("option").map((o) => o.textContent)).toEqual([SAVE_AS_COPY.onlyMe, "Platform group"]);
    expect(screen.getByText(SAVE_AS_COPY.helperManager)).toBeVisible();
    await user.selectOptions(screen.getByLabelText("Available to"), "Platform group");
    expect(screen.getByText(SAVE_AS_COPY.disclosure)).toBeVisible();
    setField(screen.getByLabelText("Name"), "Team");
    await user.click(saveButton());
    expect(sent(save)).toMatchObject({ scope: "group", group_id: "g-1", name: "Team", kind: "template" });
    expect(props.onSaved).toHaveBeenCalledWith(SAVED);
    expect(props.onOpenChange).toHaveBeenCalledWith(false);
  });

  it("tells the person to sign in again, and offers no group, when the sign-in's groups are unverified", () => {
    setup({ publish: { ...MANAGER, groups_unverified: true } });
    expect(screen.getAllByRole("option")).toHaveLength(1);
    expect(screen.getByText(TEMPLATE_REFUSAL.GROUP_UNVERIFIED())).toBeVisible();
  });

  it("does not show the shared-template disclosure for Only me", () => {
    setup();
    expect(screen.queryByText(SAVE_AS_COPY.disclosure)).toBeNull();
  });

  it("saves the whole draft as full when nothing blocks it, keeping explicit empties", async () => {
    const { user, save } = setup();
    setField(screen.getByLabelText("Name"), "Nightly");
    await user.click(saveButton());
    const req = sent(save);
    expect(req.document.coverage).toBe("full");
    expect(req.document.intent).toEqual(INTENT);
    expect(JSON.stringify(req)).not.toMatch(/title|description/);
  });

  it("saves a draft with blockers as partial", async () => {
    const { user, save } = setup({ hasBlockers: true });
    setField(screen.getByLabelText("Name"), "Nightly");
    await user.click(saveButton());
    expect(sent(save).document.coverage).toBe("partial");
  });

  it("saves only the checked groups, as partial", async () => {
    const { user, save } = setup();
    await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
    await user.click(screen.getByLabelText(SAVE_AS_COPY.partLabels.where));
    await user.click(screen.getByLabelText(SAVE_AS_COPY.partLabels.access));
    setField(screen.getByLabelText("Name"), "Slim");
    await user.click(saveButton());
    const req = sent(save);
    expect(req.document.coverage).toBe("partial");
    expect(req.document.intent).toEqual({ experience: "background", no_end: false });
  });

  it("blocks Save, with the reason in view, when every group is unchecked", async () => {
    const { user } = setup({ copy: SEAM_COPY });
    await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
    for (const id of ["run", "where", "access", "limits"] as const) await user.click(screen.getByLabelText(SAVE_AS_COPY.partLabels[id]));
    setField(screen.getByLabelText("Name"), "None");
    expect(saveButton()).toBeDisabled();
    expect(screen.getByText(SEAM_COPY.nothingPicked)).toBeVisible();
  });

  it("says why Save is off with nothing checked, in the canon's own words", async () => {
    const { user } = setup();
    expect(SAVE_AS_COPY.nothingPicked).toBe(NR_SAVE.NOTHING_PICKED);
    await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
    for (const id of ["run", "where", "access", "limits"] as const) await user.click(screen.getByLabelText(SAVE_AS_COPY.partLabels[id]));
    setField(screen.getByLabelText("Name"), "None");
    expect(saveButton()).toBeDisabled();
    expect(screen.getByText("Choose at least one part to include.")).toBeVisible();
  });

  it("lists a left-out dependency under needs_setup, in the server's words, and retries once", async () => {
    const { user, save } = setup({ intent: { model_provider: "p", experience: "background" } as unknown as RunIntent });
    const path = "intent.model_provider";
    save.mockRejectedValueOnce(new TemplateSaveError(422, TEMPLATE_REFUSAL.DEPENDENCY_MISSING(path, "agent"), TEMPLATE_REASON.DEPENDENCY_MISSING,
      [{ path, reason: TEMPLATE_REASON.DEPENDENCY_MISSING, message: TEMPLATE_REFUSAL.DEPENDENCY_MISSING(path, "agent") }]));
    await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
    setField(screen.getByLabelText("Name"), "Dep");
    await user.click(saveButton());
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(sent(save, 0).document.needs_setup).toBeUndefined();
    expect(sent(save, 1).document.needs_setup).toEqual([{ field: "agent" }]);
  });

  it("the save sent again after another person signed in still names the person who clicked", async () => {
    // The server then refuses it rather than save the template as the next person.
    const { user, save } = setup({ intent: { model_provider: "p", experience: "background" } as unknown as RunIntent });
    const path = "intent.model_provider";
    let refuse!: (e: unknown) => void;
    save.mockImplementationOnce(() => new Promise((_, fail) => (refuse = fail)));
    await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
    setField(screen.getByLabelText("Name"), "Dep");
    setExpectedPrincipal("a@example.com");
    await user.click(saveButton());
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1));

    setExpectedPrincipal("b@example.com");
    refuse(new TemplateSaveError(422, TEMPLATE_REFUSAL.DEPENDENCY_MISSING(path, "agent"), TEMPLATE_REASON.DEPENDENCY_MISSING,
      [{ path, reason: TEMPLATE_REASON.DEPENDENCY_MISSING, message: TEMPLATE_REFUSAL.DEPENDENCY_MISSING(path, "agent") }]));
    await waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    expect(save.mock.calls.map((c) => c[1])).toEqual(["a@example.com", "a@example.com"]);
    setExpectedPrincipal("");
  });

  describe("kind policy", () => {
    it("saves only the draft's policy keys as a partial policy, with the policy checklist", async () => {
      const { user, save } = setup({ kind: "policy" });
      expect(screen.getByRole("heading", { name: "Save as policy" })).toBeVisible();
      await user.click(screen.getByLabelText(SAVE_AS_COPY.subset));
      expect(screen.getAllByRole("checkbox").map((c) => c.id)).toEqual(["save-as-part-network", "save-as-part-credentials"]);
      await user.click(screen.getByLabelText(SAVE_AS_COPY.partLabels.credentials));
      setField(screen.getByLabelText("Name"), "Pkg");
      await user.click(saveButton("policy"));
      const req = sent(save);
      expect(req).toMatchObject({ kind: "policy", document: { coverage: "partial", intent: { inline_policy: { allowed_domains: ["pypi.org"] } } } });
      expect(req.document.needs_setup).toBeUndefined();
    });

    it("saves everything as the allowed policy keys alone, never the draft's other fields or tool rules", async () => {
      const { user, save } = setup({ kind: "policy" });
      setField(screen.getByLabelText("Name"), "Pkg");
      await user.click(saveButton("policy"));
      expect(sent(save).document.intent).toEqual({ inline_policy: { allowed_domains: ["pypi.org"], eligible_grants: [] } });
    });

    it("blocks Save, with the reason in view, when the draft changed no policy", async () => {
      setup({ kind: "policy", intent: { experience: "background" } as RunIntent });
      setField(screen.getByLabelText("Name"), "Pkg");
      expect(saveButton("policy")).toBeDisabled();
      expect(screen.getByText(SAVE_AS_COPY.nothingChanged)).toBeVisible();
    });
  });

  describe("own drives in a shared template (DR5-L-privacy)", () => {
    const withDrives = { experience: "background", drives: [{ drive_id: "mine" }, { drive_id: "team" }] } as unknown as RunIntent;

    it("leaves them out of the checklist and the saved document, and says so, once the audience is shared", async () => {
      const { user, save } = setup({ publish: MANAGER, intent: withDrives, ownDriveIds: new Set(["mine"]), copy: SEAM_COPY });
      expect(screen.queryByText(SEAM_COPY.ownDrivesLeftOut)).toBeNull();
      await user.selectOptions(screen.getByLabelText("Available to"), "Platform group");
      expect(screen.getByText(SEAM_COPY.ownDrivesLeftOut)).toBeVisible();
      setField(screen.getByLabelText("Name"), "Team");
      await user.click(saveButton());
      expect((sent(save).document.intent as { drives: unknown }).drives).toEqual([{ drive_id: "team" }]);
    });

    it("says so in the canon's own words once the audience is shared", async () => {
      const { user, save } = setup({ publish: MANAGER, intent: withDrives, ownDriveIds: new Set(["mine"]) });
      expect(SAVE_AS_COPY.ownDrivesLeftOut).toBe(NR_SAVE.OWN_DRIVES_LEFT_OUT);
      expect(screen.queryByText("Your own drives are left out of shared templates.")).toBeNull();
      await user.selectOptions(screen.getByLabelText("Available to"), "Platform group");
      expect(screen.getByText("Your own drives are left out of shared templates.")).toBeVisible();
      setField(screen.getByLabelText("Name"), "Team");
      await user.click(saveButton());
      expect((sent(save).document.intent as { drives: unknown }).drives).toEqual([{ drive_id: "team" }]);
    });

    it("saves a shared template that left them out as partial", async () => {
      const { user, save } = setup({ publish: MANAGER, intent: withDrives, ownDriveIds: new Set(["mine"]) });
      await user.selectOptions(screen.getByLabelText("Available to"), "Platform group");
      setField(screen.getByLabelText("Name"), "Team");
      await user.click(saveButton());
      expect(sent(save).document.coverage).toBe("partial");
    });

    it("keeps them for Only me", async () => {
      const { user, save } = setup({ publish: MANAGER, intent: withDrives, ownDriveIds: new Set(["mine"]) });
      setField(screen.getByLabelText("Name"), "Mine");
      await user.click(saveButton());
      expect((sent(save).document.intent as { drives: unknown }).drives).toEqual([{ drive_id: "mine" }, { drive_id: "team" }]);
    });
  });
});
