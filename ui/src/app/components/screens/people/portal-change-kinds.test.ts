/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A held change to a portal's admission rule, to an issuer's retirement or to a console portal's registration reads
// in plain words in the changes list, not as its stored kind name.
import { describe, it, expect } from "vitest";
import { kindLabel } from "../../../lib/change-review";
import type { GovernanceChange } from "../../../lib/types";

const held = (target_kind: string) => ({ target_kind }) as GovernanceChange;

describe("the held portal change kinds", () => {
  it("name an admission change, an issuer retirement and a console registration", () => {
    expect(kindLabel(held("delegate_admission"))).toBe("Portal admission change");
    expect(kindLabel(held("portal_issuer_retire"))).toBe("Portal issuer retirement");
    expect(kindLabel(held("console_portal"))).toBe("Console portal registration");
  });
});
