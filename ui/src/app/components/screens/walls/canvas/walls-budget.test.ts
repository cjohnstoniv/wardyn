/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run view's draw-call budget: 150 a frame. The scene's builders stay at or under 130 drawables, counting the
// traffic and impact layers at full capacity ("drawables at most 130" in scene-build.test.ts); the sky and ground, the
// arrows, the burst ring, the iris, the sparks and the post passes fill the rest.

import { describe, expect, it } from "vitest";
import { ATMOSPHERE_DRAWABLES } from "./atmosphere";
import { IRIS_DRAWS } from "./holds";
import { RING_DRAWS, SPARK_DRAWS } from "./impacts";
import { POST_CALLS } from "./post";
import { ARROW_DRAWS } from "./traffic";

const FRAME_CALLS = 150;
const BUILDER_DRAWABLES = 130;

describe("the run view's draw-call budget", () => {
  it("the layers outside the builders fit what the builders and the post passes leave", () => {
    const outside = ATMOSPHERE_DRAWABLES + ARROW_DRAWS + RING_DRAWS + IRIS_DRAWS + SPARK_DRAWS;
    expect(outside, `outside the builders: ${outside}`).toBeLessThanOrEqual(FRAME_CALLS - BUILDER_DRAWABLES - POST_CALLS);
  });

  it("each constant keeps its value", () => {
    expect({ ATMOSPHERE_DRAWABLES, ARROW_DRAWS, RING_DRAWS, IRIS_DRAWS, SPARK_DRAWS, POST_CALLS }).toEqual({
      ATMOSPHERE_DRAWABLES: 2,
      ARROW_DRAWS: 1,
      RING_DRAWS: 1,
      IRIS_DRAWS: 1,
      SPARK_DRAWS: 1,
      POST_CALLS: 14,
    });
  });
});
