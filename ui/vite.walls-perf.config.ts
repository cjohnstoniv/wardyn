/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { defineConfig } from "vite";
import base from "./vite.config";

// The frame-time page and nothing else. The console build (vite.config.ts) never names it.
export default defineConfig({
  ...base,
  build: { ...base.build, outDir: "dist-walls-perf", rollupOptions: { input: { "walls-perf": "walls-perf.html" } } },
});
