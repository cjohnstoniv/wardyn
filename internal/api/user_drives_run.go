// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The RUN seam for user drives: turning `drive: {enabled, read_only}` on a create-run request into the mount a
// runner executes, or into the one refusal that explains why there is none. Its own file, beside runs_create.go,
// for the 1000-line gate and because a security seam reads better whole.
// Three refusal shapes: the profile's door is shut = 403 + authz.denied; the group snapshot is unreadable = 403
// groups_snapshot_stale; everything else = 422, NO audit (denyUserRunQuota's split). The split is about the CALLER:
// a door refusal is an authorization event a SIEM should see, while "no drive is allocated to you" is an unmet
// precondition that would bury the real denials. Enabled but unmountable is an error, not a quiet launch: a run
// that silently lacks its storage writes its work into a container layer deleted at teardown, so every arm REFUSES.
// The resolved mount travels on dispatchParams beside the governance ceiling's dispatch-time input, NOT on the run row
// (no migration): the window belongs to ONE launch; re-resolving at dispatch is impossible (the row carries only CreatedBy,
// not the identity resolution keys on), so a revoke takes effect on the next run, as reassertCeilingDenies does. A run
// promoted from a pool queue replays the create fold (run_queue_start.go), so it resolves the drive again at that start.
package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// driveRefusalReasons is the CLOSED label set wardyn_drive_refusals_total
// carries, in the order /metrics prints them — every series present from the
// first scrape, so a dashboard does not have to wait for a refusal to learn the
// label exists, and an alert on a rate can be written before the first one.
//
// One entry per arm below. A refusal with no reason in this list cannot be
// recorded, which is the point: adding an arm means naming it here, and naming
// it here is what makes it operable.
// The driveRefusal* reason values themselves live in reasons.go (#656 slice 2
// review round: TestReasonDocsMatchReasonsGo only reads that file, so every
// wire-visible reason's literal belongs there, not scattered beside each
// lane).
var driveRefusalReasons = []string{
	driveRefusalNoAllocation, driveRefusalPaused, driveRefusalRunnerCannotMount,
	driveRefusalBackendElsewhere, driveRefusalCeilingMoved, driveRefusalHomeMissing,
	driveRefusalHomeUnreadable, driveRefusalShareUnreachable, driveRefusalReadOnly, driveRefusalDrivesDisabled,
	driveRefusalReclaiming,
}

// refuseDrive is the ONE place a run is told it cannot have its drive: it writes the member's frozen sentence,
// counts the refusal by reason, and logs the operator's half, in that order and never one without the others.
// Before it, five of the six arms recorded nothing: a refused drive was a 422 to the member and silence
// everywhere else, so a missing share home reached an operator as a support ticket or not at all.
// The member gets driveRefusal's sentence and nothing else; the operator's diagnosis (the drive, the backend, the
// path, the roots) goes to slog, so attrs may name the operator's filesystem and the message may not (the split
// driveShareIsBindable argues). Not an audit row: an audit row is an authorization event about a principal's
// attempt, and a NAS outage recorded as "bob was denied" would tell an auditor the wrong story.
func (s *Server) refuseDrive(w http.ResponseWriter, status int, reason, member string, attrs ...any) {
	s.metrics.driveRefused(reason)
	slog.Warn("wardynd: user drive: a run was refused its drive",
		append([]any{slog.String("reason", reason)}, attrs...)...)
	// #656: reason was already the metric/log class (driveRefusalReasons); the
	// wire now gets the same one, not a second vocabulary for the same cause.
	writeErrorReason(w, status, reason, driveRefusal(member))
}

// driveDoorProfile names the governance profile whose DenyUserDrive DOOR is shut for this caller, or "" when the
// door is open. ONE predicate, read by the enforcement path (userDriveDoorRefusal's 403) and the display path
// (userDriveDeniedByUnit, the /me field) alike: two spellings of one authz rule is one place a widening can hide.
// Keyed on ceiling.Profile != nil, the scoping rule every limit in denyUserGovernance follows: an UNASSIGNED
// member has no profile, so there is no door. And on !isOperator, belt to that braces: the operator exemption
// should be readable at the site it applies to. An operator's drive still RESOLVES; only the door does not apply.
func (s *Server) driveDoorProfile(ctx context.Context, ceiling governanceCeiling) (string, bool) {
	if s.runUngoverned(ctx) {
		return "", false
	}
	return driveDoorShut(ceiling)
}

