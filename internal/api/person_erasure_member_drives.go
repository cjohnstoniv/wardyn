// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/erasure"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// eraseMemberDrivesOf is the member_drives scope: it deletes every drive the
// person created, tombstoned ones included, through deleteMemberDrive, the
// path a delete takes, so the lifecycle check and the substrate's in-use check
// run and the row goes only once its object has. A drive that cannot be deleted
// stays, usable, and fails the scope by name; the rest are still deleted, and a
// retry finishes. A tombstone older than a minute is taken over, so a delete
// that died part way is finished by the retry.
func (s *Server) eraseMemberDrivesOf(ctx context.Context, person string) (any, error) {
	ms, ok := s.cfg.Store.(store.MemberDriveStore)
	if !ok {
		return nil, fmt.Errorf("%w: the store keeps no member drives", erasure.ErrNotAvailable)
	}
	owned, err := ms.ListMemberDrivesOf(ctx, types.CanonicalUserSubject(person))
	if err != nil {
		return nil, err
	}
	deleted, keptTeam := 0, 0
	var errs []error
	for _, o := range owned {
		// A person's own team drive belongs to its unit: a leaver's cleanup keeps it (#3459), unless its owner had
		// already asked for its delete, which the cleanup then finishes.
		if o.Team && !o.Deleting() {
			keptTeam++
			continue
		}
		refused, err := s.memberDriveOwnerStarting(ctx, ms, o, memberDriveByAdmin)
		if err != nil {
			errs = append(errs, fmt.Errorf("member drive %q: %w", o.Name, err))
			continue
		}
		if refused {
			errs = append(errs, fmt.Errorf("member drive %q could not be deleted: %s", o.Name, memberDriveStartingWhose(o)))
			continue
		}
		d, started, err := ms.BeginMemberDriveDeleteAdmin(ctx, o.ID)
		switch {
		case errors.Is(err, store.ErrNotFound):
			continue // deleted since the list
		case errors.Is(err, store.ErrMemberDriveBusy):
			errs = append(errs, fmt.Errorf("member drive %q is being deleted by another request", o.Name))
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("member drive %q: %w", o.Name, err))
			continue
		}
		res := s.deleteMemberDrive(ctx, ms, d, started, memberDriveByAdmin)
		switch {
		case res.err != nil:
			errs = append(errs, fmt.Errorf("member drive %q: %w", d.Name, res.err))
		case res.driverErr != nil && res.untouched:
			errs = append(errs, fmt.Errorf("storage deletion was refused for drive %q: %w", d.Name, res.driverErr))
		case res.driverErr != nil:
			// Refused after the issue without the substrate saying nothing changed (a Kubernetes claim already
			// terminating): the drive is held and its storage may be going, so only the underlying error is kept.
			errs = append(errs, fmt.Errorf("member drive %q is held: Wardyn could not confirm that deleting its storage finished: %w", d.Name, res.driverErr))
		case res.reason == reasonMemberDriveDeleteUnavailable:
			errs = append(errs, fmt.Errorf("member drive %q could not be deleted: this server cannot delete its storage", d.Name))
		case res.reason == reasonMemberDriveInUse:
			errs = append(errs, fmt.Errorf("member drive %q could not be deleted: %s", d.Name, memberDriveStartingWhose(d)))
		case res.reason == reasonMemberDriveBusy:
			// The claim taken above was consumed or taken over before the issue: no storage call ran.
			errs = append(errs, fmt.Errorf("member drive %q is being deleted by another request", d.Name))
		case res.reason == reasonMemberDriveDeleteDeferred:
			errs = append(errs, fmt.Errorf("member drive %q is being deleted: its Mac is offline, and its disk is removed when it reconnects", d.Name))
		case res.reason == reasonMemberDriveRecordOnly:
			deleted++ // its Mac is no longer registered, so only the record was Wardyn's to remove
		case res.reason != "" && res.issued != 0:
			// The delete was issued and its end is not confirmed: the drive is held and its storage may be partly or wholly gone.
			errs = append(errs, fmt.Errorf("member drive %q is held: Wardyn could not confirm that deleting its storage finished", d.Name))
		case res.reason != "":
			errs = append(errs, fmt.Errorf("member drive %q could not be deleted: deleting its storage failed", d.Name))
		default:
			deleted++
		}
	}
	machines, err := s.eraseKeptMachinesOf(ctx, person) // the same scope reaches a kept machine (kept_machine_delete.go)
	return map[string]any{"drives": deleted, "kept_machines": machines, "kept_team_drives": keptTeam},
		errors.Join(append(errs, err, s.eraseMachineSnapshotsOf(ctx, person))...)
}

// eraseMachineSnapshotsOf is the snapshots' part of the member_drives scope. A snapshot is a copy of the person's
// disk on a runner, and its row names them. A row whose layer is gone is deleted; any other fails the scope, so an
// erasure never reports success with a copy of the disk kept. features.machine_snapshots cannot be turned on yet:
// what makes snapshots work deletes the layers here before that.
func (s *Server) eraseMachineSnapshotsOf(ctx context.Context, person string) error {
	ms, ok := s.cfg.Store.(store.MachineSnapshotStore)
	if !ok {
		return nil
	}
	_, left, err := ms.EraseMachineSnapshotsOf(ctx, types.CanonicalUserSubject(person))
	if err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("%d machine snapshots were kept: a runner may still hold their disks", left)
	}
	return nil
}

// memberDriveStartingWhose says whose starting run holds a member drive's delete: its owner's, or anyone's for a team
// drive, which every unit member's run may mount.
func memberDriveStartingWhose(d types.UserDrive) string {
	if d.Team {
		return "a run on it is starting"
	}
	return "a run of its owner's is starting"
}
