// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// A drive kept on an organisation runner (drive_runner_places, features.org_runner_drives) mounts on that runner, in
// the runs namespace its place names, or the run is refused. Five stops hold it there:
//   - kindTargets keeps that runner alone (placedDriveKinds);
//   - create and preflight refuse it anywhere else, in the same step (driveOffItsPlaceMsg), and create builds its
//     mount only there (runDriveMountableHere);
//   - the local plan verifies it only there (drivePathsOn and the placement gate);
//   - dispatch refuses any other target (placedDriveTargetErr, placedDriveNamespaceErr);
//   - the runner refuses a drive not kept on it, or a claim Wardyn did not name.

// attachDrivePlaces sets each drive's place. The place is read whatever features.org_runner_drives says, and it holds
// while the switch is off or the key unavailable: the drive is then marked placeOff, refused, and mounts nowhere, never
// as if it had no place, until the switch is on again or an admin removes the place. Drives with no place are
// untouched. An unreadable site config or place store is an error: the run is refused.
func (s *Server) attachDrivePlaces(ctx context.Context, reach []reachableDrive) error {
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok || len(reach) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(reach))
	for _, d := range reach {
		ids = append(ids, d.winner.Drive.ID)
	}
	places, err := ps.DriveRunnerPlaces(ctx, ids)
	if err != nil {
		return fmt.Errorf("read the drives' places: %w", err)
	}
	if len(places) == 0 {
		return nil
	}
	on, err := s.orgRunnerDrivesOn(ctx)
	if err != nil {
		return err
	}
	for i := range reach {
		if p, ok := places[reach[i].winner.Drive.ID]; ok {
			reach[i].place, reach[i].placeOff = &p, !on
		}
	}
	return nil
}

// boundRunner is the one runner d mounts on, nil for none: the organisation runner it is kept on, else
// driveBoundRunnerOf's.
func (d runDrive) boundRunner() *uuid.UUID {
	if d.place != nil {
		id := d.place.RunnerID
		return &id
	}
	return driveBoundRunnerOf(d.resolved.Drive)
}

// placedNamespace is the runs namespace the one runner placement kept serves the run's pool in, "" for none.
func (p runPlacement) placedNamespace() string {
	if p.placedRunner() == nil {
		return ""
	}
	return p.eligible[0].runsNamespace
}

// runDriveOnRunner is driveOnRunner for a run's drive, with a kept drive judged by its place.
func (s *Server) runDriveOnRunner(ctx context.Context, d runDrive, at drivePlace) string {
	if d.place == nil {
		return s.driveOnRunner(ctx, d.resolved.Drive, at.runner, at.macOS)
	}
	return placedDriveRefusalMsg(d, at)
}

// placedDriveRefusalMsg is "" when at is d's place, else the member's sentence. A macOS VM is never one.
func placedDriveRefusalMsg(d runDrive, at drivePlace) string {
	switch {
	case at.runner == nil || *at.runner != d.place.RunnerID || at.macOS:
		return drivePlacedElsewhereMsg(d.resolved.Drive.Name)
	case at.namespace != d.place.RunsNamespace:
		return drivePlacedNamespaceMsg(d.resolved.Drive.Name, d.place.RunsNamespace)
	}
	return ""
}

// runDriveMountableHere is driveIsMountableHere for a run's drive. A kept drive is judged by its place alone: the
// deployment's own substrate never mounts it, so none of that substrate's checks apply.
func (s *Server) runDriveMountableHere(ctx context.Context, w http.ResponseWriter, d runDrive, at drivePlace) bool {
	if d.place == nil {
		return s.driveIsMountableHere(ctx, w, d.resolved, at)
	}
	if msg := placedDriveRefusalMsg(d, at); msg != "" {
		writeErrorReason(w, http.StatusUnprocessableEntity, string(authz.ReasonDriveNotInPool), msg)
		return false
	}
	return true
}

