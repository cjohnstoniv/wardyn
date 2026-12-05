// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const adoHost = "dev.azure.com"

var (
	viaOrgADOPolicy = DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeViaOrg}}}
	adoOrigin       = CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, GrantKind: types.GrantAPIKey}
	adoViaOrgOrigin = CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, GrantKind: types.GrantAPIKey, ViaOrgOptIn: true}
)

// viaOrgADOPlan is a run with an Azure DevOps lane's injection and gate, its origins stamped, on a person's own runner.
func viaOrgADOPlan(origin CredentialOrigin, policy DeliveryPolicy) (LocalPlan, uuid.UUID) {
	grant := uuid.New()
	spec := runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{
		Injection: []runner.InjectionGrant{{GrantID: grant, Rule: egress.InjectionRule{Host: adoHost, Header: "Authorization", SecretName: types.ADOEntraAccessTokenSecret}}},
		ADOGrant:  &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{adoHost}},
		MITMHosts: []string{adoHost},
	}}
	return LocalPlan{
		Spec: spec, Delivery: policy, Trust: types.RunnerTrustPersonal, OwnerKind: types.RunnerOwnerPerson,
		Posture: &types.RunnerPosture{OS: "linux"},
		Origins: map[string]CredentialOrigin{"ProxyConfig.Injection[0]": origin, "ProxyConfig.ADOGrant": origin},
	}, grant
}

// The via_org delivery decision for a minted Azure DevOps token, one table at LocalEligibility, the planner's door: the
// switch, the runner's owner, trust class, floor and posture, and the bearer and own_pat modes.
func TestLocalEligibility_ADOViaOrgMatrix(t *testing.T) {
	requirePosture := DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeViaOrg, RequirePosture: &PostureRequirement{DiskEncrypted: true}}}}
	for _, tc := range []struct {
		name   string
		origin CredentialOrigin
		policy DeliveryPolicy
		edit   func(*LocalPlan)
		reason Reason
		detail string
	}{
		{name: "2 person's runner, switch on", origin: adoViaOrgOrigin, policy: viaOrgADOPolicy},
		{name: "2 person's runner, switch and runner_resident on", origin: CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ViaOrgOptIn: true, ResidentOptIn: true}, policy: viaOrgADOPolicy},
		{name: "3 org_cluster runner, switch on", origin: adoViaOrgOrigin, policy: viaOrgADOPolicy,
			edit: func(p *LocalPlan) { p.Trust, p.OwnerKind = types.RunnerTrustOrgCluster, types.RunnerOwnerOrg }},
		{name: "5 switch off", origin: adoOrigin, policy: viaOrgADOPolicy, reason: ReasonPlacementCredential, detail: "does not allow its tokens on runners via the organisation"},
		{name: "5 switch off, runner_resident on", origin: CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ResidentOptIn: true}, policy: viaOrgADOPolicy,
			reason: ReasonPlacementCredential, detail: "does not allow its tokens on runners via the organisation"},
		{name: "6 unknown trust class", origin: adoViaOrgOrigin, policy: viaOrgADOPolicy, edit: func(p *LocalPlan) { p.Trust = "" },
			reason: ReasonPlacementCredential, detail: "never delivered to a runner of unknown trust class"},
		{name: "7 confinement floor", origin: adoViaOrgOrigin, policy: viaOrgADOPolicy, edit: func(p *LocalPlan) { p.ConfinementFloor = types.CC3 },
			reason: ReasonRunnerPostureUnmet, detail: "floor"},
		{name: "8 require_posture met", origin: adoViaOrgOrigin, policy: requirePosture, edit: func(p *LocalPlan) { p.Posture = &types.RunnerPosture{DiskEncrypted: true} }},
		{name: "8 require_posture, runner reports none (a Kubernetes runner)", origin: adoViaOrgOrigin, policy: requirePosture, edit: func(p *LocalPlan) { p.Posture = nil },
			reason: ReasonRunnerPostureUnmet, detail: "no reported posture"},
		{name: "8 require_posture not met", origin: adoViaOrgOrigin, policy: requirePosture,
			reason: ReasonRunnerPostureUnmet, detail: "disk_encrypted"},
		{name: "11 bearer or own_pat leaves the switch off", origin: adoOrigin, policy: viaOrgADOPolicy,
			reason: ReasonPlacementCredential, detail: "or its token mode is not minted_pat"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, _ := viaOrgADOPlan(tc.origin, tc.policy)
			if tc.edit != nil {
				tc.edit(&p)
			}
			_, r := LocalEligibility(p)
			if tc.reason == "" {
				if r != nil {
					t.Fatalf("refused: %+v, want admitted", r)
				}
				return
			}
			if r == nil || r.Reason != tc.reason || !strings.Contains(r.Detail, tc.detail) {
				t.Fatalf("refusal %+v, want %s containing %q", r, tc.reason, tc.detail)
			}
		})
	}
}

