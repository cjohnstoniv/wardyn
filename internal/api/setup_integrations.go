// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// setup_integrations.go wires the Integrations entity (integrations.go) into
// the live server and the first-run setup surface:
//   - integrationsWithCapabilities folds the caller's stored-secret presence
//     into the capability matrix's external-signal input (capEnv, defined in
//     integrations.go); the row itself goes to capabilitiesFor unchanged.
//   - SetupIntegration is the wire shape GET /integrations and
//     SetupStatus.Integrations both return: an effective row (stored or
//     legacy-derived) plus its live capabilities.
//   - SetupHarnessTool/setupHarnessTools project the static coding-agent
//     harness catalog (harnessCatalog, harness.go) for SetupStatus.Harnesses.

// SetupIntegration is one integration as the UI sees it: the effective row
// (stored or legacy-derived, integrationRow) plus its live capability
// matrix. Shared wire shape for GET /integrations and
// SetupStatus.Integrations, so there is exactly one representation of "an
// integration" on the wire.
type SetupIntegration struct {
	integrationRow
	Capabilities []Capability `json:"capabilities"`
}

// UnmarshalJSON decodes the embedded row (see integrationRow.UnmarshalJSON —
// the embedded Integration's custom decoder would otherwise be promoted here
// and swallow capabilities) and then the wrapper's own field.
func (si *SetupIntegration) UnmarshalJSON(b []byte) error {
	if err := json.Unmarshal(b, &si.integrationRow); err != nil {
		return err
	}
	var caps struct {
		Capabilities []Capability `json:"capabilities"`
	}
	if err := json.Unmarshal(b, &caps); err != nil {
		return err
	}
	si.Capabilities = caps.Capabilities
	return nil
}

// integrationsWithCapabilities computes the full effective integration set
// enriched with each row's live capabilities — the one computation GET
// /integrations and SetupStatus.Integrations both call, so they can never
// disagree. `present` is the CALLER's presence map — owner-scoped for a
// request (presentSecretNamesFor with secretOwnerFromRequest), so a member's
// own key lists exactly as it resolves in their run; operator-wide elsewhere.
func (s *Server) integrationsWithCapabilities(ctx context.Context, present map[string]bool) []SetupIntegration {
	rows := s.effectiveIntegrations(ctx, present)
	env := capEnv{SecretPresent: func(name string) bool { return present[name] }}
	out := make([]SetupIntegration, len(rows))
	for i, row := range rows {
		out[i] = SetupIntegration{integrationRow: row, Capabilities: capabilitiesFor(row.Integration, env)}
	}
	return out
}

// userSafeIntegration is the ONE projection of an integration row for a non-operator, used by both routes that publish these
// rows: GET /integrations and GET /setup/status.
//
// It drops secrets[].secret_name (a credential REF, the datum routes.go names as the reason GET /site-config is admin-only),
// egress[] (internal hostnames, the class already narrowed for /sources and /base-images), config[] (operator-authored
// connection detail) and docs[]; serving them here would make the /site-config narrowing cosmetic. It keeps what the run-launch
// UI renders: identity (id, name, kind), whether it is off, what it is the default for, source ("stored" vs "legacy" is not
// topology) and the live capability matrix.
//
// Nil-ing the four fields is not enough: capabilitiesFor derives each cell FROM the row, and gatedCap/secretGate interpolate the
// credential ref verbatim ("secret %q not stored", integrations.go), which leaked it through capabilities[].reason. A cell's
// ANSWER is kept (a member must still learn the capability is unusable); its derived TEXT is scrubbed, see userSafeCapabilities.
func userSafeIntegration(in SetupIntegration) SetupIntegration {
	in.Capabilities = userSafeCapabilities(in.Capabilities, in.Integration)
	in.Secrets = nil
	in.Egress = nil
	in.Config = nil
	in.Docs = ""
	return in
}

