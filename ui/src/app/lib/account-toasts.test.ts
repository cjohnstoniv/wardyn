/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The console's `toast` posts nothing from a sign-out until the next sign-in, so a late completion of the old account's
// action never lands on the sign-in gate; and nothing else imports sonner's own `toast` around that guard.
import { describe, it, expect, vi, beforeEach } from "vitest";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";

const sonner = vi.hoisted(() => {
  const toast = Object.assign(vi.fn(), {
    success: vi.fn(() => 1),
    error: vi.fn(() => 2),
    info: vi.fn(() => 3),
    warning: vi.fn(() => 4),
    dismiss: vi.fn(),
  });
  return { toast };
});
vi.mock("sonner", () => sonner);

import { beginSignOut, endSignOut, gateNotice, setSignInGate, toast } from "./account-toasts";

beforeEach(() => {
  setSignInGate(false);
  vi.clearAllMocks();
});

describe("toast", () => {
  it("posts as sonner's own does while a person is signed in", () => {
    expect(toast.error("x", { description: "d" })).toBe(2);
    toast.success("y");
    toast("z");
    expect(sonner.toast.error).toHaveBeenCalledWith("x", { description: "d" });
    expect(sonner.toast.success).toHaveBeenCalledWith("y");
    expect(sonner.toast).toHaveBeenCalledWith("z");
  });

  it("posts nothing from the start of a sign-out, through its end, until the next sign-in", () => {
    beginSignOut();
    toast.error("a@example.com failed");
    toast.warning("late");
    toast("bare");
    endSignOut();
    toast.success("after the logout settled");
    toast.info("on the gate");
    expect(sonner.toast.error).not.toHaveBeenCalled();
    expect(sonner.toast.warning).not.toHaveBeenCalled();
    expect(sonner.toast.success).not.toHaveBeenCalled();
    expect(sonner.toast.info).not.toHaveBeenCalled();
    expect(sonner.toast).not.toHaveBeenCalled();
    setSignInGate(false);
    toast.success("signed in again");
    expect(sonner.toast.success).toHaveBeenCalledWith("signed in again");
  });

  it("posts nothing while the gate is what shows, with no sign-out behind it", () => {
    setSignInGate(true);
    toast.error("late");
    expect(sonner.toast.error).not.toHaveBeenCalled();
  });

  it("still dismisses, and the gate's own notice still posts", () => {
    beginSignOut();
    endSignOut();
    toast.dismiss();
    gateNotice("Sign-out failed", { description: "body" });
    expect(sonner.toast.dismiss).toHaveBeenCalled();
    expect(sonner.toast.error).toHaveBeenCalledWith("Sign-out failed", { description: "body" });
  });
});

describe("importers of sonner", () => {
  it("are the guarded toast's own file and the Toaster, nowhere else", () => {
    const src = join(__dirname, "..", "..");
    const importers: string[] = [];
    const walk = (dir: string) => {
      for (const e of readdirSync(dir, { withFileTypes: true })) {
        const p = join(dir, e.name);
        if (e.isDirectory()) walk(p);
        else if (/\.tsx?$/.test(e.name) && !/\.test\.tsx?$/.test(e.name) && /\bfrom\s*["']sonner["']/.test(readFileSync(p, "utf8"))) importers.push(p.slice(src.length + 1).replace(/\\/g, "/"));
      }
    };
    walk(src);
    expect(importers.sort()).toEqual(["app/components/ui/sonner.tsx", "app/lib/account-toasts.ts"]);
  });
});
