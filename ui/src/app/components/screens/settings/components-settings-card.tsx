/**
 * Copyright 2026 The Wardyn Authors
 * SPDX-License-Identifier: Apache-2.0
 */

// Settings card: the organisation's custom-component policy, the `components`
// block of the site config (types.ComponentSettings): the autonomy cap for
// runs that use a component the launcher defined, whether env-var and file
// delivery are allowed, and whether a component's header credential keeps the
// strongest-sandbox floor. "Who may define their own components" is not a
// site-config field: it is the `custom_component` feature rule on Permissions,
// so this card links there rather than holding a second copy of that switch.
//
// Saved through PUT /site-config with the GET's ETag as If-Match, like the
// sign-in help card, so a save can't spread a stale document over a newer one.
// Super-admin only, by being mounted from AdminSettingsScreen alone.
import * as React from "react";
import { Loader2 } from "lucide-react";
import { useNavigate } from "react-router-dom";
import { toast } from "../../../lib/account-toasts";
import { HttpError } from "../../../lib/api/core";
import { health } from "../../../lib/api/health";
import { getErrorMessage } from "../../../lib/format";
import type { ComponentSettings, SiteConfig } from "../../../lib/types";
import { Button } from "../../ui/button";
import { INLINE_ACTIONS } from "../../wardyn/form-actions";
import { RadioGroup, RadioGroupItem } from "../../ui/radio-group";
import { CollapsibleCard } from "../../wardyn/collapsible-card";
import { COMPONENTS_ADMIN as T } from "../../wardyn/copy/components-admin";
import { Switch } from "../../wardyn/form-primitives";
import { ErrorState, failureSentence } from "../../wardyn/states";
import { useUnsavedGuard } from "../../../lib/use-unsaved-guard";
import { useShellSetupStatus } from "../../wardyn/model-access-context";
import { LocalMcpOffConfirm } from "./local-mcp-off-confirm";

type Cap = NonNullable<ComponentSettings["autonomy_cap"]>;

const CAPS: { value: Cap; label: string; hint: string }[] = [
  { value: "", label: T.CAP_NONE, hint: T.CAP_NONE_HINT },
  { value: "L1", label: T.CAP_L1, hint: T.CAP_L1_HINT },
  { value: "L0", label: T.CAP_L0, hint: T.CAP_L0_HINT },
];

// The block to send: only what differs from the default, so an all-default
// choice sends an empty block, which the server stores as none. A key left out
// keeps the stored Local MCP servers value, so Enforced is sent explicitly
// when the stored value is Off.
export function settingsBody(d: { cap: Cap; residentAllowed: boolean; vault: boolean; localMcp?: "off" | "on"; storedLocalMcp?: "off" | "on" }): ComponentSettings {
  return {
    ...(d.cap ? { autonomy_cap: d.cap } : {}),
    ...(d.localMcp === "off" ? { local_mcp_servers: "off" as const } : {}),
    ...(d.localMcp === "on" && d.storedLocalMcp === "off" ? { local_mcp_servers: "on" as const } : {}),
    ...(d.residentAllowed ? {} : { deny_resident_delivery: true }),
    ...(d.vault ? { require_vault_for_credentials: true } : {}),
  };
}

const draftOf = (c?: ComponentSettings) => ({
  cap: c?.autonomy_cap ?? "",
  residentAllowed: !c?.deny_resident_delivery,
  vault: !!c?.require_vault_for_credentials,
  // Unset reads on.
  localMcp: c?.local_mcp_servers === "off" ? ("off" as const) : ("on" as const),
});

function summaryOf(d: ReturnType<typeof draftOf>): string {
  return [
    T.SUMMARY_CAP[d.cap],
    !d.residentAllowed && T.SUMMARY_RESIDENT_OFF,
    d.vault && T.SUMMARY_VAULT_ON,
  ]
    .filter(Boolean)
    .join(" · ");
}

function Row({ label, hint, children }: { label: string; hint: string; children: React.ReactNode }) {
  return (
    <div className="flex items-start justify-between gap-4 py-3">
      <div className="max-w-[60ch]">
        <p className="text-body font-medium text-foreground">{label}</p>
        <p className="mt-0.5 text-xs text-muted-foreground">{hint}</p>
      </div>
      {children}
    </div>
  );
}

