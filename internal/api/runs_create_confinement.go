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

// enforcedConfinement is the PURE confinement math both the launch path and the
// preflight dry-run run: the requested class when set (never WEAKER than the
// policy minimum), else the STRONGEST class advertised is that meets
// the policy minimum (never the minimum itself; see strongestAdvertisedAtOrAbove) unless the
// organisation's default barrier org is at or above it and advertised (defaultBarrier),
// then the deterministic BLAST-RADIUS floor.
//
// advertised is the runner's advertised confinement set, passed IN rather than
// fetched here: this function stays pure (no runner, no context) so preflight
// can share it verbatim (TestPreflightMirrorsLaunchGates encodes that split).
// Callers with no runner (or an unread one) pass nil — strongestAdvertisedAtOrAbove
// then leaves the default at the policy minimum, byte-identical to before this
// rule existed.
//
// That floor is defense-in-depth and applies to EVERY run (manual wizard and
// direct API callers, not just composed ones): a run holding powerful
// credentials (write-capable, or a third-party/production api_key) MUST run in
// the strongest sandbox so a sandbox escape can't carry those credentials out to
// your host. A host that cannot provide CC3 then fails closed at the caller's
// capability check rather than running the workload under-confined (invariant 5).
//
// It writes no HTTP so preflight can share it: the returned error's text IS the
// 422 body both callers send (the wizard test hardcodes that string), and
// preflight deliberately skips the caller-side gates that follow it.
//
// source says who chose a defaulted class (the organisation or the server) and is empty when the
// request named one. The blast-radius floor raising a defaulted class to CC3 makes it the server's.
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

// raisedBy is the confinement_floors names behind the run's class for run.create's confinement_raised_by: the traits
// by, and strongest_offered when that raised the class (confinementStrongest).
func (f *runFold) raisedBy(by []string) []string {
	if f.confinementStrongest {
		return append(by, "strongest_offered")
	}
	return by
}

// raisedWarning is raisedBy for Review's confinementRaisedWarning: when strongest_offered raised the class, the
// sentence names the class it raised the run to.
func (f *runFold) raisedWarning(class types.ConfinementClass, by []string) (types.ConfinementClass, []string) {
	if f.confinementStrongest {
		class = f.enforced
	}
	return class, f.raisedBy(by)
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

// credentialConfinementAdvisory is the WARN-never-refuse counterpart to the
// blast-radius floor above (0.8 #150). A stored AWS SSO credential is
// delivered to the sandbox at DISPATCH — after enforcedConfinement has already
// resolved the class above — so it is never itself an eligible grant and
// composer.RequiredConfinementFloor never sees it: folding it in there would
// change ENFORCEMENT, which is explicitly out of scope here. Silence would
// leave a run holding a captured AWS identity under a confinement class
// nothing chose for that reason; this says so instead of raising the floor for
// it, because a host that can only ever offer the weakest class must still be
// able to launch — adding a refusal here would break every single-class
// deployment.
//
// ssoDelivered is the caller's own answer to "is this run's model credential
// the captured-AWS-SSO lane" (the chosen provider's kind is bedrock_sso) —
// taken once by the caller from the SAME choice the model-credential grade
// already made (modelCredentialFacts.Kind), never re-derived here. Pure, with the same purity contract as enforcedConfinement,
// so it is called from both the launch path and the preflight path off the
// same resolved body — the two can never disagree about whether a run carries
// the advisory.
//
// spec is currently unread: it rides along for the same reason
// enforcedConfinement takes the whole spec rather than just the fields it
// needs today — a future policy-level exception would have somewhere to read
// from without a signature change.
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

// resolveEnforcedConfinement resolves the run's confinement class and gates it
// against what the placement the run gets and the identity provider can
// actually deliver (invariant 5, fail closed). The request value wins when set (never WEAKER than the
// policy minimum); an unspecified request defaults to the STRONGEST class the
// runner advertises at or above the policy minimum (strongestAdvertisedAtOrAbove).
// The deterministic BLAST-RADIUS floor then raises powerful-credential
// runs to CC3, and the runner must advertise the EXACT enforced class
// (membership, not rank: a Kata-only host advertises [CC1, CC3] with no
// CC2, so a rank check would pass a CC2 demand and fail later with a raw docker
// error). Writes the HTTP error itself and returns ok=false on any refusal.
// Extracted verbatim from handleCreateRun.
//
// place is the run's resolved placement. A pooled run is placed on one of its pool's eligible candidates,
// so its default barrier is the strongest of theirs (offeredClasses), and create, Review and the preview
// agree on it. Its capabilities are those of the placement the POOL decided, never the request's: a
// self-hosted run is held to its own eligible runners' classes (bind then picks one that enforces the
// class), and a remote-provided one to the deployment's executor. p and runnerID are an unpooled
// request's placement and runner. place.orgBarrier is the organisation's default barrier (defaultBarrier);
// source says who chose a defaulted class.
func (s *Server) resolveEnforcedConfinement(ctx context.Context, w http.ResponseWriter, p types.Placement, runnerID uuid.UUID, spec types.RunPolicySpec, reqCC types.ConfinementClass, baseline composer.Baseline, place runPlacement) (types.ConfinementClass, runnerpool.BarrierDefaultSource, bool) {
	enforced, source, _, ok := s.enforceConfinement(ctx, w, p, runnerID, spec, reqCC, baseline, place)
	return enforced, source, ok
}

// enforceConfinement is resolveEnforcedConfinement's body; strongest says the profile's strongest_offered raised the
// class (raiseToStrongest), which run.create names in confinement_raised_by.
func (s *Server) enforceConfinement(ctx context.Context, w http.ResponseWriter, p types.Placement, runnerID uuid.UUID, spec types.RunPolicySpec, reqCC types.ConfinementClass, baseline composer.Baseline, place runPlacement) (enforced types.ConfinementClass, source runnerpool.BarrierDefaultSource, strongest, ok bool) {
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
	// Membership, not rank: CC2 (gVisor/runsc) and CC3 (Kata/krun) resolve to
	// INDEPENDENT runtimes, so a host can advertise a non-contiguous set (e.g. a
	// Kata-only host advertises [CC1, CC3], no CC2). A rank check —
	// confinementGE(best, enforced) — would let a CC2 demand pass on that host
	// because CC3 outranks CC2, then fail at sandbox create with a raw docker
	// error. Require the exact enforced class to be advertised. enforced=="" means
	// no class is required (policy floor unset, no request) ⇒ any runner passes.
	// Also the fail-closed net for a floor (explicit or defaulted) the runner
	// cannot enforce at all — strongestAdvertisedAtOrAbove falls back to the
	// floor unchanged when nothing advertised meets it, so THIS check is what
	// still 422s that case exactly as it did before the default rule existed.
	if !headless && enforced != "" && !classEnforced(caps.ConfinementClasses, enforced, vm) {
		if place.pooled && p == types.PlacementLocal {
			ref := targetRefusal(placement.ReasonPlacementCapability, place.pool.Name, place.pool.Scope)
			writeJSON(w, ref.status, ref.body)
			return "", "", false, false
		}
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonConfinementClassUnsupported, fmt.Sprintf(
			"runner %q cannot enforce confinement_class %s (available: %s)",
			caps.Driver, enforced, classesOrNone(caps.ConfinementClasses)))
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
