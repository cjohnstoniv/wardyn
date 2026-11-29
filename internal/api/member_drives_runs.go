// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Member drives in runs: a person's own drives join their catalogue and
// drives[] through the owner, never through a grant, so no member drive is
// ever the legacy drive. Dispatch re-reads each one right before the sandbox
// is created, and a shared template cannot carry one.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// memberReachableDrives appends the caller's own member drives to out: matched
// on the exact sign-in subject (never the email), each resolved through an
// in-memory user-tier grant to its owner, so its home and object are the ones
// delete reclaims. A drive being deleted is left out. A kept work folder
// (keep_work_folder) is listed but marked held until the run it was kept from has
// ended: the drop of a run that never started deletes its drive, and a run that
// attached it in the meantime would lose what it wrote. None is legacy. A
// caller whose runs are created as someone else (a device, a service identity)
// reaches none, since dispatch re-reads each drive under the run's creator.
func (s *Server) memberReachableDrives(ctx context.Context, out []reachableDrive, ceiling driveSizeCeiling) ([]reachableDrive, error) {
	ms, ok := s.cfg.Store.(store.MemberDriveStore)
	owner := types.CanonicalUserSubject(oidcHumanFromContext(ctx))
	if _, actor := actorFromContext(ctx, ""); !ok || owner == "" || types.CanonicalUserSubject(actor) != owner {
		return out, nil
	}
	// A kept drive's run ending and the drive's tombstone commit together (store.keptDriveHoldSQL), so the drive
	// and whether its run has ended are read in one statement where the store can: read apart, an end that lands
	// between the two reads offers a drive that was just marked, and the run it is given to cannot mount it.
	var heldIDs map[uuid.UUID]bool
	var drives []types.UserDrive
	var err error
	if hs, ok := s.cfg.Store.(store.HeldMemberDriveStore); ok {
		drives, heldIDs, err = hs.ListMemberDrivesOfWithHeld(ctx, owner)
	} else {
		drives, err = ms.ListMemberDrivesOf(ctx, owner)
	}
	if err != nil {
		return nil, fmt.Errorf("api: list member drives: %w", err)
	}
	_, oneSnapshot := s.cfg.Store.(store.HeldMemberDriveStore)
	for _, d := range drives {
		if d.OwnerSubject != owner || d.Deleting() || d.Team {
			continue
		}
		held := heldIDs[d.ID]
		if !oneSnapshot {
			held = d.KeptFromRun != nil && !s.keptRunEnded(ctx, *d.KeptFromRun)
		}
		r := reachableDrive{owned: true, held: held, legacyHeld: d.LegacyUnsettled, winner: store.UserDriveWinner{Drive: d, Grant: types.UserDriveGrant{
			SubjectType: types.CapabilitySubjectUser, Subject: owner, DriveID: d.ID, Enabled: true,
		}}}
		r.resolved, r.err = newResolvedDrive(&r.winner.Drive, &r.winner.Grant, types.CapabilitySubjectUser, []string{owner}, ceiling)
		if r.err != nil && !errors.Is(r.err, errDriveUnmountable) {
			return nil, r.err
		}
		out = append(out, r)
	}
	return out, nil
}