// driveDoorShut is the door WITHOUT the caller: does THIS ceiling deny mounting
// a drive, and under which profile's name.
//
// Split out because the admin PREVIEW asks the same question about somebody
// else — it resolves the ceiling for the CLAIMS an admin typed, where the
// caller's own operator status is not the question and would answer "open" for
// every previewed principal. Two spellings of one authz rule is one place a
// widening can hide, so the rule stays here and only the exemption moves.
func driveDoorShut(ceiling governanceCeiling) (string, bool) {
	if ceiling.Unit == nil || !ceiling.Limits.DenyUserDrive {
		return "", false
	}
	// The DECISION is the bool, never the name: a profile row's name is TEXT NOT
	// NULL UNIQUE with no non-empty CHECK, so returning the name alone made a
	// blank-named profile with DenyUserDrive set read as "no door" and fail OPEN
	// at the enforcement site. The name is display only.
	return ceiling.Unit.Name, true
}

// driveDeniedByUnitMsg is the door's frozen member sentence
// (DRIVE_MEMBER.DENIED_DRIVE), composed once because two surfaces ship it: the
// enforcement 403 below and the admin preview, which answers a claim set the
// door would refuse with the same bytes rather than a paraphrase.
//
// No backticks. §7's header note makes a backticked substring in the canon a
// MONO SPAN the console applies at display time, never characters on the wire —
// the rule ValidateAuthoredTarget's reserved-target refusal already follows, and
// the canon module (ui/src/app/lib/user-drives-copy.ts) carries none. The wire
// bytes are the canon's bytes; the console renders `drive` as mono itself.
func driveDeniedByUnitMsg(profile string) string {
	return fmt.Sprintf("mounting a user drive is not allowed by your governance profile %q. Launch without drive.", profile)
}

// driveIsMountableHere is the pair of refusals that are about the DEPLOYMENT and this allocation, with no run
// request in them, which is why they live apart from driveMountFor: the admin PREVIEW has to answer them too. It writes
// its own 422 and returns false once it has.
//  0. The runner cannot bind a drive at all (runner.Capabilities.UserDrives). Checked first because it is the
//     dominant fact (no request can satisfy it on this build), and for the reason resolveEnforcedConfinement checks
//     ConfinementClasses: the control plane must refuse to schedule a run demanding more than the driver declares.
//     A Capabilities error is a 503, not a 422 ("cannot" vs "cannot tell"). It reuses REFUSED_BACKEND, so no member
//     string is added, and is scoped to a wired runner, as that sibling gate is.
//  1. Backend unavailable here. A drive's backend names exactly one substrate (types.DriveBackend.RunnerTarget) and
//     the write boundary refuses a mismatched one, so this fires only for a row valid when written and not now (a
//     deployment that re-pointed WARDYN_RUNNER). Re-checked rather than trusted.
//  2. The share is not there (host_path only; see driveShareIsBindable).
func (s *Server) driveIsMountableHere(ctx context.Context, w http.ResponseWriter, resolved types.ResolvedDrive, at drivePlace) bool {
	f := s.driveBindFailureHere(ctx, resolved, at)
	if f == nil {
		return true
	}
	f.write(s, w)
	return false
}

