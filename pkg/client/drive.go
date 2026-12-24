// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// MemberDriveAdminItem is one person's drive in GET /api/v1/drives/member.
type MemberDriveAdminItem struct {
	ID      uuid.UUID          `json:"id"`
	Name    string             `json:"name"`
	Owner   string             `json:"owner"`
	Backend types.DriveBackend `json:"backend"`
	// HomeRunnerID is the Mac a mac_disk drive's disk is kept on (types.UserDrive.HomeRunnerID); absent on every other backend.
	HomeRunnerID *uuid.UUID `json:"home_runner_id,omitempty"`
	SizeMiB      int        `json:"size_mib,omitempty"`
	StorageClass string     `json:"storage_class,omitempty"`
	// Object is the Docker volume or claim name the drive stores into.
	Object    string    `json:"object"`
	CreatedAt time.Time `json:"created_at"`
	// Deleting is true while a delete of the drive is in flight.
	Deleting bool `json:"deleting"`
	// Team is true on a person's own team drive, shared with a governance unit (#3459).
	Team bool `json:"team,omitempty"`
	// TeamUnitID is the unit the team drive belongs to; absent once that unit is deleted.
	TeamUnitID *uuid.UUID `json:"team_unit_id,omitempty"`
	// MembersCanWrite is true once a super admin let the unit write to the team drive.
	MembersCanWrite bool `json:"members_can_write,omitempty"`
	// TeamUnitName is the team unit's name, empty when the unit is gone or could not be read.
	TeamUnitName string `json:"team_unit_name,omitempty"`
}

// MemberDriveList is GET /api/v1/drives/member: one page of every person's
// drives, by owner then name, and how many there are in all.
type MemberDriveList struct {
	Drives []MemberDriveAdminItem `json:"drives"`
	Total  int                    `json:"total"`
}

// MemberDriveDeleteResult is DELETE /api/v1/drives/member/{id}'s answer: the
// same facts its drive.member.delete audit row carries. Outcome is deleted or
// already_absent, or for a Mac disk image deferred (202: the delete waits for
// the Mac) or record_only (the Mac is no longer registered and keeps the image).
type MemberDriveDeleteResult struct {
	Drive   string             `json:"drive"`
	DriveID uuid.UUID          `json:"drive_id"`
	Owner   string             `json:"owner"`
	Backend types.DriveBackend `json:"backend"`
	Object  string             `json:"object"`
	Outcome string             `json:"outcome"`
}

// MemberTeamDriveWrite is the body of PUT /api/v1/drives/member/{id}/team: a super admin lets a person's team drive's
// unit write to it, or stops it.
type MemberTeamDriveWrite struct {
	MembersCanWrite bool `json:"members_can_write"`
}

// ListMemberDrives returns one page of every person's drives
// (GET /api/v1/drives/member, super admin).
func (c *Client) ListMemberDrives(ctx context.Context, opts ListOpts) (MemberDriveList, error) {
	var out MemberDriveList
	err := c.do(ctx, http.MethodGet, appendListOpts("/api/v1/drives/member", []ListOpts{opts}), nil, &out)
	return out, err
}

// DeleteMemberDrive deletes one person's drive and its files
// (DELETE /api/v1/drives/member/{id}, super admin).
func (c *Client) DeleteMemberDrive(ctx context.Context, id uuid.UUID) (MemberDriveDeleteResult, error) {
	var out MemberDriveDeleteResult
	err := c.do(ctx, http.MethodDelete, "/api/v1/drives/member/"+id.String(), nil, &out)
	return out, err
}

// The closed sets of MeDrive.
const (
	MeDriveSectionUser   = "user"
	MeDriveSectionShared = "shared"

	MeDriveSourcePersonal     = "personal"
	MeDriveSourceTeam         = "team"
	MeDriveSourceOrganisation = "organisation"

	MeDriveUnavailablePaused      = "paused"
	MeDriveUnavailableUnmountable = "unmountable"
	MeDriveUnavailableNotInPool   = "not_in_pool"
	// MeDriveUnavailablePlacementDenied: the caller's profile denies remote runs, and drives mount only there.
	MeDriveUnavailablePlacementDenied = "placement_denied"
	// MeDriveUnavailableBoundElsewhere: the pool holds only the caller's own runners, and the drive's second
	// place is bound to a runner it does not hold.
	MeDriveUnavailableBoundElsewhere = "bound_elsewhere"
	// MeDriveUnavailableDeleting: the caller's own drive whose delete has not finished. It is never attachable; the
	// server retries the delete, and DELETE /me/drives/{id} tries again a minute after its last try.
	MeDriveUnavailableDeleting = "deleting"
)