// userSafeCapabilities is the anti-forgetting half of the projection: a member-visible DERIVED string may not restate a datum
// the projection withheld. Rather than allowlisting today's reason sentences or teaching this file which reasons interpolate a
// ref (which the next capability cell would silently break), it compares each reason against the row's OWN withheld values and
// replaces the whole sentence when one appears, so a new cell that interpolates a secret name, egress host or config value is
// projected correctly the day it is written.
//
// The replacement is secretGate's already-shipped ref-less sentence, not a new string: it is what this field already says for
// a capability whose credential ref is unset, and which credential it is belongs to the operator.
//
// Non-mutating, like userSafeIntegrations: both publishing routes share one value computed per request, so editing the slice
// in place would reach an operator's copy.
func userSafeCapabilities(caps []Capability, in types.Integration) []Capability {
	if len(caps) == 0 {
		return caps
	}
	withheld := withheldIntegrationValues(in)
	out := make([]Capability, len(caps))
	copy(out, caps)
	for i := range out {
		if out[i].Reason == "" {
			continue
		}
		for _, bad := range withheld {
			if strings.Contains(out[i].Reason, bad) {
				out[i].Reason = reasonCredentialWithheld
				break
			}
		}
	}
	return out
}

// reasonCredentialWithheld is secretGate's own ref-less sentence
// (integrations.go), reused verbatim so this projection introduces no new
// member-facing copy.
const reasonCredentialWithheld = "No credential configured"

// withheldIntegrationValues lists the strings userSafeIntegration drops from
// a row: the credential refs, the egress entries (and their bare hosts, since a
// reason may name the host without the ":port" the entry carries), the
// operator's config values and the docs link. Empty and 1-2 character values
// are skipped — they cannot identify a host or a credential, and would blank
// every reason that happens to contain the fragment.
func withheldIntegrationValues(in types.Integration) []string {
	var out []string
	add := func(v string) {
		if v = strings.TrimSpace(v); len(v) > 2 {
			out = append(out, v)
		}
	}
	for _, sec := range in.Secrets {
		add(sec.SecretName)
	}
	for _, host := range in.Egress {
		add(host)
		if h, _, ok := strings.Cut(host, ":"); ok {
			add(h)
		}
	}
	for _, v := range in.Config {
		add(fmt.Sprint(v))
	}
	add(in.Docs)
	return out
}

// userDropsIntegration reports whether a row must be dropped from a member's view ENTIRELY, rather than merely projected by
// userSafeIntegration. A DERIVED git_host row's identity IS an internal hostname (gitHostRows, integrations.go:
// id="git_host:"+host, name=host), and userSafeIntegration's nulling never touches id/name. The launch card never lets a member
// pick a git_host row directly (source control is chosen through the workspace's repo field), so dropping costs nothing there,
// and dropping beats masking: an opaque replacement label would itself become the id handlePutIntegration silently adopts on the
// next PUT.
//
// A STORED git_host row is left alone: an operator who explicitly PUTs one (adopting a derived row, or authoring one) has
// deliberately published that identity, same as any other stored row's id/name.
func userDropsIntegration(in SetupIntegration) bool {
	return in.Source == "legacy" && in.Kind == types.IntegrationKindGitHost
}

// userSafeIntegrations projects a whole list, leaving the caller's slice
// untouched — both call sites share a value computed once per request
// (integrationsWithCapabilities), so editing in place would redact an
// operator's own copy. Rows userDropsIntegration names are omitted
// entirely; every other row is projected by userSafeIntegration.
func userSafeIntegrations(rows []SetupIntegration) []SetupIntegration {
	if len(rows) == 0 {
		return rows
	}
	out := make([]SetupIntegration, 0, len(rows))
	for _, in := range rows {
		if userDropsIntegration(in) {
			continue
		}
		out = append(out, userSafeIntegration(in))
	}
	return out
}

