// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// enforcedConfinement is the PURE confinement math both the launch path and the preflight
// dry-run run: the requested class when set (never WEAKER than the policy minimum), else the
// STRONGEST advertised class that meets the minimum (strongestAdvertisedAtOrAbove), unless the
// organisation's default barrier is at or above it and advertised (defaultBarrier); then the
// BLAST-RADIUS floor. advertised is passed IN, so the function stays pure (no runner, no
// context) and preflight shares it verbatim (TestPreflightMirrorsLaunchGates); nil leaves the
// default at the policy minimum. The floor is defense-in-depth for EVERY run (wizard and direct
// API): powerful credentials (write-capable, or third-party or production api_key) MUST run in
// the strongest sandbox; a host without CC3 fails closed at the caller's capability check
// (invariant 5). It writes no HTTP: the error text IS the 422 body both callers send. source:
// who chose a defaulted class.
func enforcedConfinement(spec types.RunPolicySpec, reqCC types.ConfinementClass, advertised []types.ConfinementClass, org types.ConfinementClass, baseline composer.Baseline) (enforced types.ConfinementClass, source runnerpool.BarrierDefaultSource, err error) {
	enforced, source, _, err = resolveConfinement(spec, reqCC, advertised, org, baseline)
	return enforced, source, err
}

// resolveConfinement is enforcedConfinement's body; raised says the blast-radius floor lifted the class
// to CC3, which Review reports (confinement_raise_cause).
func resolveConfinement(spec types.RunPolicySpec, reqCC types.ConfinementClass, advertised []types.ConfinementClass, org types.ConfinementClass, baseline composer.Baseline) (enforced types.ConfinementClass, source runnerpool.BarrierDefaultSource, raised bool, err error) {
	if reqCC != "" {
		if !confinementGE(reqCC, spec.MinConfinementClass) {
			return "", "", false, fmt.Errorf("confinement_class %s is weaker than the policy minimum %s",
				reqCC, spec.MinConfinementClass)
		}
		enforced = reqCC
	} else {
		enforced, source = defaultBarrier(advertised, spec.MinConfinementClass, org)
	}
	if composer.RequiredConfinementFloor(spec, baseline) == types.CC3 && !confinementGE(enforced, types.CC3) {
		enforced, raised = types.CC3, true
		if source != "" {
			source = runnerpool.BarrierDefaultServer
		}
	}
	return enforced, source, raised, nil
}

// blastRadiusRaiseCause is Review's confinement_raise_cause: blast_radius_floor when the floor lifted the
// class to CC3, else empty.
func blastRadiusRaiseCause(raised bool) string {
	if raised {
		return "blast_radius_floor"
	}
	return ""
}

// blastRadiusRaiseWarning is the sentence Review shows beside that cause; none when the floor raised nothing.
func blastRadiusRaiseWarning(raised bool) []string {
	if !raised {
		return nil
	}
	return []string{"Raised to CC3 by the blast-radius floor: this run holds a write-capable grant or an API key for a host outside the baseline."}
}

// strongestRaise is how a strongest_offered profile raises a run's class (raiseToStrongest).
type strongestRaise struct {
	// on: the profile sets confinement_floors.strongest_offered.
	on bool
	// vm: the run is a virtual machine whose own boundary counts here (vmBoundaryCounts).
	vm bool
	// interactive: the run opens a shell, which an exec-less runtime has none of.
	interactive bool
	// limits are the run's pool's: only a barrier they allow is raised to. Nil allows every class.
	limits *types.RunnerPoolLimits
}

// allows reports whether the run's pool allows barrier c.
func (r strongestRaise) allows(c types.ConfinementClass) bool {
	return r.limits == nil || r.limits.AllowsBarrier(c)
}

// raiseToStrongest is a strongest_offered profile's class: CC3 for a virtual machine run whose pool allows CC3 (its
// own boundary), else the strongest class at or above class among offered that the pool allows and, for an
// interactive run, execLess does not name; class itself when none is. It also says whether that raised the class.
func raiseToStrongest(class types.ConfinementClass, offered, execLess []types.ConfinementClass, r strongestRaise) (types.ConfinementClass, bool) {
	if !r.on || class == "" {
		return class, false
	}
	if r.vm && r.allows(types.CC3) {
		return types.CC3, class != types.CC3
	}
	var offer []types.ConfinementClass
	for _, c := range offered {
		if r.allows(c) && (!r.interactive || !slices.Contains(execLess, c)) {
			offer = append(offer, c)
		}
	}
	best := strongestAdvertisedAtOrAbove(offer, class)
	return best, best != class
}

