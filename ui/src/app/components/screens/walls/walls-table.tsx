/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Walls view's 2D tables: the list view's Runs table, and one run's parity tables, where every labelled scene node
// is a row. They are the 2D tier and the List view, and they draw only what walls-model.ts built. A cell that carries
// a traffic tone says its class in `data-traffic`.

import type { ReactNode } from "react";
import { Link } from "react-router-dom";
import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { TONE_FILL, TONE_TEXT, sceneNodes } from "./legend";
import {
  DOOR_ID,
  LIST_COLUMNS,
  LIST_HEADINGS,
  type CandidateCard,
  type ListCell,
  type ListColumn,
  type ListRow,
  type RunScene,
  type SceneNode,
} from "./walls-model";

const TH = "px-2 py-1 text-left font-medium text-muted-foreground";
const TD = "px-2 py-1 align-top";

// A server string the model marked as possibly not what it looks like.
function Label({ text, idn }: { text: string; idn?: boolean }) {
  if (!idn) return <>{text}</>;
  return (
    <span data-idn="" title={C.IDN_NOTE} className="italic">
      {text}
    </span>
  );
}

function Table({ title, head, children }: { title: string; head: readonly string[]; children: ReactNode }) {
  return (
    <section aria-label={title} className="min-w-0">
      <h2 className="label-eyebrow">{title}</h2>
      <div className="mt-1 overflow-x-auto">
        <table className="w-full text-body">
          <thead>
            <tr className="border-b border-border">
              {head.map((h) => (
                <th key={h} scope="col" className={TH}>
                  {h}
                </th>
              ))}
            </tr>
          </thead>
          <tbody>{children}</tbody>
        </table>
      </div>
    </section>
  );
}

// ---- the list view

const cellOf = (row: ListRow, key: ListColumn): ListCell => row.cells.find((c) => c.key === key) ?? { key, text: C.NO_VALUE };

export function RunsTable({ rows, projection, elsewhereRuns }: { rows: ListRow[]; projection: "security" | "unit"; elsewhereRuns?: number | string }) {
  const cols = LIST_COLUMNS[projection];
  return (
    <div className="space-y-2">
      <Table title={C.TABLE_RUNS} head={cols.map((k) => LIST_HEADINGS[k])}>
        {rows.length === 0 && (
          <tr>
            <td colSpan={cols.length} className={`${TD} text-muted-foreground`}>
              {C.LIST_EMPTY}
            </td>
          </tr>
        )}
        {rows.map((row) => (
          <ListRowView key={row.id} row={row} cols={cols} />
        ))}
      </Table>
      {elsewhereRuns !== undefined && <p className="text-body text-muted-foreground">{C.NOT_SHOWN_ELSEWHERE(elsewhereRuns)}</p>}
    </div>
  );
}

/** Each unit's candidate allowlist, under the Runs table: its revision and the counts of its current list. */
export function CandidateLists({ cards }: { cards: CandidateCard[] }) {
  if (cards.length === 0) return null;
  return (
    <div className="grid gap-3 sm:grid-cols-2">
      {cards.map((c) => (
        <section key={c.unitId} aria-label={C.CANDIDATE_LIST(c.revision)} data-candidate-unit={c.unitId} className="min-w-0 space-y-1 rounded border border-border p-3 text-body">
          <h2 className="label-eyebrow">
            <Label text={c.name.text} idn={c.name.idn} />
          </h2>
          <p className="text-muted-foreground">{C.CANDIDATE_LIST(c.revision)}</p>
          {c.none && <p className="text-muted-foreground">{C.CANDIDATE_NONE}</p>}
          {c.facts.length > 0 && (
            <dl className="space-y-1">
              {c.facts.map((f) => (
                <div key={f.label}>
                  <dt className="text-meta text-muted-foreground">{f.label}</dt>
                  <dd className="text-foreground">{f.value}</dd>
                  <dd className="text-meta text-muted-foreground">{f.sub}</dd>
                </div>
              ))}
            </dl>
          )}
          <p className="text-meta text-muted-foreground">{C.CANDIDATE_NOTE}</p>
        </section>
      ))}
    </div>
  );
}

