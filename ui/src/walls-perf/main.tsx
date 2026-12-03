/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { createRoot } from "react-dom/client";
import { MemoryRouter } from "react-router-dom";
import { Harness } from "./harness";
import "../styles/index.css";

const container = document.getElementById("walls-perf-root");
if (!container) {
  throw new Error('Root element "#walls-perf-root" not found');
}

createRoot(container).render(
  <MemoryRouter>
    <Harness />
  </MemoryRouter>,
);