// Resident is unchanged: an org runner never holds the token and a person's runner with the opt-in does.
func TestLocalEligibility_ADOResidentUnchangedByViaOrg(t *testing.T) {
	resident := DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeRunnerResident}}}
	optIn := CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ResidentOptIn: true}
	p, _ := viaOrgADOPlan(optIn, resident)
	if _, r := LocalEligibility(p); r != nil {
		t.Fatalf("resident ADO on the person's own runner: %+v, want resident admitted", r)
	}
	p.Trust, p.OwnerKind = types.RunnerTrustOrgCluster, types.RunnerOwnerOrg
	if _, r := LocalEligibility(p); r == nil || !strings.Contains(r.Detail, "runner_resident only on a person's own runner") {
		t.Fatalf("resident ADO on an org runner: %+v, want the person-owned refusal", r)
	}
	// A via_org opt-in alone does not make a resident row deliver.
	p, _ = viaOrgADOPlan(CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ViaOrgOptIn: true}, resident)
	if _, r := LocalEligibility(p); r == nil || !strings.Contains(r.Detail, "opted in to runner_resident") {
		t.Fatalf("resident with only the via_org switch: %+v, want the runner_resident opt-in refusal", r)
	}
}

// The Azure CLI sign-in's tenant follows the gate: a via_org plan is stripped of the gate and with it the key (so the proxy
// admits no Entra host), and a runner_resident plan keeps it.
func TestLocalEligibility_ADOCLITenantFollowsTheGate(t *testing.T) {
	const entra = "login.microsoftonline.com"
	t.Run("via_org", func(t *testing.T) {
		p, _ := viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
		p.Spec.ProxyConfig.ADOGrant.CLITenantID = "t"
		spec, r := LocalEligibility(p)
		if r != nil {
			t.Fatalf("refused: %+v, want admitted", r)
		}
		if spec.ProxyConfig.ADOGrant != nil {
			t.Errorf("stripped ADOGrant = %+v, want nil", spec.ProxyConfig.ADOGrant)
		}
		if slices.ContainsFunc(spec.ProxyConfig.Policy.AllowedDomains, func(d string) bool { return strings.HasPrefix(d, entra) }) {
			t.Errorf("allowed domains %v list %s", spec.ProxyConfig.Policy.AllowedDomains, entra)
		}
	})
	t.Run("resident", func(t *testing.T) {
		resident := DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeRunnerResident}}}
		p, _ := viaOrgADOPlan(CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ResidentOptIn: true}, resident)
		p.Spec.ProxyConfig.ADOGrant.CLITenantID = "t"
		spec, r := LocalEligibility(p)
		if r != nil {
			t.Fatalf("refused: %+v, want admitted", r)
		}
		if got := spec.ProxyConfig.ADOGrant; got == nil || got.CLITenantID != "t" {
			t.Errorf("ADOGrant = %+v, want CLITenantID \"t\"", got)
		}
	})
}

