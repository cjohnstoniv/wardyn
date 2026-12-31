// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The Entra lane's half of the workspace-provider write boundary: the rules a
// row carrying `lanes: [entra]`, an `entra` block or `credential_source:
// per_user` is held to.
//
// It is a SEPARATE FILE from workspace_providers.go for one reason —
// scripts/check-file-size.sh — and not because the rules are separable: they
// run inside validateWorkspaceProviders like every other row rule, on both
// doors, in one pass.
package api

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PROVIDERS_400_ENTRA — the refusal bodies this file writes. frozen as shipped like the
// constants in workspace_providers.go, and
// asserted through the constants for the same reason.
const (
	providers400EntraHost = "git[%d].entra: the entra lane is available on dev.azure.com and <org>.visualstudio.com only — %q does not accept Entra tokens"
	providers400EntraNone = "git[%d].entra: the entra lane needs an entra block naming the tenant and the client"
	providers400EntraOrph = "git[%d].entra: an entra block means nothing on a row whose lanes do not include %q"
	providers400EntraGUID = "git[%d].entra.%s: %q is not a GUID — a tenant and a client are named by GUID, never by an alias"
	providers400EntraCap  = "git[%d].entra.%s[%d]: %q is not a capability — want one of: %s"
	providers400EntraCeil = "git[%d].entra.capability_ceiling: name at least one capability — an empty ceiling has no reading that is not a guess"
	providers400EntraShar = "git[%d].credential_source: the %q lane needs per_user — there is no such thing as a shared Entra sign-in"
	providers400EntraProf = "git[%d].entra.default_profile: %q is outside capability_ceiling"
	providers400EntraS1   = "git[%d].entra.token_mode: Per-run tokens need this row to use Wardyn's own sign-in app, and that app to have a client secret. Name Wardyn's app here and set WARDYN_OIDC_CLIENT_SECRET, or choose another way to connect."
	providers400EntraApp  = "git[%d].entra.client_id: git[%d] creates per-run tokens with this app registration, so Entra sign-in can't use it: its tokens would let a run create tokens. Name another app, or keep Wardyn creating a token for each run."
	providers400EntraHrs  = "git[%d].entra.pat_max_hours: Enter 1 to %d hours."
	providers400EntraDays = "git[%d].entra.pat_max_days: Enter 1 to %d days."
	providers400EntraMode = "git[%d].entra.token_mode: %q is not a token mode — want one of: %s"
	providers400EntraRes  = "git[%d].entra.runner_resident_sandbox: it has no effect in this version and can't be turned on; leave it off"
	providers400EntraOwnV = "git[%d].entra.runner_via_org: an own_pat row's token is the person's own — only a token Wardyn creates can be delivered to a runner via the organisation"
	providers400EntraOwnR = "git[%d].entra.runner_resident: an own_pat row's token is the person's own — only a token Wardyn creates can be held on a runner"
	providers400Source    = "git[%d].credential_source: %q is not a credential source — want one of: %s"
	providers400PerUser   = "git[%d].credential_source: per_user needs the %q lane — no other git lane authorizes a person as themselves"
	providers400EntraTwo  = "git[%d].lanes: git[%d] already carries the %q lane — a person signs in to one Azure DevOps organisation per deployment, so disable one of the two rows"
)

// entraGUID is the tenant/client id shape.
//
// A GUID and NOTHING ELSE. Entra also accepts a verified domain and the
// aliases "common" and "organizations" wherever a tenant is named, and every
// one of those is refused here: "common" means "whichever tenant the person
// happens to belong to", which is the exact opposite of an organisation
// pinning its own, and a domain is a name that can be re-pointed.
var entraGUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// validateProviderEntra holds one row's Entra lane, Entra block and credential
// source to their invariants.
//
// It runs for EVERY row, not only the ones with a lane, because two of the
// rules are about a row that did NOT opt in: an entra block without the lane
// reads as configuration that does nothing, and per_user without the lane
// reads as per-person authorization on a lane that has no per-person path.
// Both are an admin's intent silently not taking effect, which is the failure
// this whole block exists to stop.
func validateProviderEntra(i int, row types.GitProvider) error {
	hasLane := slices.Contains(row.Lanes, types.GitLaneEntra)
	if src := row.CredentialSource; src != "" {
		if !src.Valid() {
			return fmt.Errorf(providers400Source, i, string(src),
				strings.Join(types.ClosedCredentialSourceList(), ", "))
		}
		// A Server row and a GitHub row have no Entra sign-in: their person-owned
		// lane is pat (validateGitHubOwnTokenRow holds a GitHub one to its shape).
		ownPAT := (row.Kind == types.GitProviderAzureDevOps || row.Kind == types.GitProviderGitHub) &&
			slices.Contains(row.Lanes, types.GitLanePAT)
		if src == types.CredentialSourcePerUser && !hasLane && !ownPAT {
			return fmt.Errorf(providers400PerUser, i, string(types.GitLaneEntra))
		}
	}
	if !hasLane {
		if row.Entra != nil {
			return fmt.Errorf(providers400EntraOrph, i, string(types.GitLaneEntra))
		}
		return nil
	}
	if err := entraLaneHosts(i, row); err != nil {
		return err
	}
	// The lane REQUIRES per_user, rather than merely permitting it. An Entra
	// sign-in is a person authenticating as themselves against their own
	// tenant; "shared" would have to mean one person's identity silently
	// backing everyone else's runs, which is the failure this lane exists to
	// end. Refusing it here beats storing a row whose credential_source has no
	// defined meaning.
	if row.CredentialSource != types.CredentialSourcePerUser {
		return fmt.Errorf(providers400EntraShar, i, string(types.GitLaneEntra))
	}
	if row.Entra == nil {
		return fmt.Errorf(providers400EntraNone, i)
	}
	return validateEntraBlock(i, *row.Entra)
}