// driveBindFailure is ONE deployment-side refusal, DECIDED but not yet written: the status, the metric's reason
// token, the member sentence and the operator's log attributes. The launch door and the admin preview WRITE it;
// /me needs the same answer as a fact ("would this allocation bind here") and must not write anything, count a
// refusal or log one: a /me poll is a display read on a timer, so a throwaway ResponseWriter would inflate
// wardyn_user_drive_refused_total and fill the log with WARNs. A reason of "" is the ONE arm that is not a drive
// refusal: the runner could not be asked, a 503 about the deployment that carries no metric today. Modelled
// rather than special-cased at the call sites.
type driveBindFailure struct {
	status int
	reason string
	member string
	attrs  []any
	// silent suppresses the metric and the WARN while keeping the body byte-
	// identical. It is set on ONE arm: the probe returned because the CALLER's
	// context ended, not because the share failed to answer. driveShareProbe's
	// cancel arm and its timeout arm are indistinguishable from their return
	// values, so counting both inflated the one counter that is supposed to mean
	// "this deployment's shares stopped answering" with clients that closed the
	// tab.
	silent bool
}

// body is the refusal's wire text, in ONE place: the frozen member sentence
// wrapped by driveRefusal for a real drive refusal, and the bare operator
// sentence for the runner-unavailable arm. The admin PREVIEW writes this without
// the metric and the WARN, so the two audiences cannot drift in the string.
func (f *driveBindFailure) body() string {
	if f.reason == "" {
		return f.member
	}
	return driveRefusal(f.member)
}

// write emits the failure the way the enforcement door always has: refuseDrive
// (metric + WARN + the frozen member sentence) for a real refusal, and the plain
// 503 for the runner-unavailable arm.
func (f *driveBindFailure) write(s *Server, w http.ResponseWriter) {
	if f.reason == "" || f.silent {
		// #656: deliberately still a bare writeError — f.reason=="" is the
		// runner-unavailable arm (a 503 about the deployment, no class), and
		// silent's whole point is not counting or naming this refusal the way a
		// real one is (see driveBindFailure's own doc comment); giving it a wire
		// class here would undo that.
		writeError(w, f.status, f.body())
		return
	}
	s.refuseDrive(w, f.status, f.reason, f.member, f.attrs...)
}

// driveBindFailureHere is driveIsMountableHere's DECISION, with no writer, no
// metric and no log — nil means "this deployment would bind it". at is where the
// run mounts it: on a person's own runner only a second place bound to that
// runner binds, and that runner checks the path against its owner's roots
// (drivePathsOn, then its own driver), so none of the organisation's checks
// below apply there.
func (s *Server) driveBindFailureHere(ctx context.Context, resolved types.ResolvedDrive, at drivePlace) *driveBindFailure {
	// A disk drive mounts only where it is kept; stepDriveEligibility has held the run to a macOS VM.
	if disk := resolved.Drive.Backend == types.DriveBackendMacDisk; at.runner != nil || disk {
		if msg := s.driveOnRunner(ctx, resolved.Drive, at.runner, at.macOS); msg != "" {
			return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalBackendElsewhere,
				member: strings.TrimPrefix(msg, "drive: "), attrs: []any{slog.String("drive", resolved.Drive.Name)}}
		}
		return nil
	}
	if s.cfg.Runner != nil {
		caps, cerr := s.cfg.Runner.Capabilities(ctx)
		if cerr != nil {
			return &driveBindFailure{status: http.StatusServiceUnavailable,
				member: loggedMsg(ctx, "runner capabilities unavailable", cerr)}
		}
		if !caps.UserDrives {
			return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalRunnerCannotMount,
				member: fmt.Sprintf("this deployment cannot mount your drive (its runner %q does not mount drives)", caps.Driver),
				attrs:  []any{slog.String("drive", resolved.Drive.Name), slog.String("driver", caps.Driver)}}
		}
	}
	if target := resolved.Drive.Backend.RunnerTarget(); target != s.cfg.RunnerTarget {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalBackendElsewhere,
			member: fmt.Sprintf("this deployment cannot mount your drive (it is a %q drive and this deployment dispatches to %q)",
				resolved.Drive.Backend, s.cfg.RunnerTarget),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("backend", string(resolved.Drive.Backend)),
				slog.String("backend_runner", target), slog.String("deployment_runner", s.cfg.RunnerTarget)}}
	}
	return s.driveShareBindFailure(ctx, resolved)
}

