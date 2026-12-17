// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// integrations_run.go is the RUNTIME half of the Integrations entity (integrations.go holds the entity, its validation and its
// capability matrix): what happens to a run's resolved policy when it is granted one. Two things, and nothing else: the
// integration's hosts join the run's egress allowlist (the whole reason a host is reachable without being hand-listed in every
// workspace), and a header-delivering integration authors ONE api_key grant per host through the SAME proxy-side injection
// mechanism every other api_key grant rides (Wardyn holds the secret, the proxy adds the header, the sandbox never holds it).
// Nothing is ambient. A run gets an integration only when its workspace requires it (an `integration:<id>` requirement key,
// folded by applyWorkspaceRequirements), never because it merely exists: fifty configured integrations and a workspace naming
// none yield a spec byte-identical to having none (TestIntegrationFold_NothingIsAmbient).

// applyIntegrationRequirement folds ONE granted integration into the run's resolved spec, returning the audit entry for the
// caller to record (launch does; preflight discards: requirementAuditEntry). rows is the caller's effective integration set
// (s.effectiveIntegrations), computed ONCE and passed to every call: recomputing it per requirement is a full secret listing +
// subscription/Bedrock peek.
// ok=false (no grant, no mutation, nothing audited) when the row cannot deliver anything: the id names nothing in rows, the row
// is Disabled, or it names no hosts. Those are silent degrades, as applyRequiredSecretGrant's rule that a missing or unusable
// credential must never brick a run.
// A per-capability off switch (DisabledCapabilities) narrows which half applies: "egress_host" skips the host union, "credential"
// skips the injection, matching what the read matrix (applyDisabled, integrations.go) reports. Hosts are unioned UNCONDITIONALLY
// (net of that switch), even under AllowAllEgress: the credential injector requires an explicit exact allowlist entry and does
// not honor allow-all (Policy.AllowedExactHost). `present` is the SAME presence map `rows` came from, owner-scoped on a request
// so a member's own key both synthesises its row AND passes the stored-secret guard below.
func (s *Server) applyIntegrationRequirement(ctx context.Context, present map[string]bool, rows []integrationRow, spec *types.RunPolicySpec, id string, ahead, denied []string) []requirementAuditEntry {
	integ, found := resolveIntegrationRefFrom(rows, id)
	if !found || integ.Disabled || len(integ.Egress) == 0 {
		return nil
	}
	// A host that serves a model never takes an integration's credential: a
	// model credential comes only from the run's model provider. The host
	// still opens; the credential is skipped, audited on its own row. A site
	// config that cannot be read leaves the provider rows unknown, so every
	// host is skipped (fail closed, as the write door answers 500).
	reason := reasonRequirementModelHost
	var sc types.SiteConfig
	if s.cfg.Store != nil {
		got, err := s.cfg.Store.GetSiteConfig(ctx)
		if err != nil {
			reason = reasonRequirementModelHostUnknown
		}
		sc = got
	}
	serving := s.modelServingHosts(sc)
	if reason == reasonRequirementModelHostUnknown {
		serving = func(string) bool { return true }
	}
	modelHosts := slices.DeleteFunc(slices.Clone(integ.Egress), func(h string) bool { return !serving(h) })
	var events []requirementAuditEntry
	disabledCap := make(map[string]bool, len(integ.DisabledCapabilities))
	for _, capID := range integ.DisabledCapabilities {
		disabledCap[capID] = true
	}
	var addedEgress, grantedHosts, unlistedHosts []string
	if !disabledCap["egress_host"] {
		addedEgress = unionAllowedDomains(spec, integ.Egress)
	}
	_, header, _, hasHeader := integ.HeaderSecret()
	if !disabledCap["credential"] {
		grantedHosts, unlistedHosts = applyIntegrationInjection(present, spec, integ, modelHosts, ahead, denied)
		if hasHeader && len(modelHosts) > 0 {
			events = append(events, requirementSkip(id, reason, map[string]any{"integration_id": id, "hosts": modelHosts}))
		}
		if len(unlistedHosts) > 0 {
			events = append(events, requirementSkip(id, skipHostNotAllowlisted, map[string]any{"integration_id": id, "hosts": unlistedHosts}))
		}
	}
	if len(addedEgress) == 0 && len(grantedHosts) == 0 {
		// Everything this row offers was already on the spec (another workspace
		// requires the same integration, or a policy already listed its hosts),
		// or both capabilities are switched off. Nothing changed, so there is
		// nothing more to audit.
		return events
	}
	return append(events, requirementAuditEntry{
		action: "run.requirement.inject", target: id,
		data: map[string]any{
			"integration_id": id, "added_domains": addedEgress,
			"injected_hosts": grantedHosts, "header": header,
		},
	})
}

// applyIntegrationInjection authors one proxy-side api_key grant per host for a header-delivering integration and returns the
// hosts granted. Role-agnostic, deliberately: the row's proxy_header-delivered secret is its credential whatever ROLE it carries
// (validateIntegrationWrite allows at most one per row). Naming is the whole consent: nothing is granted until a workspace
// requires the integration (or a redirect points at it, resolveRedirectToken). A secret with NO declared delivery is never
// matched. Honest ceiling: the proxy injects a header only on plain HTTP or inside a TLS-MITM'd tunnel, and MITMHosts comes from
// the artifact-redirect plan and the Bedrock bearer host ONLY (runs_dispatch.go), so on an https:// host this grant is authored
// but nothing reaches the wire; widening MITM is a trust decision (isCorpMITMHost's note). Four guards, each dropping a host
// rather than failing the run: the named secret must be stored (else the proxy fails CLOSED at startup); the host must be a BARE
// EXACT host; it must be an EXACT entry of the run's allowlist and in no deny list in force, else the proxy refuses the rule
// (skipped, audited); a host with an api_key grant is left alone (TestIntegrationFold_NeverDoubleGrantsAHost).
func applyIntegrationInjection(present map[string]bool, spec *types.RunPolicySpec, integ types.Integration, skip, ahead, denied []string) (granted, unlisted []string) {
	// HeaderSecret is the row's proxy_header-delivered secret; an empty stored
	// format is already materialized as "%s" (the raw secret IS the header
	// value — the right default for a custom credential header like x-api-key
	// or DD-API-KEY; injectionRuleFromScope defaults an empty format to
	// "Bearer %s", which would be wrong for every one of those).
	secretName, header, format, ok := integ.HeaderSecret()
	if !ok || secretName == "" || !present[secretName] {
		return nil, nil
	}
	for _, host := range integ.Egress {
		if !bareExactHost(host) || slices.Contains(skip, host) {
			continue
		}
		if hostDeniedBy(slices.Concat(spec.DeniedDomains, denied), host) ||
			!domainAllowedExact(spec.AllowedDomains, host) && !domainAllowedExact(ahead, host) {
			unlisted = append(unlisted, host)
			continue
		}
		if _, exists := apiKeyGrantForHost(spec, host); exists {
			continue
		}
		scope, _ := json.Marshal(map[string]string{
			"host": host, "header": header, "format": format, "secret_name": secretName,
		})
		spec.EligibleGrants = append(spec.EligibleGrants, types.GrantSpec{
			Kind: types.GrantAPIKey, Scope: scope, TTLSeconds: 3600, RequiresApproval: false,
		})
		granted = append(granted, host)
	}
	return granted, unlisted
}
