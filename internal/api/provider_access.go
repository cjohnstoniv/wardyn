// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// provider_access.go grades every model provider a person is granted (MP-12).
// It reuses modelaccess.go's vocabulary and its Bedrock/subscription
// dispatch siblings' scope and read helpers (provider_bedrock.go,
// provider_subscription.go) rather than re-deriving them, so a state here and
// the refusal dispatch gives for the same credential can never disagree.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The action sentences provider_access composes for
// the kinds modelaccess.go's AWS-only vocabulary does not already cover.
const (
	providerAccessAddKeyAction   = "Add your key"
	providerAccessAddTokenAction = "Add your token"
	providerAccessSignInClaude   = "Sign in to Claude"
	providerAccessSignInAzure    = "Sign in to Azure"
	// providerAccessAzureEndedAction: the stored Azure sign-in's renewal was
	// refused in a way only a person present can clear.
	providerAccessAzureEndedAction = "Your Azure sign-in has ended — sign in again."
	// providerAccessClaudeAgingAction mirrors the Getting-started aging line
	// (multi-provider-design.md 5.4, row C10) byte for byte, since the console
	// may render it verbatim like every other composed action.
	providerAccessClaudeAgingAction = "Your Claude sign-in is over 11 months old and may stop working — sign in again."
	// providerAccessPortalAction: a live session from another AWS access
	// portal than the provider names. Names no URL — the row carries none.
	providerAccessPortalAction = "Your stored AWS session is from a different AWS access portal than this provider uses — sign in again."
)