function ListRowView({ row, cols }: { row: ListRow; cols: readonly ListColumn[] }) {
  return (
    <>
      <tr data-row={row.kind} className="border-b border-border">
        {cols.map((k) => {
          const c = cellOf(row, k);
          const tone = c.tone ? TONE_TEXT[c.tone] : "text-foreground";
          return (
            <td key={k} data-traffic={c.tone ? k : undefined} className={`${TD} ${tone}`}>
              {k === "run" && row.href ? (
                <Link to={row.href} className="underline-offset-2 hover:underline">
                  <Label text={c.text} idn={c.idn} />
                </Link>
              ) : (
                <Label text={c.text} idn={c.idn} />
              )}
            </td>
          );
        })}
      </tr>
      {row.note && (
        <tr>
          <td colSpan={cols.length} className={`${TD} text-meta text-muted-foreground`}>
            {row.note}
          </td>
        </tr>
      )}
    </>
  );
}

// ---- one run

const PATH_KIND: Record<string, string> = { host: C.KIND.HOST, wildcard: C.KIND.WILDCARD, allow_all: C.KIND.ALLOW_ALL };
export const INNER_KIND: Record<string, string> = {
  internal_host: C.KIND.INTERNAL_HOST,
  redirect: C.KIND.REDIRECT,
  control_plane: C.KIND.CONTROL_PLANE,
  secret_store: C.KIND.SECRET_STORE,
};
const DISCOVERED_PREFIX = C.DISCOVERED("");

interface RowProps {
  node: SceneNode;
  selected: boolean;
  onSelect(id: string): void;
  children: ReactNode;
}

function NodeRow({ node, selected, onSelect, children }: RowProps) {
  return (
    <tr
      data-node={node.id}
      aria-selected={selected}
      onClick={() => onSelect(node.id)}
      className={`cursor-pointer border-b border-border ${selected ? "bg-accent" : ""}`}
    >
      {children}
    </tr>
  );
}

const joined = (xs: readonly string[] | undefined): string => (xs && xs.length ? xs.join(" · ") : C.NO_VALUE);

export interface RunTablesProps {
  scene: RunScene;
  selectedId: string | null;
  onSelect(id: string): void;
}

