/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The organisation's component editor: a dialog over the catalog. An org row may
// share an operator secret (header delivery only) and may send a header over
// plain HTTP; a person's saved row may do neither, which is why this editor
// exists apart from the member's own. The server validates the whole definition
// (types.ComponentDefinition.Validate), so a refusal is shown as sent.
import * as React from "react";
import { Loader2 } from "lucide-react";
import { components as api } from "../../../lib/api/components";
import { modelProviders } from "../../../lib/api/model-providers";
import { PROVIDER_EDITOR } from "../../../lib/model-providers-copy";
import { getErrorMessage } from "../../../lib/format";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import type { Component } from "../../../lib/types";
import { Button } from "../../ui/button";
import { CopyButton } from "../../wardyn/copy-button";
import { Chip } from "../../wardyn/primitives";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "../../ui/dialog";
import { Input } from "../../ui/input";
import { COMPONENTS_ADMIN as T } from "../../wardyn/copy/components-admin";
import { Field } from "../../wardyn/form-primitives";
import { useShellSetupStatus } from "../../wardyn/model-access-context";
import { NR_TOOLS } from "../../wardyn/copy/new-run/tools";
import { McpSandboxPolicy, noMethods, policyDraftOf, policyEdit, widens } from "../new-run-flow/steps/tools/mcp-sandbox-policy";
import {
  audienceEditable,
  sandboxEditable,
  draftOf,
  hostLines,
  newUuid,
  requestOf,
  requestRulesRefusal,
  withStored,
  type ComponentDraft,
} from "./component-editor-model";
import { ComponentForm, type ComponentFormCopy, type ComponentFormIds } from "../new-run-flow/checks/component-form";
import type { SecretRowOrgCopy } from "../new-run-flow/checks/custom-component-secret-row";

// A save refused for the audience: a duplicate, no provider with identity on, or a value the server won't take.
const AUDIENCE_REFUSAL = /gateway[_ ]audience/i;