// driveMountFor folds a resolved drive and the run request into the mount, or writes the 422 that says why it
// cannot. Three refusals, all the same class: the caller is authorized, the allocation exists, and this particular
// RUN cannot have it. The first two are driveIsMountableHere's, shared with the preview; the third is this seam's
// alone, because only it holds a request.
//
//	Widening. read_only:false against a read-only allocation is refused rather than ignored: honouring the
//	allocation silently would launch a run the member believes is writable. The narrow direction (read_only:true
//	on a writable allocation) is always honoured: that is what NARROW-ONLY means, and it matches
//	WorkspaceSelection.ReadOnly exactly.
func (s *Server) driveMountFor(ctx context.Context, w http.ResponseWriter, d runDrive, at drivePlace) (*types.DriveMount, bool) {
	resolved := d.resolved
	if !s.runDriveMountableHere(ctx, w, d, at) {
		return nil, false
	}
	// On a person's own runner the mount carries the drive's stored binding, read before the swap, never the
	// runner placement chose: the local plan's RuleBound gate (drivePathsOn) then holds the bound runner to the
	// run's own, a second check beside driveBindFailureHere's.
	// A disk drive has no second place: it carries the Mac it is kept on.
	var bound *uuid.UUID
	var namespace string
	switch {
	case d.place != nil:
		// Kept on an organisation runner: the same claim, on that runner, in its place's namespace (run_drive_places.go).
		bound, namespace = &d.place.RunnerID, d.place.RunsNamespace
	case resolved.Drive.Backend == types.DriveBackendMacDisk:
		bound = resolved.Drive.HomeRunnerID
	case at.runner != nil && resolved.Tier == types.DriveSubjectPortal:
		// A portal's folder has no second place: the resolve already refuses a drive that has one, and this is the second
		// stop, so the mount is never recomputed as an ordinary host path.
		slog.Warn("wardynd: user drive: a portal's drive resolved to a second place and mounts nothing", slog.String("drive", resolved.Drive.Name))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonDriveNotAllocatedToPortal), portalDriveNotAllocatedMsg)
		return nil, false
	case at.runner != nil:
		bound = resolved.Drive.AltRunnerID
		resolved = secondPlaceResolved(resolved)
	}
	if refusal := driveReadOnlyRefusal(d.narrow, resolved); refusal != nil {
		refusal.drive.write(s, w)
		return nil, false
	}
	if f := s.driveReclaimFailure(ctx, resolved); f != nil {
		f.write(s, w)
		return nil, false
	}

	return &types.DriveMount{
		// The row's id, carried so a driver's labels and an offboarding sweep
		// can group by the DRIVE. ObjectName cannot answer that: it is
		// per-principal by construction.
		DriveID:    resolved.Drive.ID,
		Backend:    resolved.Drive.Backend,
		ObjectName: resolved.ObjectName,
		// THIS drive's own share root, so the Docker driver can bound the bind to
		// the tree this row was authored against and not merely to the union of
		// every root the deployment allows. Copied verbatim from the resolved row
		// — the driver must never re-join a root and a home, and the two bounds
		// (the operator's env ceiling, this drive's root) are deliberately both
		// asserted there. Empty for every non-host_path backend, which has no
		// host tree; the driver treats an empty one on a share as a refusal.
		HostRoot: resolved.Drive.HostRoot,
		// The drive's human name, for the run.drive.mount audit row's Target
		// ("<drive>/<home>" on a share) — the member reads which drive and which
		// directory, and the absolute host path stays in the payload's `object`.
		DriveName: resolved.Drive.Name,
		// The provisioner a managed claim asks for, carried so the k8s substrate
		// never has to read the drive row it was resolved from.
		StorageClass: resolved.Drive.StorageClass,
		HomeName:     resolved.HomeName,
		// The resolver's fingerprint of the principal the home was derived from,
		// carried verbatim rather than recomputed. This seam holds the request
		// and the folded allocation, never the claims — and a second derivation
		// from a differently-picked claim is precisely the drift the label the
		// driver stamps from it exists to catch.
		SubjectHash: resolved.SubjectHash,
		// The derived path (runner.DriveTargetFor), carried rather than assumed,
		// so the path the runner binds at and the paths validateWorkspaceSources/
		// validatePolicySpec refuse to let anyone else name are the SAME symbols.
		Target:      d.target,
		ReadOnly:    d.readOnly(),
		SizeMiB:     resolved.SizeMiB,
		Enforcement: resolved.Enforcement,
		Team:        resolved.Team,
		RunnerID:    bound,
		Namespace:   namespace,
	}, true
}

