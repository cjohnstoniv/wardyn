/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { ImageAdmissionVerdict } from "./image-admission";

/** One extra container a run keeps beside its agent, as create admitted it (Go: types.RunExtraContainer). */
export interface ExtraContainer {
  name: string;
  /** The admitted pin when admission pinned one. */
  image: string;
  command?: string[];
  ports?: number[];
  cpu_millis: number;
  memory_mib: number;
  image_admission?: ImageAdmissionVerdict;
}

// What a run's sandbox has used, read from outside it (internal/types/run_usage.go).
export interface RunUsage {
  /** Absent for a run that ended with no reading at all: only `final` and `memory_unmeasured` are served then. */
  cpu_seconds?: number;
  /** Absent when memory_unmeasured: no complete reading had any working set, so there is no peak to show. */
  peak_memory_bytes?: number;
  source?: string;
  sampled_at?: string;
  final: boolean;
  partial?: boolean;
  memory_unmeasured?: boolean;
}
