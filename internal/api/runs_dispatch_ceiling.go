// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// The dispatch-time half of a governance profile: the phase that re-asserts an ASSIGNED ceiling's DENY set over a run
// dispatch has finished composing.
//
// A create-time deny is not sufficient, because dispatch legitimately WIDENS the run after create returned: the
// artifact-redirect phase substitutes a corporate mirror into the allowlist and authors a token injection for it
// (runs_dispatch.go, artifact_redirect.go), the LLM transport widens egress for Bedrock, and subscription and Bedrock
// bearer injections are appended after that. A profile that denied a corporate host at create time would get it back, with
// a credential on it, from a later phase: the "phases narrow only" contract at the top of dispatchRun holds for the
// git-broker phase alone.

// dispatchCeiling is the acting principal's ceiling in the shape dispatch needs
// it, and it is a required positional argument of dispatchRun/dispatchAndSettle rather than a field on dispatchParams: a
// silently-unset optional field is exactly the failure a positional argument forecloses, so a lane can no longer run with
// no enforcement and no run.ceiling.reassert row to say so.
//
// Two properties make forgetting impossible. COMPILE: the ceiling is an argument, so a new dispatch lane cannot be written
// without deciding what to pass. RUNTIME: `resolved` is set only by the constructors below, so the zero value (what a
// hurried caller would reach for to satisfy the compiler) is REFUSED by dispatchRun and the run fails closed. There is
// deliberately no "exempt" constructor: every lane can resolve a real ceiling, and for an operator effectiveCeiling
// short-circuits to (nil profile, no store read), the same provable no-op an exemption would have been, without a door that
// can be claimed by mistake.
type dispatchCeiling struct {
	localSelfDefinedComponents bool
	// The ceiling's recording level and output, and whether a ceiling binds the run at all (a member's): applyRunRecording and applyRecordingOutput.
	recording       types.RecordingLevel
	recordingOutput types.RecordingOutput
	recordingBound  bool
	// resolved records that this value came from a constructor. Never set it by
	// hand; the zero value must stay the "nobody decided" state.
	resolved bool
	// deny is the ceiling's OWN deny list — never the run's merged
	// policy.DeniedDomains; see ceilingDenies for why a merged-list matcher
	// would kill every broker lane on a deployment with no profile at all.
	deny []string
	// profile is the assigned profile's NAME, for the run.ceiling.reassert audit
	// event and the placement_denied sentence.
	profile string
	// denyPlacements is the profile's deny_placements, held against the run's placement once more at
	// dispatch (dispatchPlacementDenied).
	denyPlacements []types.Placement
	// maxEphemeralDiskMiB is GovernanceLimits.MaxEphemeralDiskMiB — the profile's
	// ceiling on the writable scratch a run gets, 0 = unlimited. It rides here for
	// the same reason deny does: applyEphemeralDisk is a dispatch phase, and the
	// ceiling is already this function's argument.
	//
	// A clamp, not a deny, so it shares nothing with the deny machinery below: no
	// lane is withheld and no run is refused, which is forced by disk_mib being
	// authored on POLICIES (a refusal would break every stored policy the day an
	// admin first writes a limit — internal/types/governance.go says so).
	maxEphemeralDiskMiB int
	// maxCPUMillis and maxMemoryMiB are GovernanceLimits.MaxCPUMillis/MaxMemoryMiB as the
	// member cap reads them (memberBound: never below the member default), 0 = unlimited,
	// carried for the same reason: applySandboxSize is a dispatch phase and re-applies what
	// create and preflight already bound, so a lane that resolved its spec some other way
	// still cannot hand out more than the profile allows, and dispatch never cuts what the
	// fold applied.
	maxCPUMillis, maxMemoryMiB int
	// adoEntra is what the autonomy gate RESOLVED about this run's per-person
	// Azure DevOps lane at create (adoEntraGrade, runs_dispatch_ado_inject.go).
	//
	// It rides HERE, on the required positional argument, for the reason the
	// type comment above already argues: the gate freezes a level from one
	// site-config read and dispatch authors the credential from a later one, so
	// the resolution has to travel, and a dispatchParams field that a lane can
	// silently leave unset is the defect class this struct exists to close.
	adoEntra adoEntraGrade
	// bedrock is the same freeze for the Amazon Bedrock model credential
	// (bedrockCredGrade, runs_autonomy_bedrock.go), on the same argument.
	bedrock bedrockCredGrade
	// adoStanding bounds the run's STANDING Azure DevOps capabilities
	// (adoStandingBound, runs_dispatch_ado_inject.go). It rides here because
	// half of a member's bound, the row's default_profile, is known only at
	// dispatch, and the other half is this principal's ceiling.
	adoStanding adoStandingBound
	// agentGuardrailLocks is the rubric's agent_guardrail_locks term, which
	// selects the locked L2 managed-settings document (agentPolicyFor).
	agentGuardrailLocks bool
	// modelLimit and modelBudget are the assigned profile's model list (run_allowed_models.go) and budget (run_model_budget.go); zero for no profile.
	modelLimit  allowedModelsLimit
	modelBudget modelBudgetLimit
	// reasonLayers are the governance layers' stored domain reasons, for run.policy.resolve (dispatchDomainReasons).
	reasonLayers []domainReasonLayer
	// listRevisions are the list-source stamps of the layers, for run.policy.resolve (listRevisionsOf).
	listRevisions []dispatchListRevision
}

