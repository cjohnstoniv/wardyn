/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe } from "vitest";
import { expectNoOwnCopy } from "../../../lib/test-fixtures";

// The candidate egress list section renders copy from wardyn/copy/egress-candidate.ts and never authors its own.
describe("The candidate egress list section renders no copy of its own", () => {
  expectNoOwnCopy("src/app/components/screens/governance", ["unit-egress-candidate.tsx"]);
});
