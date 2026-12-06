/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The custom-component dialog (#1914): a person defines a service by the hosts
// it reaches and the secrets it needs, then either uses it for this run only or
// saves it to reuse. It is the one form behind New Run's Add control and Your
// account's saved components.
//
// A refused form names the field and keeps everything typed: nothing here
// resets on a refusal. A saved component's answer lists what it still needs
// (D18) with a way to add it. A person's definition has no plain-HTTP control
// (D6) and no shared secret; the server refuses both anyway.
import * as React from "react";
import { Link } from "react-router-dom";
import { Loader2, TriangleAlert } from "lucide-react";
import { components as api } from "../../../../lib/api/components";
import { HttpError } from "../../../../lib/api/core";
import { getErrorMessage } from "../../../../lib/format";
import type { Component, ComponentRef, ComponentSaved } from "../../../../lib/types";
import { Button } from "../../../ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../../ui/dialog";
import { Input } from "../../../ui/input";
import { CUSTOM_COMPONENT as T } from "../../../wardyn/copy/components";
import { Field } from "../../../wardyn/form-primitives";
import { useShellSetupStatus } from "../../../wardyn/model-access-context";
import { Segmented } from "../../../wardyn/segmented";
import {
  draftOf,
  firstErrorField,
  placeServerError,
  requestOf,
  validateDraft,
  withStored,
  type ComponentDraft,
  type FormErrors,
} from "./custom-component-form-model";
import { requestRulesRefusal } from "../../components/component-editor-model";
import { ruleDomId } from "../../components/request-rules-field";
import { ComponentForm, type ComponentFormCopy, type ComponentFormIds } from "./component-form";
import { FieldError, errorProps, secretDomId } from "./custom-component-secret-row";

export interface CustomComponentDialogProps {
  /** A saved row being edited; absent for a new component. */
  component?: Component;
  /** "run": opened from New Run's Add control (may be for this run only).
   *  "saved": opened from Your account, which always saves. */
  context: "run" | "saved";
  /** False when the deployment refuses env and file delivery for every component. */
  residentAllowed: boolean;
  /** Where a person adds a secret of their own. */
  secretsPath: string;
  /** Wraps a link that leaves the page, so unsaved work is asked about first. */
  guardLink?: (to: string) => (e: React.MouseEvent) => void;
  onClose: () => void;
  /** Run context: the attachment to add to the run. */
  onAttach?: (ref: ComponentRef) => void;
  /** A save landed. */
  onSaved?: (saved: ComponentSaved) => void;
  /** Run context: the form to open on, carried over from the short form, instead of a blank one. */
  initialDraft?: ComponentDraft;
  /** Run context: the keep choice to open on, carried over with `initialDraft`. */
  initialKeep?: Keep;
}

export type Keep = "run" | "save";

const settingId = (s: { key: number }, field: "name" | "value") => `ccd-set-${s.key}-${field}`;
const RULES_ID = "ccd-rules";

// What the shared form says and the ids its controls take in this dialog.
const FORM_COPY: ComponentFormCopy = {
  hosts: T.HOSTS,
  hostsHint: T.HOSTS_HINT,
  image: T.IMAGE,
  imageHint: T.IMAGE_HINT,
  imagePlaceholder: T.IMAGE_PLACEHOLDER,
  secrets: T.SECRETS,
  secretsHint: T.SECRETS_HINT,
  addSecret: T.ADD_SECRET,
  settings: T.SETTINGS,
  settingsHint: T.SETTINGS_HINT,
  settingName: T.SETTING_NAME,
  settingValue: T.SETTING_VALUE,
  addSetting: T.ADD_SETTING,
  removeSetting: T.REMOVE_SETTING,
  secretName: T.SECRET_NAME,
  removeSecret: T.REMOVE_SECRET,
  delivery: T.DELIVERY,
  mode: {
    header: { label: T.DELIVERY_HEADER, hint: T.DELIVERY_HEADER_HINT },
    env: { label: T.DELIVERY_ENV, hint: T.DELIVERY_ENV_HINT },
    file: { label: T.DELIVERY_FILE, hint: T.DELIVERY_FILE_HINT },
  },
  headerHost: T.HEADER_HOST,
  headerHostHint: T.HEADER_HOST_HINT,
  headerHostNone: T.HEADER_HOST_NONE,
  headerName: T.HEADER_NAME,
  headerNamePlaceholder: T.HEADER_NAME_PLACEHOLDER,
  headerFormat: T.HEADER_FORMAT,
  headerFormatPlaceholder: T.HEADER_FORMAT_PLACEHOLDER,
  headerFormatHint: T.HEADER_FORMAT_HINT,
  varLabel: T.VAR,
  varHint: T.VAR_HINT,
  fileLabel: T.FILE,
  fileHint: T.FILE_HINT,
};
const FORM_IDS: ComponentFormIds = { hosts: "ccd-hosts", image: "ccd-image", rules: RULES_ID, secret: secretDomId, setting: settingId, secretTestId: "custom-component-secret-row" };

/** The control a field path stands for, so a refusal can move focus to it. */
function domIdOf(field: string, d: ComponentDraft, errors: FormErrors, rulesOn: boolean | null): string | undefined {
  if (field === "name") return "ccd-name";
  if (field === "hosts") return "ccd-hosts";
  if (field === "request_rules") {
    const named = requestRulesRefusal(errors.request_rules ?? "");
    // A rule input exists only while the rules are on; otherwise the sentence itself takes focus.
    return rulesOn && named?.index !== undefined && named.part ? ruleDomId(RULES_ID, named.index, named.part) : `${RULES_ID}-error`;
  }
  const secret = /^secrets\.(\d+)\.(.+)$/.exec(field);
  if (secret) {
    const row = d.secrets.find((s) => s.key === Number(secret[1]));
    return row ? secretDomId(row, secret[2]) : undefined;
  }
  const setting = /^settings\.(\d+)\.(name|value)$/.exec(field);
  if (setting) {
    const row = d.settings.find((s) => s.key === Number(setting[1]));
    return row ? settingId(row, setting[2] as "name" | "value") : undefined;
  }
  return undefined;
}

export function CustomComponentDialog({
  component,
  context,
  residentAllowed,
  secretsPath,
  guardLink,
  onClose,
  onAttach,
  onSaved,
  initialDraft,
  initialKeep,
}: CustomComponentDialogProps) {
  const [draft, setDraft] = React.useState<ComponentDraft>(() => initialDraft ?? draftOf(component ?? null));
  const [keep, setKeep] = React.useState<Keep>(initialKeep ?? (context === "run" ? "run" : "save"));
  const [errors, setErrors] = React.useState<FormErrors>({});
  const [saving, setSaving] = React.useState(false);
  const [saved, setSaved] = React.useState<ComponentSaved | null>(null);
  const summaryRef = React.useRef<HTMLDivElement>(null);
  const refused = Object.keys(errors).length > 0;
  const setup = useShellSetupStatus().status;
  const rulesOn = setup ? setup.features?.component_request_rules === true : null;
  const rulesRefusal = errors.request_rules ? requestRulesRefusal(errors.request_rules) : null;

  // Focus the first control that owns a sentence, or the sentence block when none does.
  const focusFirst = (found: FormErrors, d: ComponentDraft) => {
    const field = firstErrorField(found, d);
    const target = field ? domIdOf(field, d, found, rulesOn) : undefined;
    window.requestAnimationFrame(() => {
      const el = target ? document.getElementById(target) : null;
      (el ?? summaryRef.current)?.focus();
    });
  };
  const refuse = (found: FormErrors) => {
    setErrors(found);
    focusFirst(found, draft);
  };

  const submit = async () => {
    const found = validateDraft(draft, { named: keep === "save", residentAllowed });
    if (Object.keys(found).length > 0) return refuse(found);
    setErrors({});
    const req = requestOf(draft);
    if (keep === "run") {
      onAttach?.({ inline: req.definition, ...(req.name && { name: req.name }) });
      onClose();
      return;
    }
    setSaving(true);
    try {
      // An edit keeps what this form has no control for (an MCP server's address and transport), and names the
      // version it opened, so a save from another tab since is refused rather than written back.
      const result = component
        ? await api.updateMine(component.id, { ...withStored(req, component, ""), expected_version: component.version })
        : await api.saveMine(req);
      onSaved?.(result);
      if (context === "run") onAttach?.({ id: result.id });
      if ((result.requirements ?? []).some((r) => r.status === "missing")) setSaved(result);
      else onClose();
    } catch (e) {
      // A name already in use belongs to the name field; the rest carry their path.
      const message = getErrorMessage(e);
      refuse(e instanceof HttpError && e.reason === "component_name_conflict" ? { name: message } : placeServerError(message, draft));
    } finally {
      setSaving(false);
    }
  };

  const title = component ? T.TITLE_EDIT : T.TITLE_NEW;

  if (saved) {
    const missing = (saved.requirements ?? []).filter((r) => r.status === "missing");
    return (
      <Dialog open onOpenChange={(o) => !o && onClose()}>
        <DialogContent className="sm:max-w-lg">
          <DialogHeader>
            <DialogTitle>{T.SAVED(saved.name)}</DialogTitle>
            <DialogDescription>{T.NEEDS_TITLE}</DialogDescription>
          </DialogHeader>
          <ul className="space-y-2" data-testid="custom-component-needs">
            {missing.map((r) => (
              <li key={`${r.kind}:${r.name}`} className="text-sm">
                <div>{T.NEEDS_SECRET(r.name ?? "")}</div>
                {r.fix === "add_secret" && (
                  <Link to={secretsPath} className="text-xs font-medium text-info hover:underline" onClick={guardLink?.(secretsPath)}>
                    {T.NEEDS_ADD}
                  </Link>
                )}
              </li>
            ))}
          </ul>
          <DialogFooter>
            <Button onClick={onClose}>{T.DONE}</Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    );
  }

  return (
    <Dialog open onOpenChange={(o) => !o && !saving && onClose()}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{T.LEAD}</DialogDescription>
        </DialogHeader>

        {refused && (
          <div ref={summaryRef} tabIndex={-1} role="alert" className="space-y-1 rounded-lg border border-danger/30 bg-danger-subtle px-3 py-2 text-sm text-danger outline-none">
            <p className="flex items-start gap-1.5 font-medium">
              <TriangleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
              {keep === "run" ? T.REFUSED_RUN : T.REFUSED}
            </p>
            {errors.form && <p>{errors.form}</p>}
            {errors.secrets && <p>{errors.secrets}</p>}
            {errors.settings && <p>{errors.settings}</p>}
          </div>
        )}

        {context === "run" && !component && (
          <Field label={T.KEEP}>
            <Segmented
              value={keep}
              options={[
                { value: "run", label: T.KEEP_RUN },
                { value: "save", label: T.KEEP_SAVE },
              ]}
              onChange={setKeep}
              disabled={saving}
            />
          </Field>
        )}
        {context === "run" && !component && keep === "save" && <p className="-mt-2 text-xs text-muted-foreground">{T.KEEP_SAVE_HINT}</p>}

        <ComponentForm
          draft={draft}
          onDraft={setDraft}
          copy={FORM_COPY}
          ids={FORM_IDS}
          errors={errors}
          saving={saving}
          lockFields={saving}
          residentAllowed={residentAllowed}
          rules={{
            on: rulesOn,
            hadRules: (component?.definition.request_rules ?? []).length > 0,
            refusal: errors.request_rules ?? null,
            failing: rulesRefusal,
          }}
          lead={
            <>
              <Field label={T.NAME} htmlFor="ccd-name" hint={keep === "save" ? T.NAME_HINT_SAVE : T.NAME_HINT_RUN} required={keep === "save"}>
                <Input
                  id="ccd-name"
                  autoFocus
                  disabled={saving}
                  value={draft.name}
                  onChange={(e) => setDraft({ ...draft, name: e.target.value })}
                  autoComplete="off"
                  {...errorProps("ccd-name", errors.name)}
                />
              </Field>
              <FieldError id="ccd-name" text={errors.name} />
            </>
          }
        />

        <DialogFooter>
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            {T.CANCEL}
          </Button>
          <Button disabled={saving} onClick={() => void submit()}>
            {saving && <Loader2 className="size-3.5 animate-spin" />}
            {keep === "run" ? T.ADD_TO_RUN : T.SAVE}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