// ceilingForDispatch is the ONE translation from a resolved ceiling into the dispatch value, so "absent row => absent
// behaviour" cannot be re-decided per call site.
//
// It carries denies only for an ASSIGNED profile: a member with no assignment resolves to Config.DefaultPolicy, whose
// denies are ALREADY in their run's policy by every ordinary path, so re-asserting them would be a behaviour change on
// deployments that never authored a profile. An operator short-circuits earlier, at effectiveCeiling's step 1. Either way
// the result is resolved: "this principal has no profile" is an answer, and the zero value is not.
//
// ado is the SECOND thing every lane must decide: what the autonomy gate resolved about the per-person Azure DevOps lane
// for this run. It is a parameter, not a field, for the ceiling's own reason (an unset one would author a credential nobody
// graded), and adoEntraUngraded() is the honest answer for the four lanes that run no gate, not a way of skipping the
// question. bedrock is the third, answered by bedrockCredUngraded() for the same lanes.
func ceilingForDispatch(c governanceCeiling, ado adoEntraGrade, bedrock bedrockCredGrade) dispatchCeiling {
	standing := adoStandingFor(c)
	if c.Unit == nil {
		return dispatchCeiling{resolved: true, adoEntra: ado, bedrock: bedrock, adoStanding: standing,
			recording: c.Spec.Recording, recordingOutput: c.Spec.RecordingOutput, recordingBound: !c.Operator, reasonLayers: domainReasonLayersOf(c),
			listRevisions: listRevisionsOf(c)}
	}
	return dispatchCeiling{
		resolved: true, deny: c.Spec.DeniedDomains, profile: c.Unit.Name, denyPlacements: c.Limits.DenyPlacements,
		localSelfDefinedComponents: c.Limits.LocalSelfDefinedComponents,
		maxEphemeralDiskMiB:        c.Limits.MaxEphemeralDiskMiB, maxCPUMillis: memberBound(c.Limits.MaxCPUMillis, c.memberSize().CPUMillis),
		maxMemoryMiB: memberBound(c.Limits.MaxMemoryMiB, c.memberSize().MemoryMiB), adoEntra: ado, bedrock: bedrock, adoStanding: standing,
		agentGuardrailLocks: c.Limits.AutonomyRubric != nil && c.Limits.AutonomyRubric.AgentGuardrailLocks,
		recording:           c.Spec.Recording, recordingOutput: c.Spec.RecordingOutput, recordingBound: !c.Operator,
		modelLimit: modelLimitOf(c), modelBudget: modelBudgetOf(c), reasonLayers: domainReasonLayersOf(c), listRevisions: listRevisionsOf(c),
	}
}

// effectivePolicyDatum is the run.policy.resolve snapshot: the audited policy plus one fact about it that is not a policy
// field. The spec is EMBEDDED, so the JSON object stays byte-for-byte the policy snapshot every existing reader parses
// (docs/AUDIT-ACTIONS.md calls it "(full policy snapshot)" and the run-detail Effective-policy widget reads it), plus at
// most one key.
//
// disk_mib_filled rather than an enforcement WORD: whether the size is soft is what dispatch actually holds. Whether a cap
// binds is the host's answer, decided per driver inside applyDiskQuota from `docker info`, and the orchestrator aggregates
// only the WEAKEST word across substrates, so naming one here would disclose a guess. The bit says what follows: no policy
// wrote this size, so a host that cannot keep it runs UNCAPPED instead of refusing the run. It is still written for readers
// that predate disk_mib_basis, which says where the size came from.
type effectivePolicyDatum struct {
	types.RunPolicySpec
	DiskMiBFilled bool                  `json:"disk_mib_filled,omitempty"`
	DiskMiBBasis  client.MainDriveBasis `json:"disk_mib_basis,omitempty"`
	// DiskMiBDefaultSource is the layer whose default sized the run (pool or deployment), with basis default.
	DiskMiBDefaultSource types.LimitSource `json:"disk_mib_default_source,omitempty"`
	// Provenance is which layer set each value as create resolved it (layer,
	// leaf name, locked), never a contact. Absent for a lane with no create resolution.
	Provenance        knobProvenance                        `json:"provenance,omitempty"`
	LocalFolderLayers map[string]types.LocalFolderWallLayer `json:"local_folder_layers,omitempty"`
	// HostMarks is which allowed hosts the run's proxy opens (run_host_marks.go). Nil on an envelope
	// recorded before it existed, which means unknown.
	HostMarks *hostMarks `json:"host_marks,omitempty"`
	dispatchEgressCandidateField
	dispatchDomainReasonsField
	dispatchListRevisionsField
}

// applyEphemeralDisk is where the org and profile maximums bind a run's ephemeral scratch size at dispatch, and where the
// lanes with no fold decision (scans, record, verify, logins, probes) get theirs. A create has decided its size
// (mainDriveFor), so for it this is a re-assertion. Returns whether the number it left was FILLED IN rather than asked for
// (runner.Resources.DiskMiBSoft). Precedence is ephemeralDiskFor's: the policy's own disk_mib, FILLED from the org default
// when zero, CLAMPED to min(org max, the profile's MaxEphemeralDiskMiB), zeros meaning "no bound".
//
// A zero request with no org default stays zero here; a create differs (see applyDiskQuota). WHY HERE and not on the create
// path: resolvePolicy deliberately does not clamp an admin-authored STORED policy, and resourceLimitsToRunner is a pure
// mapper with neither the ceiling nor the site config in scope; dispatch is the one seam holding all three, after every
// widening phase and before run.policy.resolve, which discloses the effective number. Scope differs on purpose:
// storage.ephemeral.max_disk_mib is the ORG's and binds EVERY caller; MaxEphemeralDiskMiB binds assigned members only. The
// dry doors report mainDriveFor's number, not this one; TestPreflightAndDispatchAgreeOnEphemeralDisk is the pin.
func applyEphemeralDisk(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec,
	siteCfg types.SiteConfig, c dispatchCeiling,
) bool {
	eph := orgEphemeralOf(siteCfg)
	requested := 0
	if policy.Resources != nil {
		requested = policy.Resources.DiskMiB
	}
	disk, filled := ephemeralDiskFor(requested, eph, c.maxEphemeralDiskMiB)
	if disk == requested {
		return false
	}
	// A FRESH block, never an in-place write: policy is a SHALLOW copy of the
	// caller's spec (runs_dispatch.go), so its Resources pointer is still the
	// caller's — and for a run that authored no policy that is the process-global
	// default/ceiling spec. Same reason composer.Clamp rebuilds the struct.
	rl := types.ResourceLimits{}
	if policy.Resources != nil {
		rl = *policy.Resources
	}
	rl.DiskMiB = disk
	policy.Resources = &rl
	if filled {
		slog.InfoContext(ctx, "wardynd: ephemeral disk filled from the org default; a host that cannot enforce it runs uncapped rather than failing closed",
			slog.String("run_id", run.ID.String()), slog.Int("disk_mib", disk))
		return true
	}
	slog.InfoContext(ctx, "wardynd: "+composer.WarnResourcesCapped,
		slog.String("run_id", run.ID.String()), slog.Int("requested_disk_mib", requested),
		slog.Int("disk_mib", disk), slog.Int("provider_max_disk_mib", eph.MaxDiskMiB),
		slog.Int("profile_max_disk_mib", c.maxEphemeralDiskMiB))
	return false
}