// memberDriveCreateState is the catalogue's create block: nil for a caller who
// is not a person, else create's own doors (memberDriveCreateDoors) and the
// count, read without writing any refusal row.
func (s *Server) memberDriveCreateState(r *http.Request) *client.MemberDriveCreate {
	ctx := r.Context()
	owner := types.CanonicalUserSubject(oidcHumanFromContext(ctx))
	if owner == "" || neverOperator(ctx) {
		return nil
	}
	out := &client.MemberDriveCreate{}
	if provider, err := s.userDriveProvider(ctx); err == nil && provider.MemberCreate != nil {
		out.KeepWorkFolder = provider.MemberCreate.KeepMainDrive
	}
	ms, ok := s.cfg.Store.(store.MemberDriveStore)
	if !ok {
		out.Reason = client.MemberDriveCreateUnsupported
		return out
	}
	mine, err := ms.ListMemberDrivesOf(ctx, owner)
	if err != nil {
		out.Reason = client.MemberDriveCreateGovernance
		return out
	}
	out.Count = len(mine)
	row, policy, refusal := s.memberDriveCreateDoors(r, false)
	out.Limit = policy.MaxPerPerson
	switch {
	case refusal == nil && out.Count >= out.Limit:
		out.Reason = client.MemberDriveCreateLimitReached
	case refusal == nil:
		out.Allowed, out.Enforcement = true, types.EnforcementFor(row.Backend)
	case refusal.body.Reason == reasonMemberDrivesDisabled:
		out.Reason = client.MemberDriveCreateDisabled
	case refusal.body.Reason == reasonMemberDrivesDeniedByUnit:
		out.Reason = client.MemberDriveCreateDeniedByUnit
		if c, err := s.effectiveCeiling(ctx); err == nil && c.Unit != nil {
			out.DeniedByUnit = c.Unit.Name
		}
	case refusal.body.Reason == reasonMemberDriveUnsupported:
		out.Reason = client.MemberDriveCreateUnsupported
	case refusal.body.Reason == reasonMemberDriveDeleteUnavailable:
		out.Reason = client.MemberDriveCreateDeleteUnavailable
	case refusal.body.Reason == reasonGroupsSnapshotStale:
		out.Reason = client.MemberDriveCreateGroupsStale
	default:
		out.Reason = client.MemberDriveCreateGovernance
	}
	out.TeamDrivesAllowed = out.Allowed && s.memberTeamDrivesOffered(r, policy)
	return out
}

// memberDriveOwners is the run's member drives, each id to its owner, for
// dispatch's re-read.
func memberDriveOwners(drives []runDrive) map[uuid.UUID]string {
	var out map[uuid.UUID]string
	for _, d := range drives {
		if owner := d.resolved.Drive.OwnerSubject; owner != "" {
			if out == nil {
				out = map[uuid.UUID]string{}
			}
			out[d.resolved.Drive.ID] = owner
		}
	}
	return out
}

// sandboxCreateAdmitted is dispatch's last doors before CreateSandbox: the local placement classification, then the
// member drives' re-read and their write grants' re-read, then the disk drive holds.
func (s *Server) sandboxCreateAdmitted(ctx context.Context, run types.AgentRun, ceiling dispatchCeiling, sc types.SiteConfig,
	spec *runner.SandboxSpec, orgConfigKeys []string, llm llmTransport, p dispatchParams) bool {
	return s.classifyLocalDispatch(ctx, run, ceiling, sc, spec, orgConfigKeys, llm, p.TrustedOutput) &&
		s.memberDrivesStillThere(ctx, run, p.MemberDrives) &&
		s.memberDriveWritesStillGranted(ctx, run, p.MemberDrives, spec.Drives) &&
		s.holdMacDiskDrives(ctx, run, p.Drives)
}

// driveWriteWithdrawnMsg fails a run that would mount a member drive writable after its write access was taken back.
func driveWriteWithdrawnMsg(name string) string {
	return fmt.Sprintf("Drive %s can no longer be written by this run: its write access was turned off after the run was launched, so the run was not started. Launch it again to mount the drive read-only, or ask for write access.", name)
}

// memberDriveWritesStillGranted re-reads, right before the sandbox is created, the write access of each member drive
// in drives that would mount writable: its owner's own drive must still be writable, and another person's team drive
// must still let its unit write. One taken back since the run was resolved fails the run, and is never mounted
// read-only in its place. A drive whose access cannot be read fails it too.
func (s *Server) memberDriveWritesStillGranted(ctx context.Context, run types.AgentRun, owners map[uuid.UUID]string, drives []types.DriveMount) bool {
	runOwner := types.CanonicalUserSubject(run.CreatedBy)
	for _, m := range drives {
		owner, member := owners[m.DriveID]
		if !member || m.ReadOnly || s.memberDriveWriteGranted(ctx, runOwner, owner, m.DriveID) {
			continue
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"reason": driveRefusalReadOnly, "drive_id": m.DriveID})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, driveWriteWithdrawnMsg(m.DriveName))
		return false
	}
	return true
}