// placedDriveKinds is kindTargets' step for a run whose drives are kept on an organisation runner; ok true means its
// answer is final. It runs after the asked-kind, macOS VM and denied-kind filters and before the GPU narrowing,
// boundFolderTargets and M10: keepGPUExecutors would drop the local kind of a GPU run, and a run whose folders are
// bound to a runner keeps that rule. targets is the pool's whole candidate list, before the filters. A bound
// organisation runner is a place: a second place binds only to a person's claimed runner (driveSecondPlaceRefusal)
// and a disk drive only to a person's Mac. The remote-hosted kind is never kept.
func (s *Server) placedDriveKinds(ctx context.Context, f placementInput, pool types.RunnerPool, targets []poolTarget, kinds map[types.Placement][]poolTarget) (map[types.Placement][]poolTarget, *runRefusal, bool) {
	if !f.drives || f.driveRunner == nil || f.mountRunner != nil {
		return nil, nil, false
	}
	if on := targetsOn(kinds[types.PlacementLocal], f.driveRunner); len(on) > 0 {
		if on[0].ownerKind != types.RunnerOwnerOrg {
			return nil, nil, false
		}
		return map[types.Placement][]poolTarget{types.PlacementLocal: on}, nil, true
	}
	if on := targetsOn(targets, f.driveRunner); len(on) > 0 {
		if on[0].ownerKind != types.RunnerOwnerOrg {
			return nil, nil, false
		}
		msg := drivePlacedKindMsg(pool.Name)
		return nil, driveDenied(authz.Deny(authz.ReasonDriveNotInPool, "runs.drive", msg), msg), true
	}
	rs, ok := s.cfg.Store.(store.RunnerStore)
	if !ok {
		return nil, nil, false
	}
	rn, err := rs.GetRunner(ctx, *f.driveRunner)
	if err != nil {
		return nil, runServerError("read the drive's runner", err), true
	}
	if rn.OwnerKind != types.RunnerOwnerOrg {
		return nil, nil, false
	}
	msg := drivePlacedNotInPoolMsg(pool.Name)
	return nil, driveDenied(authz.Deny(authz.ReasonDriveNotInPool, "runs.drive", msg), msg), true
}

// driveOffItsPlaceMsg is the refusal for the first drive a run cannot mount where placement put it, "" for none:
// a disk drive in a run not placed on one person's own runner (with the reason it gets on the wrong one), then a drive
// kept on an organisation runner when at is not its place. stepDriveEligibility calls it before a preview returns,
// so a preflight that is green never meets this refusal at create.
func (s *Server) driveOffItsPlaceMsg(ctx context.Context, drives []runDrive, at drivePlace) string {
	if i := slices.IndexFunc(drives, func(d runDrive) bool { return d.resolved.Drive.Backend == types.DriveBackendMacDisk }); i >= 0 && at.runner == nil {
		return s.driveOnRunner(ctx, drives[i].resolved.Drive, nil, at.macOS)
	}
	for _, d := range drives {
		if d.place == nil {
			continue
		}
		if msg := placedDriveRefusalMsg(d, at); msg != "" {
			return msg
		}
	}
	return ""
}

// placedDriveAvailability is a kept drive's catalogue answer for pool: unmountable while its place holds with the
// switch off; "" when the pool has its runner in the namespace its place names; else not_in_pool. Unchecked (no pool
// named) is "". A read error is "": a display read, and the launch judges again (catalogueDrivePool's rule).
func (s *Server) placedDriveAvailability(ctx context.Context, d reachableDrive, pool store.RunnerPoolCatalogueRow, checked bool) string {
	if d.placeOff {
		return client.MeDriveUnavailableUnmountable
	}
	if !checked {
		return ""
	}
	ps, ok := s.cfg.Store.(store.RunnerPoolStore)
	if !ok {
		return ""
	}
	members, err := ps.ListRunnerPoolMembers(ctx, pool.Pool.ID)
	if err != nil {
		return ""
	}
	if slices.ContainsFunc(members, func(m types.RunnerPoolMember) bool {
		return m.RunnerID != nil && *m.RunnerID == d.place.RunnerID && m.RunsNamespace == d.place.RunsNamespace
	}) {
		return ""
	}
	return client.MeDriveUnavailableNotInPool
}

