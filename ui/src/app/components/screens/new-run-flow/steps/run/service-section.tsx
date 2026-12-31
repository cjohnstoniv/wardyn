/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { Input } from "../../../../ui/input";
import { Label } from "../../../../ui/label";
import { Segmented } from "../../../../wardyn/segmented";
import { Switch } from "../../../../wardyn/form-primitives";
import { DEFAULT_HEALTH_FAILURES, DEFAULT_HEALTH_INTERVAL_SEC, SERVICE_FORM as T, SERVICE_FORM_ERRORS as E, SERVICE_PAUSE_WARNING } from "../../../../wardyn/copy/run-service";
import type { RunService } from "../../../../../lib/types/runs";
import { serviceProblems, type ServiceField } from "../../lenses/service-lens";
import { Notice } from "../../../../wardyn/notice";

export interface ServiceSectionProps {
  service: RunService | undefined;
  onKeepRunning: (on: boolean) => void;
  onRestart: (restart: RunService["restart"]) => void;
  onPort: (port: number) => void;
  onHealth: (patch: Partial<NonNullable<RunService["health"]>>) => void;
  /** Wardyn's own check of the port on or off (service.health.probe). */
  onProbe: (on: boolean) => void;
  /** The server's refusal of a service field, shown as it said it. */
  refusal?: string;
  /** The checks say the person's limits pause idle runs, which freezes a service that waits for requests. */
  pauses?: boolean;
  /** The number fields' text as the draft holds it, so text that is no number survives leaving the step. */
  typed?: Partial<Record<TypedField, string>>;
  onTyped?: (field: TypedField, text: string) => void;
}

type TypedField = "port" | "interval" | "failures";

/**
 * The number the field says, never a different one: 0 when empty (the server fills a health check's 0 with its
 * default), and -1 for text that is no number, so the range check refuses it.
 */
const typedNumber = (text: string): number => (/^\s*(\d+(\.\d*)?|\.\d+)?\s*$/.test(text) ? Number(text) : -1);
const shown = (n: number | undefined): string => (n ? String(n) : "");

/** A numeric field that keeps what was typed: the draft's number redraws it only when it says something else. */
function NumberInput({ value, onValue, typed, onTyped, ...props }: Omit<React.ComponentProps<typeof Input>, "value" | "onChange"> & {
  value: number | undefined; onValue: (n: number) => void; typed?: string; onTyped?: (text: string) => void;
}) {
  const [local, setText] = React.useState(() => shown(value));
  const text = typed ?? local;
  return (
    <Input
      {...props}
      inputMode="numeric"
      value={typedNumber(text) === (value ?? 0) ? text : shown(value)}
      onChange={(e) => {
        setText(e.target.value);
        onTyped?.(e.target.value);
        onValue(typedNumber(e.target.value));
      }}
    />
  );
}

const FIELD_ID: Record<ServiceField, string> = { port: "nr-service-port", path: "nr-service-path", interval: "nr-service-every", failures: "nr-service-failures" };
const FIELD_TEXT: Record<ServiceField, string> = { port: E.PORT_INVALID, path: E.PATH_INVALID, interval: E.EVERY_INVALID, failures: E.FAILURES_INVALID };

