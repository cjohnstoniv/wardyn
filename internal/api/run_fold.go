// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// foldMode is the door a run request is folded for. The three doors share one
// fold so Review and the policy preview cannot drift from the launch they
// describe; what differs between them is named by a step's modes in
// runFoldSteps or by an explicit f.mode test inside a step, both of which
// TestPreflightMirrorsLaunchGates reads.
type foldMode uint8

const (
	foldCreate    foldMode = 1 << iota // POST /runs: real gates, audited, renews, persists afterwards
	foldPreflight                      // POST /runs/preflight: launch's refusals, dry, no row
	foldPreview                        // the policy preview: no credential values, no capacity probes
	foldAll       = foldCreate | foldPreflight | foldPreview
)

// runFold is one request's trip through runFoldSteps: the inputs the door's
// prologue decided, and what each step resolved for the steps after it and for
// the door's own edge (create's persistence and audit, Review's grading, the
// preview's facts).
type runFold struct {
	mode    foldMode
	w       http.ResponseWriter
	r       *http.Request
	req     *createRunRequest
	ceiling governanceCeiling
	reqCC   types.ConfinementClass
	// baseline is the operator's egress baseline, read ONCE per request by stepBaseline: the
	// confinement floor, the autonomy posture and the door's own grading and facts all read this
	// value, so one request cannot grade on two sets.
	baseline composer.Baseline

	spec          types.RunPolicySpec
	policyID      *uuid.UUID
	policyWarns   []string
	source        policySourceRecord
	ephemeralDirs []string
	// drives are the run's authorized drives (stepDrive), and driveMounts their
	// mounts at create and preflight; the preview resolves no mount.
	drives      []runDrive
	driveMounts []types.DriveMount
	// keep is the drive keep_work_folder makes at create (stepDrive); nil when not asked.
	keep *keptWorkFolder
	// keptPin is the Mac a resumed machine is kept on, which placement holds the run to (stepPlacement);
	// machine is what dispatch inserts or claims for a request with machine (stepKeptMachine). nil when not asked.
	keptPin *uuid.UUID
	machine *keptMachinePlan
	// seed is what seeding the request's workspaces decided (attached first,
	// the primary leading); wsRefs adds every other one the spec references.
	seed   workspaceSeed
	wsRefs []types.Workspace
	// carriedImage is the base image a policy-carried workspace sets when neither the request nor an attached
	// workspace chose one, which dispatch then uses (resolveCreateRunImage); stepWorkspaces holds it to the
	// digest rule.
	carriedImage string
	// signinImageUngranted: the person's own image keeps its desktop sign-ins
	// off at dispatch (signinVariantUngranted), decided here with the caller's
	// identity, which the detached launch does not hold.
	signinImageUngranted bool
	// imageBuildRefusal is the image's registration or builder refusal, found by stepSeedWorkspace and answered
	// by stepImageBuild once the floor and the placement gates have answered. nil when the image passed.
	imageBuildRefusal *runRefusal
	// attachments is the run's mount map and startFolder its one working
	// directory (WARDYN_START_FOLDER), both from stepWorkspaces.
	attachments        []client.RunAttachment
	startFolder        string
	present            map[string]bool
	reqEvents          []requirementAuditEntry
	directGitHubAdded  []string
	comps              runComponents
	enforced           types.ConfinementClass
	placed             backendPlacement                // the barriers the placement enforces, as stepConfinement read them (Review's backend row)
	confinementDefault runnerpool.BarrierDefaultSource // who chose enforced when the request named no class
	confinementRaised  bool                            // the blast-radius floor lifted enforced to CC3 (dry doors only)
	mpChoice           runProviderChoice
	modelCred          modelCredentialFacts
	autonomy           types.AutonomyResolution
	autonomyWarns      []string
	innerWalls         *types.HarnessInnerWalls // stepToolPolicy: the started harness's walls, frozen on the run row
	scmSite            types.SiteConfig
	adoGrade           adoEntraGrade
	bedrockGrade       bedrockCredGrade
	adoNarrowed        string
	adoDecline         adoLaneDecline // stepADOStanding: why the run is not on the per-person Azure DevOps lane
	fitWarnings        []string
	end                createEnd
	prov               []provenanceRow
	pushSets           []types.PushRuleSet
	// place is where the run goes (stepPlacement): the resolved pool and the fully eligible targets.
	place runPlacement
	// mainDrive is the main drive's size (stepMainDrive).
	mainDrive mainDrive
	// queued says the run waits for a slot (pool-queue.md section 6): its pool has a concurrent-run cap,
	// set by stepPlacement at create and Review. A waiting run renews no credential, takes no host
	// capacity or deployment slot, and is refused for its size only when it can never fit; promotion
	// applies the rest when a slot frees.
	queued bool
	// schedule is a scheduled launch's start (start_at), set by stepPlacement; such a run always waits.
	// nil on the queue's start, which replays the request after its time.
	schedule *runSchedule
	// promoted says the fold is the queue's start replaying a promoted run: promotion has already
	// admitted it against the host, the deployment cap and the fit, so those steps stand down.
	promoted bool
	// barrierOptions are Review's barriers for the resolved pool under this draft's floors (stepConfinement).
	barrierOptions []client.BarrierOption
	// harnesses is a run-mode request's harness set and image the image that
	// carries it (stepHarnessSet; nil when a custom image or workspace decides);
	// harnessChoices is each harness's model-provider choice (stepModelProvider).
	harnesses      []types.RunHarness
	image          *client.ImageFact
	harnessChoices []harnessChoice
	// localDelivery is the credential delivery policy and trust class a local run was judged at
	// (stepLocalEligibility); create persists its grants by the same judgement, never a second read.
	localDelivery localJudgement
	// admission is the image admission verdict for the member's image (stepImageAdmission), which the run row
	// and the run.create row carry; nil when no check applied.
	admission  *types.ImageAdmissionVerdict
	containers []types.RunExtraContainer // the run's extras with their verdicts (stepContainerAdmission); nil for none
	// adopted is an adopted run's terms (stepPodAdoption), its containers' images pinned by admission
	// (stepContainerAdmission); nil for any other run. adoptionTicket is its plain ticket, read at create only: it
	// rides the 201 once and is never stored, audited or logged.
	adopted        *types.RunPodAdoption
	adoptionTicket string
	// windowsFold is stepWindowsImage's: a windows_vm run's registered image and the seat it takes.
	windowsFold

	// confinementStrongest: the class the profile's strongest_offered raised enforced to, "" for none (raiseToStrongest).
	confinementStrongest strongestRaised
}