// The policy's doors, Validate and CheckBuildable: a global via_org row is accepted, require_posture is allowed on it, and
// a per-trust override is refused.
func TestDeliveryPolicy_ADOViaOrg(t *testing.T) {
	var none DeliveryPolicy
	if err := viaOrgADOPolicy.Validate(); err != nil {
		t.Errorf("global via_org row, Validate: %v", err)
	}
	if err := viaOrgADOPolicy.CheckBuildable(none); err != nil {
		t.Errorf("global via_org row, CheckBuildable: %v, want accepted", err)
	}
	withPosture := DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeViaOrg, RequirePosture: &PostureRequirement{MDMManaged: true}}}}
	if err := withPosture.Validate(); err != nil {
		t.Errorf("per-runner via_org opt-in, Validate: %v, want accepted", err)
	}
	if err := withPosture.CheckBuildable(none); err != nil {
		t.Errorf("per-runner via_org opt-in, CheckBuildable: %v", err)
	}
	// require_posture stays refused for a via_org row of any other class, and for a mode other than resident or ADO via_org.
	for name, p := range map[string]DeliveryPolicy{
		"api_key via_org": {Classes: map[string]ClassPolicy{ClassAPIKey: {Mode: ModeViaOrg, RequirePosture: &PostureRequirement{MDMManaged: true}}}},
		"ado refuse":      {Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeRefuse, RequirePosture: &PostureRequirement{MDMManaged: true}}}},
	} {
		if err := p.Validate(); !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("%s: %v, want ErrInvalidPolicy", name, err)
		}
	}
	// Never per trust class.
	for _, trust := range []types.RunnerTrustClass{types.RunnerTrustPersonal, types.RunnerTrustOrgCluster} {
		byTrust := DeliveryPolicy{ByTrust: map[types.RunnerTrustClass]TrustPolicy{trust: {Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeViaOrg}}}}}
		if err := byTrust.Validate(); !errors.Is(err, ErrInvalidPolicy) {
			t.Errorf("via_org under by_trust.%s: %v, want ErrInvalidPolicy", trust, err)
		}
	}
	override := DeliveryPolicy{
		Classes: viaOrgADOPolicy.Classes,
		ByTrust: map[types.RunnerTrustClass]TrustPolicy{types.RunnerTrustPersonal: {Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeRunnerResident}}}},
	}
	if err := override.Validate(); !errors.Is(err, ErrInvalidPolicy) {
		t.Errorf("an override of a global via_org row: %v, want ErrInvalidPolicy", err)
	}
}

// An Azure DevOps origin is never an eligible_grants entry delivered via_org. That holds because classify.go has no
// Brokered api_key row for the eligible_grants walk (GrantKind api_key rows are own and operator only), not because
// ViaOrgADOAdmits refuses: on an empty plan it admits, which the last assertion records so that a future Brokered
// api_key row fails here.
func TestViaOrgGrant_ADOOriginIsNeverAnEligibleGrant(t *testing.T) {
	for _, trust := range []types.RunnerTrustClass{"", types.RunnerTrustPersonal, types.RunnerTrustOrgCluster} {
		for _, o := range []CredentialOrigin{adoOrigin, adoViaOrgOrigin} {
			if ViaOrgGrant(o, viaOrgADOPolicy, trust) {
				t.Errorf("trust %q origin %+v: ViaOrgGrant true", trust, o)
			}
		}
	}
	if r := ViaOrgADOAdmits(adoViaOrgOrigin, LocalPlan{Delivery: viaOrgADOPolicy, Trust: types.RunnerTrustPersonal}, "x"); r != nil {
		t.Errorf("ViaOrgADOAdmits on an empty plan with the switch on refused: %+v", r)
	}
	if ViaOrgGrant(adoViaOrgOrigin, viaOrgADOPolicy, types.RunnerTrustPersonal) {
		t.Error("ViaOrgGrant true for an ADO origin on an empty plan with the switch on")
	}
}

// An own-PAT injection on the gate's host beside a via_org gate would lose its gate when the laptop copy drops the
// gate, so the plan is refused naming the mixed delivery.
func TestLocalEligibility_ADOMixedDeliveryRefuses(t *testing.T) {
	p, _ := viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
	own := CredentialOrigin{Class: ClassOwn, Delivery: ClassAPIKey, GrantKind: types.GrantAPIKey, Stored: true, OwnNamespace: true, OwnerOnly: true}
	p.Origins["ProxyConfig.Injection[0]"] = own
	_, r := LocalEligibility(p)
	if r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.Injection[0]" || !strings.Contains(r.Detail, "mixed Azure DevOps delivery") {
		t.Fatalf("refusal %+v, want the mixed-delivery refusal at the injection", r)
	}
	// An own injection on another host is not on the gate's hosts: admitted.
	p, _ = viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
	p.Spec.ProxyConfig.Injection = append(p.Spec.ProxyConfig.Injection, runner.InjectionGrant{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "api.other.example", Header: "Authorization", SecretName: "mine"}})
	p.Origins["ProxyConfig.Injection[1]"] = own
	if _, r := LocalEligibility(p); r != nil {
		t.Fatalf("own injection on another host: %+v, want admitted", r)
	}
}

