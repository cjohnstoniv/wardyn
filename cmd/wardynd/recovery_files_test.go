// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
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
	got, err := stageDrives(root, []types.UserDriveListItem{{UserDrive: team}, {UserDrive: share}}, grants, nil)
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

// sharedDriveSet is a team drive allocated to a group and to a portal, and a person's Docker volume drive allocated
// to a group, on which runs held two members' volumes. Each of the four homes holds bytes; stage puts the named ones
// in a set and returns its root.
type sharedDriveSet struct {
	team, own                       types.UserDrive
	grants                          []types.UserDriveGrant
	held                            [][2]string
	group, portal, memberA, memberB string
}

func newSharedDriveSet(t *testing.T) sharedDriveSet {
	t.Helper()
	s := sharedDriveSet{
		team: types.UserDrive{ID: uuid.New(), Name: "Team", Backend: types.DriveBackendDockerVolume, Team: true, ObjectScheme: types.DriveObjectSchemeID},
		own:  types.UserDrive{ID: uuid.New(), Name: "Own", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash, ObjectScheme: types.DriveObjectSchemeID},
	}
	portal := uuid.New()
	s.grants = []types.UserDriveGrant{
		{DriveID: s.team.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true},
		{DriveID: s.team.ID, SubjectType: types.DriveSubjectPortal, Subject: portal.String(), Enabled: true},
		{DriveID: s.own.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true},
	}
	s.group, s.portal = types.DriveTeamHome(s.team), types.DrivePortalHome(s.team, portal)
	var err error
	if s.memberA, err = types.DriveHomeName(s.own, "alice", ""); err != nil {
		t.Fatal(err)
	}
	if s.memberB, err = types.DriveHomeName(s.own, "bob", ""); err != nil {
		t.Fatal(err)
	}
	backend := string(types.DriveBackendDockerVolume)
	s.held = [][2]string{{backend, types.DriveObjectName(s.own, s.memberA)}, {backend, types.DriveObjectName(s.own, s.memberB)}}
	return s
}

func (s sharedDriveSet) drives() []types.UserDriveListItem {
	return []types.UserDriveListItem{{UserDrive: s.team}, {UserDrive: s.own}}
}

func (s sharedDriveSet) stage(t *testing.T, homes map[uuid.UUID][]string) *os.Root {
	t.Helper()
	dir := t.TempDir()
	for id, list := range homes {
		for _, home := range list {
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
	t.Cleanup(func() { root.Close() })
	return root
}

// TestDrivesCheck_APopulatedHomeMissingFromADriveWithAnotherStagedHomeIsNamed stages one home of each drive: the
// team folder but not the portal's, and one member's volume but not the other held one. The manifest records each
// missing home not_in_set by name and object, and the rehearsal is incomplete naming both. Mutation: record a drive
// not_in_set only when none of its homes is staged (the old rule), and both homes vanish and the check passes.
func TestDrivesCheck_APopulatedHomeMissingFromADriveWithAnotherStagedHomeIsNamed(t *testing.T) {
	s := newSharedDriveSet(t)
	root := s.stage(t, map[uuid.UUID][]string{s.team.ID: {s.group}, s.own.ID: {s.memberA}})
	got, err := stageDrives(root, s.drives(), s.grants, s.held)
	if err != nil {
		t.Fatal(err)
	}
	wantMissing := map[[2]string]string{
		{s.team.ID.String(), s.portal}: types.DrivePortalObjectName(s.team, s.portal),
		{s.own.ID.String(), s.memberB}: types.DriveObjectName(s.own, s.memberB),
	}
	for _, e := range got {
		if e.State != treeNotInSet {
			continue
		}
		obj, ok := wantMissing[[2]string{e.DriveID, e.Home}]
		if !ok || e.Object != obj {
			t.Errorf("unexpected not_in_set entry %+v", e)
		}
		delete(wantMissing, [2]string{e.DriveID, e.Home})
	}
	if len(wantMissing) != 0 {
		t.Fatalf("homes not recorded not_in_set: %v (entries %+v)", wantMissing, got)
	}
	c := drivesCheck(rehearseSet{Drives: got, DriveInventory: true}, root)
	if c.Result != resultIncomplete || len(c.Failing) != 0 {
		t.Fatalf("drives = %+v; want incomplete with nothing failing", c)
	}
	for _, ref := range []string{"drive " + s.team.ID.String() + " home " + s.portal, "drive " + s.own.ID.String() + " home " + s.memberB} {
		if !strings.Contains(c.Detail, ref) {
			t.Errorf("detail %q does not name %q", c.Detail, ref)
		}
	}
	if c.Counts["not_in_set"] != 2 || c.Counts["staged"] != 2 {
		t.Errorf("counts = %v; want 2 staged, 2 not_in_set", c.Counts)
	}
}

// TestDrivesCheck_EveryNamedHomeStagedPasses stages all four homes: nothing is not_in_set and the check passes.
func TestDrivesCheck_EveryNamedHomeStagedPasses(t *testing.T) {
	s := newSharedDriveSet(t)
	root := s.stage(t, map[uuid.UUID][]string{s.team.ID: {s.group, s.portal}, s.own.ID: {s.memberA, s.memberB}})
	got, err := stageDrives(root, s.drives(), s.grants, s.held)
	if err != nil {
		t.Fatal(err)
	}
	c := drivesCheck(rehearseSet{Drives: got, DriveInventory: true}, root)
	if c.Result != resultPass || c.Counts["staged"] != 4 || c.Counts["not_in_set"] != 0 {
		t.Fatalf("drives = %+v; want a pass over 4 staged homes", c)
	}
}

// TestDrivesCheck_AManifestWithoutTheHomeInventoryIsIncomplete rehearses a complete set against the same entries
// from a manifest that does not say it names every home: one an older release wrote (the field absent from its JSON),
// or one whose drive_object_holds read failed. Either is incomplete, never a pass, whatever is staged.
func TestDrivesCheck_AManifestWithoutTheHomeInventoryIsIncomplete(t *testing.T) {
	s := newSharedDriveSet(t)
	root := s.stage(t, map[uuid.UUID][]string{s.team.ID: {s.group, s.portal}, s.own.ID: {s.memberA, s.memberB}})
	got, err := stageDrives(root, s.drives(), s.grants, s.held)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(map[string]any{"manifest": recoveryManifestVersion, "drives": got})
	if err != nil {
		t.Fatal(err)
	}
	var old recoveryManifest
	if err := json.Unmarshal(body, &old); err != nil {
		t.Fatal(err)
	}
	c := drivesCheck(rehearseSetOf(t.TempDir(), old), root)
	if c.Result != resultIncomplete || c.Detail != driveInventoryMissing || len(c.Failing) != 0 {
		t.Fatalf("drives = %+v; want incomplete saying the manifest does not name every home", c)
	}
	// The hold read failed: member B's volume, not staged, is named by nothing, so only the missing inventory
	// keeps the check from passing.
	partialRoot := s.stage(t, map[uuid.UUID][]string{s.team.ID: {s.group, s.portal}, s.own.ID: {s.memberA}})
	partial, err := stageDrives(partialRoot, s.drives(), s.grants, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c := drivesCheck(rehearseSet{Drives: partial}, partialRoot); c.Result != resultIncomplete || c.Detail != driveInventoryMissing {
		t.Fatalf("drives = %+v; want incomplete saying the manifest does not name every home", c)
	}
}
