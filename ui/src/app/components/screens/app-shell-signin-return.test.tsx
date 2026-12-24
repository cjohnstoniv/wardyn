/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// A sign-in callback returns to "/" with its result in the query, and the landing route replaces that address. The
// strips that say the result are lazy chunks: one that loads after the landing still says it, once.
import { afterEach, expect, it, vi } from "vitest";
import { act, render, screen, waitFor } from "@testing-library/react";
import { BrowserRouter, Navigate, Route, Routes } from "react-router-dom";

import { AppShell } from "./app-shell";
import { ADO_SIGNIN } from "../wardyn/copy/ado-signin-error-copy";
import { ModelAccessProvider } from "../wardyn/model-access-context";
import { ThemeProvider } from "../wardyn/theme-provider";
import { providerStatus } from "../../lib/test-fixtures";
import { takeSignInReturn } from "../../lib/signin-return";

const chunk = vi.hoisted(() => {
  let load!: () => void;
  return { ready: new Promise<void>((r) => (load = r)), load: () => load() };
});
vi.mock("../wardyn/ado-signin-banner", async (original) => {
  await chunk.ready;
  return original();
});

afterEach(() => {
  vi.unstubAllGlobals();
  window.history.pushState({}, "", "/");
});

it("a strip that loads after the landing route replaced the address still says how the sign-in went", async () => {
  vi.stubGlobal("fetch", vi.fn(() => Promise.resolve({ ok: true, json: async () => ({}) })) as unknown as typeof fetch);
  window.history.pushState({}, "", "/?ado_signin_error=consent_required");
  render(
    <BrowserRouter>
      <ThemeProvider>
        <ModelAccessProvider status={providerStatus([])} onRefresh={() => {}}>
          <Routes>
            <Route element={<AppShell pendingApprovals={0} attentionCount={0} onSignOut={() => {}} />}>
              <Route path="/" element={<Navigate to="/runs" replace />} />
              <Route path="/runs" element={<div>runs screen</div>} />
            </Route>
          </Routes>
        </ModelAccessProvider>
      </ThemeProvider>
    </BrowserRouter>,
  );
  await waitFor(() => expect(window.location.pathname + window.location.search).toBe("/runs"));
  expect(screen.queryByText(ADO_SIGNIN.REASON.consent_required)).toBeNull();
  await act(async () => chunk.load());
  expect(await screen.findByText(ADO_SIGNIN.REASON.consent_required)).toBeInTheDocument();
  expect(takeSignInReturn({ done: "ado_signin", error: "ado_signin_error" })).toBeNull();
});
