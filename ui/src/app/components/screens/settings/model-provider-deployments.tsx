/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ReactNode } from "react";
import { Plus, Trash2 } from "lucide-react";
import { PROVIDER_DEPLOYMENTS as T } from "../../../lib/provider-models-copy";
import { Button } from "../../ui/button";
import { Input } from "../../ui/input";
import { INFERENCE_SHAPES } from "./model-provider-inference-paths";
import type { ProviderDraft } from "./model-provider-draft";
import {
  listedModelIds,
  refusedRow,
  refusedSentence,
  showsDeployments,
  type DeploymentRouteDraft,
  type DeploymentRowDraft,
} from "./model-provider-models-draft";

// The server's caps (types.MaxProviderDeployments, types.MaxProviderDeploymentRoutes); its own refusal still stands past them.
const MAX_DEPLOYMENTS = 64;
const MAX_ROUTES = 4;

const SELECT_CLASS =
  "border-input bg-input-background h-9 rounded-md border px-3 font-mono text-sm outline-none focus-visible:border-ring focus-visible:ring-[3px] focus-visible:ring-ring aria-invalid:border-danger";

// One row's two fields: stacked on a phone, each with its column name above; side by side from sm, under a shared heading.
function Cell({ heading, wide, children }: { heading: string; wide?: boolean; children: ReactNode }) {
  return (
    <div className={wide ? "flex min-w-0 flex-1 flex-col gap-1" : "flex min-w-0 flex-col gap-1 sm:w-[200px] sm:flex-none"}>
      <span aria-hidden="true" className="text-xs text-muted-foreground sm:hidden">
        {heading}
      </span>
      {children}
    </div>
  );
}

function Headings({ left, right }: { left: string; right: string }) {
  return (
    <div aria-hidden="true" className="hidden items-center gap-2 pr-10 text-xs text-muted-foreground sm:flex">
      <span className="flex-1">{left}</span>
      <span className="w-[200px] flex-none">{right}</span>
    </div>
  );
}

// A group of rows. The server's refusal of it marks the group, the row it names and, once, says its sentence.
function Group({
  label,
  labelId,
  invalid,
  sentence,
  children,
}: {
  label: string;
  labelId: string;
  invalid: boolean;
  sentence: string | null;
  children: ReactNode;
}) {
  return (
    <div
      role="group"
      aria-labelledby={labelId}
      aria-invalid={invalid || undefined}
      className={invalid ? "space-y-2 rounded-md border border-danger p-2" : "space-y-2"}
    >
      <p id={labelId} className="text-sm font-medium">
        {label}
      </p>
      {children}
      {invalid && sentence && (
        <p className="text-xs leading-snug text-danger">
          {sentence}
        </p>
      )}
    </div>
  );
}