// SetupProviderAccess is one provider's connection state for the caller — the
// wire shape provider_access: [{provider, state, action, deadline}] the design
// names: a provider id, one of modelaccess.go's five states, an
// already-composed sentence, and (only when the state names one) a deadline
// instant. No secret name or start URL. NewDestination is the already-disclosed host. The one place a pinned
// account and role appear is the pin-mismatch action, which names both pairs
// to the caller — members included — because they must pick the pinned pair
// when they sign in again.
//
// SourceRunID is the sign-in run whose capture the caller's stored credential
// for this provider is (#993): stamped server-side from that run's own token
// when the capture lands (ssotoken.go, provider_signin.go), read from the
// caller's own provider-scoped store, so the console confirms THIS sign-in
// from the credential itself rather than from its best-effort audit row.
// Absent for a kind with no sign-in (a typed key) and for no capture.
//
// AddedAt and LastUsedAt are the caller's own stored credential's metadata
// (CS-6), absent when none is stored.
type SetupProviderAccess struct {
	Provider    string     `json:"provider"`
	State       string     `json:"state"`
	Action      string     `json:"action,omitempty"`
	Deadline    string     `json:"deadline,omitempty"`
	SourceRunID string     `json:"source_run_id,omitempty"`
	AddedAt     *time.Time `json:"added_at,omitempty"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
	// SignedInAt is when the person last signed in to an endpoint that signs people in (the capture's own time).
	// Unlike AddedAt, which a replaced credential keeps, it moves on every sign-in, and never on a renewal, so a
	// console can tell a sign-in it just started from the one it began with.
	SignedInAt     *time.Time `json:"signed_in_at,omitempty"`
	Cause          string     `json:"cause,omitempty"`
	ChangedAt      *time.Time `json:"changed_at,omitempty"`
	NewDestination string     `json:"new_destination,omitempty"`
}

// setupModelProviderState is handleSetupStatus's one call site for
// SetupStatus.ModelProviders, its ProviderAccess sibling and the checklist rows
// graded from it: each is derived from the one before, so bundling them keeps
// the handler to one statement (its own funlen ratchet, setup.go's doc comment).
func (s *Server) setupModelProviderState(ctx context.Context, sc types.SiteConfig, owner string) ([]SetupModelProvider, []SetupProviderAccess, []SetupCheck) {
	// Only the providers this caller may run on ("Available to", capModelProvider).
	// Filtered here, at the carrier, not in setupModelProviders: the sign-in and
	// credential doors read that too and answer an ungranted provider themselves.
	mp := capVisible(ctx, s, capModelProvider, s.setupModelProviders(ctx, sc), func(p SetupModelProvider) string { return p.ID })
	access := s.setupProviderAccess(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), sc, mp, owner)
	defaultFor := map[string][]string{}
	for _, sp := range mp {
		defaultFor[sp.ID] = sp.DefaultFor
	}
	checks := make([]SetupCheck, 0, len(access))
	for _, a := range access {
		p, _ := modelProviderByID(sc.ModelProviders, a.Provider)
		checks = append(checks, providerAccessCheck(p, a, len(defaultFor[a.Provider]) > 0))
	}
	checks = append(checks, s.awsSigV4FallbackChecks(sc, mp)...)
	checks = append(checks, s.awsSigV4RefusedRunnerChecks(ctx, sc, mp)...)
	checks = append(checks, s.serviceGrantSecretExpiryChecks(ctx, sc, mp)...)
	return mp, access, append(checks, s.scrubRefusedRunnerChecks(ctx)...)
}

// awsSigV4FallbackChecks warn, with WARDYN_AWS_SIGV4_AT_PROXY on, of each AWS sign-in provider in mp
// whose lane the proxy does not re-sign, and why: those runs still get role credentials in the
// sandbox. Advisory: the decision is dispatch's own (awsSigV4Lane), taken again for each run.
func (s *Server) awsSigV4FallbackChecks(sc types.SiteConfig, mp []SetupModelProvider) []SetupCheck {
	var checks []SetupCheck
	for _, sp := range mp {
		p, ok := modelProviderByID(sc.ModelProviders, sp.ID)
		if !ok || p.Kind != types.ModelProviderBedrockSSO {
			continue
		}
		if _, why := s.awsSigV4Lane(providerBedrockHosts(p)); why.Code != "" && why.Code != awsSigV4WhyOff {
			detail := "Runs on this provider are not signed at the proxy, so their AWS role credentials enter the sandbox: " + why.String() + "."
			if len(s.cfg.AWSSigV4Required) > 0 {
				placements := make([]string, len(s.cfg.AWSSigV4Required))
				for i, pl := range s.cfg.AWSSigV4Required {
					placements[i] = string(pl)
				}
				detail = "Runs on this provider are REFUSED on the placements " + strings.Join(placements, ", ") + " (WARDYN_AWS_SIGV4_REQUIRED), because they are not signed at the proxy: " + why.String() + "."
			}
			checks = append(checks, SetupCheck{ID: "aws_sigv4_fallback:" + sp.ID, Label: "AWS signing at the proxy: " + cmp.Or(p.Name, sp.ID),
				Status: "warn", Detail: detail})
		}
	}
	return checks
}

// awsSigV4RefusedRunnerChecks warn, with an AWS sign-in provider in mp whose lane the proxy re-signs
// (WARDYN_AWS_SIGV4_AT_PROXY on), of each claimed runner connected to this replica whose caps do not
// name aws_sigv4: its wardyn-runnerd cannot re-sign, so the remote substrate refuses those runs' create
// there. One row per runner; setup shows the checklist to an operator only (redactSetupStatusForUser).
// Advisory, as awsSigV4FallbackChecks is: a runner not connected here is not graded, and a store that
// cannot be read leaves the rows out.
func (s *Server) awsSigV4RefusedRunnerChecks(ctx context.Context, sc types.SiteConfig, mp []SetupModelProvider) []SetupCheck {
	resigned := slices.ContainsFunc(mp, func(sp SetupModelProvider) bool {
		p, ok := modelProviderByID(sc.ModelProviders, sp.ID)
		if !ok || p.Kind != types.ModelProviderBedrockSSO {
			return false
		}
		_, why := s.awsSigV4Lane(providerBedrockHosts(p))
		return why.Code == ""
	})
	if !resigned {
		return nil
	}
	var checks []SetupCheck
	for _, r := range s.connectedRunnersWithout(ctx, runnerwire.ProxySettingAWSSigV4) {
		name := cmp.Or(r.Name, r.ID.String())
		checks = append(checks, SetupCheck{ID: "aws_sigv4_refused:" + r.ID.String(), Label: "AWS signing at the proxy: " + name, Status: "warn",
			Detail: "Runs on " + name + " are REFUSED while WARDYN_AWS_SIGV4_AT_PROXY is on: its wardyn-runnerd is too old to sign AWS requests at its proxy.",
			Fix:    "Upgrade wardyn-runnerd on that computer to 0.10 or later."})
	}
	return checks
}

// scrubRefusedRunnerChecks warn, with WARDYN_PROXY_RESPONSE_SCRUB on, of each claimed runner connected to this
// replica whose caps do not name scrub_responses: the remote substrate refuses there every run whose proxy holds a
// credential the organisation knows of, which is most runs, since a model credential counts, and starts the rest
// without the scrub (scrubResponsesFor). One row per runner, advisory and operator-only, as
// awsSigV4RefusedRunnerChecks.
func (s *Server) scrubRefusedRunnerChecks(ctx context.Context) []SetupCheck {
	if !s.cfg.ScrubProxyResponses {
		return nil
	}
	var checks []SetupCheck
	for _, r := range s.connectedRunnersWithout(ctx, runnerwire.ProxySettingScrubResponses) {
		name := cmp.Or(r.Name, r.ID.String())
		checks = append(checks, SetupCheck{ID: "scrub_refused:" + r.ID.String(), Label: "Response scrub: " + name, Status: "warn",
			Detail: "Runs with a credential the organisation adds, which is most runs since a model credential counts, are REFUSED on " + name +
				" while WARDYN_PROXY_RESPONSE_SCRUB is on: its wardyn-runnerd is too old to scrub responses at its proxy. Other runs start there unscrubbed.",
			Fix: "Upgrade wardyn-runnerd on that computer to 0.10 or later. Setting WARDYN_PROXY_RESPONSE_SCRUB=false helps only new runs and" +
				" revives of runs stored without the scrub; a run already stored with it is still refused there until the upgrade."})
	}
	return checks
}

// connectedRunnersWithout is each claimed runner connected to this replica whose caps do not name the run proxy
// setting. A runner not connected here is left out, and so is every runner when the store cannot be read.
func (s *Server) connectedRunnersWithout(ctx context.Context, setting string) []types.Runner {
	rs, ok := s.cfg.Store.(store.RunnerStore)
	if !ok {
		return nil
	}
	runners, err := rs.ListRunners(ctx)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: setup status: list runners", slog.Any("err", err))
		return nil
	}
	var out []types.Runner
	for _, r := range runners {
		if r.State != types.RunnerClaimed {
			continue
		}
		caps, connected := s.runnerLastCaps(r.ID)
		if !connected || slices.Contains(caps.ProxySettings, setting) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// The checklist copy for the per-provider rows.
// %s is the credential's noun (providerCredentialNoun).
const (
	providerAccessLiveDetail     = "Your %s for this provider is connected; runs on it use your own credential."
	providerAccessExpiringDetail = "Your %s for this provider may stop working soon; runs on it fail once it does."
	providerAccessExpiredDetail  = "Your %s for this provider can no longer be used, so runs on it are refused until you sign in again."
	providerAccessMissingDetail  = "No %s is available for this provider, so runs on it are refused until you connect one."
	// providerAccessMechanismDetail: the shared admin token under OIDC.
	providerAccessMechanismDetail = "This request arrived on the shared admin token, which owns no model credential — a person's own console session answers this row."
	// providerAccessLLMLiveDetail: %s = the provider ids this caller can run on.
	providerAccessLLMLiveDetail    = "Model providers you can run on now: %s."
	providerAccessLLMMissingDetail = "Model providers are configured, but you have no working credential for any of them — agent-harness runs will be refused until you connect one."
	providerAccessLLMMissingFix    = "Connect your own credential on a provider's row below (Settings → Model providers)."
)

// providerAccessCheck is awsSSOCredentialRow and llmProviderCheck's per_user
// arm generalised per provider (MP-12): one checklist row per provider_access
// row, in the checklist's grammar. Its fix is the provider_access action
// verbatim, so the checklist and the member's own console never disagree about
// one credential. Graded through the caller's own credential, so never
// Blocking (SetupCheck's doc). isDefault is whether this provider is the
// roster default for at least one of the caller's harnesses (5.4): an
// unconnected NON-default provider is not an alarm, since nothing routes to
// it unless the caller chooses it themselves.
func providerAccessCheck(p types.ModelProvider, a SetupProviderAccess, isDefault bool) SetupCheck {
	chk := SetupCheck{ID: "llm_provider:" + a.Provider, Label: "LLM access: " + cmp.Or(p.Name, a.Provider), Fix: a.Action}
	noun := providerCredentialNoun(p.Kind)
	switch a.State {
	case modelAccessLive:
		chk.Status, chk.Detail = "ok", fmt.Sprintf(providerAccessLiveDetail, noun)
	case modelAccessExpiring:
		chk.Status, chk.Detail = "warn", fmt.Sprintf(providerAccessExpiringDetail, noun)
	case modelAccessExpiredSignin:
		chk.Status, chk.Detail = "warn", fmt.Sprintf(providerAccessExpiredDetail, noun)
	case modelAccessNotApplicable:
		chk.Status, chk.Detail, chk.Fix = "info", providerAccessMechanismDetail, bedrockMechanismFix
	default:
		chk.Status, chk.Detail = "warn", fmt.Sprintf(providerAccessMissingDetail, noun)
		if a.Cause == "store_unreadable" {
			chk.Detail = providerAccessRecheck
		}
		if !isDefault {
			chk.Status = "info"
		}
	}
	return chk
}

// providerCredentialNoun names what a person holds for a provider kind.
func providerCredentialNoun(k types.ModelProviderKind) string {
	switch k {
	case types.ModelProviderBedrockSSO:
		return "AWS sign-in"
	case types.ModelProviderAnthropicSubscription:
		return "Claude sign-in"
	case types.ModelProviderAzureFoundry:
		return "Azure sign-in" // pending F1649-P3
	case types.ModelProviderCustomEndpoint, types.ModelProviderLocalModel:
		return "token"
	default:
		return "API key"
	}
}

// providerAccessLLMCheck is llmProviderCheck's provider-block arm: with no
// legacy signal, the LLM access row answers from the caller's own
// provider_access rows rather than saying nothing is configured beside a list
// that names providers. ok=false with no granted provider.
func providerAccessLLMCheck(access []SetupProviderAccess) (SetupCheck, bool) {
	if len(access) == 0 {
		return SetupCheck{}, false
	}
	chk := SetupCheck{ID: "llm_provider", Label: "LLM access", Status: "warn",
		Detail: providerAccessLLMMissingDetail, Fix: providerAccessLLMMissingFix}
	var usable []string
	for _, a := range access {
		if a.State == modelAccessLive || a.State == modelAccessExpiring {
			usable = append(usable, a.Provider)
		}
	}
	switch {
	case len(usable) > 0:
		chk.Status, chk.Detail, chk.Fix = "ok", fmt.Sprintf(providerAccessLLMLiveDetail, strings.Join(usable, ", ")), ""
	case access[0].State == modelAccessNotApplicable: // per caller, so every row agrees
		chk.Status, chk.Detail, chk.Fix = "info", providerAccessMechanismDetail, bedrockMechanismFix
	}
	return chk, true
}

// setupProviderAccess is SetupStatus.ProviderAccess: one row per provider in
// providers (already filtered to this caller's launchable harnesses by
// setupModelProviders), graded against the caller's OWN credential for it.
// A disabled provider gets no row: dispatch refuses it outright (mp.Disabled,
// provider_subscription.go/provider_bedrock.go), so grading it live or warn
// would tell the caller connecting/reconnecting a credential helps when it
// cannot. nil with no provider block, same as its input.
func (s *Server) setupProviderAccess(ctx context.Context, sc types.SiteConfig, providers []SetupModelProvider, owner string) []SetupProviderAccess {
	if len(providers) == 0 {
		return nil
	}
	out := make([]SetupProviderAccess, 0, len(providers))
	for _, sp := range providers {
		if sp.Disabled {
			continue
		}
		p, ok := modelProviderByID(sc.ModelProviders, sp.ID)
		if !ok {
			continue
		}
		out = append(out, s.providerAccessFor(ctx, p, owner))
	}
	s.attachOwnCredentialMeta(ctx, sc, out, owner)
	return out
}

// providerAccessMechanism reports whether owner is the shared admin bearer
// token rather than a person — no credential of its own to grade for ANY
// provider kind, mirroring credentialOwner's / perPersonSubscriptionPosture's
// refusal for the write doors this state describes the read side of.
func (s *Server) providerAccessMechanism(owner string) bool {
	return owner == "" || (s.cfg.OIDC != nil && owner == adminTokenPrincipal)
}

// providerAccessFor grades one provider for owner. Every read is owner's own
// namespace only (ownSecret, readAWSSSOBlob under a per-user scope) — never
// the operator's — the same strict discipline dispatch itself applies before
// it ever wires a credential onto a run.
func (s *Server) providerAccessFor(ctx context.Context, p types.ModelProvider, owner string) SetupProviderAccess {
	row := SetupProviderAccess{Provider: p.ID}
	if s.providerAccessMechanism(owner) {
		row.State = modelAccessNotApplicable
		return row
	}
	switch p.Kind {
	case types.ModelProviderBedrockSSO:
		s.gradeProviderBedrockSSO(ctx, &row, p, owner)
	case types.ModelProviderAnthropicSubscription:
		s.gradeProviderSubscription(ctx, &row, p, owner)
	case types.ModelProviderAzureFoundry:
		s.gradeProviderAzureFoundry(ctx, &row, p, owner)
	case types.ModelProviderCustomEndpoint:
		if serviceGrantAppliesTo(p, owner) && serviceGrantListed(p.OIDC.ServiceGrant, owner) {
			s.gradeProviderServiceGrant(ctx, &row, p)
		} else if p.OIDC != nil {
			s.gradeProviderEndpointOIDC(ctx, &row, p, owner)
		} else {
			s.gradeProviderKey(ctx, &row, p, owner)
		}
	default:
		// Every other closed kind is a typed key or token: providerTypedKinds
		// (model_provider_credentials.go) — anthropic_api_key, openai_api_key,
		// bedrock_bearer, custom_endpoint, local_model — all stored under the one -key name
		// and graded by presence alone. "No key probe" (the design's own
		// words): dispatch is what finds out a stored key no longer works.
		s.gradeProviderKey(ctx, &row, p, owner)
	}
	s.missingProviderCause(ctx, &row, p, owner)
	return row
}

// gradeProviderKey grades a typed-key/token provider: stored -> live, absent
// -> not_configured. custom_endpoint says "token" throughout (5.4/5.6's own
// copy), every other typed kind says "key".
func (s *Server) gradeProviderKey(ctx context.Context, row *SetupProviderAccess, p types.ModelProvider, owner string) {
	if providerTakesNoCredential(p) { // nothing to connect: the provider serves everyone it is granted to
		row.State = modelAccessLive
		return
	}
	raw, found, err := s.ownSecret(ctx, owner, providerSecretName(p.UID, providerKeyPart))
	if err != nil {
		unreadableProvider(row)
		return
	}
	live := found && len(raw) > 0
	addAction := providerAccessAddKeyAction
	if p.Kind == types.ModelProviderCustomEndpoint || p.Kind == types.ModelProviderLocalModel {
		addAction = providerAccessAddTokenAction
	}
	if live {
		row.State = modelAccessLive
		return
	}
	row.State = modelAccessNotConfigured
	row.Action = addAction
}

// gradeProviderAzureFoundry grades a per-person Azure sign-in from the
// person's own sealed -entra part, never the -key part: absent -> not_configured,
// present -> live, present with a recorded end (adoEntraBlob.DeadAt, set when a
// renewal met a refusal only a person present clears) -> expired_signin. A dead
// refresh token is deleted by the redeem path, so it reads not_configured.
func (s *Server) gradeProviderAzureFoundry(ctx context.Context, row *SetupProviderAccess, p types.ModelProvider, owner string) {
	raw, found, err := s.ownSecret(ctx, owner, providerSecretName(p.UID, providerEntraPart))
	if err != nil {
		unreadableProvider(row)
		return
	}
	if !found || len(raw) == 0 {
		row.State = modelAccessNotConfigured
		row.Action = providerAccessSignInAzure
		return
	}
	var blob adoEntraBlob
	if json.Unmarshal(raw, &blob) == nil && blob.signInEnded() {
		row.State = modelAccessExpiredSignin
		row.Action = providerAccessAzureEndedAction
		return
	}
	row.State = modelAccessLive
}

// gradeProviderSubscription grades a per-person Claude subscription: absent ->
// not_configured, present -> live unless its capture has crossed
// harnessTokenAging, a conservative age heuristic (no machine-readable expiry
// on a setup-token).
func (s *Server) gradeProviderSubscription(ctx context.Context, row *SetupProviderAccess, p types.ModelProvider, owner string) {
	raw, found, err := s.ownSecret(ctx, owner, providerSecretName(p.UID, providerOAuthPart))
	if err != nil {
		unreadableProvider(row)
		return
	}
	var blob managedCredBlob
	if found && json.Unmarshal(raw, &blob) == nil && blob.Token != "" {
		row.SourceRunID = blob.SourceRunID
		if s.cfg.Now().UTC().Sub(blob.CapturedAt) > harnessTokenAging {
			row.State = modelAccessExpiring
			row.Action = providerAccessClaudeAgingAction
			return
		}
		row.State = modelAccessLive
		return
	}
	row.State = modelAccessNotConfigured
	row.Action = providerAccessSignInClaude
}

// gradeProviderBedrockSSO grades a captured AWS SSO session against a Bedrock
// SSO provider, reusing awsSSOCredentialState/modelAccessAction/
// modelAccessDeadline — modelaccess.go's own vocabulary — over the
// provider-scoped read providerBedrockRefusal already reads from at dispatch.
// A session the provider's own account/role pin, access portal or region no
// longer allows grades expired_signin: a live,
// renewable session for the WRONG identity is not "live" from this person's
// seat, and dispatch would refuse it (mpBRPinned) the instant they tried.
func (s *Server) gradeProviderBedrockSSO(ctx context.Context, row *SetupProviderAccess, p types.ModelProvider, owner string) {
	scope := chosenProvider{provider: p, owner: owner}.awsScope()
	blob, found, err := s.readAWSSSOBlob(ctx, scope)
	var syntax *json.SyntaxError
	var shape *json.UnmarshalTypeError
	if err != nil && !errors.As(err, &syntax) && !errors.As(err, &shape) {
		unreadableProvider(row)
		return
	}
	if found {
		row.SourceRunID = blob.SourceRunID
	}
	now := s.cfg.Now().UTC()
	spent := s.awsSSOTokenSpentFor(blob)
	_, refused := s.awsSSORefusedFor(blob)
	skew := s.awsSSOTuning().Skew
	row.State = awsSSOCredentialState(blob, found, spent, refused, now, skew)
	row.Deadline = modelAccessDeadline(blob, found, spent, refused, now, skew)
	row.Action = modelAccessAction(row.State, row.Deadline)
	if !found || p.Bedrock == nil {
		return
	}
	if stored, pinned, mismatch := providerPinContradiction(p, awsSSOPin{AccountID: blob.AccountID, RoleName: blob.RoleName}); mismatch {
		row.State = modelAccessExpiredSignin
		row.Deadline = ""
		row.Action = fmt.Sprintf(modelAccessPinContradictedAction, stored.AccountID, stored.RoleName, pinned.AccountID, pinned.RoleName)
		return
	}
	// Dispatch's next refusal after the pin (mpBRPortal): a session captured
	// against another access portal — reachable whenever an admin edits the
	// provider's portal, which rule 8 does not purge on.
	if !sameStartURL(blob.StartURL, p.Bedrock.SSOStartURL) {
		row.State = modelAccessExpiredSignin
		row.Deadline = ""
		row.Action = providerAccessPortalAction
		return
	}
	// And after the portal, dispatch's refusal of a session for another region than the
	// provider's (mpBRNotSignedIn), which no sign-in stores: only a new sign-in serves. A
	// provider with no region is refused for that instead, which no sign-in repairs.
	if p.Bedrock.Region != "" && blob.Region != p.Bedrock.Region {
		row.State = modelAccessExpiredSignin
		row.Deadline = ""
		row.Action = modelAccessSignInAction
	}
}

// providerPinContradiction reports a stored session whose account/role the
// provider's pin no longer allows: the pin a bedrock_sso provider names is ON
// THE PROVIDER RECORD (BedrockSettings.SSOAccountID/SSORoleName).
func providerPinContradiction(p types.ModelProvider, stored awsSSOPin) (awsSSOPin, awsSSOPin, bool) {
	if !stored.set() || p.Bedrock == nil {
		return awsSSOPin{}, awsSSOPin{}, false
	}
	pinned := awsSSOPin{AccountID: p.Bedrock.SSOAccountID, RoleName: p.Bedrock.SSORoleName}
	if !pinned.set() || stored == pinned {
		return awsSSOPin{}, awsSSOPin{}, false
	}
	return stored, pinned, true
}