// legacyDrivePlaceRefusal refuses the drive.enabled flag's drive when it has a place, whatever
// features.org_runner_drives says: the flag names no pool, so a kept drive is attached by id in the drives list.
func (s *Server) legacyDrivePlaceRefusal(ctx context.Context, d types.UserDrive) *runRefusal {
	ps, ok := s.cfg.Store.(store.DriveRunnerPlaceStore)
	if !ok {
		return nil
	}
	places, err := ps.DriveRunnerPlaces(ctx, []uuid.UUID{d.ID})
	if err != nil {
		return runServerError("read the drive's place", err)
	}
	if _, kept := places[d.ID]; kept {
		return runError(http.StatusUnprocessableEntity, string(authz.ReasonDriveNotInPool), drivePlacedLegacyMsg(d.Name))
	}
	return nil
}

// placedDriveTargetErr refuses a create, retry, revive or move that would put a drive kept on a runner anywhere but
// that runner. It reads neither the switch nor the place: the mount carries both, as the run was admitted.
func placedDriveTargetErr(run types.AgentRun, spec runner.SandboxSpec) error {
	for _, d := range spec.Drives {
		if d.Namespace == "" {
			continue
		}
		if run.RunnerID == nil || d.RunnerID == nil || *d.RunnerID != *run.RunnerID {
			return fmt.Errorf("%w: drive %s is kept on another runner", runner.ErrExecutorUnavailable, d.DriveName)
		}
	}
	return nil
}

// placedDriveNamespaceErr refuses a drive kept in one runs namespace when the run's pool membership puts it in another.
func placedDriveNamespaceErr(spec runner.SandboxSpec) error {
	for _, d := range spec.Drives {
		if d.Namespace != "" && d.Namespace != spec.Namespace {
			return fmt.Errorf("%w: drive %s is kept in runs namespace %q, and the run's pool membership places it in %q", runner.ErrExecutorUnavailable, d.DriveName, d.Namespace, spec.Namespace)
		}
	}
	return nil
}

// drivePlacedElsewhereMsg refuses a drive kept on an organisation runner anywhere else.
func drivePlacedElsewhereMsg(name string) string {
	return fmt.Sprintf("drive: %q is kept on one organisation runner and mounts only there — choose the pool that runs on it, or launch without drive", name)
}

// drivePlacedNamespaceMsg refuses a kept drive in a pool that runs on its runner in another namespace.
func drivePlacedNamespaceMsg(name, ns string) string {
	return fmt.Sprintf("drive: %q is kept in the runs namespace %q, and this pool runs on its runner in another namespace — choose the pool that runs in %q, or launch without drive", name, ns, ns)
}

// drivePlacedKindMsg refuses a run whose drives are kept on an organisation runner of pool when the run asks for remote
// placement or its profile denies local placement.
func drivePlacedKindMsg(pool string) string {
	return fmt.Sprintf("This run's drives are kept on an organisation runner in pool %q, and this run cannot use it: it asks for remote placement, or its profile denies local placement. Launch without them, or on the runner they are kept on.", pool)
}

// drivePlacedNotInPoolMsg refuses a run whose drives are kept on an organisation runner that pool does not have.
func drivePlacedNotInPoolMsg(pool string) string {
	return fmt.Sprintf("This run's drives are kept on an organisation runner that is not in pool %q. Choose the pool that runs on it, or launch without them.", pool)
}

// drivePlacedLegacyMsg refuses the drive.enabled flag's drive when it is kept on an organisation runner.
func drivePlacedLegacyMsg(name string) string {
	return fmt.Sprintf("drive: %q is kept on one organisation runner — attach it by id in the drives list, in the pool that runs on that runner", name)
}

// drivePlacedOffMsg refuses a drive whose place holds while features.org_runner_drives is off.
func drivePlacedOffMsg(name string) string {
	return fmt.Sprintf("drive: %q is kept on an organisation runner, and drives kept on organisation runners are off — an admin turns them on again (features.org_runner_drives), or removes the drive's place", name)
}

// targetsOn is the targets that are runner, none when runner is nil.
func targetsOn(targets []poolTarget, runner *uuid.UUID) []poolTarget {
	var out []poolTarget
	for _, t := range targets {
		if runner != nil && t.runnerID != nil && *t.runnerID == *runner {
			out = append(out, t)
		}
	}
	return out
}