// settleMainDrive is dispatch's disk step. A create's fold decided the main drive (mainDriveFor):
// its size is written here and its soft bit rides along, then the org and profile maximums
// re-apply (a no-op on a decided size). A lane with no decision (md nil) keeps applyEphemeralDisk.
// It returns whether the size is soft.
func settleMainDrive(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec, siteCfg types.SiteConfig,
	c dispatchCeiling, md *mainDriveDecision,
) bool {
	if md != nil {
		md.apply(policy)
	}
	return applyEphemeralDisk(ctx, run, policy, siteCfg, c) || (md != nil && md.Soft)
}

// memberBound is a profile maximum as the member cap reads it (runnerpool.MemberCap with no ceiling
// size): never below the member default; 0, no maximum, is left alone.
func memberBound(profileMax, memberDefault int) int {
	if profileMax <= 0 {
		return 0
	}
	return runnerpool.MemberCap(0, profileMax, memberDefault)
}

// applySandboxSize is the dispatch half of the profile's CPU/memory maximums: the same
// composer.CapResources create and preflight ran, applied once more to the policy the sandbox
// is about to be built from. c's maximums are already the member cap (memberBound), so no further
// floor applies. It writes a FRESH block (see CapResources), never the caller's.
func applySandboxSize(ctx context.Context, run types.AgentRun, policy *types.RunPolicySpec, c dispatchCeiling) {
	capped, changed := composer.CapResources(policy.Resources,
		types.GovernanceLimits{MaxCPUMillis: c.maxCPUMillis, MaxMemoryMiB: c.maxMemoryMiB}, types.ResourceLimits{})
	if !changed {
		return
	}
	policy.Resources = capped
	slog.InfoContext(ctx, "wardynd: "+composer.WarnResourcesCapped,
		slog.String("run_id", run.ID.String()), slog.Int("cpu_millis", capped.CPUMillis), slog.Int("memory_mib", capped.MemoryMiB),
		slog.Int("member_cap_cpu_millis", c.maxCPUMillis), slog.Int("member_cap_memory_mib", c.maxMemoryMiB))
}

// ephemeralDiskFor is applyEphemeralDisk's precedence: the policy's disk_mib, FILLED from the org's default_disk_mib when
// that is zero, CLAMPED to min(the org's max_disk_mib, the profile's MaxEphemeralDiskMiB), zeros meaning "no bound" on
// either ceiling.
//
// SCOPE is the CALLER's to decide: eph is the ORG's block and binds every caller, operators and unassigned members
// included; profileMaxDiskMiB is passed 0 for anyone the profile does not bind. `filled` is the provenance bit, not a
// second number: a size the org filled in degrades to uncapped on a host that cannot keep it (runner.Resources.DiskMiBSoft,
// applyDiskQuota), while a policy-authored one fails the create closed there. Only the ORG DEFAULT is a fill: a maximum
// bounds a request and never invents one.
func ephemeralDiskFor(requested int, eph types.EphemeralProvider, profileMaxDiskMiB int) (disk int, filled bool) {
	disk = requested
	if disk == 0 && eph.DefaultDiskMiB > 0 {
		disk, filled = eph.DefaultDiskMiB, true
	}
	disk = composer.CapDiskMiB(disk, eph.MaxDiskMiB)
	disk = composer.CapDiskMiB(disk, profileMaxDiskMiB)
	return disk, filled
}

// orgEphemeralOf reads the org's storage.ephemeral block out of a site config,
// absent blocks reading as the zero value (no default, no maximum).
func orgEphemeralOf(siteCfg types.SiteConfig) types.EphemeralProvider {
	if wp := siteCfg.WorkspaceProviders; wp != nil && wp.Storage != nil && wp.Storage.Ephemeral != nil {
		return *wp.Storage.Ephemeral
	}
	return types.EphemeralProvider{}
}

// boundResources is the CPU and memory half of resolveRunPolicy, called identically from its inline
// arm and its stored/default arm (the drift that let one of them preview a size the other did not).
// The main drive is not here: stepMainDrive sizes it once, for every door (run_main_drive.go).
//
// Scope, per ceiling: the profile's MaxCPUMillis and MaxMemoryMiB bind an ASSIGNED MEMBER only — an
// operator short-circuits at effectiveCeiling's step 1 and an unassigned member resolves no limits —
// so they are ZEROED for anyone else rather than the block being skipped.
func (s *Server) boundResources(ctx context.Context, r *http.Request, spec *types.RunPolicySpec, ceiling governanceCeiling) {
	// The member who sent no policy never reaches composer.Clamp (it would drop their workspace
	// mounts), so this resource-only bound is the only thing between their ceiling's own size and
	// their sandbox. Its cut is not warned here: stepResources applies the run's ask within every
	// limit and says when it was cut.
	if bounded, changed := s.memberResources(ctx, spec.Resources, ceiling); changed {
		spec.Resources = bounded
	}
}

// memberResources is a spec's CPU and memory under the caller's profile maximums (composer.CapResources
// at the member default): what boundResources leaves on every run's spec, and the size the pool list
// takes as an untouched run's, so the two answer one size. Anyone not under a profile is unchanged.
func (s *Server) memberResources(ctx context.Context, res *types.ResourceLimits, ceiling governanceCeiling) (*types.ResourceLimits, bool) {
	var limits types.GovernanceLimits
	if ceiling.Unit != nil && !s.runUngoverned(ctx) {
		limits = types.GovernanceLimits{MaxCPUMillis: ceiling.Limits.MaxCPUMillis, MaxMemoryMiB: ceiling.Limits.MaxMemoryMiB}
	}
	return composer.CapResources(res, limits, ceiling.memberSize())
}

// resolveDispatchCeiling is effectiveCeiling + ceilingForDispatch, for the lanes
// that do not already hold a resolved ceiling (the source scan, the site-config
// probes, the managed-harness login).
//
// FAIL CLOSED on a resolver error, exactly as launchRecordRun does: carrying on
// would silently substitute the deployment ceiling for a profile that may be far
// narrower — a widening caused by a database hiccup, on lanes that hand out
// brokered clone credentials and proxy-side injections.
func (s *Server) resolveDispatchCeiling(ctx context.Context) (dispatchCeiling, governanceCeiling, error) {
	c, err := s.effectiveCeiling(ctx)
	if err != nil {
		return dispatchCeiling{}, governanceCeiling{}, fmt.Errorf("resolve governance ceiling: %w", err)
	}
	// adoEntraUngraded: every lane that resolves its own ceiling here — the scan,
	// the probe and the harness login — runs no autonomy gate, so no rubric
	// capped the run and there is no grade for dispatch to be held to.
	return ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded()), c, nil
}

