/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// One secret of the component form: which stored secret, and how it reaches the
// run. The member's row has no "shared" choice and no plain-HTTP control (D6): a
// header secret a person defines is only ever sent over TLS. The organisation
// editor passes `org`, which adds both. One row serves both dialogs; each
// brings its own words (`copy`) and its own control ids (`idOf`).
import { X } from "lucide-react";
import type { ComponentDeliveryMode } from "../../../../lib/types";
import { Button } from "../../../ui/button";
import { Checkbox } from "../../../ui/checkbox";
import { Input } from "../../../ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "../../../ui/select";
import { Field, fieldHintId } from "../../../wardyn/form-primitives";
import { Segmented } from "../../../wardyn/segmented";
import { secretField, type FormErrors, type SecretDraft } from "./custom-component-form-model";

/** The words of one secret row; both dialogs fill it from their own copy. */
export interface SecretRowCopy {
  secretName: string;
  removeSecret: (n: number) => string;
  delivery: string;
  /** The label of each delivery choice, and the line under the choices. */
  mode: Record<ComponentDeliveryMode, { label: string; hint: string }>;
  headerHost: string;
  headerHostHint: string;
  headerHostNone: string;
  headerName: string;
  headerNamePlaceholder: string;
  headerFormat: string;
  headerFormatPlaceholder: string;
  headerFormatHint: string;
  varLabel: string;
  varHint: string;
  fileLabel: string;
  fileHint: string;
}

/** What only an organisation's row has: sending a header over plain HTTP, and sharing the secret. */
export interface SecretRowOrgCopy {
  plainHttp: string;
  plainHttpHint: string;
  whose: string;
  whoseOwn: string;
  whoseShared: string;
  whoseSharedHint: string;
  whoseOwnHint: string;
  whoseSharedHeaderOnly: string;
}

const MODE_ORDER: ComponentDeliveryMode[] = ["header", "env", "file"];

/** The DOM id of a member form secret row's control, so a refused form can focus it. */
export const secretDomId = (s: { key: number }, field: string): string => `ccd-s-${s.key}-${field}`;

/** A field's sentence, tied to its control by id so a screen reader reads it with the field. */
export function FieldError({ id, text }: { id: string; text?: string }) {
  if (!text) return null;
  return (
    <p id={`${id}-error`} className="-mt-1 text-xs text-danger">
      {text}
    </p>
  );
}

/** What a control says about its error: `aria-invalid` and where to read it. */
export const errorProps = (id: string, text?: string) =>
  text ? ({ "aria-invalid": true, "aria-describedby": `${id}-error` } as const) : {};