// raiseResolved is raiseToStrongest for a resolved class and who chose it: a defaulted class it raises becomes the
// server's choice.
func raiseResolved(class types.ConfinementClass, source runnerpool.BarrierDefaultSource, offered, execLess []types.ConfinementClass, r strongestRaise) (types.ConfinementClass, runnerpool.BarrierDefaultSource, bool) {
	class, raised := raiseToStrongest(class, offered, execLess, r)
	if raised && source != "" {
		source = runnerpool.BarrierDefaultServer
	}
	return class, source, raised
}

// strongestRaised is the class a profile's strongest_offered raised a run to (raiseToStrongest), "" when it raised
// nothing.
type strongestRaised types.ConfinementClass

// raisedTo is the strongestRaised of a run whose class ended at class: class when strongest_offered raised it.
func raisedTo(class types.ConfinementClass, raised bool) strongestRaised {
	if raised {
		return strongestRaised(class)
	}
	return ""
}

// by is the confinement_floors names behind the run's class for run.create's confinement_raised_by: the traits by,
// and strongest_offered when that raised the class.
func (r strongestRaised) by(by []string) []string {
	if r != "" {
		return append(by, "strongest_offered")
	}
	return by
}

// warning is by for Review's confinementRaisedWarning: when strongest_offered raised the class, the sentence names
// the class it raised the run to.
func (r strongestRaised) warning(class types.ConfinementClass, by []string) (types.ConfinementClass, []string) {
	if r != "" {
		class = types.ConfinementClass(r)
	}
	return class, r.by(by)
}

// stampConfinementDefault records on run.create who chose the class of a launch that named none: the
// organisation's default barrier or the server's strongest-offered rule. A launch that named a class
// carries nothing, as confinement_source already says so.
func stampConfinementDefault(data map[string]any, reqCC types.ConfinementClass, source runnerpool.BarrierDefaultSource) {
	if reqCC == "" && source != "" {
		data["confinement_default"] = source
	}
}

// credentialConfinementBelowFloor is the ONE value the run.create audit row's
// credential_confinement field carries today — a closed vocabulary, like
// confinement_source's requested/defaulted, so an incident review can GROUP on
// it instead of parsing free text. Absent (field omitted) covers everything
// else: no SSO-delivered credential, or one whose enforced confinement already
// meets CC3.
const credentialConfinementBelowFloor = "below_floor"

// credentialConfinementAdvisory is the WARN-never-refuse counterpart to the blast-radius floor
// above (#150). A stored AWS SSO credential is delivered at DISPATCH, after enforcedConfinement
// resolved the class, so composer.RequiredConfinementFloor never sees it; folding it in there
// would change ENFORCEMENT. Silence would leave a run holding a captured AWS identity under a
// class nothing chose for that reason, so this says so instead of raising the floor: a host
// that only offers the weakest class must still launch, and a refusal would break every
// single-class deployment.
//
// ssoDelivered is the caller's answer to "is the model credential the captured-AWS-SSO lane"
// (provider kind bedrock_sso), taken once from the SAME choice the credential grade made
// (modelCredentialFacts.Kind). Pure, like enforcedConfinement, so launch and preflight cannot
// disagree (TestPreflightAndCreateAgreeOnCredentialConfinementAdvisory). spec is unread.
func credentialConfinementAdvisory(spec types.RunPolicySpec, enforced types.ConfinementClass, ssoDelivered bool) string {
	if !ssoDelivered || confinementGE(enforced, types.CC3) {
		return ""
	}
	return fmt.Sprintf(credentialConfinementAdvisorySentence, enforced)
}

// appendCredentialConfinementAdvisory is the two call sites' shared plumbing
// around credentialConfinementAdvisory (runs.go's handleCreateRun and
// preflight.go's handlePreflightRun): append the sentence to warnings when it
// fires, and report whether it did, since the create path's audit row needs
// that same answer for credential_confinement. kind is the chosen provider's
// modelCredentialFacts.Kind both callers already have in hand.
func appendCredentialConfinementAdvisory(warnings []string, spec types.RunPolicySpec, enforced types.ConfinementClass, kind string) ([]string, bool) {
	advisory := credentialConfinementAdvisory(spec, enforced, kind == string(types.ModelProviderBedrockSSO))
	if advisory == "" {
		return warnings, false
	}
	return append(warnings, advisory), true
}

