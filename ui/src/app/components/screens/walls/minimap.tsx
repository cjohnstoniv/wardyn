/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run's minimap: an inline SVG, top down, of the agent room, its exit door, and the gates and inner nodes past
// it (the org exit for a unit admin). A click, or Enter or Space on a focused mark, puts the node in the inspector. It draws model nodes only, no images.

import { WALLS_VIEW as C } from "../../wardyn/copy/walls-view";
import { drawnNodes } from "./legend";
import type { RunScene, SceneNode, Tone } from "./walls-model";

const W = 240;
const H = 120;
const ROOM = { x: 12, y: 30, w: 70, h: 60 };
const DOOR = { x: ROOM.x + ROOM.w - 3, y: ROOM.y + ROOM.h / 2 - 8, w: 6, h: 16 };

const FILL: Record<Tone, string> = {
  primary: "fill-primary",
  cyan: "fill-cyan",
  danger: "fill-danger",
  warning: "fill-warning",
  muted: "fill-muted-foreground",
  border: "fill-border",
  violet: "fill-violet",
  info: "fill-info",
  foreground: "fill-foreground",
};

// One column of nodes, spread over the height.
function column(nodes: SceneNode[], x: number): { node: SceneNode; x: number; y: number }[] {
  const step = H / (nodes.length + 1);
  return nodes.map((node, i) => ({ node, x, y: step * (i + 1) }));
}

export interface MinimapProps {
  scene: RunScene;
  folded: boolean;
  selectedId: string | null;
  onSelect(id: string): void;
}

export function Minimap({ scene, folded, selectedId, onSelect }: MinimapProps) {
  const drawn = drawnNodes(scene, folded);
  const gates = drawn.filter((n) => n.kind === "gate" || n.kind === "gate_cluster" || n.kind === "org_exit");
  const inner = drawn.filter((n) => n.kind === "inner");
  const marks = [...column(gates, 150), ...column(inner, 214)];
  const doorX = DOOR.x + DOOR.w;
  const doorY = DOOR.y + DOOR.h / 2;

  return (
    <section aria-label={C.MAP}>
      <h2 className="label-eyebrow">{C.MAP}</h2>
      <svg viewBox={`0 0 ${W} ${H}`} className="mt-2 w-full" role="group" aria-label={C.MAP}>
        <rect x={ROOM.x} y={ROOM.y} width={ROOM.w} height={ROOM.h} rx={4} className="fill-none stroke-border" strokeWidth={2} />
        <text x={ROOM.x + 6} y={ROOM.y + 14} className="fill-muted-foreground text-meta">
          {C.MAP_ROOM}
        </text>
        <text x={ROOM.x + 6} y={ROOM.y + 28} className="fill-muted-foreground text-meta">
          {C.SHAPE[scene.run.shape]}
        </text>
        <rect x={DOOR.x} y={DOOR.y} width={DOOR.w} height={DOOR.h} className="fill-foreground" data-door={scene.run.door}>
          <title>{C.EXIT_DOOR[scene.run.door]}</title>
        </rect>
        {column(gates, 150).map(({ node, x, y }) => (
          <line key={`l:${node.id}`} x1={doorX} y1={doorY} x2={x} y2={y} className="stroke-border" strokeWidth={1} />
        ))}
        {marks.map(({ node, x, y }) => (
          <g
            key={node.id}
            data-map-node={node.id}
            role="button"
            aria-label={node.label}
            aria-pressed={node.id === selectedId}
            tabIndex={0}
            className="cursor-pointer focus-visible:outline-2 focus-visible:outline-primary"
            onClick={() => onSelect(node.id)}
            onKeyDown={(e) => {
              if (e.key !== "Enter" && e.key !== " ") return;
              e.preventDefault();
              onSelect(node.id);
            }}
          >
            <circle cx={x} cy={y} r={node.id === selectedId ? 7 : 5} className={FILL[node.tone]} />
            <title>{node.label}</title>
          </g>
        ))}
      </svg>
    </section>
  );
}
