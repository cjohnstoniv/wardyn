/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { afterEach, describe, expect, it, vi } from "vitest";
import { assistant } from "../../../../lib/api/assistant";
import { ASSISTANT as T } from "../../../wardyn/copy/assistant";
import { HttpError } from "../../../../lib/api/core";
import { afterEdits, editsKept, editsReleased, flushEdits, forgetEdits, hasLine, onEditFailure, onEditsEnded, postEdit, releaseEdits, resetEdits } from "./edit-queue";

const edits = vi.spyOn(assistant, "postEdits");
afterEach(() => edits.mockReset());
const one = (id: string) => postEdit(id, { a: 1 }, new Map([["a", "1"]]));

describe("the edit queue", () => {
  it("forgets a session's line once it has drained with nothing to show", async () => {
    edits.mockResolvedValue({ seq: 1 });
    one("q-ok");
    expect(hasLine("q-ok")).toBe(true);
    await expect(flushEdits("q-ok")).resolves.toBeNull();
    await Promise.resolve();
    expect(hasLine("q-ok")).toBe(false);
  });

  it("keeps a line that holds a failure until a later post is taken, and while an editor listens", async () => {
    edits.mockRejectedValue(new Error("refused"));
    one("q-fail");
    await expect(flushEdits("q-fail")).resolves.toBe("refused");
    edits.mockResolvedValue({ seq: 1 });
    await Promise.resolve();
    expect(hasLine("q-fail")).toBe(true);
    const seen: (string | null)[] = [];
    const stop = onEditFailure("q-fail", (f) => seen.push(f));
    one("q-fail");
    await flushEdits("q-fail");
    await Promise.resolve();
    expect(seen).toEqual(["refused", null]);
    expect(hasLine("q-fail")).toBe(true);
    stop();
    expect(hasLine("q-fail")).toBe(false);
  });

  it("sends the last draft again when a caller waits and the last post had failed, and answers with that attempt", async () => {
    edits.mockRejectedValueOnce(new Error("refused")).mockResolvedValueOnce({ seq: 1 });
    postEdit("q-retry", { a: 1 }, new Map([["a", "1"]]));
    await expect(flushEdits("q-retry")).resolves.toBeNull();
    expect(edits).toHaveBeenCalledTimes(2);
    expect(edits.mock.calls[1]).toEqual(edits.mock.calls[0]);
    await Promise.resolve();
    expect(hasLine("q-retry")).toBe(false);
  });

  it("keeps the failure when the one retry fails too, and tries once more at the next wait", async () => {
    edits.mockRejectedValue(new Error("still refused"));
    one("q-retry-fail");
    await expect(flushEdits("q-retry-fail")).resolves.toBe("still refused");
    expect(edits).toHaveBeenCalledTimes(2);
    await expect(flushEdits("q-retry-fail")).resolves.toBe("still refused");
    expect(edits).toHaveBeenCalledTimes(3);
    edits.mockResolvedValue({ seq: 1 });
    await expect(flushEdits("q-retry-fail")).resolves.toBeNull();
  });

  it("runs a job only once the session's edits are settled, and not at all when they could not be saved", async () => {
    let answer: () => void = () => undefined;
    edits.mockImplementation(() => new Promise((ok) => (answer = () => ok({ seq: 1 }))));
    one("q-job");
    const job = vi.fn().mockResolvedValue("sent");
    const done = afterEdits("q-job", job);
    await Promise.resolve();
    expect(job).not.toHaveBeenCalled();
    answer();
    await expect(done).resolves.toEqual({ value: "sent" });
    edits.mockReset().mockRejectedValue(new Error("refused"));
    one("q-job-fail");
    const other = vi.fn();
    await expect(afterEdits("q-job-fail", other)).resolves.toEqual({ failure: "refused" });
    expect(other).not.toHaveBeenCalled();
  });

  it("names a failed field again in the next post, and drops it once a post that names it is taken", async () => {
    edits.mockRejectedValueOnce(new Error("refused")).mockResolvedValue({ seq: 1 });
    postEdit("q-union", { allowed_domains: ["a.example"] }, new Map([["allowed_domains", '["a.example"]']]));
    postEdit("q-union", { allowed_domains: ["a.example"], allowed_methods: ["GET"] }, new Map([["allowed_methods", '["GET"]']]));
    await flushEdits("q-union");
    const named = (n: number) => edits.mock.calls[n][1].changed.map((c) => c.field).sort();
    expect(edits).toHaveBeenCalledTimes(2);
    expect(named(1)).toEqual(["allowed_domains", "allowed_methods"]);
    postEdit("q-union", { allowed_methods: ["GET", "HEAD"] }, new Map([["allowed_methods", '["GET","HEAD"]']]));
    await flushEdits("q-union");
    expect(named(2)).toEqual(["allowed_methods"]);
  });

  it("lets go of a session's line, failure and all, when the session ends", async () => {
    edits.mockRejectedValue(new Error("refused"));
    one("q-end");
    await flushEdits("q-end");
    expect(hasLine("q-end")).toBe(true);
    releaseEdits("q-end");
    expect(hasLine("q-end")).toBe(false);
    await expect(flushEdits("q-end")).resolves.toBe(T.ENDED);
  });

  it("never sends an older draft after a newer edit made while a caller waited on a failed line", async () => {
    edits.mockRejectedValueOnce(new Error("refused")).mockResolvedValue({ seq: 1 });
    postEdit("q-stale", { v: 1 }, new Map([["a", "1"]]));
    await new Promise((r) => setTimeout(r, 0));
    const waiting = flushEdits("q-stale");
    postEdit("q-stale", { v: 2 }, new Map([["b", "2"]]));
    await expect(waiting).resolves.toBeNull();
    expect(edits.mock.calls.map((c) => c[1].draft)).toEqual([{ v: 1 }, { v: 2 }]);
    // The newer post carries the field that failed as well as its own.
    expect(edits.mock.calls[1][1].changed.map((c) => c.field).sort()).toEqual(["a", "b"]);
  });

  it("does not bring a released session's line back: an edit makes none, a wait is answered session ended and a watcher is told nothing", async () => {
    releaseEdits("q-gone");
    postEdit("q-gone", { a: 1 }, new Map([["a", "1"]]));
    expect(edits).not.toHaveBeenCalled();
    expect(hasLine("q-gone")).toBe(false);
    await expect(flushEdits("q-gone")).resolves.toBe(T.ENDED);
    const seen: (string | null)[] = [];
    const stop = onEditFailure("q-gone", (f) => seen.push(f));
    expect(seen).toEqual([null]);
    stop();
    expect(hasLine("q-gone")).toBe(false);
  });

  it("does not retry against a session that ended while its post was in flight, and answers a waiting caller session ended", async () => {
    let fail: (e: Error) => void = () => undefined;
    edits.mockImplementation(() => new Promise((_ok, no) => (fail = no)));
    one("q-late");
    const waiting = flushEdits("q-late");
    releaseEdits("q-late");
    fail(new Error("refused"));
    await expect(waiting).resolves.toBe(T.ENDED);
    expect(edits).toHaveBeenCalledTimes(1);
    expect(hasLine("q-late")).toBe(false);
  });

  it("sends nothing queued behind a post when the session ended meanwhile", async () => {
    let answer: () => void = () => undefined;
    edits.mockImplementation(() => new Promise((ok) => (answer = () => ok({ seq: 1 }))));
    one("q-behind");
    postEdit("q-behind", { a: 2 }, new Map([["a", "2"]]));
    releaseEdits("q-behind");
    answer();
    await new Promise((r) => setTimeout(r, 0));
    expect(edits).toHaveBeenCalledTimes(1);
  });

  it("sends a failed draft again once for callers that wait together, whether the retry is taken or not", async () => {
    edits.mockRejectedValueOnce(new Error("refused")).mockResolvedValue({ seq: 1 });
    one("q-share");
    await new Promise((r) => setTimeout(r, 0));
    await expect(Promise.all([flushEdits("q-share"), flushEdits("q-share")])).resolves.toEqual([null, null]);
    expect(edits).toHaveBeenCalledTimes(2);

    edits.mockReset().mockRejectedValue(new Error("still refused"));
    one("q-share-2");
    await new Promise((r) => setTimeout(r, 0));
    await expect(Promise.all([flushEdits("q-share-2"), flushEdits("q-share-2")])).resolves.toEqual(["still refused", "still refused"]);
    expect(edits).toHaveBeenCalledTimes(2);
  });

  it("answers a caller already waiting when the session is released, without waiting for the request", async () => {
    edits.mockImplementation(() => new Promise(() => undefined));
    one("q-wait");
    const waiting = flushEdits("q-wait");
    releaseEdits("q-wait");
    await expect(waiting).resolves.toBe(T.ENDED);
  });

  it("does not tell an editor of a failure that comes in after the session was released", async () => {
    let fail: (e: Error) => void = () => undefined;
    edits.mockImplementation(() => new Promise((_ok, no) => (fail = no)));
    one("q-quiet");
    const seen: (string | null)[] = [];
    onEditFailure("q-quiet", (f) => seen.push(f));
    releaseEdits("q-quiet");
    const before = seen.length;
    fail(new Error("refused"));
    await new Promise((r) => setTimeout(r, 0));
    expect(seen).toHaveLength(before);
  });

  it.each([
    [1, "a 409", new HttpError(409, "The session has ended.")],
    [2, "an erased session", new HttpError(404, "No such session.", "assistant_session_not_found")],
    [3, "a role that no longer allows the assistant", new HttpError(403, "Not allowed.", "assistant_role_denied")],
  ])("(%i) takes %s answering an edit as the session ending: not retried, the queue released and the screen told", async (n, _name, refusal) => {
    const told = vi.fn();
    const stop = onEditsEnded(told);
    edits.mockRejectedValue(refusal);
    one(`q-gone-${n}`);
    await expect(flushEdits(`q-gone-${n}`)).resolves.toBe(T.ENDED);
    expect(edits).toHaveBeenCalledTimes(1);
    expect(told).toHaveBeenCalledWith(`q-gone-${n}`, refusal);
    expect(hasLine(`q-gone-${n}`)).toBe(false);
    stop();
  });

  it("answers callers that come while the failed draft is being sent again with that same send, and never sends it a third time", async () => {
    let fail: (e: Error) => void = () => undefined;
    edits
      .mockResolvedValue({ seq: 1 })
      .mockRejectedValueOnce(new Error("refused"))
      .mockImplementationOnce(() => new Promise((_ok, no) => (fail = no)));
    one("q-join");
    await new Promise((r) => setTimeout(r, 0));
    const first = flushEdits("q-join");
    await vi.waitFor(() => expect(edits).toHaveBeenCalledTimes(2));
    // Two more callers (a Save and a Send) come while that send is in flight.
    const second = flushEdits("q-join");
    const third = afterEdits("q-join", async () => "sent");
    fail(new Error("still refused"));
    await expect(Promise.all([first, second, third])).resolves.toEqual(["still refused", "still refused", { failure: "still refused" }]);
    expect(edits).toHaveBeenCalledTimes(2);
  });

  it("keeps a 409 assistant_build_files_pending as a failure to send again: that session is live while it fetches", async () => {
    const told = vi.fn();
    const stop = onEditsEnded(told);
    edits.mockRejectedValue(new HttpError(409, "Send the files or start again before you write to the assistant.", "assistant_build_files_pending"));
    one("q-fetching");
    await expect(flushEdits("q-fetching")).resolves.toBe("Send the files or start again before you write to the assistant.");
    expect(edits).toHaveBeenCalledTimes(2);
    expect(told).not.toHaveBeenCalled();
    expect(hasLine("q-fetching")).toBe(true);
    stop();
    releaseEdits("q-fetching");
  });

  it("ignores a rejection that comes after the session was let go, and keeps nothing once finished sessions are gone", async () => {
    resetEdits();
    const ended = vi.fn();
    const stop = onEditsEnded(ended);
    const settled = () => new Promise((done) => setTimeout(done, 0));
    let refuse: (e: unknown) => void = () => undefined;
    edits.mockImplementationOnce(() => new Promise((_, no) => (refuse = no)));
    one("q-late");
    releaseEdits("q-late");
    forgetEdits("q-late");
    // Its post is still out, so the session still reads as over and a late save sends nothing.
    expect(editsReleased("q-late")).toBe(true);
    one("q-late");
    await expect(afterEdits("q-late", async () => "saved")).resolves.toEqual({ failure: T.ENDED });
    refuse(new HttpError(409, "gone", "assistant_session_not_found"));
    await settled();
    expect(ended).not.toHaveBeenCalled();
    expect(edits).toHaveBeenCalledTimes(1);
    expect(editsKept()).toBe(0);

    edits.mockResolvedValue({ seq: 1 });
    for (let i = 0; i < 5; i++) {
      const id = `q-done-${i}`;
      one(id);
      await flushEdits(id);
      releaseEdits(id);
      forgetEdits(id);
    }
    await settled();
    expect(editsKept()).toBe(0);
    stop();
  });
});
