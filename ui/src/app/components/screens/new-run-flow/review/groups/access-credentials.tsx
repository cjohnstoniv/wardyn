/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The credentials a run's tools bring, under the hosts in Access. It lists
// a kubectl cluster's service account, named after the cluster, with the
// namespaces and what the run may do there: the organisation row says those,
// and the preview's credential only says that one is delivered. It also lists,
// under each server's own heading, the secrets of a server that starts from a
// command, named from the draft's own component.

import * as React from "react";
import { components as api } from "../../../../../lib/api/components";
import type { MyComponents } from "../../../../../lib/types/components";
import type { AccessFacts } from "../../../../../lib/types/new-run-access";
import type { RunIntent } from "../../draft/run-intent";
import { NR_REVIEW } from "../../../../wardyn/copy/new-run/review";
import { NR_TOOLS } from "../../../../wardyn/copy/new-run/tools";
import { Chip } from "../../../../wardyn/primitives";
import { clusterName, joined, kubectlLimits, type KubectlCLIView } from "../../steps/tools/tool-access";
import { isLocalMcp, secretNames } from "../../steps/tools/local-mcp";
import { deliveryLabel } from "../../steps/tools/totals";

const KUBE_API = "kube_api";

/** The person's catalogue, read once and only when a credential needs a row of it. */
function useOrgRows(needed: boolean): MyComponents["org"] {
  const [org, setOrg] = React.useState<MyComponents["org"]>([]);
  React.useEffect(() => {
    if (!needed) return;
    let live = true;
    api.mine().then((m) => live && setOrg(m.org), () => undefined);
    return () => { live = false; };
  }, [needed]);
  return org;
}

/** `only` limits the list to a kubectl cluster's accounts ("cluster") or to the servers that start from a command ("mcp"). */
export function AccessCredentials({ access, intent, only }: { access: AccessFacts | undefined; intent?: RunIntent; only?: "cluster" | "mcp" }) {
  const secrets = intent ? secretNames(access, intent) : new Map<string, string>();
  const kube = only === "mcp" ? [] : (access?.credentials ?? []).filter((c) => c.kind === KUBE_API);
  // A server's credentials sit under its own heading: its proxy holds a header, and the chip says where any other one lands.
  const servers = only === "cluster" ? [] : (access?.rows ?? []).filter(isLocalMcp).map((row) => ({ row, credentials: (access?.credentials ?? []).filter((c) => c.row === row.id && c.kind !== KUBE_API) })).filter((s) => s.credentials.length > 0);
  const org = useOrgRows(kube.length > 0);
  if (kube.length === 0 && servers.length === 0) return null;
  return (
    <>
      <h4 className="label-eyebrow mt-1">{NR_REVIEW.POLICY_CREDENTIALS}</h4>
      {kube.map((c) => {
        const row = org.find((o) => o.id === c.row);
        const forRow = access?.rows.find((r) => r.id === c.row)?.name;
        const delivery = deliveryLabel(c.delivery);
        const namespaces = ((row?.cli as KubectlCLIView | undefined)?.namespaces ?? []).join(", ");
        return (
          <div key={c.id} className="flex items-start justify-between gap-2 text-sm">
            <span className="min-w-0">
              {row ? NR_TOOLS.KUBE_CREDENTIAL(clusterName(row.name)) : c.label}
              {forRow && <span className="text-muted-foreground"> {NR_TOOLS.FOR_ROW(forRow)}</span>}
              {row && <span className="block text-muted-foreground">{joined([...(namespaces ? [NR_TOOLS.KUBE_NAMESPACES(namespaces)] : []), ...kubectlLimits(row.cli)])}</span>}
            </span>
            {delivery && <Chip className="whitespace-normal">{delivery}</Chip>}
          </div>
        );
      })}
      {servers.map(({ row, credentials }) => (
        <div key={row.id} className="flex flex-col gap-1">
          <p className="text-sm text-foreground">{NR_TOOLS.MCP_CRED_HEADING(row.name)}</p>
          {credentials.map((c) => {
            const delivery = deliveryLabel(c.delivery);
            return (
              <div key={c.id} className="flex items-start justify-between gap-2 text-sm">
                <span className="min-w-0">{secrets.get(c.id) ?? c.label}</span>
                {delivery && <Chip className="whitespace-normal">{delivery}</Chip>}
              </div>
            );
          })}
        </div>
      ))}
    </>
  );
}