// A git PAT grant on the gate's host is served by the runner's own broker lane, never the organisation's gate, so it is
// refused beside a via_org gate however the host is spelled; the proxy keys its host tables with spaces trimmed.
func TestLocalEligibility_ADOMixedDeliveryRefusesAGitPATGrantOnTheGateHost(t *testing.T) {
	own := CredentialOrigin{Class: ClassOwn, Delivery: ClassGitPATBroker, Stored: true, OwnNamespace: true, OwnerOnly: true}
	for _, key := range []string{adoHost, " Dev.Azure.Com ", "dev.azure.com."} {
		p, _ := viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
		p.Spec.ProxyConfig.PATGrants = map[string]proxy.PATGrant{key: {}}
		p.Origins["ProxyConfig.PATGrants["+key+"]"] = own
		_, r := LocalEligibility(p)
		if r == nil || r.Reason != ReasonPlacementCredential || r.Field != "ProxyConfig.PATGrants["+key+"]" || !strings.Contains(r.Detail, "mixed Azure DevOps delivery") {
			t.Errorf("PATGrants key %q: refusal %+v, want the mixed-delivery refusal at the grant", key, r)
		}
	}
	// A grant on another host is not on the gate's hosts, and with no via_org gate the grant is not mixed with anything.
	p, _ := viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
	p.Spec.ProxyConfig.PATGrants = map[string]proxy.PATGrant{"git.example": {}}
	p.Origins["ProxyConfig.PATGrants[git.example]"] = own
	if _, r := LocalEligibility(p); r != nil && strings.Contains(r.Detail, "mixed Azure DevOps delivery") {
		t.Errorf("a PAT grant on another host: %+v, want no mixed-delivery refusal", r)
	}
	// An injection spelled with spaces and capitals is the gate's host too.
	p, _ = viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
	p.Spec.ProxyConfig.Injection = append(p.Spec.ProxyConfig.Injection, runner.InjectionGrant{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: " DEV.azure.com ", Header: "Authorization", SecretName: "mine"}})
	p.Origins["ProxyConfig.Injection[1]"] = CredentialOrigin{Class: ClassOwn, Delivery: ClassAPIKey, GrantKind: types.GrantAPIKey, Stored: true, OwnNamespace: true, OwnerOnly: true}
	if _, r := LocalEligibility(p); r == nil || r.Field != "ProxyConfig.Injection[1]" || !strings.Contains(r.Detail, "mixed Azure DevOps delivery") {
		t.Errorf("an injection on a padded spelling of the gate host: %+v, want the mixed-delivery refusal", r)
	}
}

// The laptop copy of a via_org ADO plan carries a route per host and no gate or token rule; a resident plan is unchanged.
func TestLocalCopy_ADOViaOrgCarriesRoutesOnly(t *testing.T) {
	p, grant := viaOrgADOPlan(adoViaOrgOrigin, viaOrgADOPolicy)
	out, r := LocalEligibility(p)
	if r != nil {
		t.Fatalf("refused: %+v", r)
	}
	pc := out.ProxyConfig
	if pc.ADOGrant != nil {
		t.Errorf("laptop copy keeps the gate: %+v", pc.ADOGrant)
	}
	if slices.ContainsFunc(pc.Injection, func(in runner.InjectionGrant) bool { return in.Rule.SecretName == types.ADOEntraAccessTokenSecret }) {
		t.Errorf("laptop copy keeps the token injection: %+v", pc.Injection)
	}
	if want := []proxy.ViaOrgRoute{{GrantID: grant, Host: adoHost}}; !slices.Equal(pc.ViaOrgRoutes, want) {
		t.Errorf("routes = %+v, want %+v", pc.ViaOrgRoutes, want)
	}
	if !slices.Contains(pc.MITMHosts, adoHost) {
		t.Errorf("MITMHosts = %v, want %s", pc.MITMHosts, adoHost)
	}
	if p.Spec.ProxyConfig.ADOGrant == nil || len(p.Spec.ProxyConfig.Injection) != 1 {
		t.Error("the strip changed the caller's spec")
	}

	resident := DeliveryPolicy{Classes: map[string]ClassPolicy{ClassADOMintedPAT: {Mode: ModeRunnerResident}}}
	rp, _ := viaOrgADOPlan(CredentialOrigin{Class: ClassBrokered, Delivery: ClassADOMintedPAT, ResidentOptIn: true}, resident)
	rout, r := LocalEligibility(rp)
	if r != nil {
		t.Fatalf("resident refused: %+v", r)
	}
	if rout.ProxyConfig.ADOGrant == nil || len(rout.ProxyConfig.Injection) != 1 || len(rout.ProxyConfig.ViaOrgRoutes) != 0 {
		t.Errorf("a resident plan's spec changed: %+v", rout.ProxyConfig)
	}
}