// ceilingDenies reports whether the CEILING's deny list covers host: an exact bare host, a "*." wildcard entry, or either
// carrying a ":port" qualifier.
//
// The list is the ceiling's alone, and that is not a detail: dispatch pollutes the run's merged policy.DeniedDomains on
// purpose (confineGitBrokerEgress appends github.com and the forge's SSH host to EVERY brokered run,
// appendNetworkRedirectDenials adds each redirect's From host), so a merged-list predicate would drop every broker lane and
// corp-mirror injection on a deployment with no governance profile at all. Matching reuses entryCoversAny
// (artifact_redirect.go), so the wildcard rule has ONE definition.
//
// A PORT-QUALIFIED ceiling entry ("gitlab.corp.io:443") matches the bare host here, deliberately stronger than the proxy's
// per-request rule: a credential is not port-scoped, so one presented to a host the ceiling walls off on ANY port is
// withheld. The deny UNION keeps the entry verbatim, so the proxy's per-request evaluation is unchanged.
func ceilingDenies(deny []string, host string) bool {
	h := map[string]bool{egressEntryHost(host): true}
	for _, d := range deny {
		if entryCoversAny(d, h) {
			return true
		}
	}
	return false
}

// ceilingDeniesAny is ceilingDenies over a set of hosts — "does the ceiling wall
// off ANY host this lane's traffic goes to".
func ceilingDeniesAny(deny []string, hosts []string) bool {
	return slices.ContainsFunc(hosts, func(h string) bool { return ceilingDenies(deny, h) })
}

// withholding decides which credentials a run is not given (#3238). A host is withheld when the
// ceiling (a profile's walls) denies it, or an outer layer the final seal met denies it or names an
// allowlist that does not cover it (sealLayer: the Wardyn boundary in hard_limits, or a boundary that
// could not be read, which allows nothing). The ceiling's own allowlist never withholds: the late
// hosts a run is trusted with (workspace, model, source control) sit outside it, bounded by their
// source. With no ceiling denies and no layer it withholds nothing, which is every run in no_limits
// with no profile.
type withholding struct {
	deny   []string
	layers []sealLayer
	// pinnedOut is the name of the run's first organisation component whose unit pin no longer
	// covers the run's unit: every credential is then withheld. Only the live doors set it.
	pinnedOut string
	// withdrawn is why a component the run carries no longer stands for its owner (componentWithdrawn):
	// every credential is then withheld. Only the live doors set it.
	withdrawn string
}

// binds reports whether anything can be withheld at all.
func (w withholding) binds() bool {
	return len(w.deny) > 0 || slices.ContainsFunc(w.layers, func(l sealLayer) bool {
		return l.grants != nil || len(l.withheldGrants) > 0 || l.egress.AllowedDomains != nil || (l.egress.DeniedDomains != nil && len(*l.egress.DeniedDomains) > 0)
	})
}

// grantWithheld reports whether a grant is kept from the run whatever its host: a layer names the
// grants a run may be given and none of them covers it (governanceGrantWithinCeiling, the comparator
// the resolve meet uses). It binds every grant the run holds, the ones a launch adds (model
// provider, workspace, integration and source-control credentials) included. A secret-backed gateway header's
// grant skips the pairing: no eligible_grants entry can name one, so the boundary's provider_secret_headers judges
// it instead (keepProviderSecretHeaders, and the sink live), and a withheld_grants entry still names it.
func (w withholding) grantWithheld(g types.GrantSpec) bool {
	header := providerHeaderGrant(g)
	return slices.ContainsFunc(w.layers, func(l sealLayer) bool {
		return (l.grants != nil && !header && governanceGrantWithinCeiling(g, *l.grants) != nil) || grantWithheldBy(g, l.withheldGrants)
	})
}

// withheldScopeless is a withheld entry with no scope: absent, or the null a stored spec round-trips to.
func withheldScopeless(s json.RawMessage) bool {
	t := bytes.TrimSpace(s)
	return len(t) == 0 || string(t) == "null"
}

// grantWithheldBy reports whether a layer's withheld list names g: an entry with no scope names every
// grant of its kind, one with a scope the grants of the same pairing (composer.CeilingGrantsCovering).
// Identity only: unlike the ceiling comparator, a longer TTL or a dropped approval never lets g past.
func grantWithheldBy(g types.GrantSpec, list []types.GrantSpec) bool {
	return slices.ContainsFunc(list, func(w types.GrantSpec) bool {
		return w.Kind == g.Kind && (withheldScopeless(w.Scope) || len(composer.CeilingGrantsCovering(g, []types.GrantSpec{w})) > 0)
	})
}

// credentialWithheld reports whether a grant is kept from the run: by its kind and scope
// (grantWithheld), because a host it delivers to is withheld (grantHosts), or because a component the
// run carries is pinned to a unit the run is not in (pinnedOut) or withdrawn (withdrawn): a grant does
// not record which component it came from, so every one is.
func (w withholding) credentialWithheld(g types.GrantSpec) bool {
	return w.pinnedOut != "" || w.withdrawn != "" || w.grantWithheld(g) || w.withheldAny(grantHosts(g))
}

// grantHosts is the hosts a grant's credential is delivered to: the git broker's re-origination set
// for a GitHub installation token, the scope's host for a PAT, an SSH key or a header injection,
// with the hosts a re-signed AWS session signs and a model provider's alias hosts. A grant with no host of its own has none.
func grantHosts(g types.GrantSpec) []string {
	switch g.Kind {
	case types.GrantGitHubToken:
		return gitBrokerManagedHosts
	case types.GrantGitPAT:
		if sc, err := types.DecodeGitPATScope(g.Scope); err == nil && sc.Host != "" {
			return []string{sc.Host}
		}
	case types.GrantSSHKey:
		if h, _, _, _, err := sshKeyScopeFields(g.Scope); err == nil && h != "" {
			return []string{h}
		}
	case types.GrantAPIKey:
		var sc struct {
			Host        string   `json:"host"`
			SignedHosts []string `json:"signed_hosts"`
			AliasHosts  []string `json:"alias_hosts"`
		}
		if json.Unmarshal(g.Scope, &sc) == nil && sc.Host != "" {
			return append(append([]string{sc.Host}, sc.SignedHosts...), sc.AliasHosts...)
		}
	}
	return nil
}

