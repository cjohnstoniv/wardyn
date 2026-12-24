/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// The setup funnel's site-config read and its one write path.
import * as React from "react";
import { toast } from "../../../lib/account-toasts";
import type { SiteConfig } from "../../../lib/types";
import { health as healthApi } from "../../../lib/api/health";
import { HttpError } from "../../../lib/api/core";
import { PROVIDERS, PROVIDERS_EXTRA } from "../../../lib/workspace-providers-copy";
import { SITE } from "../../wardyn/copy";

export function useSetupSiteConfig(adminReads: boolean) {
  // Site config feeds the Integrations step's own derivation (SCM/mirror/proxy
  // rows) — read-only here now that the three corporate-baseline steps that
  // used to write it (Host Proxy / SCM Provider / Artifact Redirect) are gone
  // from the funnel; they're embedded in the Integrations "Add integration"
  // dialog instead, which owns its own local copy for editing.
  const [siteConfig, setSiteConfig] = React.useState<SiteConfig | null>(null);
  // #492: the last GET's (or the last successful PUT's) ETag — sent back as
  // If-Match on the one write path below, the same discipline
  // sign-in-help-card.tsx already applies to its own two site-config fields.
  // Without this, saveSiteConfig PUT the whole document from a GET that could
  // already be stale (another tab's scm_hosts/egress_redirects save, or that
  // card's own sign_in_help_* save) and silently reverted it.
  const [siteConfigEtag, setSiteConfigEtag] = React.useState<string | null>(null);
  // The last site-config read failed: Corporate network shows it and holds Next until a read lands.
  const [siteConfigFailed, setSiteConfigFailed] = React.useState(false);

  // Read-only fetch — the orchestrator only needs SiteConfig to derive the
  // Integrations badge count; every WRITE to it now happens inside the
  // embedded Integrations step's own "Add integration" dialog, which keeps
  // its own local copy (see integrations/add-integration-dialog.tsx). Uses
  // the ETag-carrying snapshot (not plain getSiteConfig) so the write path
  // below always has the CURRENT document's ETag to send as If-Match, even
  // though most callers of reloadSiteConfig never write anything themselves.
  // Reads overlap, so each is numbered: one that started before a newer answer or a landed save is dropped.
  const readsStarted = React.useRef(0);
  const readsDone = React.useRef(0);
  const reloadSiteConfig = React.useCallback(() => {
    if (!adminReads) return Promise.resolve();
    const read = ++readsStarted.current;
    const outdated = () => {
      if (read <= readsDone.current) return true;
      readsDone.current = read;
      return false;
    };
    return healthApi
      .getSiteConfigSnapshot()
      .then(({ siteConfig, etag }) => {
        if (outdated()) return;
        setSiteConfig(siteConfig);
        setSiteConfigEtag(etag);
        setSiteConfigFailed(false);
      })
      .catch(() => {
        if (!outdated()) setSiteConfigFailed(true);
      });
  }, [adminReads]);

  // The one write path into SiteConfig from within Getting Started — today
  // only Corporate network uses it (Host proxy / Egress redirection saves).
  // PUTs then re-GETs so this orchestrator's own copy — and the rail badges
  // derived from it — never goes stale after an in-step save.
  //
  // F6-F6 (Appendix A V8): the write's four advisory signals must reach the
  // caller — a putSiteConfig that returned void would tell an admin naming a
  // secret ref nothing stores that the save landed cleanly. These two
  // warnings are ADDITIONAL toasts, stacked above whatever success toast the
  // saving step itself already shows (corp-network-proxy.tsx /
  // corp-network-egress.tsx) — never a replacement for it, so a clean save's
  // plain success is untouched.
  //
  // #492: sends the last reload's ETag as If-Match (sign-in-help-card.tsx's
  // own discipline, applied here) — a PUT built from a document that changed
  // underneath since that reload is refused 412, not silently accepted. On a
  // 412, reloadSiteConfig() refreshes this orchestrator's copy (and its ETag,
  // for a retry) but the step's own draft is left exactly where the operator
  // left it: the Host proxy fields seed from the `siteConfig` PROP once,
  // in the first render that has a loaded snapshot, and the Egress add
  // form / edit row clear or collapse
  // only when mutate() reports the save landed. mutate() (step-bodies.tsx's
  // useSiteConfigStep) still shows its own toast for the failure — thrown as
  // a plain Error here only so its description is the human sentence, not the
  // server's raw If-Match refusal text.
  const saveSiteConfig = React.useCallback(
    async (next: SiteConfig) => {
      try {
        const result = await healthApi.putSiteConfig(next, siteConfigEtag);
        // What is saved now, also when the read below fails.
        readsDone.current = readsStarted.current;
        setSiteConfig(next);
        await reloadSiteConfig();
        if (result.danglingSecretRefs.length > 0) {
          toast.warning(PROVIDERS_EXTRA.SAVED_DANGLING_REFS(result.danglingSecretRefs));
        }
        // A POINTER on the wire: only a PRESENT positive number is a narrowed-
        // sources warning — never `?? 0`, which would claim "narrowed nothing"
        // for a save (this screen's own) that named no provider block at all.
        if (typeof result.sourcesNoLongerAdmitted === "number" && result.sourcesNoLongerAdmitted > 0) {
          toast.warning(PROVIDERS.SAVED_NARROWED(result.sourcesNoLongerAdmitted));
        }
      } catch (e) {
        // Also a save with no answer may have landed.
        await reloadSiteConfig();
        if (e instanceof HttpError && e.status === 412) {
          throw new Error(SITE.SAVED_ELSEWHERE);
        }
        throw e;
      }
    },
    [reloadSiteConfig, siteConfigEtag],
  );
  return { siteConfig, siteConfigFailed, reloadSiteConfig, saveSiteConfig };
}
