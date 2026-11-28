// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestStageDrives_NamesEachPortalFolderByItsOwnObject stages a team drive with its group folder, two portals'
// folders and the folder of a removed portal, and a person's host_path drive whose home, derived from the
// person's sub, has the portal folder's shape. Each manifest entry names the object the run mounted: the
// group folder DriveObjectName's, each portal's DrivePortalObjectName's, the removed portal's an explicit
// unknown, and the host_path home its own <host_root>/<home>, never the staging directory. Every fixture
// passes the drive and allocation rules. Mutation: name every home by DriveObjectName, and both portal
// entries name a wardyn-drive- volume; apply the portal shape to every drive, and the share path is lost.
func TestStageDrives_NamesEachPortalFolderByItsOwnObject(t *testing.T) {
	team := types.UserDrive{ID: uuid.New(), Name: "Team", Backend: types.DriveBackendDockerVolume, Team: true, ObjectScheme: types.DriveObjectSchemeID}
	share := types.UserDrive{ID: uuid.New(), Name: "Share", Backend: types.DriveBackendHostPath, HostRoot: "/srv/share", HomeTemplate: types.HomeTemplateSub}
	for _, d := range []*types.UserDrive{&team, &share} {
		if err := types.ValidateUserDrive(d, "docker"); err != nil {
			t.Fatalf("drive %s: %v", d.Name, err)
		}
	}
	portalA, portalB := uuid.New(), uuid.New()
	const sub = "p-0123456789abcdef0123"
	shareHome, err := types.DriveHomeName(share, sub, "")
	if err != nil || !portalHomeShape.MatchString(shareHome) {
		t.Fatalf("share home = %q, %v; want the portal folder's shape", shareHome, err)
	}
	grants := []types.UserDriveGrant{
		{DriveID: team.ID, SubjectType: types.DriveSubjectPortal, Subject: portalA.String(), Enabled: true},
		{DriveID: team.ID, SubjectType: types.DriveSubjectPortal, Subject: portalB.String(), Enabled: true},
		{DriveID: team.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true},
		{DriveID: share.ID, SubjectType: types.CapabilitySubjectUser, Subject: sub, Enabled: true},
	}
	for i := range grants {
		d := team
		if grants[i].DriveID == share.ID {
			d = share
		}
		if err := types.ValidateTeamDriveGrant(d, grants[i]); err != nil {
			t.Fatalf("allocation %d: %v", i, err)
		}
		if err := types.ValidateUserDriveGrant(&grants[i]); err != nil {
			t.Fatalf("allocation %d: %v", i, err)
		}
	}
	group, homeA, homeB := types.DriveTeamHome(team), types.DrivePortalHome(team, portalA), types.DrivePortalHome(team, portalB)
	removed := types.DrivePortalHome(team, uuid.New())
	staged := map[uuid.UUID][]string{team.ID: {group, homeA, homeB, removed}, share.ID: {shareHome}}
	dir := t.TempDir()
	for id, homes := range staged {
		for _, home := range homes {
			p := filepath.Join(dir, drivesDir, id.String(), home)
			if err := os.MkdirAll(p, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p, "f"), []byte(home), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	got, err := stageDrives(root, []types.UserDriveListItem{{UserDrive: team}, {UserDrive: share}}, grants)
	if err != nil {
		t.Fatal(err)
	}
	type key struct{ drive, home string }
	want := map[key][2]string{
		{team.ID.String(), group}:      {types.DriveObjectName(team, group), ""},
		{team.ID.String(), homeA}:      {types.DrivePortalObjectName(team, homeA), ""},
		{team.ID.String(), homeB}:      {types.DrivePortalObjectName(team, homeB), ""},
		{team.ID.String(), removed}:    {"", recoveryObjectUnknown},
		{share.ID.String(), shareHome}: {"/srv/share/" + sub, ""},
	}
	if len(got) != len(want) {
		t.Fatalf("%d manifest entries, want %d: %+v", len(got), len(want), got)
	}
	objects := map[string]bool{}
	for _, e := range got {
		w, ok := want[key{e.DriveID, e.Home}]
		if !ok || e.State != treeStaged {
			t.Fatalf("unexpected entry %+v", e)
		}
		if e.Object != w[0] || e.ObjectUnknown != w[1] {
			t.Errorf("drive %s home %s: object %q (unknown %q), want %q (unknown %q)", e.DriveID, e.Home, e.Object, e.ObjectUnknown, w[0], w[1])
		}
		if e.Object == e.Home || e.Object == filepath.Join(drivesDir, e.DriveID, e.Home) {
			t.Errorf("drive %s home %s: the object is the staging directory's name", e.DriveID, e.Home)
		}
		if e.Object != "" {
			objects[e.Object] = true
		}
	}
	if len(objects) != 4 {
		t.Errorf("%d distinct objects, want 4 (group, two portals, share path): %v", len(objects), objects)
	}
}