/** One run's parity tables. The unit projection's scene holds only its paths, its org exit and its unit bands. */
export function RunTables({ scene, selectedId, onSelect }: RunTablesProps) {
  const byId = new Map(sceneNodes(scene).map((n) => [n.id, n]));
  const nameOf = (id: string | undefined): string => {
    if (!id) return C.NO_VALUE;
    if (id === DOOR_ID) return C.EXIT_DOOR[scene.run.door];
    return byId.get(id)?.label ?? C.NO_VALUE;
  };
  const row = (n: SceneNode, cells: ReactNode) => (
    <NodeRow key={n.id} node={n} selected={n.id === selectedId} onSelect={onSelect}>
      {cells}
    </NodeRow>
  );
  const name = (n: SceneNode) => (
    <td className={`${TD} text-foreground`}>
      <Label text={n.label} idn={n.idn} />
    </td>
  );
  const ways = [...scene.paths, ...scene.exits];
  const gates = [...scene.gates, ...scene.inner];

  return (
    <div className="space-y-4">
      {ways.length > 0 && (
        <Table title={C.TABLE_PATHS} head={[C.COL_HOST, C.COL_KIND, C.COL_ROUTE, C.COL_GATE, C.COL_DISCOVERED]}>
          {ways.map((n) => {
            const kind = n.kind === "path" ? (PATH_KIND[n.detail?.[0] ?? ""] ?? C.KIND.HOST) : n.kind === "org_exit" ? C.ORG_EXIT : C.KIND.EXIT;
            const tags = n.tags ?? [];
            const landing = n.via ? `${nameOf(n.via)} → ${nameOf(n.to)}` : nameOf(n.to);
            return row(
              n,
              <>
                {name(n)}
                <td className={`${TD} text-muted-foreground`}>{kind}</td>
                <td className={`${TD} text-muted-foreground`}>{joined(tags.filter((t) => !t.startsWith(DISCOVERED_PREFIX)))}</td>
                <td className={`${TD} text-muted-foreground`}>{n.kind === "org_exit" ? C.NO_VALUE : landing}</td>
                <td className={`${TD} text-muted-foreground`}>{joined(tags.filter((t) => t.startsWith(DISCOVERED_PREFIX)))}</td>
              </>,
            );
          })}
        </Table>
      )}

      {gates.length > 0 && (
        <Table title={C.TABLE_GATES} head={[C.COL_NAME, C.COL_KIND, C.COL_DETAIL]}>
          {gates.map((n) => {
            const kind = n.kind === "gate_cluster" ? C.KIND.GATE_CLUSTER : n.kind === "gate" ? C.KIND.GATE : (INNER_KIND[n.detail?.[0] ?? ""] ?? C.NO_VALUE);
            const detail = n.kind === "inner" ? n.detail?.slice(1) : n.detail;
            return row(
              n,
              <>
                <td className={`${TD} text-foreground ${n.group ? "pl-6" : ""}`}>
                  <Label text={n.label} idn={n.idn} />
                </td>
                <td className={`${TD} text-muted-foreground`}>{kind}</td>
                <td className={`${TD} text-muted-foreground`}>{joined(detail)}</td>
              </>,
            );
          })}
        </Table>
      )}

      {scene.strata.length > 0 && (
        <Table title={C.TABLE_STRATA} head={[C.COL_NAME, C.COL_DETAIL]}>
          {scene.strata.map((n) =>
            row(
              n,
              <>
                <td className={`${TD} text-foreground`}>
                  <span aria-hidden className={`mr-2 inline-block size-2 rounded-sm ${TONE_FILL[n.tone]}`} />
                  <Label text={n.label} idn={n.idn} />
                </td>
                <td className={`${TD} text-muted-foreground`}>{joined(n.detail)}</td>
              </>,
            ),
          )}
        </Table>
      )}

      {scene.struck.length > 0 && (
        <Table title={C.TABLE_STRUCK} head={[C.COL_HOST, C.COL_DETAIL, C.COL_STRUCK_AT]}>
          {scene.struck.map((n) =>
            row(
              n,
              <>
                {name(n)}
                <td className={`${TD} text-muted-foreground`}>{joined(n.detail)}</td>
                <td className={`${TD} text-muted-foreground`}>{nameOf(n.to)}</td>
              </>,
            ),
          )}
        </Table>
      )}

      {scene.holds.length > 0 && (
        <Table title={C.TABLE_HOLDS} head={[C.COL_NAME, C.COL_COUNT, C.COL_DETAIL, ""]}>
          {scene.holds.map((n) =>
            row(
              n,
              <>
                {name(n)}
                <td data-traffic="held" className={`${TD} ${TONE_TEXT[n.tone]}`}>
                  {n.count ?? C.NO_VALUE}
                </td>
                <td className={`${TD} text-muted-foreground`}>{joined(n.detail)}</td>
                <td className={TD}>
                  {n.href && (
                    <Link to={n.href} data-testid="walls-approvals-link" className="text-info underline-offset-2 hover:underline">
                      {C.APPROVALS_LINK}
                    </Link>
                  )}
                </td>
              </>,
            ),
          )}
        </Table>
      )}

      {scene.grants.length > 0 && (
        <Table title={C.TABLE_CREDENTIALS} head={[C.COL_KIND, C.COL_WHERE]}>
          {scene.grants.map((n) =>
            row(
              n,
              <>
                {name(n)}
                <td className={`${TD} ${TONE_TEXT[n.tone]}`}>{joined(n.detail)}</td>
              </>,
            ),
          )}
        </Table>
      )}

      {scene.doors.length > 0 && (
        <Table title={C.TABLE_DOORS} head={[C.COL_NAME, C.COL_DETAIL]}>
          {scene.doors.map((n) =>
            row(
              n,
              <>
                {name(n)}
                <td className={`${TD} text-muted-foreground`}>{joined(n.detail)}</td>
              </>,
            ),
          )}
        </Table>
      )}

      <CountersTable scene={scene} />
    </div>
  );
}

export function CountersTable({ scene }: { scene: RunScene }) {
  return (
    <Table title={C.COUNTERS} head={[C.COL_COUNTER, C.LAST_15_MIN]}>
      {scene.counters.map((r) => (
        <tr key={r.key} data-counter={r.key} data-traffic={r.key} className={`border-b border-border ${TONE_TEXT[r.tone]}`}>
          <td className={TD}>{r.label}</td>
          <td className={TD}>
            {r.value}
            {r.sub && <span className="ml-2 text-meta text-muted-foreground">{r.sub}</span>}
          </td>
        </tr>
      ))}
    </Table>
  );
}