export function SecretRow({
  n,
  secret,
  hostChoices,
  residentAllowed,
  errors,
  copy: T,
  org,
  idOf,
  testId,
  onChange,
  onRemove,
}: {
  n: number;
  secret: SecretDraft;
  hostChoices: string[];
  residentAllowed: boolean;
  errors: FormErrors;
  copy: SecretRowCopy;
  org?: SecretRowOrgCopy;
  /** The DOM id of one of this row's controls, by field. */
  idOf: (secret: { key: number }, field: string) => string;
  testId: string;
  onChange: (s: SecretDraft) => void;
  onRemove: () => void;
}) {
  const set = (patch: Partial<SecretDraft>) => onChange({ ...secret, ...patch });
  const err = (field: string) => errors[secretField(secret, field)];
  const dom = (field: string) => idOf(secret, field);
  const header = secret.mode === "header";
  const host = secret.host || (hostChoices.length === 1 ? hostChoices[0] : "");
  // Env and file are offered only where the organisation allows them, but a row
  // already using one keeps its option so the refusal can name it.
  const options = MODE_ORDER.filter((m) => residentAllowed || m === "header" || m === secret.mode).map((m) => ({ value: m, label: T.mode[m].label }));

  return (
    <div className="space-y-3 rounded-lg border border-border p-3" data-testid={testId}>
      <div className="flex items-end gap-2">
        <Field label={T.secretName} htmlFor={dom("secret_name")} className="flex-1">
          <Input
            id={dom("secret_name")}
            value={secret.secret_name}
            onChange={(e) => set({ secret_name: e.target.value })}
            className="font-mono"
            autoComplete="off"
            spellCheck={false}
            {...errorProps(dom("secret_name"), err("secret_name"))}
          />
        </Field>
        <Button type="button" variant="ghost" size="icon" aria-label={T.removeSecret(n)} onClick={onRemove}>
          <X className="size-4" />
        </Button>
      </div>
      <FieldError id={dom("secret_name")} text={err("secret_name")} />

      <Field label={T.delivery} className={org ? "@container" : undefined}>
        <Segmented
          value={secret.mode}
          options={options}
          onChange={(mode) => set({ mode, ...(org && mode !== "header" && { shared: false }) })}
          stackOnPhone={!!org}
        />
      </Field>
      <p className="-mt-1 text-xs text-muted-foreground">{T.mode[secret.mode].hint}</p>
      <FieldError id={dom("mode")} text={err("mode")} />

      {header && (
        <div className="space-y-3">
          <Field label={T.headerHost} htmlFor={dom("host")} hint={hostChoices.length > 0 ? T.headerHostHint : T.headerHostNone}>
            <Select value={host} onValueChange={(v) => set({ host: v })} disabled={hostChoices.length === 0}>
              <SelectTrigger id={dom("host")} {...(org ? { "aria-describedby": fieldHintId(dom("host")) } : errorProps(dom("host"), err("host")))}>
                <SelectValue />
              </SelectTrigger>
              <SelectContent>
                {hostChoices.map((h) => (
                  <SelectItem key={h} value={h}>
                    {h}
                  </SelectItem>
                ))}
              </SelectContent>
            </Select>
          </Field>
          <FieldError id={dom("host")} text={err("host")} />
          <div className="grid gap-3 sm:grid-cols-2">
            <Field label={T.headerName} htmlFor={dom("header")}>
              <Input
                id={dom("header")}
                value={secret.header}
                placeholder={T.headerNamePlaceholder}
                onChange={(e) => set({ header: e.target.value })}
                className="font-mono"
                autoComplete="off"
                {...errorProps(dom("header"), err("header"))}
              />
            </Field>
            <Field label={T.headerFormat} htmlFor={dom("format")}>
              <Input
                id={dom("format")}
                value={secret.format}
                placeholder={T.headerFormatPlaceholder}
                onChange={(e) => set({ format: e.target.value })}
                className="font-mono"
                autoComplete="off"
                {...errorProps(dom("format"), err("format"))}
              />
            </Field>
          </div>
          <FieldError id={dom("header")} text={err("header")} />
          <FieldError id={dom("format")} text={err("format")} />
          <p className="-mt-1 text-xs text-muted-foreground">{T.headerFormatHint}</p>
          {org && (
            <div className="flex items-start gap-2.5">
              <Checkbox id={dom("plain")} className="mt-0.5" checked={secret.plain_http} onCheckedChange={(v) => set({ plain_http: v === true })} />
              <label htmlFor={dom("plain")} className="cursor-pointer">
                <span className="block text-sm text-foreground">{org.plainHttp}</span>
                <span className="block text-xs text-muted-foreground">{org.plainHttpHint}</span>
              </label>
            </div>
          )}
        </div>
      )}

      {secret.mode === "env" && (
        <>
          <Field label={T.varLabel} htmlFor={dom("var")} hint={T.varHint}>
            <Input
              id={dom("var")}
              value={secret.var}
              onChange={(e) => set({ var: e.target.value })}
              className="font-mono"
              autoComplete="off"
              {...errorProps(dom("var"), err("var"))}
            />
          </Field>
          <FieldError id={dom("var")} text={err("var")} />
        </>
      )}
      {secret.mode === "file" && (
        <>
          <Field label={T.fileLabel} htmlFor={dom("file")} hint={T.fileHint}>
            <Input
              id={dom("file")}
              value={secret.file}
              onChange={(e) => set({ file: e.target.value })}
              className="font-mono"
              autoComplete="off"
              {...errorProps(dom("file"), err("file"))}
            />
          </Field>
          <FieldError id={dom("file")} text={err("file")} />
        </>
      )}

      {org && (
        <>
          <Field label={org.whose} className="@container">
            <Segmented
              value={secret.shared ? "shared" : "own"}
              options={[
                { value: "own", label: org.whoseOwn },
                { value: "shared", label: org.whoseShared },
              ]}
              onChange={(v) => set({ shared: v === "shared" })}
              disabled={!header}
              stackOnPhone
            />
          </Field>
          <p className="-mt-1 text-xs text-muted-foreground">
            {!header ? org.whoseSharedHeaderOnly : secret.shared ? org.whoseSharedHint : org.whoseOwnHint}
          </p>
        </>
      )}
    </div>
  );
}