// A custom endpoint's gateway deployment ids, each mapped to a listed model, and the gateway's own routes that
// name one. Shown with a models list (or a row to refuse); `refused` is the last refused save's sentence and
// `refusedAt` the field the server named.
export function ProviderDeployments({
  draft,
  onChange,
  refused,
  refusedAt,
}: {
  draft: ProviderDraft;
  onChange: (patch: Partial<Pick<ProviderDraft, "deploymentRows" | "deploymentRoutes">>) => void;
  refused: string | null;
  refusedAt: string | null;
}) {
  if (!showsDeployments(draft)) return null;
  const listed = listedModelIds(draft);
  const deployments = draft.deploymentRows;
  const routes = draft.deploymentRoutes;
  const patchDeployment = (i: number, p: Partial<DeploymentRowDraft>) =>
    onChange({ deploymentRows: deployments.map((r, j) => (j === i ? { ...r, ...p } : r)) });
  const patchRoute = (i: number, p: Partial<DeploymentRouteDraft>) =>
    onChange({ deploymentRoutes: routes.map((r, j) => (j === i ? { ...r, ...p } : r)) });
  const depRefused = refusedAt === "deployments";
  const routeRefused = refusedAt === "deployment_routes";
  const depRow = depRefused ? refusedRow(refused, "deployments") : -1;
  const routeRow = routeRefused ? refusedRow(refused, "deployment_routes") : -1;
  // A sentence about the row's model, not its id.
  const modelAtFault = depRefused && /: model "/.test(refusedSentence(refused));
  const fullDeployments = deployments.length >= MAX_DEPLOYMENTS;
  const fullRoutes = routes.length >= MAX_ROUTES;
  return (
    <div className="space-y-4">
      <Group label={T.DEPLOYMENTS_LABEL} labelId="mp-deployments-label" invalid={depRefused} sentence={refusedSentence(refused)}>
        {deployments.length > 0 && <Headings left={T.ID_HEADING} right={T.MODEL_HEADING} />}
        {deployments.map((row, i) => (
          <div key={i} className="flex flex-col gap-2 rounded-md border p-2 sm:flex-row sm:items-center sm:border-0 sm:p-0">
            <Cell heading={T.ID_HEADING} wide>
              <Input
                className="min-w-0 font-mono"
                placeholder={T.ID_PLACEHOLDER}
                aria-label={T.ID_LABEL(i + 1)}
                aria-invalid={(depRow === i && !modelAtFault) || undefined}
                value={row.id}
                onChange={(e) => patchDeployment(i, { id: e.target.value })}
              />
            </Cell>
            <Cell heading={T.MODEL_HEADING}>
              <select
                className={SELECT_CLASS}
                aria-label={T.MODEL_LABEL(i + 1)}
                aria-invalid={(depRow === i && modelAtFault) || undefined}
                value={row.model}
                onChange={(e) => patchDeployment(i, { model: e.target.value })}
              >
                {[...new Set([...listed, ...(row.model ? [row.model] : [])])].map((m) => (
                  <option key={m} value={m}>
                    {m}
                  </option>
                ))}
              </select>
            </Cell>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="self-end sm:self-auto"
              aria-label={T.REMOVE_DEPLOYMENT(i + 1)}
              onClick={() => onChange({ deploymentRows: deployments.filter((_, j) => j !== i) })}
            >
              <Trash2 className="size-4" aria-hidden="true" />
            </Button>
          </div>
        ))}
        <div className="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={fullDeployments}
            onClick={() => onChange({ deploymentRows: [...deployments, { id: "", model: listed[0] ?? "" }] })}
          >
            <Plus className="size-4" aria-hidden="true" />
            {T.ADD_DEPLOYMENT}
          </Button>
          {fullDeployments && <span className="text-xs text-muted-foreground">{T.DEPLOYMENTS_CAP}</span>}
        </div>
      </Group>
      <Group label={T.ROUTES_LABEL} labelId="mp-routes-label" invalid={routeRefused} sentence={refusedSentence(refused)}>
        {routes.length > 0 && <Headings left={T.PATH_HEADING} right={T.FORMAT_HEADING} />}
        {routes.map((row, i) => (
          <div key={i} className="flex flex-col gap-2 rounded-md border p-2 sm:flex-row sm:items-center sm:border-0 sm:p-0">
            <Cell heading={T.PATH_HEADING} wide>
              <Input
                className="min-w-0 font-mono"
                placeholder={T.PATH_PLACEHOLDER}
                aria-label={T.PATH_LABEL(i + 1)}
                aria-invalid={routeRow === i || undefined}
                value={row.path}
                onChange={(e) => patchRoute(i, { path: e.target.value })}
              />
            </Cell>
            <Cell heading={T.FORMAT_HEADING}>
              <select
                className={SELECT_CLASS}
                aria-label={T.FORMAT_LABEL(i + 1)}
                value={row.shape}
                onChange={(e) => patchRoute(i, { shape: e.target.value })}
              >
                {INFERENCE_SHAPES.map((s) => (
                  <option key={s} value={s}>
                    {s}
                  </option>
                ))}
              </select>
            </Cell>
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="self-end sm:self-auto"
              aria-label={T.REMOVE_ROUTE(i + 1)}
              onClick={() => onChange({ deploymentRoutes: routes.filter((_, j) => j !== i) })}
            >
              <Trash2 className="size-4" aria-hidden="true" />
            </Button>
          </div>
        ))}
        <div className="flex items-center gap-2">
          <Button
            type="button"
            variant="outline"
            size="sm"
            disabled={fullRoutes}
            onClick={() => onChange({ deploymentRoutes: [...routes, { path: "", shape: INFERENCE_SHAPES[1] }] })}
          >
            <Plus className="size-4" aria-hidden="true" />
            {T.ADD_ROUTE}
          </Button>
          {fullRoutes && <span className="text-xs text-muted-foreground">{T.ROUTES_CAP}</span>}
        </div>
      </Group>
      <p className="text-xs leading-snug text-muted-foreground">{T.HINT}</p>
    </div>
  );
}