// setupHarnessToolID is the capAgent value a harness is offered under — the
// run's --agent string.
func setupHarnessToolID(t SetupHarnessTool) string { return t.ID }

// handleListIntegrations returns the effective integration set (stored ∪ legacy-derived) with each row's live capabilities,
// paginated by ?limit=&offset= (see parseListPage). Read-only, humanOrAdmin. No audit: a read, like GET /site-config.
//
// Projected for a non-operator (userSafeIntegration): a secret name IS a credential ref, the same reason GET /site-config is
// operatorOnly, so a member may not read secrets[].secret_name or the internal egress hosts here either. The tier stays (the
// launch card needs identity and capability); credential refs, hosts and operator config do not cross it.
//
// The set is admin-authored, not a growing per-request table, so pagedItems' fetch-all + in-Go window (nil pageFn) is the whole
// story, with the same ?limit=&offset=/X-Wardyn-Truncated contract as every other list route.
//
//	GET /api/v1/integrations
func (s *Server) handleListIntegrations(w http.ResponseWriter, r *http.Request) {
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	present := s.presentSecretNamesFor(r.Context(), s.secretOwnerFromRequest(r))
	rows := s.integrationsWithCapabilities(r.Context(), present)
	if !s.isOperator(r.Context()) {
		rows = userSafeIntegrations(rows)
	}
	windowed, truncated, _ := pagedItems(page, nil, func() ([]SetupIntegration, error) { return rows, nil })
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, map[string]any{"integrations": windowed})
}

// integrationByID recomputes the live capability matrix for exactly one row of
// sc.Integrations — the shared response shape the three write handlers below
// return (the same SetupIntegration GET /integrations uses), built directly
// from the just-saved SiteConfig rather than a full effectiveIntegrations
// recompute. Zero value if id is somehow absent (defense only — every caller
// just wrote or found this exact id).
func (s *Server) integrationByID(ctx context.Context, sc types.SiteConfig, id string) SetupIntegration {
	for _, in := range sc.Integrations {
		if in.ID != id {
			continue
		}
		row := integrationRow{Integration: in, Source: "stored"}
		present := s.presentSecretNames(ctx)
		env := capEnv{SecretPresent: func(name string) bool { return present[name] }}
		return SetupIntegration{integrationRow: row, Capabilities: capabilitiesFor(row.Integration, env)}
	}
	return SetupIntegration{}
}

// putIntegrationRequest is the wire body for PUT /integrations/{id}: every operator-settable field of a stored Integration, and
// ONLY those: name, kind, disabled, secrets, egress, config, docs, disabled_capabilities. default_for is not one (no writable
// kind takes it), so the strict decode refuses it by name. id comes from the URL, not the body.
//
// PUT is a FULL REPLACEMENT (handlePutSiteConfig's doctrine: no partial merge), but the body is NOT a GET document. GET
// /integrations emits five fields the server owns and this DTO has no home for (id, created_at, updated_at, source,
// capabilities), and the decode is STRICT, so PUTting a GET row back unchanged is a 400 naming the first of them. Take the GET
// row, drop those five, send the rest. Strict stays deliberately: this write decides which credential a granted run presents,
// so a misspelled field name must 400 rather than silently resolve to the zero value.
type putIntegrationRequest struct {
	Name                 string                    `json:"name"`
	Kind                 string                    `json:"kind"`
	Disabled             bool                      `json:"disabled,omitempty"`
	Secrets              []types.IntegrationSecret `json:"secrets,omitempty"`
	Egress               []string                  `json:"egress,omitempty"`
	Config               map[string]any            `json:"config,omitempty"`
	Docs                 string                    `json:"docs,omitempty"`
	DisabledCapabilities []string                  `json:"disabled_capabilities,omitempty"`
}

