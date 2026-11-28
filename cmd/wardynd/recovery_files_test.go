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

// TestStageDrives_NamesEachPortalFolderByItsOwnObject stages one team drive with its group folder and two
// portals' folders. Each manifest entry names the volume the run mounted for that folder: the group folder
// DriveObjectName's, each portal's DrivePortalObjectName's, never the staging directory. A home of the
// portal folder's shape that no allocation names is an explicit unknown, and one an allocation overrides to
// is that drive object. Mutation: name every home by DriveObjectName again, and both portal entries name a
// wardyn-drive- volume the bytes never lived in.
func TestStageDrives_NamesEachPortalFolderByItsOwnObject(t *testing.T) {
	d := types.UserDrive{ID: uuid.New(), Name: "Team", Backend: types.DriveBackendDockerVolume, ObjectScheme: types.DriveObjectSchemeID}
	portalA, portalB := uuid.New(), uuid.New()
	group, homeA, homeB := types.DriveTeamHome(d), types.DrivePortalHome(d, portalA), types.DrivePortalHome(d, portalB)
	orphan, override := "p-0123456789abcdef0123", "p-fedcba9876543210fedc"
	dir := t.TempDir()
	for _, home := range []string{group, homeA, homeB, orphan, override} {
		p := filepath.Join(dir, drivesDir, d.ID.String(), home)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(p, "f"), []byte(home), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	grants := []types.UserDriveGrant{
		{DriveID: d.ID, SubjectType: types.DriveSubjectPortal, Subject: portalA.String()},
		{DriveID: d.ID, SubjectType: types.DriveSubjectPortal, Subject: portalB.String()},
		{DriveID: d.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng"},
		{DriveID: d.ID, SubjectType: types.CapabilitySubjectUser, Subject: "ana@example.com", HomeOverride: override},
	}
	got, err := stageDrives(root, []types.UserDriveListItem{{UserDrive: d}}, grants)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		group:    {types.DriveObjectName(d, group), ""},
		homeA:    {types.DrivePortalObjectName(d, homeA), ""},
		homeB:    {types.DrivePortalObjectName(d, homeB), ""},
		orphan:   {"", recoveryObjectUnknown},
		override: {types.DriveObjectName(d, override), ""},
	}
	if len(got) != len(want) {
		t.Fatalf("%d manifest entries, want %d: %+v", len(got), len(want), got)
	}
	objects := map[string]bool{}
	for _, e := range got {
		w, ok := want[e.Home]
		if !ok || e.DriveID != d.ID.String() || e.State != treeStaged {
			t.Fatalf("unexpected entry %+v", e)
		}
		if e.Object != w[0] || e.ObjectUnknown != w[1] {
			t.Errorf("home %s: object %q (unknown %q), want %q (unknown %q)", e.Home, e.Object, e.ObjectUnknown, w[0], w[1])
		}
		if e.Object == e.Home || e.Object == filepath.Join(drivesDir, e.DriveID, e.Home) {
			t.Errorf("home %s: the object is the staging directory's name", e.Home)
		}
		if e.Object != "" {
			objects[e.Object] = true
		}
	}
	if len(objects) != 4 {
		t.Errorf("%d distinct objects, want 4 (group, two portals, override): %v", len(objects), objects)
	}
}
