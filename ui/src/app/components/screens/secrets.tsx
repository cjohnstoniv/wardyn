/**
 * Copyright 2025 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

import * as React from "react";
import { KeyRound, Lock, MoreHorizontal, Plus, RotateCw, Trash2 } from "lucide-react";
import { getExpectedPrincipal } from "../../lib/api/core";
import { secrets as secretsApi, type SecretScope } from "../../lib/api/secrets";
import { providers as providersApi } from "../../lib/api/providers";
import { useMyCapabilities } from "../../lib/capabilities";
import { DENIED } from "../../lib/permissions-copy";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../ui/table";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "../ui/dropdown-menu";
import { Mono } from "../wardyn/code-block";
import { Chip } from "../wardyn/primitives";
import { EmptyState, ErrorState, failureSentence, TableSkeleton } from "../wardyn/states";
import { useSearchDraft, useUrlFilters } from "../../lib/use-url-filters";
import { PageHeader } from "../wardyn/page-header";
import { PageContainer } from "../wardyn/page-container";
import { DeleteConfirmDialog } from "../wardyn/delete-confirm-dialog";
import { CAPABILITY } from "../wardyn/copy";
import { OWN_SECRETS, SECRETS_PAGE } from "../wardyn/copy/components";
import { WRITE_ONLY } from "../wardyn/copy/door";
import { SECRETS_BROKER_UNCHECKED } from "../wardyn/copy/lookup-failures";
import { useOperator, useOperatorResolved } from "../wardyn/operator-context";
import { AddSecretDialog } from "./secrets-add-dialog";

export { AddSecretDialog, SecretOverwriteWarning } from "./secrets-add-dialog";

// Secret names are constrained server-side to a safe identifier set; mirror that
// here so we reject obviously-bad names before the round-trip.
export const SECRET_NAME_RE = /^[a-z0-9]([a-z0-9._-]{0,126}[a-z0-9])?$/;

// Prebuilt secret-name suggestions offered on a blank-name open of AddSecretDialog
// (never on a prefilled/rotate open — the operator already knows the name then).
// Chips only prefill the Name field, never a value — the credential itself is
// always typed/pasted by the operator.
// github-pat/gitlab-pat are deliberately not suggested here — they're now
// LEGACY_NAMES (lib/scm-provider.ts): the SCM ladder writes git-pat-<slug>
// instead, and suggesting the old flat names would contradict that convention.
// Nor are the old model key names: the API refuses to store them
// (retiredModelCredentialNames), and the dialog points to Model providers instead.
export const PROVIDER_NAME_CHIPS = [
  "kubeconfig",
  "npm-token",
  "pypi-token",
  "docker-registry",
] as const;

// Rungs 2/3 of the SCM safest-path ladder (ScmProviderStep) name their secrets
// with these prefixes; both are standing credentials, unlike a GitHub App's
// per-run brokered token.
const STANDING_NAME_RE = /^(ssh-key-|git-pat-)/;
// The names a workspace run's SSH clone uses with no grant written for it
// (canonicalSSHKeySecret, internal/api/runs_scm.go). Every other name needs a grant.
export const WORKSPACE_SSH_KEY_RE = /^ssh-key-(github-com|dev-azure-com)$/;
const standingTooltip = (name: string) =>
  WORKSPACE_SSH_KEY_RE.test(name)
    ? "Auto-used by workspace runs that clone from this host over SSH, with no per-run prompt — delete to revoke."
    : "Not tied to one run: any run with a grant that names it can use it — delete to revoke.";

export function SecretsScreen() {
  const operator = useOperator();
  // When `secret` is enforced, handleListSecrets returns only the names this
  // member holds — say so, or a short list reads as "there are only two
  // secrets here" rather than "you were shown two of them".
  const caps = useMyCapabilities(!operator);
  // Every name shown, and the ones that are the caller's own (the only rows a
  // person may rotate or delete: a write or delete lands in their own namespace).
  // An administrator's list is their own namespace, so the two are one.
  const [names, setNames] = React.useState<string[]>([]);
  const [mine, setMine] = React.useState<string[]>([]);
  const [status, setStatus] = React.useState<"loading" | "error" | "ready">("loading");
  const [filters, setFilters] = useUrlFilters();
  const query = filters.get("q") ?? "";
  const [draft, setQuery] = useSearchDraft(query, (q) => setFilters({ q }));
  const [addOpen, setAddOpen] = React.useState(false);
  // The namespace the rows on screen were read from, named by the route that read them. A Rotate or Delete
  // chosen on a row keeps it, so a role change since (the same person signing in again as an admin, say) cannot
  // send the write to the other namespace's secret of the same name: the route names the namespace, not the role.
  const [listedIn, setListedIn] = React.useState<SecretScope>("shared");
  const [rotate, setRotate] = React.useState<{ name: string; scope: SecretScope } | null>(null);
  // The row whose Delete was chosen, and the person this tab had confirmed then:
  // the delete names them, so it never lands on someone who signed in since.
  const [toDelete, setToDelete] = React.useState<{ name: string; person: string; scope: SecretScope } | null>(null);
  // #381 F3: the real WARDYN_GIT_PAT_BROKER switch, read from the ONE door
  // that projects it (GET /workspace-providers, operator-only). null = not
  // known: still loading, the lookup failed, or the viewer is not an operator.
  // Unknown stays unknown: the header says nothing about where a Git token is
  // held until the switch is read, because either answer can be the true one.
  const [patBroker, setPatBroker] = React.useState<boolean | null>(null);
  const [brokerFailed, setBrokerFailed] = React.useState(false);
  const loadBroker = React.useCallback(() => {
    if (!operator) return;
    setBrokerFailed(false);
    providersApi
      .getWorkspaceProviders()
      .then((snap) => setPatBroker(snap.providers.git_pat_broker_enabled ?? true))
      .catch(() => setBrokerFailed(true));
  }, [operator]);
  React.useEffect(loadBroker, [loadBroker]);

  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();
  const identityResolved = useOperatorResolved();
  const load = React.useCallback(() => {
    setStatus("loading");
    // Which namespace is this person's own is known only once /me has answered; until then `operator` is the
    // fail-open default, and a member's read of the shared list would only be refused.
    if (!identityResolved) return;
    const scope: SecretScope = operator ? "shared" : "personal";
    // An administrator's rows are the shared namespace. A member's are their own; the admin-provided names beside
    // them (no actions) still come from GET /secrets.
    (operator
      ? secretsApi.listScoped(scope).then((n) => ({ names: n, mine: n }))
      : Promise.all([secretsApi.listScoped(scope), secretsApi.listSecretsMine()]).then(([own, r]) => ({ names: r.names, mine: own })))
      .then((r) => {
        setNames(r.names);
        setMine(r.mine);
        setListedIn(scope);
        setStatus("ready");
      })
      .catch((e) => {
        setLoadMessage(failureSentence(e));
        setStatus("error");
      });
  }, [operator, identityResolved]);
  React.useEffect(load, [load]);

  // Add decides overwrite from `mine`; until a list has loaded for the person this tab has confirmed, a name
  // missing from it proves nothing.
  const inventoryKnown = status === "ready" && identityResolved;
  const ownSet = new Set(mine);
  const shown = [...mine, ...names.filter((n) => !ownSet.has(n))];
  const filtered = shown.filter((n) => !query || n.toLowerCase().includes(query.toLowerCase()));

  return (
    <PageContainer width="list">
      <PageHeader
        title="Secrets"
        // #381 F3: "Exception" only reads true when the broker is OFF (the
        // resident posture really is an exception to gitPatLine's claim); on
        // (the default), gitPatLine's own text just elaborates on the same
        // claim, so the word is dropped rather than reading as a contradiction.
        // storedSecretLine says a value "stays in Wardyn, unless a run delivers it": false for a Git token
        // with the broker off (the git helper hands over the token itself), so it waits for the switch too.
        description={`Write-only: values go in and never come out. ${
          patBroker === null
            ? SECRETS_BROKER_UNCHECKED.VALUE_DELIVERABLE
            : `${CAPABILITY.storedSecretLine} ${patBroker ? CAPABILITY.gitPatLine : `Exception: ${CAPABILITY.gitPatLineResident}`}`
        }`}
        actions={
          <>
            <Button
              onClick={() => setAddOpen(true)}
              disabled={!inventoryKnown}
              aria-describedby={status === "error" ? "secrets-add-reason" : undefined}
            >
              <Plus className="size-4" /> Add secret
            </Button>
          </>
        }
      />

      {brokerFailed && patBroker === null && (
        <p role="status" className="mb-4 flex flex-wrap items-center gap-2 rounded-lg bg-muted px-3 py-2 text-xs text-muted-foreground">
          {SECRETS_BROKER_UNCHECKED.NOTE}
          <Button variant="outline" size="sm" onClick={loadBroker}>
            {SECRETS_BROKER_UNCHECKED.RETRY}
          </Button>
        </p>
      )}

      {caps?.enforcement.secret && (
        <p className="mb-4 rounded-lg bg-muted px-3 py-2 text-xs text-muted-foreground">{DENIED.SECRETS_NARROWED}</p>
      )}

      {status === "ready" && shown.length > 0 && (
        <div className="mb-4 flex items-center gap-3">
          <Input
            placeholder="Search secrets by name…"
            aria-label="Search secrets"
            value={draft}
            onChange={(e) => setQuery(e.target.value)}
            className="min-w-0 max-w-sm"
          />
          <span className="ml-auto whitespace-nowrap text-sm text-muted-foreground">
            {filtered.length} of {shown.length} secret{shown.length === 1 ? "" : "s"}
          </span>
          <Button variant="outline" size="icon" onClick={load} aria-label="Refresh">
            <RotateCw className="size-4" />
          </Button>
        </div>
      )}

      <div className="overflow-hidden rounded-xl border border-border bg-card">
        {status === "loading" ? (
          <TableSkeleton rows={5} cols={2} />
        ) : status === "error" ? (
          <ErrorState
            message={loadMessage}
            onRetry={load}
            action={
              <p id="secrets-add-reason" className="max-w-sm text-xs text-muted-foreground">
                {SECRETS_PAGE.ADD_WAITS_FOR_LIST}
              </p>
            }
          />
        ) : shown.length === 0 ? (
          <EmptyState
            icon={KeyRound}
            title="No secrets yet."
            description={
              operator
                ? "Add an API key or access token so runs can reference it by name — the value is stored write-only and is never returned, not even to you."
                : OWN_SECRETS.EMPTY
            }
            action={
              // This screen stores any credential, not just LLM keys — match
              // the header button's "Add secret" copy instead of narrowing a
              // first-time operator's mental model.
              <Button onClick={() => setAddOpen(true)} disabled={!inventoryKnown}>
                <Plus className="size-4" /> Add your first secret
              </Button>
            }
          />
        ) : filtered.length === 0 ? (
          <EmptyState
            icon={KeyRound}
            title="No secrets match that search."
            action={
              <Button variant="outline" onClick={() => setQuery("")}>
                Clear search
              </Button>
            }
          />
        ) : (
          <Table>
            <TableHeader>
              <TableRow className="hover:bg-transparent">
                <TableHead>Name</TableHead>
                <TableHead className="w-[44px]">
                  <span className="sr-only">Actions</span>
                </TableHead>
              </TableRow>
            </TableHeader>
            <TableBody>
              {filtered.map((name) => (
                <TableRow key={name}>
                  <TableCell>
                    <div className="flex items-center justify-between gap-2">
                      <span className="inline-flex items-center gap-2">
                        <KeyRound className="size-3.5 text-cyan" />
                        <Mono className="text-foreground">{name}</Mono>
                      </span>
                      <span className="flex items-center gap-1.5">
                        {STANDING_NAME_RE.test(name) && (
                          <Chip tone="warning" title={standingTooltip(name)}>
                            Standing
                          </Chip>
                        )}
                        {ownSet.has(name) ? (
                          <Chip tone="cyan" className="gap-1 [tr:hover_&]:bg-card" title={WRITE_ONLY.TOOLTIP}>
                            <Lock className="size-3" /> {WRITE_ONLY.CHIP}
                          </Chip>
                        ) : (
                          <Chip tone="neutral" title={OWN_SECRETS.FROM_ADMIN_TITLE}>
                            {OWN_SECRETS.FROM_ADMIN}
                          </Chip>
                        )}
                      </span>
                    </div>
                  </TableCell>
                  <TableCell onClick={(e) => e.stopPropagation()}>
                    {ownSet.has(name) && (
                    <DropdownMenu>
                      <DropdownMenuTrigger asChild>
                        <Button variant="ghost" size="icon" className="size-8" aria-label={`Secret actions: ${name}`}>
                          <MoreHorizontal className="size-4" />
                        </Button>
                      </DropdownMenuTrigger>
                      <DropdownMenuContent align="end">
                        <DropdownMenuItem onClick={() => setRotate({ name, scope: listedIn })}>
                          <RotateCw className="size-4" /> Rotate
                        </DropdownMenuItem>
                        <DropdownMenuItem onClick={() => setToDelete({ name, person: getExpectedPrincipal(), scope: listedIn })} className="text-danger focus:text-danger">
                          <Trash2 className="size-4" /> Delete
                        </DropdownMenuItem>
                      </DropdownMenuContent>
                    </DropdownMenu>
                    )}
                  </TableCell>
                </TableRow>
              ))}
            </TableBody>
          </Table>
        )}
      </div>

      <AddSecretDialog
        open={addOpen}
        onOpenChange={setAddOpen}
        onSaved={load}
        onStoredLate={load}
        existingNames={mine}
        scope={listedIn}
        ownRows
        patBroker={patBroker}
      />

      <AddSecretDialog
        open={!!rotate}
        onOpenChange={(o) => !o && setRotate(null)}
        onSaved={() => {
          setRotate(null);
          load();
        }}
        onStoredLate={load}
        existingNames={mine}
        scope={rotate?.scope}
        ownRows
        initialName={rotate?.name ?? ""}
        patBroker={patBroker}
      />

      <DeleteConfirmDialog
        name={toDelete?.name ?? null}
        entity="secret"
        // Only the caller's own rows have a menu, and a delete lands in their own namespace.
        allowed
        description="Runs that reference this secret by name will no longer be able to resolve it. This cannot be undone."
        onOpenChange={(o) => !o && setToDelete(null)}
        onDelete={() => secretsApi.deleteSecret(toDelete!.name, toDelete!.person, toDelete!.scope)}
        onDeleted={() => {
          setToDelete(null);
          load();
        }}
      />
    </PageContainer>
  );
}