// driveShareBindFailure is driveMountFor's host_path arm (driveBindFailureHere is its only caller): the facts a share
// bind depends on that the row cannot carry, re-established at the mount. It writes its own 422 and returns false once
// it has. host_path ONLY; every other backend is created by Wardyn on first use or refused by the driver.
// (1) The env ceiling is re-checked: UserDriveHostRootCheck ran when the row was authored, but it is over
// WARDYN_USER_DRIVE_HOST_ROOTS and the host filesystem, neither in the row, and the path is bound into OTHER PEOPLE's
// sandboxes. It takes the REFUSED_BACKEND shape; the diagnosis (host_root, the roots) goes to slog, never into the 422.
// (2) The directory must exist and be one. Wardyn never mkdir's on a share, and a bind of a missing source is where
// Docker creates an empty root-owned directory on the operator's share.
// (3) It must answer within a bound: stat on an NFS/SMB mount can block forever inside a run-create request, and the
// syscall is uncancellable (the goroutine outlives the wait). A timeout is its own refusal, never "that directory is
// not there". GET /me runs this same decision, so the strand short-circuit in driveShareProbe is load-bearing.
// ponytail: one os.Stat, on a path already derived, once per share generation.

// driveShareBindFailure is the share half of driveBindFailureHere's DECISION, with no writer — see
// driveBindFailure for why the two audiences are split.
func (s *Server) driveShareBindFailure(ctx context.Context, resolved types.ResolvedDrive) *driveBindFailure {
	if resolved.Drive.Backend != types.DriveBackendHostPath {
		return nil
	}
	rootErr, ok := s.driveShareProbe(ctx, "root:"+resolved.Drive.HostRoot,
		func() error { return s.userDriveHostRootCheck()(resolved.Drive.HostRoot) })
	if !ok {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalShareUnreachable,
			member: fmt.Sprintf("this deployment cannot mount your drive (drive %q did not answer in time — ask an admin)",
				resolved.Drive.Name),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("host_root", resolved.Drive.HostRoot),
				slog.Duration("timeout", driveShareProbeTimeout)},
			// The caller gave up, not the share: driveShareProbe returns
			// the same (nil, false) for its timeout and for ctx.Done, and only
			// the caller can tell them apart. A member who closed the tab is not
			// a share that stopped answering, and counting it as one is how the
			// refusal metric stops meaning anything.
			silent: ctx.Err() != nil}
	}
	if err := rootErr; err != nil {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalCeilingMoved,
			member: fmt.Sprintf("this deployment cannot mount your drive (drive %q is on a share this deployment does not allow — ask an admin)",
				resolved.Drive.Name),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("host_root", resolved.Drive.HostRoot),
				slog.Any("host_roots", s.cfg.UserDriveHostRoots), slog.String("err", err.Error())}}
	}
	// The HOME name, never the resolved path: the member is told which
	// directory is missing, and the operator's filesystem layout stays where
	// GET /drives already keeps it (a boolean, not the roots).
	//
	// %s and not %q, and the doc's backticks are not typed here. §7's header
	// note makes a backticked substring a MONO SPAN the console applies, never
	// characters in the string — so a PLACEHOLDER the doc backticks ships bare
	// (this one, and it is what DRIVE_MEMBER.REFUSED_HOME_MISSING carries),
	// while a placeholder the doc QUOTES ships %q (DENIED_DRIVE's profile name).
	// A backticked LITERAL ships bare for the SAME reason: the canon module
	// carries no backtick anywhere, so REFUSED_WRITABLE's read_only:false and
	// REFUSED_HOME_INVALID's `. _ -` are wire text here and mono on screen.
	statErr, ok := s.driveShareProbe(ctx, "home:"+resolved.ObjectName, func() error {
		st, err := os.Stat(resolved.ObjectName)
		if err != nil {
			return err
		}
		if !st.IsDir() {
			return fmt.Errorf("not a directory")
		}
		// The directory EXISTS — proven by the daemon's own os.Stat, which
		// runs as root. That is exactly the fact it cannot prove: root can
		// read almost anything the sandbox's own uid 1000 cannot, so a share
		// readable only by root passed this check every day before #165 and
		// only failed once the run was already inside the sandbox. Folded
		// into the SAME bounded probe (rather than a second driveShareProbe
		// call under the same "home:" key) so the two questions share one
		// timeout and one strand entry.
		return s.driveHomeReadableByAgent(ctx, resolved)
	})
	if !ok {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalShareUnreachable,
			member: fmt.Sprintf("this deployment cannot mount your drive (drive %q did not answer in time — ask an admin)",
				resolved.Drive.Name),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("home", resolved.HomeName),
				slog.Duration("timeout", driveShareProbeTimeout)},
			silent: ctx.Err() != nil} // the caller gave up, not the share — see the root arm above
	}
	if errors.Is(statErr, errDriveHomeUnreadableByAgent) {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalHomeUnreadable,
			member: fmt.Sprintf("directory %s exists but is not readable by your run — ask an admin to fix its permissions", resolved.HomeName),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("home", resolved.HomeName),
				slog.String("object", resolved.ObjectName)}}
	}
	if statErr != nil {
		return &driveBindFailure{status: http.StatusUnprocessableEntity, reason: driveRefusalHomeMissing,
			member: fmt.Sprintf("directory %s does not exist on the share — ask an admin to create it", resolved.HomeName),
			attrs: []any{slog.String("drive", resolved.Drive.Name), slog.String("home", resolved.HomeName),
				slog.String("object", resolved.ObjectName), slog.String("err", statErr.Error())}}
	}
	return nil
}

