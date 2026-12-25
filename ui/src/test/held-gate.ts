/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Stands in for setup-screen.tsx, which holds the Corporate network tests: a test names the facts it starts from, and
// they are held as tests of `config`, the settings it renders with.
import * as React from "react";
import type { SiteConfig } from "../app/lib/types";
import {
  corpTestFacts,
  redirectTestKeys,
  upstreamKey,
  type CorpHeldGate,
  type CorpNetworkState,
} from "../app/components/screens/setup/steps";

export type GateFacts = Pick<CorpNetworkState, "proxyProbe" | "probeRunning" | "customDraft" | "redirectProbes">;

export function heldGate(facts: Partial<GateFacts> = {}, config: SiteConfig | null = null): CorpHeldGate {
  const keys = redirectTestKeys(config);
  return {
    customDraft: facts.customDraft ?? "",
    proxyTest:
      facts.proxyProbe || facts.probeRunning
        ? { key: upstreamKey(config), run: facts.probeRunning ? 0 : undefined, result: facts.proxyProbe }
        : undefined,
    redirectTests: Object.fromEntries(
      Object.entries(facts.redirectProbes ?? {}).map(([from, result]) => [from, { key: keys.get(from) ?? "", result }]),
    ),
  };
}

/** The step's gate and onGateChange props. `spy` gets the facts for the current settings after each change. */
export function useHeldGate(config: SiteConfig | null, facts: Partial<GateFacts> = {}, spy?: (facts: GateFacts) => void) {
  const [gate, onGateChange] = React.useState(() => heldGate(facts, config));
  const first = React.useRef(true);
  React.useEffect(() => {
    if (first.current) first.current = false;
    else spy?.(corpTestFacts(gate, config));
    // eslint-disable-next-line react-hooks/exhaustive-deps -- the spy follows the held tests and the settings only
  }, [gate, config]);
  return { gate, onGateChange };
}