// resolveEnforcedConfinement resolves the run's confinement class and gates it against what the
// run's placement and the identity provider can deliver (invariant 5, fail closed): the request
// value wins when set (never WEAKER than the policy minimum), else the strongest advertised
// class at or above it; the BLAST-RADIUS floor then raises powerful-credential runs to CC3, and
// the runner must advertise the EXACT enforced class (membership, not rank). Writes the HTTP
// error itself and returns ok=false on any refusal.
//
// place is the run's resolved placement. A pooled run takes the placement the POOL decided,
// never the request's: its default barrier is the strongest of the pool's eligible candidates
// (offeredClasses), so create, Review and the preview agree. p and runnerID are an unpooled
// request's placement; place.orgBarrier is defaultBarrier; source says who chose a defaulted
// class; strongest says strongest_offered raised it (raiseToStrongest).
func (s *Server) resolveEnforcedConfinement(ctx context.Context, w http.ResponseWriter, p types.Placement, runnerID uuid.UUID, spec types.RunPolicySpec, reqCC types.ConfinementClass, baseline composer.Baseline, place runPlacement) (enforced types.ConfinementClass, source runnerpool.BarrierDefaultSource, strongest, ok bool) {
	if place.pooled {
		p = place.placement
	}
	// Capabilities are read BEFORE the pure math now, not after: the default
	// branch needs the advertised set to pick the strongest class rather than
	// just the policy minimum. Still one read, still fail-closed on any error:
	// an unreadable answer or a runner that is offline refuses, since an absent
	// answer is never "nothing is required".
	//
	// ponytail: headless API-only mode (-runner none, the default) wires no
	// executor and still creates PENDING runs, so for the remote placement there
	// is nothing to read and no membership to check. Refusing there instead
	// (placementCapabilities already answers errNoRemoteExecutor) is a product
	// call: the hermetic UI e2e backend creates runs in that mode.
	headless := p == types.PlacementRemote && s.cfg.Runner == nil
	var caps runner.Capabilities
	switch {
	case place.pooled && p == types.PlacementLocal:
		caps = runner.Capabilities{ConfinementClasses: place.candidateClasses()}
	case !headless:
		pc, err := s.placementCapabilities(ctx, p, runnerID)
		if err != nil {
			var ref *placement.Refusal
			if errors.As(err, &ref) {
				writeErrorReason(w, ref.Reason.Status(), string(ref.Reason), ref.Error())
				return "", "", false, false
			}
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunnerCapabilitiesUnavailable, loggedMsg(ctx, "runner capabilities unavailable", err))
			return "", "", false, false
		}
		caps = pc.Capabilities
	}

	defaultFrom := caps.ConfinementClasses
	if offered := place.offeredClasses(); offered != nil {
		defaultFrom = offered
	}
	enforced, source, err := enforcedConfinement(spec, reqCC, defaultFrom, place.orgBarrier, baseline)
	if err != nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonConfinementClassConflict, err.Error())
		return "", "", false, false
	}
	// A virtual machine meets a class its runtimes cannot with its own boundary. A headless deployment read no
	// classes, so nothing is raised there.
	vm := place.vm && !headless
	execLess := place.execLessClasses()
	if !place.pooled {
		execLess = runner.ExecLessOf(caps.Resolved)
	}
	enforced, source, strongest = raiseResolved(enforced, source, defaultFrom, execLess, place.strongestRaise(vm))
	enforced = vmClass(caps.ConfinementClasses, enforced, vm)

	// Confinement gating: refuse to schedule a run whose confinement class the
	// placement cannot structurally enforce (invariant 5, fail closed).
	// Membership, not rank: CC2 (gVisor/runsc) and CC3 (Kata/krun) are INDEPENDENT
	// runtimes, so a Kata-only host advertises [CC1, CC3] with no CC2; a rank
	// check (confinementGE) would pass a CC2 demand there because CC3 outranks
	// CC2, then fail at sandbox create with a raw docker error
	// (TestCreateRun_ConfinementDefaultMatrix). enforced=="" means no class is
	// required, so any runner passes. This check is also what still 422s a floor
	// the runner cannot enforce at all, as strongestAdvertisedAtOrAbove falls back
	// to the floor unchanged when nothing advertised meets it.
	if !headless && enforced != "" && !classEnforced(caps.ConfinementClasses, enforced, vm) {
		if place.pooled && p == types.PlacementLocal {
			ref := targetRefusal(placement.ReasonPlacementCapability, place.pool.Name, place.pool.Scope)
			writeJSON(w, ref.status, ref.body)
			return "", "", false, false
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonConfinementClassUnsupported, fmt.Sprintf(
			"runner %q cannot enforce confinement_class %s (available: %s)%s",
			caps.Driver, enforced, classesOrNone(caps.ConfinementClasses), classWithdrawnNote(caps.ClassNetworkPolicyChecks, enforced)))
		return "", "", false, false
	}

	// Reject cloud_sts grants up front: the embedded provider hard-requires
	// SPIRE for them (invariant 5). We check via the identity provider so the
	// spire provider can later accept them without an API change.
	if checker, ok := s.cfg.Identity.(grantChecker); ok {
		if err := checker.CheckGrants(spec.EligibleGrants); err != nil {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonRunGrantsRequireSPIRE,
				"policy requires the spire identity provider: "+err.Error())
			return "", "", false, false
		}
	}
	return enforced, source, strongest, true
}
