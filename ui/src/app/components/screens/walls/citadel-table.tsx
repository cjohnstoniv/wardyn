/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The org stop's 2D tables: every building, floor, room, folded chip, the unplaced queue and (security) every idle
// machine is a row. They are the 2D tier and the screen's non-canvas slot, and they draw only what org-model.ts built.
// A row says its kind in `data-citadel-row`, never `data-row`, which is the list view's attribute. A cell that carries
// a traffic tone says its class in `data-traffic`.

import type { ReactNode } from "react";
import { WALLS_VIEW as V } from "../../wardyn/copy/walls-view";
import { WALLS_CITADEL as C } from "../../wardyn/copy/walls-citadel";
import { TONE_TEXT } from "./legend";
import { tickTone, UNREPORTED_GATE, type BuildingForm, type OrgBuilding, type OrgFloor, type OrgModel } from "./org-model";
import type { Tone } from "./walls-model";

const TH = "px-2 py-1 text-left font-medium text-muted-foreground";
const TD = "px-2 py-1 align-top";

const FORM_NAME: Record<BuildingForm, string> = {
  tower: C.KEY_TOWER,
  campus: C.KEY_CAMPUS,
  house: C.KEY_HOUSE,
  unlisted: C.KEY_UNLISTED,
  machine: C.KEY_BUILDING,
};

// A server string the model marked as possibly not what it looks like.
function Label({ text, idn }: { text: string; idn: boolean }) {
  if (!idn) return <>{text}</>;
  return (
    <span data-idn="" title={V.IDN_NOTE} className="italic">
      {text}
    </span>
  );
}

function Heads({ heads }: { heads: readonly string[] }) {
  return (
    <tr className="border-b border-border">
      {heads.map((h) => (
        <th key={h} scope="col" className={TH}>
          {h}
        </th>
      ))}
    </tr>
  );
}

interface RowProps {
  kind: "building" | "floor" | "room" | "chip" | "queue" | "idle";
  nodeId?: string;
  selected: boolean;
  onSelect(id: string): void;
  onHover?(id: string | null): void;
  children: ReactNode;
}

function Row({ kind, nodeId, selected, onSelect, onHover, children }: RowProps) {
  return (
    <tr
      data-citadel-row={kind}
      data-node={nodeId}
      aria-selected={nodeId ? selected : undefined}
      onClick={nodeId ? () => onSelect(nodeId) : undefined}
      onMouseEnter={nodeId ? () => onHover?.(nodeId) : undefined}
      onMouseLeave={nodeId ? () => onHover?.(null) : undefined}
      className={`border-b border-border ${nodeId ? "cursor-pointer" : ""} ${selected ? "bg-accent" : ""}`}
    >
      {children}
    </tr>
  );
}

const Cell = ({ children }: { children: ReactNode }) => <td className={`${TD} text-foreground`}>{children}</td>;

// A count of refused or held traffic: its class in `data-traffic`, its tone only above 0.
function Traffic({ projection, cls, n }: { projection: OrgModel["projection"]; cls: "refused" | "held"; n: number }) {
  const tone: Tone = n > 0 ? tickTone(projection, cls) : "muted";
  return (
    <td data-traffic={cls} className={`${TD} ${TONE_TEXT[tone]}`}>
      {n}
    </td>
  );
}

function floorRuns(f: OrgFloor): { live: number; ended: number } {
  let live = f.rooms.filter((r) => r.live).length;
  let ended = f.rooms.length - live;
  if (f.folded) {
    live += f.folded.live;
    ended += f.folded.count - f.folded.live;
  }
  return { live, ended };
}

function buildingRuns(b: OrgBuilding): { live: number; ended: number } {
  const t = { live: 0, ended: 0 };
  for (const f of b.floors) {
    const r = floorRuns(f);
    t.live += r.live;
    t.ended += r.ended;
  }
  return t;
}

export interface CitadelTableProps {
  model: OrgModel;
  selectedId: string | null;
  onSelect(id: string): void;
  onHover?(id: string | null): void;
  /** Visible without a canvas; `sr-only` under it. */
  visible: boolean;
}