// errDriveHomeUnreadableByAgent marks a home directory that EXISTS (the
// os.Stat above already succeeded) but that the sandbox's own agent uid could
// not read — told apart from a MISSING home so the refusal names the real
// remedy (fix permissions, not "create the directory").
var errDriveHomeUnreadableByAgent = errors.New("not readable by the agent user")

// driveHomeReadableByAgent asks the wired Runner, if it can answer at all, whether the agent's own uid, not this
// daemon's root process, can read resolved's home directory. See runner.DriveProber for why this is an OPTIONAL
// capability rather than a Runner-interface widening.
// A Runner that does not implement it, or whose probe could not run (a transient docker/apiserver error), answers
// what the code answered before: the os.Stat above already proved the directory is there, so this fails open, as
// cachedImageStillPresent does on an ImageChecker error. DriveProbeUnknown takes the same path: a probe that
// cannot see the storage must never be read as a refusal any more than as a pass.
func (s *Server) driveHomeReadableByAgent(ctx context.Context, resolved types.ResolvedDrive) error {
	prober, ok := s.cfg.Runner.(runner.DriveProber)
	if !ok {
		return nil
	}
	// The Docker probe spins up and waits on a whole container, which shares
	// this call's slot inside driveShareProbe's outer 5s budget with the
	// os.Stat that runs beside it (the "home:" closure, above) — an inner
	// bound well short of that budget so a slow probe cannot spend the
	// WHOLE thing and starve the stat of its own share. A probe that blows
	// this bound returns context.DeadlineExceeded, which is just another
	// probe error below: fail open, same as any transient docker/apiserver
	// failure.
	pctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	probe, err := prober.ProbeDrive(pctx, types.DriveMount{
		Backend:    resolved.Drive.Backend,
		ObjectName: resolved.ObjectName,
		HostRoot:   resolved.Drive.HostRoot,
		Target:     runner.DriveTarget,
	})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: user drive: the agent-readability probe did not run",
			slog.String("drive", resolved.Drive.Name), slog.String("err", err.Error()))
		// SF-14: a probe that could not run is a silent fail-open (the log
		// line above is easy to miss); this is the graphable signal that a
		// host_path drive's readability check is going unanswered.
		s.metrics.driveProbeErrorInc()
		return nil
	}
	if probe.Result == runner.DriveProbeUnreadable {
		return errDriveHomeUnreadableByAgent
	}
	return nil
}