// runFoldStep is one gate or fold of the shared sequence. run writes its own
// refusal and returns false once it has answered.
type runFoldStep struct {
	run   func(s *Server, f *runFold, rec *foldRecorder) bool
	modes foldMode
}

// runFoldSteps is every gate between a decoded, authorized run request and create's mint, in the order all
// three doors meet them. Adding a gate is one entry here plus its name in TestPreflightMirrorsLaunchGates'
// pinned list. The ORDER is security-relevant and is the contract; do not sort it:
//
//   - Request contract first; policy before any grant (later steps read the clamped spec); workspace seed,
//     then the drive.
//   - Requirements, the GitHub union and components before the confinement floor, which reads the grants and
//     hosts they add (invariant 5); the dry doors' derived egress after every gate (unionRunEgress).
//   - Placement before drives, resources and local eligibility; image admission, host capacity, the run cap
//     and the quota fit last, so a refusal leaves no identity and no run row.
//   - Confinement, provider, model pick, autonomy; the tool lane after it; No network after the last
//     host-adding step; the policy pin after the last spec writer.
var runFoldSteps = []runFoldStep{
	{(*Server).stepRunContract, foldAll},
	// A pinned portal's unit right after the contract: the ceiling arrives resolved, so the picked
	// context is checked before any later step spends work on a launch the portal may not make.
	{(*Server).stepPortalUnit, foldAll},
	// The egress baseline is read once after request validation; the floor, the autonomy posture
	// and the door's grading read that one value.
	{(*Server).stepBaseline, foldAll},
	// Policy first: the member clamp and grant narrowing run before anything is granted, and every
	// later step reads the clamped spec.
	{(*Server).stepPolicy, foldAll},
	{(*Server).stepWindowsImage, foldAll},
	{(*Server).stepComputerFolderDataOut, foldAll},
	{(*Server).stepLocalFolderWalls, foldAll},
	// Workspace seed after policy, the drive after the seed: seeding can set req.Image, so its
	// re-checks follow it, and its onboarding gate is the chokepoint on the resolved spec that no drive may answer before.
	{(*Server).stepSeedWorkspace, foldAll},
	// An Azure DevOps card edit on a policy that names no set, straight after the seed: it narrows the
	// default profile of the row that admits the run's repository, which a selected workspace names only once seeded.
	{(*Server).stepADOOverride, foldAll},
	{(*Server).stepDrive, foldAll},
	{(*Server).stepWorkspaces, foldAll},
	// The harness set after the workspaces: every included harness meets the primary's doors, and the
	// set's image refusals read the seeded image and the workspaces' base images.
	{(*Server).stepHarnessSet, foldAll},
	{(*Server).stepPushRuleSets, foldAll},
	{(*Server).stepPreviewEgress, foldPreflight | foldPreview},
	// Workspace requirements, the direct-GitHub union and components come before the confinement floor: the CC3
	// blast-radius floor reads the grants and hosts they add (invariant 5), and components see what admins already
	// credentialed. The dry doors widen workspace egress before the requirements fold; create widens after the mint (unionRunEgress).
	{(*Server).stepRequirements, foldAll},
	{(*Server).stepGitHubEgress, foldAll},
	{(*Server).stepComponents, foldAll},
	// A placement the caller's profile denies is refused first of the placement steps, so no later step
	// spends work on a run that cannot be placed.
	{(*Server).stepPlacementDenied, foldAll},
	// Placement straight after that: the pool resolves (a missing or stale default refuses, never falls back),
	// the run's size is bounded by the pool, governance, the deployment and the runners' capacity, its candidates meet
	// the policy floor and that applied size one by one, and the fully eligible set waits for create to pick a target by run id.
	{(*Server).stepPlacement, foldAll},
	{(*Server).stepLocalFolderWallsPlaced, foldAll},
	{(*Server).stepScheduleDoor, foldAll},
	// The drives against the resolved pool straight after placement, so a drive the pool's runners cannot
	// mount refuses before the run is sized.
	{(*Server).stepDriveEligibility, foldAll},
	// Resources straight after placement: the applied size is written into the spec, so host capacity, the quota
	// fit and dispatch read what the dry doors report.
	{(*Server).stepResources, foldAll},
	{(*Server).stepContainersBudget, foldAll},
	{(*Server).stepContainersRecording, foldAll},
	{(*Server).stepContainersNetwork, foldAll},
	// Local eligibility straight after placement, before anything can renew or mint: the admitted plan's refusals
	// and the unsupported-local refusal answer before the confinement floor and the provider's liveness step.
	{(*Server).stepLocalEligibility, foldAll},
	// Confinement, then the model provider, then autonomy: the autonomy grade reads the enforced class and the
	// chosen model credential.
	{(*Server).stepConfinement, foldAll},
	// The run's placement capability: a floor the pool does not allow and a placement that cannot run the request
	// are answered first at every door, and create answers a class its runner lacks first too. The dry doors only read
	// that class, so Review's refusal carries confinement_class_offered.
	{(*Server).stepPlacementCapability, foldAll},
	// An adopted pod's terms right after the run's placement capability: the placement, the recording rule, the
	// start-after-readback switch and the containers' size, before the gates that read what an adopted run lacks.
	{(*Server).stepPodAdoption, foldAll},
	// The image's registration and builder refusal right after the run's placement capability (see above).
	{(*Server).stepImageBuild, foldAll},
	{(*Server).stepGPU, foldAll},
	// The extras' budget sits right after the resources it reads, their placement right after the run's placement
	// capability, and their image admission right after the run's, for the same reason.
	{(*Server).stepContainersPlacement, foldAll},
	{(*Server).stepMCPSandbox, foldAll},
	{(*Server).stepWindowsPlacement, foldAll},
	{(*Server).stepMainDrive, foldAll},
	{(*Server).stepModelProvider, foldAll},
	// The model pick straight after the provider, since it is judged against that provider's list.
	{(*Server).stepModelPick, foldAll},
	{(*Server).stepDenyLists, foldAll},
	{(*Server).stepAWSCLIProfile, foldAll},
	{(*Server).stepAllowedModelsChecked, foldAll},
	{(*Server).stepModelBudgetMetered, foldAll},
	{(*Server).stepAutonomy, foldAll},
	// The tool lane after autonomy, the last step that can put the run on the gated lane: a person's rule, or a
	// policy rule that holds or blocks, puts a background run there too, and the person's allows are held to the
	// policy with the lane's default under it.
	{(*Server).stepToolPolicy, foldAll},
	// A No network launch's refusal straight after the tool policy, the last step that adds a host: every host
	// source the fold can see is known by then.
	{(*Server).stepNoNetwork, foldAll},
	// A workload's policy pin straight after that: the tool policy is the last step every door runs that writes
	// the spec, so the pin's digest holds every step that changes the run's policy, and a launch off its pin is
	// refused before anything is minted or written (launchPolicyDigest).
	{(*Server).stepPolicyPin, foldAll},
	// A macOS VM's hold straight after the tool lane: autonomy and the inner walls have derived the hold by then,
	// and the VM cannot hold a tool call.
	{(*Server).stepMacOSHold, foldAll},
	{(*Server).stepMacWindow, foldAll},
	// A kept machine after the window at start: its own Mac, its pool, governance, desktop sign-ins and the run's
	// lasting credentials are all resolved by then.
	{(*Server).stepKeptMachine, foldAll},
	{(*Server).stepGitHubCLIRepo, foldCreate | foldPreflight},
	// Azure DevOps standing and PAT narrowing read autonomy's site snapshot.
	{(*Server).stepADOStanding, foldAll},
	{(*Server).stepPATNarrowing, foldPreflight | foldPreview},
	// The run's end reads the resolved pool, the governance ceiling and the deployment, so it sits after
	// placement and refuses before capacity.
	{(*Server).stepRunEnd, foldAll},
	// Image admission after every cheaper gate, since it is the one step that reads a registry, and before
	// capacity, so its refusal also leaves no identity and no run row.
	{(*Server).stepImageAdmission, foldCreate | foldPreflight},
	{(*Server).stepContainerAdmission, foldCreate | foldPreflight},
	// Host capacity, the run cap and the quota fit last, so a refusal leaves no identity and no run row.
	{(*Server).stepHostCapacity, foldCreate | foldPreflight},
	{(*Server).stepRunCap, foldCreate | foldPreflight},
	{(*Server).stepRunFit, foldCreate | foldPreflight},
	// The dry doors' derived egress after every gate: create adds those hosts after the mint (unionRunEgress),
	// so nothing above may grade them.
	{(*Server).stepDerivedEgress, foldPreflight | foldPreview},
}

// foldRunRequest runs runFoldSteps for mode over a request the door has
// already decoded and authorized. ok=false means a step has answered.
//
// The preflight door passes no reqCC: it parses confinement_class inside
// stepConfinement, where launch's order meets it.
func (s *Server) foldRunRequest(w http.ResponseWriter, r *http.Request, mode foldMode,
	req *createRunRequest, ceiling governanceCeiling, reqCC types.ConfinementClass,
) (runFold, bool) {
	ctx := context.WithValue(r.Context(), workspaceListKey{}, &workspaceListMemo{})
	r = r.WithContext(context.WithValue(ctx, admittedCarriersKey{}, &admittedCarriers{}))
	f := runFold{mode: mode, w: w, r: r, req: req, ceiling: ceiling, reqCC: reqCC, promoted: startingPromoted(r.Context())}
	rec := &foldRecorder{}
	for _, step := range runFoldSteps {
		if step.modes&mode != 0 && !step.run(s, &f, rec) {
			return runFold{}, false
		}
	}
	f.prov = rec.result()
	return f, true
}

// mountsDrives reports whether a run mounts any drive, the kept work folder included.
func mountsDrives(drives []runDrive, keep *keptWorkFolder) bool {
	return len(drives) > 0 || keep != nil
}