// driveRequestOf is the write that states d. A PUT replaces the whole row, so a second place left out here is cleared.
func driveRequestOf(d UserDrive) DriveRequest {
	return DriveRequest{
		Name: d.Name, Backend: d.Backend, HostRoot: d.HostRoot,
		StorageClass: d.StorageClass, HomeTemplate: d.HomeTemplate,
		SizeMiB: d.SizeMiB, Writable: d.Writable, Reclaim: d.Reclaim, Team: d.Team,
		AltBackend: d.AltBackend, AltHostRoot: d.AltHostRoot, AltRunnerID: d.AltRunnerID,
	}
}

// driveGrantRequestOf is the write that states g beside its subject's other drives (Additional). HomeOverride and
// Enabled are always stated: the server reads nil as "the client said nothing", which could refuse a pinned home name
// (409) or mean something other than what GetDrives reported.
func driveGrantRequestOf(g UserDriveGrant) DriveGrantRequest {
	return DriveGrantRequest{
		SubjectType: g.SubjectType, Subject: g.Subject, DriveID: g.DriveID,
		Priority: g.Priority, SizeMiBOverride: g.SizeMiBOverride,
		WritableOverride: g.WritableOverride, MembersCanWrite: g.MembersCanWrite,
		HomeOverride: &g.HomeOverride, Enabled: &g.Enabled, Additional: true,
	}
}

type driveGrantKey struct {
	subjectType CapabilitySubjectType
	subject     string
	driveID     uuid.UUID
}

func driveGrantKeyOf(g UserDriveGrant) driveGrantKey {
	return driveGrantKey{g.SubjectType, g.Subject, g.DriveID}
}

// heldDrives is what the server holds: its rows as they were read before an apply, and since then each row the apply wrote.
type heldDrives struct {
	drives map[uuid.UUID]UserDrive
	grants map[driveGrantKey]UserDriveGrant
}

// drivesHeld reads the server's rows. A doc that names only new drives has nothing to compare, so it reads nothing.
func (c *Client) drivesHeld(ctx context.Context, doc DrivesDocument) (heldDrives, error) {
	h := heldDrives{drives: map[uuid.UUID]UserDrive{}, grants: map[driveGrantKey]UserDriveGrant{}}
	if len(doc.Grants) == 0 && !slices.ContainsFunc(doc.Drives, func(d UserDriveListItem) bool { return d.ID != uuid.Nil }) {
		return h, nil
	}
	now, err := c.GetDrives(ctx)
	if err != nil {
		return heldDrives{}, fmt.Errorf("read the drives before writing: %w", err)
	}
	for _, d := range now.Drives {
		h.drives[d.ID] = d.UserDrive
	}
	for _, g := range now.Grants {
		h.grants[driveGrantKeyOf(g)] = g
	}
	return h, nil
}

// drive returns the held row of d, and whether writing d would leave it as it is.
func (h heldDrives) drive(d UserDrive) (UserDrive, bool) {
	have, ok := h.drives[d.ID]
	return have, ok && reflect.DeepEqual(driveRequestOf(have), driveRequestOf(d))
}

// grant is drive for an allocation.
func (h heldDrives) grant(g UserDriveGrant) (UserDriveGrant, bool) {
	have, ok := h.grants[driveGrantKeyOf(g)]
	return have, ok && reflect.DeepEqual(driveGrantRequestOf(have), driveGrantRequestOf(g))
}

// namePortalFolders sets the object_name of each portal allocation, from which a super admin creates the claim: GetDrives
// leaves it out, and the server derives it from the portal and drive ids alone.
func namePortalFolders(grants []UserDriveGrant) {
	for i, g := range grants {
		if portal, err := uuid.Parse(g.Subject); err == nil && g.SubjectType == types.DriveSubjectPortal {
			d := UserDrive{ID: g.DriveID}
			grants[i].ObjectName = types.DrivePortalObjectName(d, types.DrivePortalHome(d, portal))
		}
	}
}
