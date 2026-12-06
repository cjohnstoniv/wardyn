/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The component form both dialogs share: the host list, the image, the request rules, the secret rows and the
// setting rows, with the field errors a refused form puts beside them. The organisation's editor and the member's
// dialog each bring their own words (`copy`), control ids (`ids`), name field (`lead`) and anything only they
// have (`afterRules`, and `org` for the shared and plain-HTTP choices on a secret). The two forms already share
// one model (component-editor-model); this is the view.
import * as React from "react";
import { Plus, X } from "lucide-react";
import { Button } from "../../../ui/button";
import { Input } from "../../../ui/input";
import { Textarea } from "../../../ui/textarea";
import { Field } from "../../../wardyn/form-primitives";
import { RequestRulesField } from "../../components/request-rules-field";
import { blankSecret, blankSetting, headerHostChoices, hostLines, settingField, type ComponentDraft, type FormErrors } from "./custom-component-form-model";
import { errorProps, FieldError, SecretRow, type SecretRowCopy, type SecretRowOrgCopy } from "./custom-component-secret-row";

export interface ComponentFormCopy extends SecretRowCopy {
  hosts: string;
  hostsHint: string;
  image: string;
  imageHint: string;
  imagePlaceholder: string;
  secrets: string;
  secretsHint: string;
  addSecret: string;
  settings: string;
  settingsHint: string;
  settingName: string;
  settingValue: string;
  addSetting: string;
  removeSetting: (n: number) => string;
}

export interface ComponentFormIds {
  hosts: string;
  image: string;
  /** The prefix of the request rules' control ids. */
  rules: string;
  secret: (secret: { key: number }, field: string) => string;
  setting: (setting: { key: number }, field: "name" | "value") => string;
  secretTestId: string;
}

type RulesProps = Omit<React.ComponentProps<typeof RequestRulesField>, "rules" | "hosts" | "onChange" | "idPrefix" | "disabled">;

export function ComponentForm({
  draft,
  onDraft,
  copy,
  ids,
  errors = {},
  saving = false,
  lockFields = false,
  residentAllowed = true,
  org,
  rules,
  lead,
  afterRules,
}: {
  draft: ComponentDraft;
  onDraft: (d: ComponentDraft) => void;
  copy: ComponentFormCopy;
  ids: ComponentFormIds;
  /** The sentences a refused form shows, by field path; none for a form that shows the server's refusal whole. */
  errors?: FormErrors;
  /** A save is in flight: the request rules stop taking edits. */
  saving?: boolean;
  /** A save is in flight and the fields and secret and setting rows stop taking edits too. */
  lockFields?: boolean;
  /** False when the deployment refuses env and file delivery for every component. */
  residentAllowed?: boolean;
  /** Present on the organisation's form: its secrets may be shared and may go over plain HTTP. */
  org?: SecretRowOrgCopy;
  rules: RulesProps;
  /** What comes before the host list: the name, and the description where there is one. */
  lead: React.ReactNode;
  /** What comes between the request rules and the secrets. */
  afterRules?: React.ReactNode;
}) {
  const hostChoices = headerHostChoices(hostLines(draft.hosts));
  return (
    <>
      {lead}

      <Field label={copy.hosts} htmlFor={ids.hosts} hint={copy.hostsHint}>
        <Textarea
          id={ids.hosts}
          rows={3}
          disabled={lockFields}
          value={draft.hosts}
          onChange={(e) => onDraft({ ...draft, hosts: e.target.value })}
          className="font-mono"
          spellCheck={false}
          {...errorProps(ids.hosts, errors.hosts)}
        />
      </Field>
      <FieldError id={ids.hosts} text={errors.hosts} />

      <Field label={copy.image} htmlFor={ids.image} hint={copy.imageHint}>
        <Input
          id={ids.image}
          disabled={lockFields}
          value={draft.image ?? ""}
          maxLength={255}
          placeholder={copy.imagePlaceholder}
          onChange={(e) => onDraft({ ...draft, image: e.target.value })}
          className="font-mono placeholder:font-sans"
          autoComplete="off"
          spellCheck={false}
        />
      </Field>
      <RequestRulesField
        {...rules}
        rules={draft.requestRules ?? []}
        hosts={hostChoices}
        onChange={(requestRules) => onDraft({ ...draft, requestRules })}
        idPrefix={ids.rules}
        disabled={saving}
      />

      {afterRules}

      <fieldset disabled={lockFields} className={org ? "min-w-0 space-y-3" : "space-y-3"}>
        <legend className="text-sm font-medium text-foreground">{copy.secrets}</legend>
        <p className="text-xs text-muted-foreground">{copy.secretsHint}</p>
        {draft.secrets.map((s, i) => (
          <SecretRow
            key={s.key}
            n={i + 1}
            secret={s}
            hostChoices={hostChoices}
            residentAllowed={residentAllowed}
            errors={errors}
            copy={copy}
            org={org}
            idOf={ids.secret}
            testId={ids.secretTestId}
            onChange={(next) => onDraft({ ...draft, secrets: draft.secrets.map((x) => (x.key === s.key ? next : x)) })}
            onRemove={() => onDraft({ ...draft, secrets: draft.secrets.filter((x) => x.key !== s.key) })}
          />
        ))}
        <Button type="button" variant="outline" size="sm" onClick={() => onDraft({ ...draft, secrets: [...draft.secrets, blankSecret()] })}>
          <Plus className="size-3.5" />
          {copy.addSecret}
        </Button>
      </fieldset>

      <fieldset disabled={lockFields} className="space-y-3">
        <legend className="text-sm font-medium text-foreground">{copy.settings}</legend>
        <p className="text-xs text-muted-foreground">{copy.settingsHint}</p>
        {draft.settings.map((s, i) => (
          <div key={s.key} className="space-y-1">
            <div className="flex items-end gap-2">
              <Field label={copy.settingName} htmlFor={ids.setting(s, "name")} className="flex-1">
                <Input
                  id={ids.setting(s, "name")}
                  value={s.name}
                  className="font-mono"
                  autoComplete="off"
                  onChange={(e) => onDraft({ ...draft, settings: draft.settings.map((x) => (x.key === s.key ? { ...x, name: e.target.value } : x)) })}
                  {...errorProps(ids.setting(s, "name"), errors[settingField(s, "name")])}
                />
              </Field>
              <Field label={copy.settingValue} htmlFor={ids.setting(s, "value")} className="flex-1">
                <Input
                  id={ids.setting(s, "value")}
                  value={s.value}
                  className="font-mono"
                  autoComplete="off"
                  onChange={(e) => onDraft({ ...draft, settings: draft.settings.map((x) => (x.key === s.key ? { ...x, value: e.target.value } : x)) })}
                  {...errorProps(ids.setting(s, "value"), errors[settingField(s, "value")])}
                />
              </Field>
              <Button
                type="button"
                variant="ghost"
                size="icon"
                aria-label={copy.removeSetting(i + 1)}
                onClick={() => onDraft({ ...draft, settings: draft.settings.filter((x) => x.key !== s.key) })}
              >
                <X className="size-4" />
              </Button>
            </div>
            <FieldError id={ids.setting(s, "name")} text={errors[settingField(s, "name")]} />
            <FieldError id={ids.setting(s, "value")} text={errors[settingField(s, "value")]} />
          </div>
        ))}
        <Button type="button" variant="outline" size="sm" onClick={() => onDraft({ ...draft, settings: [...draft.settings, blankSetting()] })}>
          <Plus className="size-3.5" />
          {copy.addSetting}
        </Button>
      </fieldset>
    </>
  );
}