// handlePutIntegration creates-or-replaces a STORED Integration. operatorOnly (same corp-wide blast radius as site-config: a row
// here reaches every run of every workspace that requires it). Validated by validateIntegrationWrite (integrations_write.go)
// before anything is read or written.
//
// Adoption: the write IS the adoption. A PUT whose id so far exists only as a DERIVATION simply stores it; the explicit POST
// {id}/adopt route left with the integration catalog, and a 409 naming a route the router no longer registers would be a dead
// end. Same audit event either way.
//
// integrationIDParam reads the {id} route param UNESCAPED: chi hands handlers the raw path segment, and adopted legacy ids
// legitimately contain colons ("anthropic_subscription:managed") which clients percent-encode; without this the lookup sees
// "…%3Amanaged" and wrongly 404s.
func integrationIDParam(r *http.Request) string {
	id := chi.URLParam(r, "id")
	if dec, err := url.PathUnescape(id); err == nil {
		return dec
	}
	return id
}

// PUT /api/v1/integrations/{id}
func (s *Server) handlePutIntegration(w http.ResponseWriter, r *http.Request) {
	id := integrationIDParam(r)
	var req putIntegrationRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	in := types.Integration{
		ID: id, Name: req.Name, Kind: req.Kind,
		Disabled: req.Disabled, Secrets: req.Secrets, Egress: req.Egress,
		Config: req.Config, Docs: req.Docs,
		DisabledCapabilities: req.DisabledCapabilities,
	}
	if err := validateIntegrationWrite(in); err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonIntegrationInvalid, "invalid integration: "+err.Error())
		return
	}
	// SEAM-1: serializes this read-modify-write against the site config's
	// other two writers (handleDeleteIntegration, handlePutSiteConfig) — see
	// handlePutIntegration's own SEAM-1 comment for why an
	// unguarded RMW here can silently erase a concurrent one.
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	ctx := r.Context()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	// A credential never rides an integration onto a host that serves a model:
	// a model credential comes only from a model provider, on its owner's own
	// key. The requirement fold skips such a host at launch too
	// (applyIntegrationRequirement); refusing it here says so up front.
	if hasProxyHeaderSecret(in) {
		serving := s.modelServingHosts(sc)
		if i := slices.IndexFunc(in.Egress, serving); i >= 0 {
			writeErrorReason(w, http.StatusBadRequest, reasonIntegrationInvalid, "invalid integration: "+fmt.Sprintf(integration400ModelHost, in.Egress[i]))
			return
		}
	}
	now := s.cfg.Now().UTC()
	rows := slices.Clone(sc.Integrations)
	if idx := slices.IndexFunc(rows, func(x types.Integration) bool { return x.ID == id }); idx >= 0 {
		in.CreatedAt, in.UpdatedAt = rows[idx].CreatedAt, now
		rows[idx] = in
	} else {
		// A PUT onto an id that so far exists only as a DERIVED row simply
		// stores it. This used to 409 and demand an explicit POST .../adopt
		// first, so that freezing a copy of live config was a deliberate act.
		// That endpoint is gone with the integration catalog, and a 409 naming
		// a route the router no longer registers is a dead end — the write IS
		// the adoption now, and it carries the same audit event either way.
		in.CreatedAt, in.UpdatedAt = now, now
		rows = append(rows, in)
	}
	sc.Integrations = rows
	saved, err := s.cfg.Store.PutSiteConfig(ctx, sc)
	if err != nil {
		writeServerError(w, r, "put site config", err)
		return
	}
	// egress and header are the two facts an incident review actually needs
	// from this event: what a granted run may now REACH, and what credential
	// header gets presented there. Both are non-secret by construction (Secrets
	// holds names, never values), and neither is recoverable from a later GET
	// once the row is edited again.
	_, auditHeader, _, _ := in.HeaderSecret()
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"integration.write", id, "success", mustJSON(map[string]any{
			"kind": in.Kind, "egress": in.Egress, "header": auditHeader,
		})))
	writeJSON(w, http.StatusOK, s.integrationByID(ctx, saved, id))
}

