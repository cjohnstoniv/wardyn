/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { defineConfig } from "@playwright/test";
import base from "../../playwright.config";

// The look stills run from a developer machine only. Every output, report and baseline path comes from the
// environment, so nothing is written inside the repository.
const need = (k: string) => {
  const v = process.env[k];
  if (!v) throw new Error(k + " unset");
  return v;
};

export default defineConfig({
  ...base,
  testDir: "..",
  outputDir: need("WARDYN_WALLS_OUT"),
  snapshotPathTemplate: need("WARDYN_WALLS_SHOTS_DIR") + "/{arg}{ext}",
  reporter: [["list"], ["json", { outputFile: need("WARDYN_WALLS_OUT") + "/results.json" }]],
  projects: (base.projects ?? []).filter((p) => p.name === "walls"),
});
