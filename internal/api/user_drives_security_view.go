// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The security admin's read of GET /drives is an ALLOW-LIST: every value below
// is built fresh from named fields, so a field added to a drive, a grant or the
// response later is absent from this tier's answer until someone copies it here
// on purpose. user_drives_security_view_test.go walks the types and fails on a
// field that is in neither the copied set nor the super-only set.
//
// Withheld from a security admin: a drive's host_root and storage_class (the
// host and the cluster), its owner subject and its delete tombstone, and the
// two deployment facts about host roots and the runner target, and the paths of
// a drive's second place and where it mounts from (alt_backend, alt_host_root,
// mounts_from). Shared: whether a drive is a team drive, whether its group
// allocation lets members write it, whether its folder lives on one Docker host,
// whether it is a share that can be reached from more than one place
// (placement_eligible), the runner its share also opens on (alt_runner_id), the
// Mac a disk drive is kept on (home_runner_id), and the deployment's team_drives
// switch, which the console needs to show a drive as it resolves.

// securityAdminDrive copies the fields of a drive a security admin may read.
func securityAdminDrive(d types.UserDrive) types.UserDrive {
	return types.UserDrive{
		ID:           d.ID,
		Name:         d.Name,
		Backend:      d.Backend,
		HomeTemplate: d.HomeTemplate,
		ObjectScheme: d.ObjectScheme,
		SizeMiB:      d.SizeMiB,
		Writable:     d.Writable,
		Reclaim:      d.Reclaim,
		CreatedAt:    d.CreatedAt,
		UpdatedAt:    d.UpdatedAt,
		CreatedBy:    d.CreatedBy,
		Team:         d.Team,
		AltRunnerID:  copyRunnerID(d.AltRunnerID),
		HomeRunnerID: copyRunnerID(d.HomeRunnerID),
	}
}

// copyRunnerID returns a copy of a runner id the caller may keep, so the view
// never aliases the drive it was built from.
func copyRunnerID(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

// securityAdminGrant copies the fields of an allocation a security admin may read.
func securityAdminGrant(g types.UserDriveGrant) types.UserDriveGrant {
	var writable *bool
	if g.WritableOverride != nil {
		v := *g.WritableOverride
		writable = &v
	}
	return types.UserDriveGrant{
		ID:               g.ID,
		SubjectType:      g.SubjectType,
		Subject:          g.Subject,
		DriveID:          g.DriveID,
		Priority:         g.Priority,
		SizeMiBOverride:  g.SizeMiBOverride,
		WritableOverride: writable,
		HomeOverride:     g.HomeOverride,
		MembersCanWrite:  g.MembersCanWrite,
		Enabled:          g.Enabled,
		CreatedAt:        g.CreatedAt,
		CreatedBy:        g.CreatedBy,
	}
}

// securityAdminDrivesView is GET /drives's body for a caller who is not a super
// admin.
func securityAdminDrivesView(in userDrivesResponse) userDrivesResponse {
	out := userDrivesResponse{
		Drives:     make([]types.UserDriveListItem, len(in.Drives)),
		Grants:     make([]types.UserDriveGrant, len(in.Grants)),
		Disabled:   in.Disabled,
		TeamDrives: in.TeamDrives,
		GrantTotal: in.GrantTotal,
	}
	for i, d := range in.Drives {
		out.Drives[i] = types.UserDriveListItem{UserDrive: securityAdminDrive(d.UserDrive), GrantCount: d.GrantCount, SingleHost: d.SingleHost, PlacementEligible: d.PlacementEligible}
	}
	for i, g := range in.Grants {
		out.Grants[i] = securityAdminGrant(g)
	}
	return out
}