// validateOneEntraRow refuses a second ENABLED row on the entra lane. The
// sign-in is served for one row only (cmd/wardynd's adoEntraRow takes the
// first), so a second row would store as valid, never be offered a sign-in,
// and have every run on it refused later for a cause that is not the real
// one. A disabled row is not served and so is not counted. It runs after the
// per-row rules, so every row counted here is a valid per_user Entra row.
func validateOneEntraRow(rows []types.GitProvider) error {
	first := -1
	for i, row := range rows {
		// An own_pat row has no sign-in to serve, so it never competes for the
		// one; each organisation's own-token row can be on at once.
		if row.Disabled || !slices.Contains(row.Lanes, types.GitLaneEntra) ||
			(row.Entra != nil && row.Entra.TokenMode == types.ADOTokenModeOwnPAT) {
			continue
		}
		if first >= 0 {
			return fmt.Errorf(providers400EntraTwo, i, first, string(types.GitLaneEntra))
		}
		first = i
	}
	return nil
}

// entraLaneHosts refuses the lane on a host that cannot carry it. Azure DevOps
// SERVER does not accept an Entra access token at all, and a self-hosted host
// is indistinguishable from an ADO Server host by name, so the rule is stated
// the safe way round: the lane is permitted on the two HOSTED addresses and
// nowhere else. The kind follows from that — github.com and every ADO host
// belong to exactly one kind each at this point in validation.
func entraLaneHosts(i int, row types.GitProvider) error {
	for _, raw := range row.BaseURLs {
		host := strings.ToLower(hostrules.HostOf(raw))
		if host != "dev.azure.com" && !strings.HasSuffix(host, ".visualstudio.com") {
			return fmt.Errorf(providers400EntraHost, i, host)
		}
	}
	return nil
}

// validateEntraBlock holds the block's own fields: two GUIDs (unless the mode
// is own_pat, where nothing signs in), a non-empty ceiling of grantable
// capabilities, a default profile inside that ceiling, a known token mode and
// the two token lifetimes in range.
func validateEntraBlock(i int, cfg types.ADOEntraConfig) error {
	// own_pat pastes a token, so it names no tenant or client; one that does is
	// still held to the GUID shape rather than stored as an alias. Such a row
	// has no sign-in, so the login and dispatch row pickers must skip it (L1,
	// #1428); until they do it is stored but not yet usable.
	signsIn := cfg.TokenMode != types.ADOTokenModeOwnPAT
	if (signsIn || cfg.TenantID != "") && !entraGUID.MatchString(cfg.TenantID) {
		return fmt.Errorf(providers400EntraGUID, i, "tenant_id", cfg.TenantID)
	}
	if (signsIn || cfg.ClientID != "") && !entraGUID.MatchString(cfg.ClientID) {
		return fmt.Errorf(providers400EntraGUID, i, "client_id", cfg.ClientID)
	}
	if len(cfg.CapabilityCeiling) == 0 {
		return fmt.Errorf(providers400EntraCeil, i)
	}
	if err := grantableCapabilities(i, "capability_ceiling", cfg.CapabilityCeiling); err != nil {
		return err
	}
	if err := grantableCapabilities(i, "default_profile", cfg.DefaultProfile); err != nil {
		return err
	}
	// cfg.Profile() and not cfg.DefaultProfile: an empty profile reads as the
	// catalogue's default one, so the ceiling has to admit THAT — a ceiling
	// without its reads and a row that named no profile would otherwise store
	// as valid and refuse every request the row exists to serve.
	for _, c := range cfg.Profile() {
		if !adoscope.Has(cfg.CapabilityCeiling, c) {
			return fmt.Errorf(providers400EntraProf, i, string(c))
		}
	}
	if cfg.TokenMode != "" && !cfg.TokenMode.Valid() {
		return fmt.Errorf(providers400EntraMode, i, string(cfg.TokenMode),
			strings.Join(types.ClosedADOTokenModeList(), ", "))
	}
	if cfg.PATMaxHours < 0 || cfg.PATMaxHours > types.ADOPATMaxHoursLimit {
		//lint:ignore ST1005 the sentence the admin reads, as written in the approved copy; it ends as a sentence does
		return fmt.Errorf(providers400EntraHrs, i, types.ADOPATMaxHoursLimit)
	}
	if cfg.PATMaxDays < 0 || cfg.PATMaxDays > types.ADOPATMaxDaysLimit {
		//lint:ignore ST1005 the sentence the admin reads, as written in the approved copy; it ends as a sentence does
		return fmt.Errorf(providers400EntraDays, i, types.ADOPATMaxDaysLimit)
	}
	if cfg.RunnerResidentSandbox && !cfg.RunnerResident {
		return fmt.Errorf(providers400EntraRes, i)
	}
	if cfg.RunnerResident && cfg.TokenMode == types.ADOTokenModeOwnPAT {
		return fmt.Errorf(providers400EntraOwnR, i)
	}
	if cfg.RunnerViaOrg && cfg.TokenMode == types.ADOTokenModeOwnPAT {
		return fmt.Errorf(providers400EntraOwnV, i)
	}
	return nil
}