// memberDriveWriteGranted is whether a member drive may still be written by the run owner's run: the owner's own
// drive while it is writable, another person's team drive while it is writable and its unit may write. A read that
// fails, or a store without the read, is false.
func (s *Server) memberDriveWriteGranted(ctx context.Context, runOwner, owner string, id uuid.UUID) bool {
	if owner == runOwner {
		ms, ok := s.cfg.Store.(interface {
			GetMemberDriveOf(ctx context.Context, owner string, id uuid.UUID) (types.UserDrive, error)
		})
		if !ok {
			return false
		}
		d, err := ms.GetMemberDriveOf(ctx, runOwner, id)
		return err == nil && d.Writable
	}
	ts, ok := s.cfg.Store.(store.MemberTeamDriveStore)
	if !ok {
		return false
	}
	t, err := ts.GetMemberTeamDrive(ctx, id)
	return err == nil && t.Drive.Writable && t.MembersCanWrite
}

// memberDrivesStillThere re-reads each member drive the run attaches, under the
// run's owner, right before the sandbox is created. One that is gone, being
// deleted, or not the run owner's fails the run as drive_not_found, so nothing
// mounts it and no volume or claim is made for it. A store that cannot answer
// fails it too.
func (s *Server) memberDrivesStillThere(ctx context.Context, run types.AgentRun, owners map[uuid.UUID]string) bool {
	if len(owners) == 0 {
		return true
	}
	ms, _ := s.cfg.Store.(interface {
		GetMemberDriveOf(ctx context.Context, owner string, id uuid.UUID) (types.UserDrive, error)
	})
	runOwner := types.CanonicalUserSubject(run.CreatedBy)
	for id, owner := range owners {
		if ms != nil && owner == runOwner {
			d, err := ms.GetMemberDriveOf(ctx, runOwner, id)
			if err == nil && !d.Deleting() && !d.LegacyUnsettled && s.memberTeamDriveSwitchOn(ctx, d) {
				continue
			}
			if err == nil && d.LegacyUnsettled && !d.Deleting() {
				// A run created before the upgrade: the drive is listed but not settled, so it is refused at the
				// re-read in the words the create gives, and is not delayed.
				s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
					run.ID.String(), "failure", mustJSON(map[string]any{"reason": string(authz.ReasonDriveNotFound)})))
				s.failAndRevoke(ctx, run.ID, types.RunStarting, legacyDriveHeldMsg(d))
				return false
			}
		}
		if owner != runOwner && s.memberTeamDriveStillThere(ctx, run, id) {
			continue
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
			run.ID.String(), "failure", mustJSON(map[string]any{"reason": string(authz.ReasonDriveNotFound)})))
		s.failAndRevoke(ctx, run.ID, types.RunStarting, driveNotFoundMsg(id.String()))
		return false
	}
	return true
}

// templateMemberDrivesRefused refuses a person's own drive in an organisation
// or group template, in drives[] or as the start folder's drive, writing the
// answer: the people it is offered to cannot attach it, and the template would
// disclose it. The diagnostic names the path, never the drive.
func (s *Server) templateMemberDrivesRefused(w http.ResponseWriter, r *http.Request, t types.RunTemplate) bool {
	var doc client.TemplateDocument
	if t.Owner.Scope == types.TemplateScopePerson || json.Unmarshal(t.Document, &doc) != nil {
		return false
	}
	var drives []client.DriveAttachment
	var start client.StartFolder
	var named [][2]string // path, drive id, in document order
	if json.Unmarshal(doc.Intent.Raw("drives"), &drives) == nil {
		for i, a := range drives {
			named = append(named, [2]string{fmt.Sprintf("intent.drives[%d]", i), a.DriveID})
		}
	}
	if json.Unmarshal(doc.Intent.Raw("start_folder"), &start) == nil && start.DriveID != "" {
		named = append(named, [2]string{"intent.start_folder.drive_id", start.DriveID})
	}
	var diags []client.TemplateDiagnostic
	for _, n := range named {
		path := n[0]
		id, err := uuid.Parse(n[1])
		if err != nil {
			continue
		}
		if s.cfg.Store == nil {
			writeServerError(w, r, "read a template's drive", errors.New("api: no store"))
			return true
		}
		d, err := s.cfg.Store.GetUserDrive(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrNotFound) || err == nil && d.OwnerSubject == "":
			continue
		case err != nil:
			writeServerError(w, r, "read a template's drive", err)
			return true
		}
		diags = append(diags, client.TemplateDiagnostic{Path: path, Reason: reasonTemplateSharedFieldRefused, Message: templateSharedFieldRefusedMsg(path, string(t.Owner.Scope))})
	}
	if len(diags) == 0 {
		return false
	}
	writeTemplateDiagnostics(w, diags...)
	return true
}