// withheld reports whether a credential for host is kept from the run.
func (w withholding) withheld(host string) bool {
	return ceilingDenies(w.deny, host) || w.layerWithheld(host)
}

// layerWithheld is withheld by the outer layers alone.
func (w withholding) layerWithheld(host string) bool {
	for _, l := range w.layers {
		if d := l.egress.DeniedDomains; d != nil && ceilingDenies(*d, host) {
			return true
		}
		if a := l.egress.AllowedDomains; a != nil && !ceilingDenies(*a, host) {
			return true
		}
	}
	return false
}

// withheldAny is withheld over a set of hosts: a lane whose traffic reaches any withheld host goes.
func (w withholding) withheldAny(hosts []string) bool { return slices.ContainsFunc(hosts, w.withheld) }

// unionCeilingDenies appends the ceiling's denies the run does not already carry and returns what it added.
//
// A meet, not a replace. The run's own denies survive untouched (the operator's or the broker phase's, both
// narrower-is-better), and no ALLOW is re-intersected: an operator-declared workspace widening still works, it simply
// cannot cross a wall the profile put up. Deny beats allow AND allow_all_egress at the proxy (Policy.evalHost), which makes
// the union the load-bearing half.
//
// Keyed on the RAW normalized entry, never egressEntryHost, exactly as confineGitBrokerEgress's dedupe is: a run that
// already denies "corp.example:443" must still get the ceiling's stronger bare "corp.example", which covers every port.
// Copies before appending so the caller's backing array is never aliased.
func unionCeilingDenies(policy *types.RunPolicySpec, deny []string) []string {
	have := make(map[string]bool, len(policy.DeniedDomains))
	for _, d := range policy.DeniedDomains {
		have[strings.ToLower(strings.TrimSpace(d))] = true
	}
	var add []string
	for _, d := range deny {
		key := strings.ToLower(strings.TrimSpace(d))
		if key == "" || have[key] {
			continue
		}
		have[key] = true
		add = append(add, d)
	}
	if len(add) > 0 {
		policy.DeniedDomains = append(append([]string(nil), policy.DeniedDomains...), add...)
	}
	return add
}

// reassertCeilingDenies re-applies the acting principal's governance-profile denies to a fully-composed run. Three effects:
// (1) UNION the ceiling's denies into policy.DeniedDomains. (2) DROP every injection rule whose host the ceiling denies,
// else the run DIES OPAQUELY (buildInjector rejects the rule, the proxy fails closed); this is a disclosed drop. (3) DROP
// the brokered credential lanes the ceiling denies: the proxy's /wardyn/gh/ and /wardyn/git/ routes mint proxy-side and
// re-originate WITHOUT consulting DeniedDomains, so a denied forge would still receive a brokered credential. Withholding
// is judged against the ceiling's denies and the outer layers the final seal met (#3238).
//
// It runs AFTER the final seal and before buildRunMounts / the ProxyConfig snapshot, below every phase that can WIDEN the
// run (TestCeilingReassertion_RunsBelowEveryWideningPhase pins the order). It does not violate confineGitBrokerEgress's
// "runs LAST" contract: it only adds DENIES and removes credentials, never AllowedDomains. No confinement floor-raise:
// ConfinementClass is fixed at create, so raising MinConfinementClass here would look enforced and not be. A provable NO-OP
// for an unassigned member, an operator or a no_limits boundary.
func (s *Server) reassertCeilingDenies(ctx context.Context, run types.AgentRun,
	policy *types.RunPolicySpec, injections *[]runner.InjectionGrant, c dispatchCeiling, layers []sealLayer,
	grantRows []types.CredentialGrant, p *dispatchParams, sandboxEnv map[string]string, llm *llmTransport, mitmHosts, componentMITMHosts *[]string,
) (_ []types.CredentialGrant, unbound []runner.InjectionGrant) {
	// THE ENFORCEMENT half is gated on the deny list, because with nothing to
	// deny there is nothing to union, no injection to drop and no lane to
	// withhold. The AUDIT half below is gated on the PROFILE instead — those are
	// two different questions, and folding them into one early return is what
	// made "always audited when a profile applies" false for the commonest
	// assigned shape there is: a profile that grants rather than denies.
	var added, droppedInjection, droppedLane, droppedGrant []string
	w := withholding{deny: c.deny, layers: layers}
	if w.binds() {
		added = unionCeilingDenies(policy, c.deny)
		grantRows, droppedGrant = dropWithheldGrants(w, grantRows, injections, p, policy, sandboxEnv)

		// The person's Azure DevOps lane goes whole (adoLaneWithheld); withdrawADOLane takes the rest of it.
		adoLane := adoLaneWithheld(w, nil, injectionRules(*injections)...)
		kept := (*injections)[:0:0] // :0:0 — never alias the caller's array
		for _, in := range *injections {
			if slices.ContainsFunc(in.Rule.Hosts(), w.withheld) || adoLane && isADOLaneRule(in.Rule) { // any name withheld: all of it
				droppedInjection = append(droppedInjection, in.Rule.Host)
				continue
			}
			kept = append(kept, in)
		}
		*injections = kept

		droppedLane = s.dropBrokeredLanes(w, p, sandboxEnv)
		if adoLane {
			droppedLane = append(droppedLane, adoCeilingLane)
		}
		droppedLane = append(droppedLane, dropGitHubDoor(w, policy, p, sandboxEnv)...)
		lanes, lane := narrowCeilingBedrockLane(w, llm, mitmHosts, injections, sandboxEnv)
		droppedLane = append(droppedLane, lanes...)
		droppedInjection = append(droppedInjection, lane...)
		slices.Sort(droppedLane)
		// A component's header host the ceiling denies loses its interception
		// entry with its injection rule (dropped above, and listed there): the
		// proxy terminates that host's TLS only to set the header.
		if componentMITMHosts != nil {
			*componentMITMHosts = slices.DeleteFunc(slices.Clone(*componentMITMHosts), func(entry string) bool {
				return w.withheld(componentMITMHost(entry))
			})
		}
	}
	unbound = withholdUnboundDispatchInjections(policy, *p, injections)
	droppedInjection = append(droppedInjection, hostsOfInjections(unbound)...)
	if len(droppedInjection) > 0 || len(droppedLane) > 0 {
		slog.WarnContext(ctx, "wardynd: governance ceiling — withholding credential lanes for hosts this principal's profile or the Wardyn boundary denies, or the run's policy does not bind",
			slog.String("run_id", run.ID.String()), slog.String("profile", c.profile),
			slog.Any("injection_hosts", droppedInjection), slog.Any("broker_lanes", droppedLane))
	}
	// An outer layer (the Wardyn boundary, a restriction, the run owner's walls) or the binding check
	// above withheld a credential from a run no profile applies to: the row is written for it too,
	// naming the layer, so a stripped credential is never silent. boundary is set only for a boundary
	// layer, personal_walls for the walls' layer.
	layerActed := len(layers) > 0 && (len(droppedInjection) > 0 || len(droppedLane) > 0 || len(droppedGrant) > 0)
	unboundOnly := len(unbound) > 0 && len(droppedInjection) == len(unbound) &&
		len(added) == 0 && len(droppedLane) == 0 && len(droppedGrant) == 0
	boundaryLayer := slices.ContainsFunc(layers, func(l sealLayer) bool { return l.rec.Layer == policyref.LayerBoundary })
	wallsLayer := slices.ContainsFunc(layers, func(l sealLayer) bool { return l.rec.Layer == policyref.LayerPersonal })
	presetLayer := slices.ContainsFunc(layers, func(l sealLayer) bool { return l.rec.Layer == policyref.LayerWallPreset })
	// No assigned profile — an operator (effectiveCeiling short-circuits at step
	// 1) or an unassigned member: no run.ceiling.reassert row, which is what
	// makes the row's ABSENCE mean "no profile applies" rather than "this door
	// skipped the ceiling". ceilingForDispatch leaves deny and profile empty
	// together, so this is the same provable no-op the deny check stood for.
	if c.profile == "" && !layerActed && len(unbound) == 0 {
		return grantRows, unbound
	}
	// ALWAYS audited when a profile applies, even with nothing to drop: "which ceiling did this run actually run under" is the
	// question the envelope at run.policy.resolve cannot answer (it records a policy, not whose walls they are), and the drops
	// are invisible there, since injections and broker grants ride ProxyConfig, not the spec. A profile with an EMPTY
	// denied_domains is where it is hardest to answer any other way: this row is the ONLY evidence of which walls the run
	// stood inside.
	//
	// The note describes what enforcement did, so it is written only when a host was added to the denies or a credential lane
	// or host was withheld; a row that did neither carries no note, because one in the indicative reads as a report of action
	// taken. The lists marshal as [], never null, for readers that decode them into []string.
	data := map[string]any{
		"unit":                    c.profile,
		"denied_added":            nonNilStrings(added),
		"dropped_injection_hosts": nonNilStrings(droppedInjection),
		"dropped_broker_lanes":    nonNilStrings(droppedLane),
	}
	if len(layers) > 0 {
		if boundaryLayer {
			data["boundary"] = true
		}
		if wallsLayer {
			data["personal_walls"] = true
		}
		if presetLayer {
			data["wall_preset"] = true
		}
		agentRulesReassertFlag(data, layers)
		data["withheld_grants"] = nonNilStrings(droppedGrant)
	}
	if note := ceilingReassertNote(c.profile, unboundOnly, boundaryLayer, len(added)+len(droppedInjection)+len(droppedLane) > 0); note != "" {
		data["note"] = note
	}
	// The SIZE half of the profile, present only when the profile sets one — so a
	// profile that sets no size adds no size fields to the row. applyEphemeralDisk
	// ran just above this phase, so ephemeral_disk_mib is the effective number the
	// sandbox gets; run.policy.resolve discloses it to everyone, and this says
	// whose ceiling shaped it.
	if c.maxEphemeralDiskMiB > 0 {
		data["max_ephemeral_disk_mib"] = c.maxEphemeralDiskMiB
		effective := 0
		if policy.Resources != nil {
			effective = policy.Resources.DiskMiB
		}
		data["ephemeral_disk_mib"] = effective
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.ceiling.reassert",
		run.ID.String(), "success", mustJSON(data)))
	return grantRows, unbound
}