export function CitadelTable({ model, selectedId, onSelect, onHover, visible }: CitadelTableProps) {
  const gateText = (b: OrgBuilding): string => {
    const id = b.gates[0] ?? UNREPORTED_GATE;
    return model.gates.find((g) => g.id === id)?.label ?? C.ROUTE_NOT_REPORTED;
  };
  const p = model.projection;
  return (
    <section aria-label={C.TABLE_ORG} className={`min-w-0 space-y-3 ${visible ? "" : "sr-only"}`}>
      {model.buildings.map((b) => {
        const t = buildingRuns(b);
        return (
          <div key={b.key} className="overflow-x-auto">
            <table className="w-full text-body">
              <thead>
                <Heads heads={[C.COL_MACHINE, C.COL_KIND, C.COL_FLOORS, C.COL_LIVE_RUNS, C.COL_ENDED_RUNS, C.COL_GATE]} />
              </thead>
              <tbody>
                <Row kind="building" nodeId={b.nodeId} selected={selectedId === b.nodeId} onSelect={onSelect} onHover={onHover}>
                  <Cell>
                    <Label text={b.label} idn={b.idn} />
                  </Cell>
                  <Cell>{b.lamp ? `${FORM_NAME[b.form]} · ${b.lamp.word}` : FORM_NAME[b.form]}</Cell>
                  <Cell>{b.floors.length}</Cell>
                  <Cell>{t.live}</Cell>
                  <Cell>{t.ended}</Cell>
                  <Cell>{gateText(b)}</Cell>
                </Row>
                {b.floors.map((f) => {
                  const r = floorRuns(f);
                  return (
                    <FloorRows key={f.nodeId} f={f} runs={C.F_RUNS_VALUE(r.live, r.ended)} projection={p} selectedId={selectedId} onSelect={onSelect} onHover={onHover} />
                  );
                })}
              </tbody>
            </table>
          </div>
        );
      })}
      {(model.unplacedQueue > 0 || (model.idle && model.idle.machines.length > 0)) && (
        <div className="overflow-x-auto">
          <table className="w-full text-body">
            <tbody>
              {model.unplacedQueue > 0 && (
                <Row kind="queue" selected={false} onSelect={onSelect}>
                  <Cell>{C.QUEUE_UNPLACED(model.unplacedQueue)}</Cell>
                </Row>
              )}
              {model.idle?.machines.map((m) => (
                <Row key={m.id} kind="idle" selected={false} onSelect={onSelect}>
                  <Cell>
                    {C.F_IDLE_MACHINES}: {m.label}
                  </Cell>
                </Row>
              ))}
            </tbody>
          </table>
        </div>
      )}
      {model.idle && <p className="text-body text-muted-foreground">{`${C.F_IDLE_DEVICES}: ${model.idle.devices}`}</p>}
    </section>
  );
}

interface FloorRowsProps extends Pick<CitadelTableProps, "selectedId" | "onSelect" | "onHover"> {
  f: OrgFloor;
  runs: string;
  projection: OrgModel["projection"];
}

function FloorRows({ f, runs, projection, selectedId, onSelect, onHover }: FloorRowsProps) {
  return (
    <>
      <Heads heads={[C.COL_POOL, C.COL_RUNS, C.COL_QUEUED]} />
      <Row kind="floor" nodeId={f.nodeId} selected={selectedId === f.nodeId} onSelect={onSelect} onHover={onHover}>
        <Cell>
          <Label text={f.label} idn={f.idn} />
        </Cell>
        <Cell>{runs}</Cell>
        <Cell>{f.queued}</Cell>
      </Row>
      {(f.rooms.length > 0 || f.folded) && <Heads heads={[V.COL_RUN, V.COL_STATE, V.REFUSED, V.HELD]} />}
      {f.rooms.map((r) => (
        <Row key={r.nodeId} kind="room" nodeId={r.nodeId} selected={selectedId === r.nodeId} onSelect={onSelect} onHover={onHover}>
          <Cell>
            <Label text={r.label} idn={r.idn} />
          </Cell>
          <Cell>{r.state.text}</Cell>
          <Traffic projection={projection} cls="refused" n={r.ticks.refused} />
          <Traffic projection={projection} cls="held" n={r.ticks.held} />
        </Row>
      ))}
      {f.folded && (
        <Row kind="chip" nodeId={f.folded.nodeId} selected={selectedId === f.folded.nodeId} onSelect={onSelect} onHover={onHover}>
          <Cell>{C.FOLDED(f.folded.count)}</Cell>
          <Cell>{V.NO_VALUE}</Cell>
          <Traffic projection={projection} cls="refused" n={f.folded.refused} />
          <Traffic projection={projection} cls="held" n={f.folded.held} />
        </Row>
      )}
    </>
  );
}