// handleDeleteIntegration removes a STORED Integration. 404 when id names no
// stored row — a legacy-derived row was never persisted, so there is nothing
// to delete; the operator's underlying secret/config is untouched and the row
// simply keeps reappearing derived on the next read, exactly as if it had
// never been adopted.
//
//	DELETE /api/v1/integrations/{id}
func (s *Server) handleDeleteIntegration(w http.ResponseWriter, r *http.Request) {
	id := integrationIDParam(r)
	// SEAM-1: see handlePutIntegration's comment.
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	ctx := r.Context()
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		writeServerError(w, r, "get site config", err)
		return
	}
	idx := slices.IndexFunc(sc.Integrations, func(x types.Integration) bool { return x.ID == id })
	if idx < 0 {
		writeErrorReason(w, http.StatusNotFound, reasonIntegrationNotFound, fmt.Sprintf("no stored integration %q", id))
		return
	}
	gone := sc.Integrations[idx]
	sc.Integrations = slices.Delete(slices.Clone(sc.Integrations), idx, idx+1)
	if _, err := s.cfg.Store.PutSiteConfig(ctx, sc); err != nil {
		writeServerError(w, r, "put site config", err)
		return
	}
	// Record what stopped being reachable — after the delete the row is gone,
	// so this event is the only remaining answer to "what did that one open?".
	// The operator's underlying secrets are NOT deleted (handleDeleteIntegration's
	// contract), which is why the credential refs are worth keeping too.
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		"integration.delete", id, "success", mustJSON(map[string]any{
			"kind": gone.Kind, "egress": gone.Egress, "credentials": gone.CredentialsMap(),
		})))
	w.WriteHeader(http.StatusNoContent)
}

// SetupHarnessTool is one coding-agent harness's static catalog metadata
// (harnessCatalog, harness.go): display name, plus whether Wardyn can wire it
// a managed model credential (Gateway) and/or a container-login subscription
// (Login), or whether it is the BYOA row (NoManagedAuth). This is the STATIC
// "what tools does Wardyn know how to run" catalog.
type SetupHarnessTool struct {
	ID            string `json:"id"`
	Display       string `json:"display"`
	HasGateway    bool   `json:"has_gateway"`
	HasLogin      bool   `json:"has_login"`
	NoManagedAuth bool   `json:"no_managed_auth,omitempty"`
	// Enabled is the ADMIN'S answer for this row: may a run name this agent?
	// True for every row when no AgentProviders block exists (legacy open mode),
	// otherwise the row's own state — and false for a catalog agent the block
	// does not mention at all.
	//
	// NOT omitempty, and that is the whole point: false is the value that has to
	// reach the console, which renders a disabled row disabled with a reason
	// rather than hiding it. A roster that silently drops agents is how "Claude
	// Code is just gone" becomes a support ticket.
	Enabled bool `json:"enabled"`
	// ProvidersUngranted (#1052) is true when at least one enabled model
	// provider serves this harness but none of the ENABLED providers in this
	// caller's own granted set (setupModelProviderState's capVisible-narrowed
	// model_providers) serve it — canon.md's R5b, "no provider serves this
	// person for this harness at all". Enabled rows only on both sides: a
	// provider the caller is granted but an admin turned off serves nobody, so
	// it does not answer a different enabled provider they are not granted. Distinct from R9 (nothing serves the harness at all,
	// which leaves this false): /setup/status's model_providers list is
	// already narrowed to granted providers before the wire, so without this
	// fact the two states were indistinguishable to the console.
	ProvidersUngranted bool `json:"providers_ungranted,omitempty"`
	// Installed: a sandbox image this server launches carries this harness's
	// CLI: Wardyn's own published image for it, an image the operator named for
	// it, or a declared harness-set image (harnessInstalled). False when the only
	// image is Wardyn's agent base, which ships no vendor CLI, or none resolves.
	Installed bool `json:"installed"`
	// ApprovalHold: Wardyn can hold this harness's tool calls for approval when it
	// starts the harness on an autonomous run (an external tool-approval contract).
	// False for codex-cli, "Your own tools" and custom agents.
	ApprovalHold bool `json:"approval_hold"`
	// DesktopSignInsOff is the roster row's "Sign-ins in a desktop: Not allowed" (#2972,
	// types.AgentProvider.DesktopSignInsOff), so New Run can say before Launch that a macOS desktop,
	// which cannot block them, is refused for this agent (macOSDesktopSignInsOff). False with no roster.
	DesktopSignInsOff bool `json:"desktop_sign_ins_off,omitempty"`
}

