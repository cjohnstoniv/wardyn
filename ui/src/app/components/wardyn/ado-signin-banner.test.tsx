/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// #659 Q2 — the Azure DevOps sign-in home banner: reads the redirect's own
// query params once, renders the matching sentence, clears the query string,
// and (identity_binding only) sends the retry through prompt=select_account.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";

import { AdoSignInBanner } from "./ado-signin-banner";
import { ADO_SIGNIN } from "./copy/ado-signin-error-copy";
import { scmAccess } from "../../lib/api/scm-access";
import type { SCMAccess } from "../../lib/types/setup";

const stored = (state: string) => vi.spyOn(scmAccess, "getMine").mockResolvedValue([{ state } as SCMAccess]);

function setURL(pathAndQuery: string) {
  window.history.pushState({}, "", pathAndQuery);
}

afterEach(() => {
  // Every test sets its own starting URL; leaving one behind would let it
  // leak into whichever test runs next.
  window.history.pushState({}, "", "/");
});

describe("AdoSignInBanner", () => {
  beforeEach(() => void stored("live"));

  it("renders nothing with neither query param present", () => {
    setURL("/runs");
    render(<AdoSignInBanner />);
    expect(screen.queryByText(ADO_SIGNIN.CONNECTED)).toBeNull();
  });

  it("ado_signin=connected: the success sentence, and the param is cleared from the address bar", async () => {
    setURL("/?ado_signin=connected");
    render(<AdoSignInBanner />);
    expect(await screen.findByText(ADO_SIGNIN.CONNECTED)).toBeInTheDocument();
    expect(window.location.search).toBe("");
  });

  it("ado_signin=connected with no stored sign-in says nothing", async () => {
    const getMine = stored("not_configured");
    setURL("/?ado_signin=connected");
    render(<AdoSignInBanner />);
    await act(async () => void (await getMine.mock.results.at(-1)?.value));
    expect(screen.queryByText(ADO_SIGNIN.CONNECTED)).toBeNull();
  });

  it("a failed read of the stored sign-in is made again, and stops after the last wait", async () => {
    vi.useFakeTimers();
    try {
      const getMine = vi.spyOn(scmAccess, "getMine").mockReset().mockRejectedValueOnce(new Error("503")).mockRejectedValueOnce(new Error("503"));
      getMine.mockResolvedValue([{ state: "live" } as SCMAccess]);
      setURL("/?ado_signin=connected");
      const { unmount } = render(<AdoSignInBanner />);
      await act(() => vi.advanceTimersByTimeAsync(2_000));
      expect(screen.queryByText(ADO_SIGNIN.CONNECTED)).toBeNull();
      await act(() => vi.advanceTimersByTimeAsync(4_000));
      expect(screen.getByText(ADO_SIGNIN.CONNECTED)).toBeInTheDocument();
      unmount();

      getMine.mockReset().mockRejectedValue(new Error("503"));
      setURL("/?ado_signin=connected");
      render(<AdoSignInBanner />);
      await act(() => vi.advanceTimersByTimeAsync(120_000));
      expect(getMine).toHaveBeenCalledTimes(5);
      expect(screen.queryByText(ADO_SIGNIN.CONNECTED)).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it("dismissing the success banner removes it", async () => {
    setURL("/?ado_signin=connected");
    render(<AdoSignInBanner />);
    await userEvent.click(await screen.findByRole("button", { name: "Dismiss" }));
    expect(screen.queryByText(ADO_SIGNIN.CONNECTED)).toBeNull();
  });

  it.each(["__proto__", "constructor", "toString"])(
    "ado_signin_error=%s (an inherited member name): reads as the exchange_failed sentence",
    (reason) => {
      setURL(`/?ado_signin_error=${reason}`);
      render(<AdoSignInBanner />);
      expect(screen.getByText(ADO_SIGNIN.REASON.exchange_failed)).toBeInTheDocument();
    },
  );

  // The five reasons that keep the plain retry — one representative case
  // (consent_required) plus a table walk of the rest for the exact sentence.
  it.each(Object.entries(ADO_SIGNIN.REASON).filter(([reason]) => reason !== "identity_binding"))(
    "ado_signin_error=%s: its own sentence, and Try again carries no prompt param",
    (reason, sentence) => {
      setURL(`/?ado_signin_error=${reason}`);
      render(<AdoSignInBanner />);
      expect(screen.getByText(sentence)).toBeInTheDocument();
      const retry = screen.getByRole("link", { name: ADO_SIGNIN.RETRY });
      expect(retry).toHaveAttribute("href", "/api/v1/scm/azure-devops/signin");
      expect(window.location.search).toBe("");
    },
  );

  // Q2: identity_binding alone adds prompt=select_account — the one retry
  // that would otherwise likely hit the same wrong Microsoft account silently.
  it("ado_signin_error=identity_binding: its own sentence, and Try again asks for the account picker", () => {
    setURL("/?ado_signin_error=identity_binding");
    render(<AdoSignInBanner />);
    expect(screen.getByText(ADO_SIGNIN.REASON.identity_binding)).toBeInTheDocument();
    const retry = screen.getByRole("link", { name: ADO_SIGNIN.RETRY });
    expect(retry).toHaveAttribute("href", "/api/v1/scm/azure-devops/signin?prompt=select_account");
  });

  // An older daemon's code, or any value this console does not know, reads
  // as exchange_failed's own sentence rather than nothing at all.
  it("an unrecognised reason falls back to the exchange_failed sentence", () => {
    setURL("/?ado_signin_error=some_future_reason");
    render(<AdoSignInBanner />);
    expect(screen.getByText(ADO_SIGNIN.REASON.exchange_failed)).toBeInTheDocument();
  });

  it("keeps the rest of the query string, only stripping its own two params", () => {
    setURL("/runs/new?prefill=1&ado_signin_error=exchange_failed");
    render(<AdoSignInBanner />);
    expect(screen.getByText(ADO_SIGNIN.REASON.exchange_failed)).toBeInTheDocument();
    expect(window.location.search).toBe("?prefill=1");
    expect(window.location.pathname).toBe("/runs/new");
  });
});