// dropWithheldGrants keeps from the run every grant the outer layers do not let it be given
// (withholding.grantWithheld), whatever lane would deliver it, and returns the rows it keeps with the
// ids it dropped (sorted). Each lane that reads a grant id loses it here: its injection, the git
// broker map (with WARDYN_GITHUB_GRANT_ID, as dropBrokeredLanes does), a PAT or SSH host, and the
// GitHub CLI door when one of its grants goes. The kept rows are what the resident secrets and the
// PAT allowlist below read, so a dropped env or file secret is never resolved. The mint and redeem
// doors refuse the same grants live (refuseWithheldGrant), for a resident lane whose id is already
// in the sandbox's env.
func dropWithheldGrants(w withholding, rows []types.CredentialGrant, injections *[]runner.InjectionGrant, p *dispatchParams,
	policy *types.RunPolicySpec, sandboxEnv map[string]string,
) ([]types.CredentialGrant, []string) {
	// The env and file secrets are resolved from the policy's own grants (resolveEnvSecretValues), so
	// a withheld one leaves the policy too, and is never read.
	policy.EligibleGrants = slices.DeleteFunc(slices.Clone(policy.EligibleGrants), w.grantWithheld)
	gone := map[uuid.UUID]bool{}
	var kept []types.CredentialGrant
	for _, g := range rows {
		if w.grantWithheld(g.Spec) {
			gone[g.ID] = true
			continue
		}
		kept = append(kept, g)
	}
	if len(gone) == 0 {
		return rows, nil
	}
	*injections = slices.DeleteFunc(slices.Clone(*injections), func(in runner.InjectionGrant) bool { return gone[in.GrantID] })
	p.GitGrants = keepGitGrants(p.GitGrants, gone)
	if id, err := uuid.Parse(sandboxEnv["WARDYN_GITHUB_GRANT_ID"]); err == nil && gone[id] {
		delete(sandboxEnv, "WARDYN_GITHUB_GRANT_ID")
	}
	p.GitPATGrants = keepGrantHosts(p.GitPATGrants, gone)
	p.SSHGrants = keepGrantHosts(p.SSHGrants, gone)
	if door := p.Components.GitHubAPI; door != nil && slices.ContainsFunc(slices.Collect(maps.Values(door.Grants)), func(id uuid.UUID) bool { return gone[id] }) {
		withdrawGitHubDoor(policy, p, sandboxEnv)
	}
	var ids []string
	for id := range gone {
		ids = append(ids, id.String())
	}
	slices.Sort(ids)
	return kept, ids
}

