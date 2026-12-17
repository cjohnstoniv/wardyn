/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import { LIST_LIMIT, wfetch, type WfetchInit } from "./core";

// readEveryPage reads a list route that pages by limit and offset and sets X-Wardyn-Truncated while more rows
// remain, and returns each page as parse made it, in order. The first read sends the path as given, so it gets
// the server's default page; each later one asks for the largest page from the row after the last one read.
// rowsIn counts a page's rows. A page with none ends the loop, so a server that keeps saying more remain
// cannot hold it.
export async function readEveryPage<B>(path: string, init: WfetchInit | undefined, parse: (res: Response) => Promise<B>, rowsIn: (page: B) => number): Promise<B[]> {
  const pages: B[] = [];
  let read = 0;
  for (;;) {
    const res = await wfetch(read === 0 ? path : `${path}${path.includes("?") ? "&" : "?"}limit=${LIST_LIMIT}&offset=${read}`, init);
    const page = await parse(res);
    pages.push(page);
    const rows = rowsIn(page);
    read += rows;
    if (rows === 0 || res.headers.get("X-Wardyn-Truncated") !== "true") return pages;
  }
}
