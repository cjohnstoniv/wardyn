/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The run scene's composer across quality changes: every composer and pass made at High is freed once, when the
// quality drops to Low and on unmount, so switching back and forth leaves nothing on the GPU.
import { renderHook } from "@testing-library/react";
import type { Camera, Scene, WebGLRenderer } from "three";
import { describe, expect, it, vi } from "vitest";

const { made, counted } = vi.hoisted(() => {
  const made = { made: new Map<string, number>(), freed: new Map<string, number>() };
  const counted = (name: string) =>
    class {
      passes: { dispose(): void }[] = [];
      constructor() {
        made.made.set(name, (made.made.get(name) ?? 0) + 1);
      }
      addPass(p: { dispose(): void }) {
        this.passes.push(p);
      }
      setPixelRatio() {}
      setSize() {}
      dispose() {
        made.freed.set(name, (made.freed.get(name) ?? 0) + 1);
      }
    };
  return { made, counted };
});
vi.mock("three/addons/postprocessing/EffectComposer.js", () => ({ EffectComposer: counted("composer") }));
vi.mock("three/addons/postprocessing/RenderPass.js", () => ({ RenderPass: counted("render") }));
vi.mock("three/addons/postprocessing/UnrealBloomPass.js", () => ({ UnrealBloomPass: counted("bloom") }));
vi.mock("three/addons/postprocessing/OutputPass.js", () => ({ OutputPass: counted("output") }));

import { useComposer } from "./post";

describe("the run scene's composer", () => {
  it("frees each composer and each pass once per creation, across High and Low switches and on unmount", () => {
    const gl = {
      toneMapping: 0,
      getPixelRatio: () => 1,
      getSize: (v: { set(x: number, y: number): unknown }) => v.set(640, 480),
    } as unknown as WebGLRenderer;
    const scene = {} as Scene;
    const camera = {} as Camera;
    const invalidate = vi.fn();
    const { result, rerender, unmount } = renderHook(({ q }: { q: "high" | "low" }) => useComposer(gl, scene, camera, q, invalidate), {
      initialProps: { q: "high" },
    });
    expect(result.current.current).not.toBeNull();
    for (const q of ["low", "high", "low", "high"] as const) rerender({ q });
    unmount();
    for (const name of ["composer", "render", "bloom", "output"]) {
      expect(made.made.get(name), name).toBe(3);
      expect(made.freed.get(name), name).toBe(3);
    }
    expect(invalidate).toHaveBeenCalled();
  });
});