// keepGitGrants is the git broker's {repo: grant_id} map without the grants in gone, as a new map; nil when
// none is left. Each repository keeps the grant it was mapped to.
func keepGitGrants(m map[string]uuid.UUID, gone map[uuid.UUID]bool) map[string]uuid.UUID {
	var out map[string]uuid.UUID
	for repo, id := range m {
		if gone[id] {
			continue
		}
		if out == nil {
			out = map[string]uuid.UUID{}
		}
		out[repo] = id
	}
	return out
}

// keepGrantHosts is a {host: grant_id} map without the grants in gone, as a new map.
func keepGrantHosts(m map[string]string, gone map[uuid.UUID]bool) map[string]string {
	if m == nil {
		return nil
	}
	out := map[string]string{}
	for host, id := range m {
		if u, err := uuid.Parse(id); err == nil && gone[u] {
			continue
		}
		out[host] = id
	}
	return out
}

// dropBrokeredLanes withholds the git-broker and PAT-broker grants whose upstream host the ceiling denies, returning what
// it dropped (sorted). Git: the /wardyn/gh/ route re-originates to gitBrokerManagedHosts and consults no deny list, so a
// ceiling denying ANY of them drops the whole map. The env var goes with it: WARDYN_GITHUB_GRANT_ID is in the sandbox env
// already and the proxy's mint refusal keys on a NON-EMPTY broker map (isBrokeredGitGrant), so emptying the map alone would
// hand back the resident-token lane; WARDYN_GIT_BROKER_REPOS STAYS (it makes wardyn-git-helper refuse to mint). PAT:
// GitPATGrants is keyed by HOST, so it drops per host; WARDYN_GIT_PAT_BROKER_HOSTS carries host names and no grant id, so
// there is nothing to unset.
//
// ponytail: the RESIDENT lanes are out of scope here and stay bounded by the name-keyed deny alone — WARDYN_GIT_PAT_GRANTS
// (PATBroker off) and WARDYN_SSH_GRANTS are marshalled into env at applyDispatchModeEnv, above this phase, and re-deriving
// them here would duplicate dropBrokeredGrants' own filtering. This phase is about the lanes that BYPASS denied_domains; a
// resident credential for a denied host still meets that deny on every named dial.
func (s *Server) dropBrokeredLanes(w withholding, p *dispatchParams, sandboxEnv map[string]string) []string {
	var dropped []string
	if len(p.GitGrants) > 0 && w.withheldAny(gitBrokerManagedHosts) {
		dropped = append(dropped, slices.Sorted(maps.Keys(p.GitGrants))...)
		p.GitGrants = nil
		delete(sandboxEnv, "WARDYN_GITHUB_GRANT_ID")
	}
	if len(p.GitPATGrants) > 0 {
		kept := map[string]string{} // a new map: the caller's is still read elsewhere
		for host, grantID := range p.GitPATGrants {
			if w.withheld(host) {
				dropped = append(dropped, host)
				continue
			}
			kept[host] = grantID
		}
		p.GitPATGrants = kept
	}
	slices.Sort(dropped)
	return dropped
}

// adoCeilingLane is how the re-assertion names the person's Azure DevOps lane in
// dropped_broker_lanes, a lane name as bedrockCeilingLane is.
const adoCeilingLane = "azure_devops"

// adoLaneWithheld is the one rule that withdraws the person's Azure DevOps lane, at dispatch and on a
// revive (reassertProxyCeiling), as dropBrokeredLanes withdraws the git broker: the lane goes whole
// when w withholds any host it reaches, by one of its injections (rules) or by its REST gate. Its
// credential rides one injection per host of the organisation (adoEntraHosts), so a deny on one host
// would otherwise leave it live on the organisation's other names and services.
func adoLaneWithheld(w withholding, gate *proxy.ADOGrantConfig, rules ...egress.InjectionRule) bool {
	if gate != nil && w.withheldAny(gate.Hosts) {
		return true
	}
	return slices.ContainsFunc(rules, func(r egress.InjectionRule) bool { return isADOLaneRule(r) && w.withheld(r.Host) })
}

// isADOLaneRule reports whether r carries the person's Azure DevOps credential.
func isADOLaneRule(r egress.InjectionRule) bool {
	return r.SecretName == types.ADOEntraAccessTokenSecret
}

// injectionRules is each injection's rule.
func injectionRules(ins []runner.InjectionGrant) []egress.InjectionRule {
	out := make([]egress.InjectionRule, 0, len(ins))
	for _, in := range ins {
		out = append(out, in.Rule)
	}
	return out
}

// adoLaneAllowEntries is the allowlist entries the lane added: its gate's hosts, port-qualified as
// authorADOEntraInjection writes them (adoEntraEgressEntries for the Services hosts, the one Server host
// on an Azure DevOps Server lane, whose Organization is a collection, not an organisation).
func adoLaneAllowEntries(gate *proxy.ADOGrantConfig) []string {
	out := make([]string, 0, len(gate.Hosts))
	for _, h := range gate.Hosts {
		out = append(out, net.JoinHostPort(h, adoEntraHostPort))
	}
	return out
}

// withdrawADOLane is the rest of the lane's withdrawal at dispatch, once reassertCeilingDenies has
// dropped its injections by adoLaneWithheld: the REST gate, the interception entries, and the
// allowlist entries the lane added (adoLaneAllowEntries). An entry own lists stays, own being the
// run's policy before any dispatch phase added a host: that policy wants it.
func withdrawADOLane(w withholding, ado *adoEntraLane, policy *types.RunPolicySpec, own []string) {
	if ado.gate == nil || !adoLaneWithheld(w, ado.gate, injectionRules(ado.injections)...) {
		return
	}
	lane := adoLaneAllowEntries(ado.gate)
	policy.AllowedDomains = slices.DeleteFunc(slices.Clone(policy.AllowedDomains), func(d string) bool {
		return slices.ContainsFunc(lane, func(e string) bool { return strings.EqualFold(e, d) }) &&
			!slices.ContainsFunc(own, func(e string) bool { return strings.EqualFold(e, d) })
	})
	ado.gate, ado.mitmHosts = nil, nil
}

// bedrockCeilingLane is how the re-assertion names the Bedrock credential lane
// in dropped_broker_lanes. A lane name rather than a host list: the lane is one
// decision (which Bedrock credential this run gets), the hosts it reaches are
// already in denied_added, and the run's OWN denies are what an auditor reads to
// see why.
const bedrockCeilingLane = "bedrock"

