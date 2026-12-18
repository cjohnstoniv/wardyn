/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The Templates screen's reads and writes: GET /templates, the revision read a rename starts from, PUT,
// DELETE and the copy route that publishes to the organisation. Every route is a member route; the server
// checks the caller against the template's scope and answers the byte-identical 404 for one it hides.
import { asJson, asNoContent, wfetch } from "../../../lib/api/core";
import { readTemplates } from "../../../lib/api/templates-list";
import type { Template, TemplateList, TemplateSaveRequest } from "../../../lib/types/templates";

const path = (id: string) => `/templates/${encodeURIComponent(id)}`;

export const templatesApi = {
  list: async (): Promise<TemplateList> => readTemplates(),

  /** The document of one revision: a rename sends back the revision the person saw, so a newer one conflicts. */
  getRevision: async (id: string, revision: number): Promise<Template> =>
    asJson<Template>(await wfetch(`${path(id)}/revisions/${revision}`)),

  // `person`: a save that read first names the person it began under (core.ts WfetchInit.asPerson).
  // `headers`: a save of a draft an assistant session made names that session (assistantSessionHeader).
  update: async (id: string, req: TemplateSaveRequest, person?: string, headers?: Record<string, string>): Promise<Template> =>
    asJson<Template>(await wfetch(path(id), { method: "PUT", asPerson: person ?? true, body: JSON.stringify(req), ...(headers ? { headers } : {}) })),

  remove: async (id: string): Promise<void> => {
    await asNoContent(await wfetch(path(id), { method: "DELETE" }));
  },

  /** Publishes the revision the person saw to the organisation (Admin view); a template saved since answers 409 template_revision_conflict. */
  publishToOrg: async (id: string, revision: number): Promise<Template> =>
    asJson<Template>(await wfetch(`${path(id)}/copy`, { method: "POST", asPerson: true, body: JSON.stringify({ scope: "org", expected_revision: revision }) })),
};