// What the shared form says, and the ids its controls take, in this editor.
const FORM_COPY: ComponentFormCopy = {
  hosts: T.HOSTS,
  hostsHint: T.HOSTS_HINT,
  image: T.IMAGE,
  imageHint: T.IMAGE_HINT,
  imagePlaceholder: T.IMAGE_PLACEHOLDER,
  secrets: T.SECRETS_LABEL,
  secretsHint: T.SECRETS_HINT,
  addSecret: T.ADD_SECRET,
  settings: T.CONFIG_LABEL,
  settingsHint: T.CONFIG_HINT,
  settingName: T.SETTING_NAME,
  settingValue: T.SETTING_VALUE,
  addSetting: T.ADD_SETTING,
  removeSetting: T.REMOVE_SETTING,
  secretName: T.SECRET_NAME,
  removeSecret: T.REMOVE_SECRET,
  delivery: T.DELIVERY,
  mode: {
    header: { label: T.DEL_HEADER, hint: T.DEL_HEADER_HINT },
    env: { label: T.DEL_ENV, hint: T.DEL_RESIDENT_HINT },
    file: { label: T.DEL_FILE, hint: T.DEL_RESIDENT_HINT },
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
const FORM_ORG: SecretRowOrgCopy = {
  plainHttp: T.PLAIN_HTTP,
  plainHttpHint: T.PLAIN_HTTP_HINT,
  whose: T.WHOSE,
  whoseOwn: T.WHOSE_OWN,
  whoseShared: T.WHOSE_SHARED,
  whoseSharedHint: T.WHOSE_SHARED_HINT,
  whoseOwnHint: T.WHOSE_OWN_HINT,
  whoseSharedHeaderOnly: T.WHOSE_SHARED_HEADER_ONLY,
};
const FORM_IDS: ComponentFormIds = {
  hosts: "component-hosts",
  image: "component-image",
  rules: "component-rules",
  secret: (s, field) => `component-secret-${s.key}-${field === "secret_name" ? "name" : field}`,
  setting: (s, field) => `component-setting-${s.key}-${field}`,
  secretTestId: "component-secret-row",
};

// What an admin copies into their gateway, shown whole beside a Copy control (as the model provider editor does).
function CopyRow({ text, label }: { text: string; label: string }) {
  return (
    <div className="flex items-center justify-between gap-2 rounded-md border border-border bg-input-background px-3 py-2">
      <code className="min-w-0 break-all font-mono text-xs">{text}</code>
      <CopyButton
        text={text}
        label={label}
        className="shrink-0 gap-1.5 rounded-md border border-border px-2.5 py-1 text-xs outline-none focus-visible:ring-[3px] focus-visible:ring-ring"
      >
        {PROVIDER_EDITOR.GATEWAY.COPY}
      </CopyButton>
    </div>
  );
}

// The run identity an organisation's remote MCP server is sent (board GW-MCP): empty sends nothing. Set, it
// shows what the token carries and the issuer and key address the gateway checks it with.
function AudienceField({
  value,
  onChange,
  saved,
  refusal,
}: {
  value: string;
  onChange: (v: string) => void;
  // The stored row has an audience: a change to it reaches runs already going.
  saved: boolean;
  refusal: string | null;
}) {
  const g = PROVIDER_EDITOR.GATEWAY;
  const [gateway, setGateway] = React.useState<{ issuer?: string; jwksPath?: string }>({});
  React.useEffect(() => {
    let live = true;
    // Display only: an admin who can't read the providers is shown no issuer or key address.
    modelProviders
      .getModelProviders()
      .then((l) => live && setGateway({ issuer: l.gatewayIssuer, jwksPath: l.gatewayJwksPath }))
      .catch(() => {});
    return () => {
      live = false;
    };
  }, []);
  const on = value.trim() !== "";
  const keyAddress = gateway.jwksPath ? `${window.location.origin}${gateway.jwksPath}` : "";
  return (
    <fieldset className="space-y-2">
      <legend className="text-sm font-medium text-foreground">{T.MCP_GROUP}</legend>
      <Field label={T.AUDIENCE} htmlFor="component-gateway-audience" hint={T.AUDIENCE_HINT}>
        <Input
          id="component-gateway-audience"
          value={value}
          onChange={(e) => onChange(e.target.value)}
          className="font-mono"
          autoComplete="off"
          spellCheck={false}
          aria-invalid={!!refusal || undefined}
        />
      </Field>
      {refusal && (
        <p role="alert" className="text-xs leading-snug text-danger">
          {refusal}
        </p>
      )}
      {on && (
        <>
          <Chip tone="warning">{g.CHIP}</Chip>
          <p className="text-body">{T.AUDIENCE_SENDS}</p>
          <a href={g.CLAIMS_URL} target="_blank" rel="noreferrer" className="block text-xs text-info underline-offset-2 hover:underline">
            {g.CLAIMS_LINK}
          </a>
          {gateway.issuer && (
            <Field label={g.ISSUER} hint={g.ISSUER_HINT}>
              <CopyRow text={gateway.issuer} label={g.COPY_ISSUER} />
            </Field>
          )}
          {keyAddress && (
            <Field label={g.KEY_ADDRESS} hint={g.KEY_ADDRESS_HINT}>
              <CopyRow text={keyAddress} label={g.COPY_KEY_ADDRESS} />
            </Field>
          )}
        </>
      )}
      {saved && <p className="text-xs leading-snug text-muted-foreground">{T.AUDIENCE_SAVED_NOTE}</p>}
    </fieldset>
  );
}

export function ComponentEditor({
  component,
  onClose,
  onSaved,
}: {
  /** The row being edited, or null for a new component. */
  component: Component | null;
  onClose: () => void;
  /** The saved row's id, and whether it was created by this save. */
  onSaved: (id: string, created: boolean, warnings: string[]) => void;
}) {
  const [draft, setDraft] = React.useState<ComponentDraft>(() => draftOf(component));
  const [saving, setSaving] = React.useState(false);
  const [error, setError] = React.useState<string | null>(null);
  const savedAudience = component?.definition.mcp?.gateway_audience ?? "";
  const [audience, setAudience] = React.useState(savedAudience);
  // A refusal about the rules is shown under the rules field, and one about the audience under that field.
  const rulesRefusal = error ? requestRulesRefusal(error) : null;
  const audienceRefused = audienceEditable(component) && !!error && !rulesRefusal && AUDIENCE_REFUSAL.test(error);
  const setup = useShellSetupStatus().status;
  const rulesOn = setup ? setup.features?.component_request_rules === true : null;
  const storedPolicy = component?.definition.mcp?.sandbox?.policy;
  const [policy, setPolicy] = React.useState(() => policyDraftOf(storedPolicy, hostLines(draft.hosts)));
  // What the policy editor opened with: a save sends only the policy fields changed since.
  const [openedPolicy] = React.useState(() => ({ draft: policy, hosts: hostLines(draft.hosts) }));
  const canSave = draft.name.trim() !== "" && !saving && !widens(policy) && !(sandboxEditable(component) && noMethods(policy));

  // Leaving with edits that were not saved asks first; a save closes this dialog (onSaved). Row keys are random, so they are left out.
  const edited = JSON.stringify(
    { ...draft, secrets: draft.secrets.map(({ key: _k, ...s }) => s), settings: draft.settings.map(({ key: _k, ...s }) => s), audience, policy },
    null,
    2,
  );
  const initial = React.useRef(edited).current;
  useUnsavedGuard("component-editor", edited !== initial, () => edited);

  const save = async () => {
    setSaving(true);
    setError(null);
    const id = component?.id ?? newUuid();
    try {
      // The version this editor opened: a row someone saved since is refused, not overwritten.
      const saved = await api.put(id, { ...withStored(requestOf(draft), component, audience, sandboxEditable(component) ? policyEdit(storedPolicy, openedPolicy, policy, hostLines(draft.hosts)) : undefined), ...(component && { expected_version: component.version }) });
      onSaved(id, component === null, saved.warnings ?? []);
    } catch (e) {
      setError(getErrorMessage(e));
    } finally {
      setSaving(false);
    }
  };

  return (
    <Dialog open onOpenChange={(o) => !o && onClose()}>
      <DialogContent className="sm:max-w-2xl">
        <DialogHeader>
          <DialogTitle>{component ? T.EDITOR_EDIT : T.EDITOR_NEW}</DialogTitle>
        </DialogHeader>

        <ComponentForm
          draft={draft}
          onDraft={setDraft}
          copy={FORM_COPY}
          ids={FORM_IDS}
          org={FORM_ORG}
          saving={saving}
          rules={{ on: rulesOn, hadRules: (component?.definition.request_rules ?? []).length > 0, refusal: rulesRefusal ? error : null, failing: rulesRefusal }}
          lead={
            <>
              <Field label={T.NAME} htmlFor="component-name" hint={T.NAME_HINT} required>
                <Input
                  id="component-name"
                  autoFocus
                  required
                  value={draft.name}
                  onChange={(e) => setDraft({ ...draft, name: e.target.value })}
                  autoComplete="off"
                />
              </Field>

              <Field label={T.DESCRIPTION} htmlFor="component-description" hint={T.DESCRIPTION_HINT}>
                <Input
                  id="component-description"
                  value={draft.description ?? ""}
                  maxLength={500}
                  onChange={(e) => setDraft({ ...draft, description: e.target.value })}
                  autoComplete="off"
                />
              </Field>
            </>
          }
          afterRules={
            <>
              {sandboxEditable(component) && (
                <fieldset className="space-y-3">
                  <legend className="text-sm font-medium text-foreground">{T.MCP_GROUP}</legend>
                  <div className="flex flex-col gap-1">
                    <p className="text-sm font-medium">{NR_TOOLS.DETAIL_WHERE}</p>
                    <p className="text-sm">{NR_TOOLS.MCP_WHERE_OWN}</p>
                    <p className="text-sm text-muted-foreground">{NR_TOOLS.MCP_WHERE_OWN_HINT}</p>
                  </div>
                  <McpSandboxPolicy idPrefix="component-sandbox" value={policy} onChange={setPolicy} hosts={hostLines(draft.hosts)} />
                </fieldset>
              )}
              {audienceEditable(component) && (
                <AudienceField value={audience} onChange={setAudience} saved={savedAudience !== ""} refusal={audienceRefused ? error : null} />
              )}
            </>
          }
        />

        {error && !audienceRefused && !rulesRefusal && (
          <p role="alert" className="text-body text-danger">
            {error}
          </p>
        )}
        <DialogFooter>
          <Button variant="ghost" disabled={saving} onClick={onClose}>
            {T.CANCEL}
          </Button>
          <Button disabled={!canSave} onClick={() => void save()}>
            {saving && <Loader2 className="size-3.5 animate-spin" />}
            {T.SAVE}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  );
}