// narrowCeilingBedrockLane withholds the Bedrock credential lane when the acting principal's profile denies a host that
// lane's traffic goes to, and reports whether it did. The re-assertion already dropped the Bedrock BEARER injection, but
// the bearer is the one Bedrock mode that is NEVER RESIDENT. In resident mode the captured session applyBedrockTransport
// wrote into sandboxEnv stayed, llm.secretEnvKeys still named it so splitSecretEnv moved it onto SandboxSpec.SecretEnv, and
// the per-run MITM host survived: a run that could not REACH Bedrock held the credential for it anyway.
//
// It narrows the TRANSPORT rather than the spec, because every consumer downstream reads it (splitSecretEnv takes
// llm.secretEnvKeys, ProxyConfig.MITMHosts takes the plan's bedrock entries). Deliberately NOT a refusal: this phase only
// adds denies and removes credentials, never fails a run; a run that needed Bedrock meets the deny at the proxy with the
// ordinary refusal. A resident captured session is withheld by its grant as well (bedrockAuth.residentGrant): no mint or
// redeem door sees it after dispatch.
func narrowCeilingBedrockLane(w withholding, llm *llmTransport, mitmHosts *[]string, injections *[]runner.InjectionGrant, sandboxEnv map[string]string) (lanes, droppedInjection []string) {
	if llm == nil || !llm.bedrockReady {
		return nil, nil
	}
	if g := llm.bedrock.residentGrant; !w.withheldAny(llm.bedrock.egressHosts) && (g == nil || !w.grantWithheld(*g)) {
		return nil, nil
	}
	laneHosts := llm.bedrock.egressHosts // read before the lane is reset below
	laneHost := func(h string) bool {
		return slices.ContainsFunc(laneHosts, func(x string) bool {
			return strings.EqualFold(componentMITMHost(x), componentMITMHost(h))
		})
	}
	// By KEY, from the plan applyBedrockTransport actually wrote: deleting by an
	// "AWS_" prefix would also take an env_secret grant's variable (resolved
	// after this phase today, but the provenance is what makes it correct rather
	// than the ordering).
	for k := range llm.bedrock.env {
		delete(sandboxEnv, k)
	}
	llm.bedrock = bedrockAuth{}
	llm.bedrockReady = false
	llm.injectBedrockBearer = false
	// The captured-SSO lane's grant is authored BEFORE this phase (resolveLLMInjections),
	// so clearing the flag is not enough: its injection rule and portal.sso MITM entry
	// are dropped below with the rest of the lane's own hosts.
	llm.injectBedrockSSO = false
	llm.secretEnvKeys = nil
	// Only the lane's own hosts: the shared list also carries the AWS CLI row's portal
	// entry, which the ceiling did not deny and whose injection rule stays.
	if mitmHosts != nil {
		*mitmHosts = slices.DeleteFunc(*mitmHosts, func(entry string) bool {
			return laneHost(strings.TrimPrefix(entry, "http://"))
		})
	}
	if injections != nil {
		kept := (*injections)[:0:0]
		for _, in := range *injections {
			if laneHost(in.Rule.Host) {
				droppedInjection = append(droppedInjection, in.Rule.Host)
				continue
			}
			kept = append(kept, in)
		}
		*injections = kept
	}
	return []string{bedrockCeilingLane}, droppedInjection
}

// mpRunHeaderWithheld refuses a run whose provider's gateway header from the secret store, or its gateway's
// credential, is withheld.
const mpRunHeaderWithheld = "Model provider %s sends its gateway a %s header from the secret store, which this run is not given " +
	"(the Wardyn boundary, a restriction, your walls or your unit withholds it or its gateway), so nothing was started. " +
	"A run never goes with only part of a gateway's headers; ask your admin."

// keepProviderSecretHeaders refuses the run, and reports false, when any secret-backed gateway header it would send
// is withheld: its grant by kind or scope (grantWithheld; eligible_grants never names one), a host of its rule
// withheld, the gateway's own credential injection dropped (by the ceiling or as unbound), or the Wardyn boundary's
// provider_secret_headers, read in either mode, not allowing it (absent allows none; an unread boundary allows
// none). It runs after reassertCeilingDenies, on the injections it kept, so a call never goes with part of a
// gateway's headers or without its credential. A revive applies the same rules (reassertProxyCeiling).
func (s *Server) keepProviderSecretHeaders(ctx context.Context, run types.AgentRun, w withholding, injections []runner.InjectionGrant, headers []providerSecretHeaderGrant) bool {
	h, withheld := s.withheldSecretHeader(ctx, w, injections, headers)
	if !withheld {
		return true
	}
	s.refuseProviderDispatch(ctx, run, types.ModelProviderCustomEndpoint, providerDenial{msg: fmt.Sprintf(mpRunHeaderWithheld, h.provider, h.header)},
		map[string]any{"reason": reasonProviderHeaderWithheld, "header": h.header, "header_provider": h.provider})
	return false
}

// withheldSecretHeader is keepProviderSecretHeaders' decision: the first header the run may not send.
func (s *Server) withheldSecretHeader(ctx context.Context, w withholding, injections []runner.InjectionGrant, headers []providerSecretHeaderGrant) (providerSecretHeaderGrant, bool) {
	if len(headers) == 0 {
		return providerSecretHeaderGrant{}, false
	}
	b, berr := s.governanceBoundary(ctx)
	for _, h := range headers {
		credential := slices.ContainsFunc(injections, func(in runner.InjectionGrant) bool { return hostEqual(in.Rule.Host, h.cfg.Host) })
		if w.credentialWithheld(h.spec) || slices.ContainsFunc(h.cfg.Hosts(), w.withheld) || !credential ||
			berr != nil || !secretHeaderCoversAll(b.Spec.ProviderSecretHeaders, h.cfg.Hosts(), h.header, h.source) {
			return h, true
		}
	}
	return providerSecretHeaderGrant{}, false
}

// providerSecretHeaderConfigs is ProxyConfig.LLMSecretHeaders: each header's rule and grant; nil with none.
func providerSecretHeaderConfigs(headers []providerSecretHeaderGrant) []proxy.InjectionConfig {
	var out []proxy.InjectionConfig
	for _, h := range headers {
		out = append(out, h.cfg)
	}
	return out
}
