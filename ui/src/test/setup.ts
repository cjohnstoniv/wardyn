/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Vitest global setup: registers @testing-library/jest-dom matchers and clears
// the DOM between tests.
import "@testing-library/jest-dom/vitest";
import { afterEach, vi } from "vitest";
import { notifyManager } from "@tanstack/react-query";
import { cleanup, configure } from "@testing-library/react";
import { stopFocusWatches } from "../app/components/ui/opener-focus";
import { queryClient } from "../app/lib/query-client";

// TanStack notifies through setTimeout(0), which a test that fakes only setInterval never sees inside act().
notifyManager.setScheduler((cb) => queueMicrotask(cb));

// findBy and waitFor give up after 1 s by default, which a loaded runner passes on a slow render: 4 s, under the
// 5 s local test budget (vitest.config.ts), so a missing element still fails with its own error, not a timeout.
configure({ asyncUtilTimeout: 4_000 });

afterEach(async () => {
  // A focus watch's settle timer must not fire after its page is gone: once the file's DOM is torn down it
  // reads `document` and throws an uncaught error that fails the whole run.
  stopFocusWatches();
  cleanup();
  queryClient.clear();
  // cleanup() can unmount an open dialog, and Radix runs its focus restore in a setTimeout(0) after unmount,
  // which starts a new watch. Let that run, then stop it too.
  if (!vi.isFakeTimers()) await new Promise((resolve) => setTimeout(resolve, 0));
  stopFocusWatches();
});

// jsdom doesn't implement a handful of DOM APIs that Radix UI primitives
// (DropdownMenu, Select, Dialog) call during open/close. Without these, opening
// a dropdown/select in a test throws "scrollIntoView is not a function" /
// "hasPointerCapture is not a function". Polyfill them as no-ops so component
// tests can drive these primitives.
if (typeof Element !== "undefined") {
  if (!Element.prototype.scrollIntoView) {
    Element.prototype.scrollIntoView = vi.fn();
  }
  if (!Element.prototype.hasPointerCapture) {
    Element.prototype.hasPointerCapture = vi.fn(() => false);
  }
  if (!Element.prototype.setPointerCapture) {
    Element.prototype.setPointerCapture = vi.fn();
  }
  if (!Element.prototype.releasePointerCapture) {
    Element.prototype.releasePointerCapture = vi.fn();
  }
}

// Same gap: Radix's useSize (Checkbox/Radio inside a <form>) constructs a
// ResizeObserver, which jsdom doesn't implement — without this, rendering a form
// that contains one throws before any assertion runs. Sizes are irrelevant here.
if (typeof globalThis.ResizeObserver === "undefined") {
  globalThis.ResizeObserver = class {
    observe() {}
    unobserve() {}
    disconnect() {}
  } as unknown as typeof ResizeObserver;
}

// jsdom's Blob/File does not implement async text()/arrayBuffer(). The compose
// form reads attachment files via file.text(); polyfill it from the underlying
// parts so component tests can exercise the real read path. (Real browsers ship
// Blob.text(); this only fills the jsdom gap.)
if (typeof Blob !== "undefined" && typeof Blob.prototype.text !== "function") {
  // jsdom stores the constructed parts internally; reconstruct the text from a
  // FileReader, falling back to String() of the parts.
  Blob.prototype.text = function (this: Blob): Promise<string> {
    return new Promise((resolve, reject) => {
      try {
        const reader = new FileReader();
        reader.onload = () => resolve(String(reader.result ?? ""));
        reader.onerror = () => reject(reader.error);
        reader.readAsText(this);
      } catch (e) {
        reject(e);
      }
    });
  };
}

// WARDYN_TEST_CLOCK_OFFSET_DAYS=400 runs the suite with the wall clock 400 days ahead, so a fixture date that was
// written as a literal "in the future" and has since expired fails here instead of on the day it lapses. `new Date()`
// and Date.now() read the shifted clock; a Date built from an explicit value, Date.parse and Date.UTC are untouched,
// and vi.useFakeTimers() with setSystemTime still pins the clock to the time the test names.
const clockOffsetMs = Number(process.env.WARDYN_TEST_CLOCK_OFFSET_DAYS ?? 0) * 24 * 60 * 60 * 1000;
if (Number.isFinite(clockOffsetMs) && clockOffsetMs !== 0) {
  const RealDate = Date;
  class ShiftedDate extends RealDate {
    constructor(...args: unknown[]) {
      super(...((args.length === 0 ? [RealDate.now() + clockOffsetMs] : args) as [number]));
    }
    static now(): number {
      return RealDate.now() + clockOffsetMs;
    }
    static [Symbol.hasInstance](value: unknown): boolean {
      return value instanceof RealDate;
    }
  }
  globalThis.Date = ShiftedDate as DateConstructor;
}