// dropNewResidentSandbox turns runner_resident_sandbox off on each row of block that would turn it on, and
// returns the first such row's index, or -1. No run reads the setting, so nothing may newly store it. A row
// stored with it on is written back as it is, so the settings beside it can still be saved.
func dropNewResidentSandbox(block *types.WorkspaceProviders, stored types.WorkspaceProviders) int {
	first := -1
	if block == nil {
		return first
	}
	for i, row := range block.Git {
		if row.Entra == nil || !row.Entra.RunnerResidentSandbox || slices.ContainsFunc(stored.Git, func(was types.GitProvider) bool {
			return was.ID == row.ID && was.Entra != nil && was.Entra.RunnerResidentSandbox
		}) {
			continue
		}
		row.Entra.RunnerResidentSandbox = false
		if first < 0 {
			first = i
		}
	}
	return first
}

// grantableCapabilities refuses a capability a row may not name: an unknown
// string, but also a DENIED area or the unclassified-write placeholder, which
// are classifier answers rather than access anyone can be granted.
func grantableCapabilities(i int, field string, caps []adoscope.Capability) error {
	for j, c := range caps {
		if !c.Grantable() {
			return fmt.Errorf(providers400EntraCap, i, field, j, string(c),
				adoscope.GrantableCapabilityList())
		}
	}
	return nil
}

// validateADOTokenModes holds a block's Azure DevOps token modes to the two
// rules that need more than the rows. Both doors run it beside
// validateWorkspaceProviders, whose rules are pure.
//
//   - S1: a minted_pat row creates tokens with the stored sign-in of the
//     console's own app, and that app must hold a secret, so a stolen store
//     alone cannot create tokens. The console's secret is sent to no other app,
//     so the row must name the console's tenant and client. With no OIDC
//     sign-in there is no such app, and minted_pat is refused.
//   - A bearer row may not name the app a minted_pat row creates tokens with:
//     that app holds the token permissions, and Entra hands every bearer it
//     issues all of them.
func (s *Server) validateADOTokenModes(p *types.WorkspaceProviders) error {
	if p == nil {
		return nil
	}
	var loginClient, loginTenant string
	var hasSecret bool
	if s.cfg.ADOLoginFacts != nil {
		loginClient, loginTenant, hasSecret = s.cfg.ADOLoginFacts()
	}
	minted := map[string]int{}
	for i, row := range p.Git {
		if row.Entra == nil || row.Entra.TokenMode != types.ADOTokenModeMintedPAT {
			continue
		}
		if !hasSecret || loginClient == "" || !strings.EqualFold(row.Entra.ClientID, loginClient) ||
			!strings.EqualFold(row.Entra.TenantID, loginTenant) {
			//lint:ignore ST1005 the sentence the admin reads, as written in the approved copy; it ends as a sentence does
			return fmt.Errorf(providers400EntraS1, i)
		}
		minted[strings.ToLower(row.Entra.ClientID)] = i
	}
	for i, row := range p.Git {
		if row.Entra == nil || cmpTokenMode(row.Entra.TokenMode) != types.ADOTokenModeBearer {
			continue
		}
		if j, ok := minted[strings.ToLower(row.Entra.ClientID)]; ok {
			//lint:ignore ST1005 the sentence the admin reads, as written in the approved copy; it ends as a sentence does
			return fmt.Errorf(providers400EntraApp, i, j)
		}
	}
	return nil
}