/** "Keep it running" under an Automation / script's command: restart it when it fails, and check it on a port inside the sandbox. */
export function ServiceSection({ service, onKeepRunning, onRestart, onPort, onHealth, onProbe, refusal, pauses, typed, onTyped }: ServiceSectionProps) {
  const health = service?.health;
  const problems = serviceProblems(service);
  // A field's invalid mark and the id of the sentence under it (and of its help, when it has one).
  const attrs = (f: ServiceField, help?: string) => ({
    id: FIELD_ID[f],
    "aria-invalid": problems[f] ? true : undefined,
    "aria-describedby": [help, problems[f] ? `${FIELD_ID[f]}-error` : undefined].filter(Boolean).join(" ") || undefined,
  });
  const error = (f: ServiceField) => problems[f] && <p id={`${FIELD_ID[f]}-error`} role="alert" className="text-sm text-danger">{FIELD_TEXT[f]}</p>;
  // The check's fields apply only while a port is named; they keep their values while it is retyped.
  const noCheck = !health || !service?.port;
  return (
    <div data-testid="service-section" className="flex flex-col gap-4">
      <div className="flex flex-col gap-1.5">
        <div className="flex items-center gap-2.5">
          <Switch checked={!!service} onChange={onKeepRunning} label={T.LABEL} />
          <span aria-hidden="true" className="text-sm font-medium">{T.LABEL}</span>
        </div>
        <p className="text-xs leading-snug text-muted-foreground">{T.HELP}</p>
        {service && pauses && (
          <Notice tone="warning" compact role="note">
            {SERVICE_PAUSE_WARNING}
          </Notice>
        )}
      </div>
      {service && (
        <>
          <div className="flex flex-col gap-2">
            <span className="text-sm font-medium">{T.RESTART_LABEL}</span>
            <Segmented
              value={service.restart}
              onChange={onRestart}
              size="compact"
              options={[
                { value: "on_failure", label: T.RESTART_ON_FAILURE },
                { value: "never", label: T.RESTART_NEVER },
              ]}
            />
          </div>
          <div className="grid gap-4 sm:grid-cols-[minmax(0,1fr)_2fr]">
            <div className="flex flex-col gap-2">
              <Label htmlFor={FIELD_ID.port}>{T.PORT_LABEL}</Label>
              <NumberInput {...attrs("port", "nr-service-port-help")} className="font-mono" value={service.port} onValue={onPort} typed={typed?.port} onTyped={(t) => onTyped?.("port", t)} />
              <p id="nr-service-port-help" className="text-xs leading-snug text-muted-foreground">{T.PORT_HELP}</p>
              {error("port")}
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor={FIELD_ID.path}>{T.PATH_LABEL}</Label>
              <Input {...attrs("path", "nr-service-path-help")} className="font-mono" placeholder="/healthz" disabled={noCheck} value={health?.path ?? ""} onChange={(e) => onHealth({ path: e.target.value })} />
              <p id="nr-service-path-help" className="text-xs leading-snug text-muted-foreground">{T.PATH_HELP}</p>
              {error("path")}
            </div>
          </div>
          <div className="flex flex-wrap items-end gap-x-6 gap-y-3">
            <div className="flex flex-col gap-2">
              <Label htmlFor={FIELD_ID.interval}>{T.EVERY_LABEL}</Label>
              <span className="flex items-center gap-2 text-sm">
                <NumberInput {...attrs("interval")} className="w-20" placeholder={String(DEFAULT_HEALTH_INTERVAL_SEC)} disabled={noCheck} value={health?.interval_sec} onValue={(n) => onHealth({ interval_sec: n })} typed={typed?.interval} onTyped={(t) => onTyped?.("interval", t)} />
                {T.SECONDS}
              </span>
              {error("interval")}
            </div>
            <div className="flex flex-col gap-2">
              <Label htmlFor={FIELD_ID.failures}>{T.FAILURES_LABEL}</Label>
              <span className="flex items-center gap-2 text-sm">
                <NumberInput {...attrs("failures")} className="w-16" placeholder={String(DEFAULT_HEALTH_FAILURES)} disabled={noCheck} value={health?.failure_threshold} onValue={(n) => onHealth({ failure_threshold: n })} typed={typed?.failures} onTyped={(t) => onTyped?.("failures", t)} />
                {T.FAILED_CHECKS}
              </span>
              {error("failures")}
            </div>
          </div>
          <div className="flex flex-col gap-1.5 border-t border-border pt-4">
            <div className="flex items-center gap-2.5">
              <Switch checked={!noCheck && health?.probe === "control_plane"} onChange={onProbe} disabled={noCheck} label={T.PROBE_LABEL} describedBy="nr-service-probe-help" />
              <span aria-hidden="true" className="text-sm font-medium">{T.PROBE_LABEL}</span>
            </div>
            <p id="nr-service-probe-help" className="text-xs leading-snug text-muted-foreground">{noCheck ? T.PROBE_NEEDS_PORT : T.PROBE_HELP}</p>
          </div>
          {refusal && (
            <Notice tone="danger" compact role="alert">
              <span className="font-mono text-xs">{refusal}</span>
            </Notice>
          )}
        </>
      )}
    </div>
  );
}