// driveShareProbeTimeout bounds ONE share filesystem question — the roots
// re-check or the home's existence.
//
// Five seconds is a local stat's worth of headroom by four orders of magnitude
// and a fraction of a hard NFS mount's own retry, so it fires only when the
// share is genuinely not answering. It is not configurable: an operator whose
// share needs longer than this to stat one directory has a mount to fix, not a
// knob to turn, and the refusal names the drive so they know which.
const driveShareProbeTimeout = 5 * time.Second

// driveShareProbes holds the subjects — a host root, a home object — whose probe
// thread has been started and has not come back, and when it started.
//
// Process-scoped on purpose, not a Server field. What it remembers is a
// stranded kernel thread, and threads belong to the process rather than to any
// one Server: two Servers over one hung mount strand into the same pool, and a
// per-Server map would let the second start the probes the first already
// learned not to. Keys are absolute paths, so distinct shares never collide.
// Entries are removed by the probe goroutine itself when the syscall finally
// returns — i.e. when the mount comes back — so nothing here outlives the
// condition it describes and there is no TTL to guess.
var driveShareProbes sync.Map // string -> time.Time (probe start)

// driveShareProbe runs one uncancellable filesystem check with a deadline, returning its error and whether it
// ANSWERED at all. ok=false means the probe is still running and we stopped waiting.
// The buffered channel is load-bearing: the goroutine must be able to finish and exit after the receiver has gone,
// or a blackholed share leaks a goroutine AND a blocked send per refused run. The caller's ctx is honoured too.
// It does not start a probe behind one that is already stranded, which is what makes the bound hold for a caller
// on a TIMER (GET /me runs this decision on every console poll): asking again cannot produce a different answer
// while the first ask is outstanding, so a subject known to be stranded is refused from memory, with the same "did
// not answer in time". Stranded means "overdue", not merely "running": a probe younger than the timeout is a
// concurrent request's legitimate one. LoadOrStore keeps the FIRST start time, so the age measured is the oldest
// outstanding syscall's.
func (s *Server) driveShareProbe(ctx context.Context, key string, check func() error) (err error, ok bool) {
	prior, loaded := driveShareProbes.LoadOrStore(key, time.Now())
	if loaded {
		if t, isTime := prior.(time.Time); isTime && time.Since(t) >= driveShareProbeTimeout {
			return nil, false
		}
	}
	done := make(chan error, 1)
	go func() {
		// Only the owner clears the mark, the caller whose LoadOrStore actually stored it: a concurrent reader inside the
		// bound runs its own check but must not delete on its way out, or the map forgets the FIRST probe while it is
		// still outstanding and the next reader stacks a syscall behind it.
		// CLEARED BEFORE THE SEND, not via defer: the send on done wakes the select below, so deleting first makes it
		// happen-before that wakeup, and a caller that receives an ANSWER never sees the mark still set.
		result := check()
		if !loaded {
			driveShareProbes.Delete(key)
		}
		done <- result
	}()
	timer := time.NewTimer(driveShareProbeTimeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err, true
	case <-timer.C:
		// Said once per strand, which is what the short-circuit above buys:
		// logging per POLL would be a flood rather than a signal, so one
		// overdue probe produces one line, and the reads behind it produce
		// none.
		slog.WarnContext(ctx, "wardynd: a user-drive share probe did not answer; its thread is stranded until the mount does, and reads behind it are refused from memory",
			slog.String("subject", key), slog.Duration("timeout", driveShareProbeTimeout))
		return nil, false
	case <-ctx.Done():
		return nil, false
	}
}