// setupHarnessTools projects the static harness catalog for SetupStatus, folded with the org's agent roster (agent_providers.go).
// The row count is catalog ∪ roster: an agent the admin did not enable is published with enabled=false so the console can say
// "not enabled by your admin" (setup_test.go's len(Harnesses) == len(harnessCatalog) holds when the roster names only catalog
// ids), and a roster row naming a WARDYN_AGENT_IMAGES id the catalog does not know is appended with no gateway/login and
// Display = the id, so a custom-image agent can be freshly picked. A roster id with neither a catalog entry nor an image
// mapping (Config.AgentImages) is dropped as unresolvable. A zero-value sc (no store, or a failed read) is legacy open mode:
// every catalog row enabled, no roster to fold in, claiming nothing unavailable on a blip.
// granted is setupModelProviderState's list (narrowed to what THIS CALLER may see and is granted, capVisible(capModelProvider)),
// reused so this fact and the picker's candidate set never disagree. providers_ungranted (#1052) is true for a harness at
// least one ENABLED provider serves org-wide but none of granted's ENABLED rows serve; a disabled granted row counts for nothing.
func setupHarnessTools(sc types.SiteConfig, agentImages map[string]string, granted []SetupModelProvider) []SetupHarnessTool {
	configured := agentProvidersConfigured(sc)
	serving := map[string]bool{}
	for _, p := range modelProviderRows(sc) {
		if p.Disabled {
			continue
		}
		for _, h := range p.Harnesses {
			serving[h.Harness] = true
		}
	}
	grantedFor := map[string]bool{}
	for _, p := range granted {
		if p.Disabled {
			continue
		}
		for _, h := range p.Harnesses {
			grantedFor[h] = true
		}
	}
	out := make([]SetupHarnessTool, len(harnessCatalog))
	inCatalog := make(map[string]bool, len(harnessCatalog))
	for i, d := range harnessCatalog {
		inCatalog[d.ID] = true
		tool := SetupHarnessTool{
			ID: d.ID, Display: d.Display,
			HasGateway: d.Gateway != nil, HasLogin: d.Login != nil,
			NoManagedAuth:      d.NoManagedAuth,
			Enabled:            true,
			ProvidersUngranted: serving[d.ID] && !grantedFor[d.ID],
			Installed:          harnessInstalled(d.ID, agentImages),
			ApprovalHold:       d.ApprovalHold,
		}
		if configured {
			row, ok := agentProviderFor(sc, d.ID)
			tool.Enabled = ok && !row.Disabled
			tool.DesktopSignInsOff = ok && row.DesktopSignInsOff
		}
		out[i] = tool
	}
	if configured {
		for _, row := range agentProviderRows(sc) {
			if inCatalog[row.ID] || agentImages[row.ID] == "" {
				continue
			}
			out = append(out, SetupHarnessTool{
				ID: row.ID, Display: row.ID, NoManagedAuth: true,
				Enabled:            !row.Disabled,
				ProvidersUngranted: serving[row.ID] && !grantedFor[row.ID],
				Installed:          harnessInstalled(row.ID, agentImages),
				DesktopSignInsOff:  row.DesktopSignInsOff,
			})
		}
	}
	return out
}
