/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { describe } from "vitest";
import { expectNoOwnCopy } from "../../../lib/test-fixtures";

// The reasons section renders copy from wardyn/copy/domain-reasons.ts and never authors its own.
describe("The reasons section renders no copy of its own", () => {
  expectNoOwnCopy("src/app/components/screens/governance", ["domain-reasons.tsx"]);
});
