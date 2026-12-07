/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The one form both component dialogs render: the ids and words it is given, the errors it shows, and what only the
// organisation's form adds to a secret.

import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { ComponentForm, type ComponentFormCopy, type ComponentFormIds } from "./component-form";
import { blankSecret, blankSetting, draftOf, secretField, settingField, type ComponentDraft } from "./custom-component-form-model";
import { secretDomId } from "./custom-component-secret-row";

const copy: ComponentFormCopy = {
  hosts: "Hosts label", hostsHint: "Hosts hint", image: "Image label", imageHint: "Image hint", imagePlaceholder: "img",
  secrets: "Secrets label", secretsHint: "Secrets hint", addSecret: "Add secret", settings: "Settings label", settingsHint: "Settings hint",
  settingName: "Setting name", settingValue: "Setting value", addSetting: "Add setting", removeSetting: (n) => `Remove setting ${n}`,
  secretName: "Secret name", removeSecret: (n) => `Remove secret ${n}`, delivery: "Delivery",
  mode: { header: { label: "Header", hint: "header hint" }, env: { label: "Env", hint: "env hint" }, file: { label: "File", hint: "file hint" } },
  headerHost: "Header host", headerHostHint: "host hint", headerHostNone: "no host", headerName: "Header name", headerNamePlaceholder: "Authorization",
  headerFormat: "Header value", headerFormatPlaceholder: "Bearer %s", headerFormatHint: "format hint", varLabel: "Variable", varHint: "var hint",
  fileLabel: "File name", fileHint: "file name hint",
};
const ids: ComponentFormIds = {
  hosts: "t-hosts", image: "t-image", rules: "t-rules", secret: secretDomId, setting: (s, f) => `t-set-${s.key}-${f}`, secretTestId: "t-secret-row",
};
const org = { plainHttp: "Plain HTTP", plainHttpHint: "ph", whose: "Whose value", whoseOwn: "Own", whoseShared: "Shared", whoseSharedHint: "sh", whoseOwnHint: "oh", whoseSharedHeaderOnly: "header only" };

function draft(): ComponentDraft {
  const d = draftOf(null);
  return { ...d, hosts: "api.example.com", secrets: [{ ...blankSecret(), secret_name: "tok" }], settings: [blankSetting()] };
}
function mount(over: Partial<React.ComponentProps<typeof ComponentForm>> = {}) {
  const onDraft = vi.fn();
  const d = draft();
  render(<ComponentForm draft={d} onDraft={onDraft} copy={copy} ids={ids} rules={{ on: false, hadRules: false }} lead={<p>LEAD</p>} afterRules={<p>AFTER</p>} {...over} />);
  return { d, onDraft };
}
afterEach(cleanup);

describe("ComponentForm", () => {
  it("renders the lead, the host list, the image, the slot after the rules, then the secret and setting rows, in that order", () => {
    mount();
    const order = ["LEAD", "Hosts label", "Image label", "AFTER", "Secrets label", "Settings label"].map((t) => screen.getByText(t));
    for (let i = 1; i < order.length; i++) expect(order[i - 1].compareDocumentPosition(order[i]) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.getByLabelText("Hosts label").id).toBe("t-hosts");
    expect(screen.getByLabelText("Image label").id).toBe("t-image");
    expect(screen.getByTestId("t-secret-row")).toBeTruthy();
  });

  it("a member's secret has no shared choice and no plain-HTTP control; an organisation's has both", () => {
    mount();
    expect(screen.queryByText("Plain HTTP")).toBeNull();
    expect(screen.queryByText("Whose value")).toBeNull();
    cleanup();
    mount({ org });
    expect(screen.getByText("Plain HTTP")).toBeTruthy();
    expect(screen.getByText("Whose value")).toBeTruthy();
  });

  it("shows each refusal beside its own field and ties it to the control", () => {
    const d = draft();
    const errors = {
      hosts: "hosts refused",
      [secretField(d.secrets[0], "secret_name")]: "secret refused",
      [settingField(d.settings[0], "name")]: "setting refused",
    };
    render(<ComponentForm draft={d} onDraft={vi.fn()} copy={copy} ids={ids} errors={errors} rules={{ on: false, hadRules: false }} lead={null} />);
    expect(screen.getByText("hosts refused").id).toBe("t-hosts-error");
    expect(screen.getByLabelText("Hosts label").getAttribute("aria-invalid")).toBe("true");
    expect(screen.getByText("secret refused").id).toBe(`${secretDomId(d.secrets[0], "secret_name")}-error`);
    expect(screen.getByText("setting refused").id).toBe(`${ids.setting(d.settings[0], "name")}-error`);
  });

  it("lockFields disables the fields and rows while a save is in flight", () => {
    mount({ lockFields: true, saving: true });
    expect((screen.getByLabelText("Hosts label") as HTMLTextAreaElement).disabled).toBe(true);
    expect(screen.getByText("Secrets label").closest("fieldset")?.disabled).toBe(true);
  });

  it("an edit goes up as a whole new draft, and Add secret adds a blank row", () => {
    const { d, onDraft } = mount();
    fireEvent.change(screen.getByLabelText("Hosts label"), { target: { value: "other.example.com" } });
    expect(onDraft).toHaveBeenLastCalledWith({ ...d, hosts: "other.example.com" });
    fireEvent.click(screen.getByText("Add secret"));
    expect(onDraft.mock.lastCall?.[0].secrets).toHaveLength(2);
  });
});
