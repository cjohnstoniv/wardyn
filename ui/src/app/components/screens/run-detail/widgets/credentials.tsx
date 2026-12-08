/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Credentials widget — ports the honesty model from run-detail.tsx's
// GrantsCard verbatim: grants are ELIGIBILITY records (what the run MAY
// request), never live credentials. Only a `credential.mint` audit event with
// outcome === "success" is a real issued credential — the broker also audits
// DENIED mint attempts under that same action, so the outcome filter is
// load-bearing, not decorative (rendering a denied mint as "brokered" would
// claim a credential that was never issued).
import { KeyRound } from "lucide-react";
import type { AuditEvent, CredentialGrant } from "../../../../lib/types";
import { relativeTime } from "../../../../lib/format";
import { grantSentence, grantsWrite } from "../../../../lib/grant-sentence";
import { ADO_PAT } from "../../../../lib/ado-pat-copy";
import { RUN_COCKPIT } from "../../../wardyn/copy";
import { Chip, WidgetCard } from "../../../wardyn/primitives";
import { AdoRunTokens } from "../ado-run-tokens";

export function CredentialsWidget({
  grants,
  audit,
  ado,
}: {
  grants: CredentialGrant[];
  audit: AuditEvent[];
  /** The run whose Azure DevOps tokens (if it holds any) list below the grants. */
  ado?: { runId: string; paused: boolean; live: boolean };
}) {
  const minted = audit.filter((e) => e.action === "credential.mint" && e.outcome === "success");
  // The per-person Azure DevOps lane's decline (run.ado_lane.skip), else a skipped
  // az sign-in (run.ado_cli.skip): the approved sentence for the row's reason
  // code, or the row's own detail for a code this console does not know (every
  // az sign-in code).
  const adoDeclineRow = (
    audit.find((e) => e.action === "run.ado_lane.skip") ?? audit.find((e) => e.action === "run.ado_cli.skip")
  )?.data;
  const adoDeclinePhrase =
    typeof adoDeclineRow?.reason === "string" ? ADO_PAT.LANE_DECLINE_REASON[adoDeclineRow.reason] : undefined;
  const adoDecline = adoDeclinePhrase ? ADO_PAT.LANE_DECLINED(adoDeclinePhrase) : adoDeclineRow?.detail;

  return (
    <WidgetCard
      title="Credentials"
      Icon={KeyRound}
      right={
        <span className="font-mono text-meta text-muted-foreground">
          {grants.length} eligible · {minted.length} minted
        </span>
      }
    >
      <p className="mb-2 text-meta leading-relaxed text-muted-foreground">
        {RUN_COCKPIT.credentialsEligibility}
      </p>

      {grants.length === 0 ? (
        // Reused verbatim from run-detail.tsx's GrantsCard — same fact, same words.
        <p className="text-xs text-muted-foreground">No credential grants are configured for this run.</p>
      ) : (
        <div className="flex flex-col gap-1.5">
          {grants.map((g) => (
            <div key={g.id} data-testid="credential-grant">
              <div className="flex items-center gap-2">
                <Chip tone="neutral">eligible</Chip>
                <span className="min-w-0 flex-1 truncate text-xs text-foreground" title={g.scope}>
                  {grantSentence(g.audience, g.scopeData ?? (g.host ? { host: g.host } : {}))}
                </span>
                {g.audience === "github_token" && g.scopeData && grantsWrite(g.scopeData) && <Chip tone="warning">grants write</Chip>}
              </div>
              {/* The API's own JSON stays one click away, never the first thing a person reads. */}
              <details className="mt-1 pl-1">
                <summary className="cursor-pointer text-meta text-muted-foreground">{RUN_COCKPIT.credentialDetails}</summary>
                <pre className="mt-1 whitespace-pre-wrap break-all font-mono text-meta text-muted-foreground">
                  {g.scopeData ? JSON.stringify(g.scopeData, null, 2) : g.scope}
                </pre>
              </details>
            </div>
          ))}
        </div>
      )}

      {minted.length > 0 && (
        <div className="mt-1.5 flex flex-col gap-1.5">
          {minted.map((e) => (
            <div key={e.id} className="flex items-center gap-2">
              <Chip tone="info">brokered</Chip>
              <span
                className="min-w-0 flex-1 truncate font-mono text-xs text-muted-foreground"
                title={e.target}
              >
                {e.target || "credential"}
              </span>
              <span className="shrink-0 font-mono text-meta text-muted-foreground">
                {relativeTime(e.time)}
              </span>
            </div>
          ))}
        </div>
      )}

      {typeof adoDecline === "string" && adoDecline !== "" && (
        <div className="mt-2.5 border-t border-border pt-2" data-testid="ado-lane-declined">
          <h5 className="text-meta font-medium text-muted-foreground">{ADO_PAT.RUN_TOKEN_TITLE}</h5>
          <p role="alert" className="mt-1.5 rounded-md border border-warning/30 bg-warning-subtle px-2 py-1.5 text-xs text-foreground">
            {adoDecline}
          </p>
        </div>
      )}
      {ado && <AdoRunTokens runId={ado.runId} paused={ado.paused} live={ado.live} />}
    </WidgetCard>
  );
}
