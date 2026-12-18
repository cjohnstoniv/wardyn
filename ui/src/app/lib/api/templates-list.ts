/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import type { TemplateList, TemplateSummary } from "../types/templates";
import { asJson, unwrapList } from "./core";
import { readEveryPage } from "./pages";

// GET /api/v1/templates -> every template the caller may use, and where they may publish. The route pages its
// templates by limit and offset, so this reads every page; where the caller may publish is the first page's.
export async function readTemplates(signal?: AbortSignal): Promise<TemplateList> {
  const pages = await readEveryPage<TemplateList>(
    "/templates",
    { method: "GET", signal },
    (res) => asJson<TemplateList>(res),
    (page) => unwrapList<TemplateSummary>(page.templates).length,
  );
  // The pages are not a snapshot, so a template a new one shifted onto the next page is kept once, by id.
  const byId = new Map<string, TemplateSummary>();
  for (const t of pages.flatMap((p) => unwrapList<TemplateSummary>(p.templates))) if (!byId.has(t.id)) byId.set(t.id, t);
  return { ...pages[0], templates: [...byId.values()] };
}