export function ComponentsSettingsCard() {
  const navigate = useNavigate();
  // The row shows only while WARDYN_MCP_OWN_SANDBOX is on; absent reads off.
  const showLocalMcp = !!useShellSetupStatus().status?.features?.mcp_own_sandbox;
  const [base, setBase] = React.useState<SiteConfig | null>(null);
  const [etag, setEtag] = React.useState<string | null>(null);
  const [saved, setSaved] = React.useState(draftOf());
  const [draft, setDraft] = React.useState(draftOf());
  const [state, setState] = React.useState<"loading" | "ready" | "failed">("loading");
  const [loadMessage, setLoadMessage] = React.useState<string | undefined>();
  const [saving, setSaving] = React.useState(false);
  const [refused, setRefused] = React.useState<string | null>(null);
  const [savedElsewhere, setSavedElsewhere] = React.useState(false);
  const [staleKept, setStaleKept] = React.useState(false);
  const [confirmOff, setConfirmOff] = React.useState(false);

  // The 412 path reloads too: the three settings are one block. It resolves to the settings just read, or null if the read failed.
  const load = React.useCallback((): Promise<ReturnType<typeof draftOf> | null> => {
    return health
      .getSiteConfigSnapshot()
      .then(({ siteConfig, etag: tag }) => {
        const next = draftOf(siteConfig.components);
        setBase(siteConfig);
        setEtag(tag);
        setSaved(next);
        setDraft(next);
        setState("ready");
        return next;
      })
      .catch((e) => {
        setLoadMessage(failureSentence(e));
        setState("failed");
        return null;
      });
  }, []);
  React.useEffect(() => {
    void load();
  }, [load]);

  const dirty = draft.cap !== saved.cap || draft.residentAllowed !== saved.residentAllowed || draft.vault !== saved.vault || draft.localMcp !== saved.localMcp;
  // Leaving with an edit that was not saved asks first, like Branding.
  useUnsavedGuard("components-settings-card", dirty, () => summaryOf(draft));

  // Off refuses what is already saved, so Save says what first. Off to Enforced refuses nothing.
  const goingOff = saved.localMcp === "on" && draft.localMcp === "off";

  const save = async () => {
    if (!base) return;
    setSaving(true);
    setRefused(null);
    setSavedElsewhere(false);
    setStaleKept(false);
    try {
      const result = await health.putSiteConfig({ ...base, components: settingsBody({ ...draft, storedLocalMcp: saved.localMcp }) }, etag);
      const next = draftOf(result.siteConfig.components);
      setBase(result.siteConfig);
      setEtag(result.etag);
      setSaved(next);
      setDraft(next);
      toast.success(T.SETTINGS_SAVED_TOAST);
    } catch (e) {
      if (e instanceof HttpError && e.status === 412) {
        // The ETag covers the whole site-config document, so another card's save also lands here. Only a change to
        // THIS card's block is "someone else"; otherwise the person's edit goes back on the fresh document.
        const fresh = await load();
        if (fresh && JSON.stringify(fresh) === JSON.stringify(saved)) {
          setDraft(draft);
          setStaleKept(true);
        } else {
          setSavedElsewhere(true);
        }
      } else if (e instanceof HttpError && e.status === 400) {
        setRefused(e.message);
      } else {
        toast.error(T.SETTINGS_SAVE_FAILED, { description: getErrorMessage(e) });
      }
    } finally {
      setSaving(false);
    }
  };

  return (
    <CollapsibleCard
      title={T.SETTINGS_TITLE}
      summary={state === "ready" ? summaryOf(saved) : undefined}
      testId="components-settings-card"
    >
      <p className="text-body leading-snug text-muted-foreground">{T.SETTINGS_LEAD}</p>

      {state === "loading" && <Loader2 role="status" aria-label="Loading" className="mt-4 size-4 animate-spin text-muted-foreground" />}
      {state === "failed" && <ErrorState size="compact" title={T.SETTINGS_LOAD_FAILED_TITLE} message={loadMessage} onRetry={() => void load()} />}

      {state === "ready" && (
        <div className="mt-3 divide-y divide-border">
          <fieldset className="py-3">
            <legend className="text-body font-medium text-foreground">{T.CAP_LABEL}</legend>
            <p className="mt-0.5 text-xs text-muted-foreground">{T.CAP_HINT}</p>
            <RadioGroup
              aria-label={T.CAP_LABEL}
              value={draft.cap || "none"}
              disabled={saving}
              onValueChange={(v) => setDraft({ ...draft, cap: v === "none" ? "" : (v as Cap) })}
              className="mt-3 gap-3"
            >
              {CAPS.map((c) => (
                <div key={c.value || "none"} className="flex items-start gap-2 text-body">
                  <RadioGroupItem id={`components-cap-${c.value || "none"}`} value={c.value || "none"} className="mt-0.5" />
                  <label htmlFor={`components-cap-${c.value || "none"}`} className="cursor-pointer">
                    <span className="block text-foreground">{c.label}</span>
                    <span className="block text-xs text-muted-foreground">{c.hint}</span>
                  </label>
                </div>
              ))}
            </RadioGroup>
          </fieldset>

          {showLocalMcp && (
            <fieldset className="py-3">
              <legend className="text-body font-medium text-foreground">{T.LOCAL_MCP_LABEL}</legend>
              <p className="mt-0.5 text-xs text-muted-foreground">{T.LOCAL_MCP_HINT}</p>
              <RadioGroup
                aria-label={T.LOCAL_MCP_LABEL}
                value={draft.localMcp}
                disabled={saving}
                onValueChange={(v) => setDraft({ ...draft, localMcp: v as "off" | "on" })}
                className="mt-3 gap-3"
              >
                {(
                  [
                    { value: "off", label: T.LOCAL_MCP_OFF, hint: T.LOCAL_MCP_OFF_HINT },
                    { value: "on", label: T.LOCAL_MCP_ON, hint: T.LOCAL_MCP_ON_HINT },
                  ] as const
                ).map((o) => (
                  <div key={o.value} className="flex items-start gap-2 text-body">
                    <RadioGroupItem id={`components-local-mcp-${o.value}`} value={o.value} className="mt-0.5" />
                    <label htmlFor={`components-local-mcp-${o.value}`} className="cursor-pointer">
                      <span className="block text-foreground">{o.label}</span>
                      <span className="block text-xs text-muted-foreground">{o.hint}</span>
                    </label>
                  </div>
                ))}
              </RadioGroup>
            </fieldset>
          )}

          <Row label={T.RESIDENT_LABEL} hint={T.RESIDENT_HINT}>
            <Switch disabled={saving} checked={draft.residentAllowed} onChange={(v) => setDraft({ ...draft, residentAllowed: v })} label={T.RESIDENT_LABEL} />
          </Row>
          <Row label={T.VAULT_LABEL} hint={T.VAULT_HINT}>
            <Switch disabled={saving} checked={draft.vault} onChange={(v) => setDraft({ ...draft, vault: v })} label={T.VAULT_LABEL} />
          </Row>

          {savedElsewhere && (
            <p role="status" className="my-3 rounded-md border border-warning/30 bg-warning-subtle px-3 py-2 text-xs text-warning">
              {T.SETTINGS_SAVED_ELSEWHERE}
            </p>
          )}
          {staleKept && (
            <p role="status" className="my-3 rounded-md border border-warning/30 bg-warning-subtle px-3 py-2 text-xs text-warning">
              {T.SETTINGS_STALE_KEPT}
            </p>
          )}
          {refused && (
            <p role="alert" className="py-3 text-xs text-danger">
              {refused}
            </p>
          )}
          <div className={`${INLINE_ACTIONS} py-3`}>
            <Button onClick={() => (goingOff ? setConfirmOff(true) : void save())} disabled={saving || !dirty}>
              {saving ? <Loader2 className="size-4 animate-spin" /> : null}
              {T.SETTINGS_SAVE}
            </Button>
          </div>

          <LocalMcpOffConfirm
            open={confirmOff}
            onCancel={() => setConfirmOff(false)}
            onConfirm={() => {
              setConfirmOff(false);
              void save();
            }}
          />

          <Row label={T.WHO_LABEL} hint={T.WHO_BODY}>
            <Button variant="outline" size="sm" onClick={() => navigate("/admin/permissions")}>
              {T.WHO_CTA}
            </Button>
          </Row>
          <Row label={T.MANAGE_LABEL} hint={T.MANAGE_BODY}>
            <Button variant="outline" size="sm" onClick={() => navigate("/admin/components")}>
              {T.MANAGE_CTA}
            </Button>
          </Row>
        </div>
      )}
    </CollapsibleCard>
  );
}
