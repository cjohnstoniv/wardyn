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
	got, err := stageDrives(root, []types.UserDriveListItem{{UserDrive: team}, {UserDrive: share}}, grants, nil, true)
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

// driveFixture is a team drive allocated to a group and a portal, with a run's hold on the folder of a portal whose
// allocation was removed; a host_path drive allocated to one person with a home override; and a member drive.
// perPerson is a Docker volume drive allocated to a group, so each member's home is derived from the membership.
type driveFixture struct {
	team, share, member, perPerson                      types.UserDrive
	grants                                              []types.UserDriveGrant
	group, portal, removed, override, own, alice, carol string
	held                                                [][2]string
}

func newDriveFixture(t *testing.T) driveFixture {
	t.Helper()
	f := driveFixture{
		team:      types.UserDrive{ID: uuid.New(), Name: "Team", Backend: types.DriveBackendDockerVolume, Team: true, ObjectScheme: types.DriveObjectSchemeID},
		share:     types.UserDrive{ID: uuid.New(), Name: "Share", Backend: types.DriveBackendHostPath, HostRoot: "/srv/share", HomeTemplate: types.HomeTemplateSub},
		member:    types.UserDrive{ID: uuid.New(), Name: "Mine", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash, ObjectScheme: types.DriveObjectSchemeID, OwnerSubject: "bob"},
		perPerson: types.UserDrive{ID: uuid.New(), Name: "Own", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash, ObjectScheme: types.DriveObjectSchemeID},
		override:  "alice-home",
	}
	portal := uuid.New()
	f.grants = []types.UserDriveGrant{
		{DriveID: f.team.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true},
		{DriveID: f.team.ID, SubjectType: types.DriveSubjectPortal, Subject: portal.String(), Enabled: true},
		{DriveID: f.share.ID, SubjectType: types.CapabilitySubjectUser, Subject: "alice", HomeOverride: f.override, Enabled: true},
		{DriveID: f.perPerson.ID, SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Enabled: true},
	}
	f.group, f.portal, f.removed = types.DriveTeamHome(f.team), types.DrivePortalHome(f.team, portal), types.DrivePortalHome(f.team, uuid.New())
	f.held = [][2]string{{string(types.DriveBackendDockerVolume), types.DrivePortalObjectName(f.team, f.removed)}}
	var err error
	for _, h := range []struct {
		d       types.UserDrive
		subject string
		home    *string
	}{{f.member, "bob", &f.own}, {f.perPerson, "alice", &f.alice}, {f.perPerson, "carol", &f.carol}} {
		if *h.home, err = types.DriveHomeName(h.d, h.subject, ""); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f driveFixture) named() []types.UserDriveListItem {
	return []types.UserDriveListItem{{UserDrive: f.team}, {UserDrive: f.share}, {UserDrive: f.member}}
}

// stageHomes puts each home, holding one file, in a new set and returns its root.
func stageHomes(t *testing.T, homes map[uuid.UUID][]string) *os.Root {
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

// checkDrives stages homes, takes the manifest's drive entries and rehearses them with drive_homes_named set. Every
// result carries backend coverage unknown, whatever it is.
func checkDrives(t *testing.T, drives []types.UserDriveListItem, grants []types.UserDriveGrant, held [][2]string, homes map[uuid.UUID][]string) ([]recoveryDrive, rehearseCheck) {
	t.Helper()
	root := stageHomes(t, homes)
	got, err := stageDrives(root, drives, grants, held, true)
	if err != nil {
		t.Fatal(err)
	}
	c := drivesCheck(rehearseSet{Drives: got, DriveHomesNamed: true}, root)
	if c.BackendCoverage != backendCoverageUnknown || c.BackendCoverageNote != backendCoverageUnknownNote {
		t.Errorf("backend coverage = %q (%q); want %q", c.BackendCoverage, c.BackendCoverageNote, backendCoverageUnknown)
	}
	return got, c
}

// TestDrivesCheck_AHomeTheDatabaseNamesMissingFromTheSetIsNamed stages the team folder, the override home and the
// member drive's home, but neither the portal's folder nor the held folder of the removed portal. Each missing one is
// recorded not_in_set by drive, home and object, and the rehearsal is incomplete naming both. Mutation: record a
// drive not_in_set only when none of its homes is staged (the old rule), and both vanish and the check passes.
func TestDrivesCheck_AHomeTheDatabaseNamesMissingFromTheSetIsNamed(t *testing.T) {
	f := newDriveFixture(t)
	got, c := checkDrives(t, f.named(), f.grants, f.held, map[uuid.UUID][]string{f.team.ID: {f.group}, f.share.ID: {f.override}, f.member.ID: {f.own}})
	wantMissing := map[[2]string][2]string{
		{f.team.ID.String(), f.portal}:  {types.DrivePortalObjectName(f.team, f.portal), ""},
		{f.team.ID.String(), f.removed}: {"", recoveryObjectUnknown},
	}
	for _, e := range got {
		if e.State != treeNotInSet {
			continue
		}
		w, ok := wantMissing[[2]string{e.DriveID, e.Home}]
		if !ok || e.Object != w[0] || e.ObjectUnknown != w[1] {
			t.Errorf("unexpected not_in_set entry %+v", e)
		}
		delete(wantMissing, [2]string{e.DriveID, e.Home})
	}
	if len(wantMissing) != 0 {
		t.Fatalf("homes not recorded not_in_set: %v (entries %+v)", wantMissing, got)
	}
	if c.Result != resultIncomplete || len(c.Failing) != 0 {
		t.Fatalf("drives = %+v; want incomplete with nothing failing", c)
	}
	for _, home := range []string{f.portal, f.removed} {
		if ref := "drive " + f.team.ID.String() + " home " + home; !strings.Contains(c.Detail, ref) {
			t.Errorf("detail %q does not name %q", c.Detail, ref)
		}
	}
}

// TestDrivesCheck_EveryNamedHomeStagedPasses stages every home the database names, the held one included: nothing
// is not_in_set, and the check passes with backend coverage unknown.
func TestDrivesCheck_EveryNamedHomeStagedPasses(t *testing.T) {
	f := newDriveFixture(t)
	_, c := checkDrives(t, f.named(), f.grants, f.held, map[uuid.UUID][]string{f.team.ID: {f.group, f.portal, f.removed}, f.share.ID: {f.override}, f.member.ID: {f.own}})
	if c.Result != resultPass || c.Counts["staged"] != 5 || c.Counts["not_in_set"] != 0 {
		t.Fatalf("drives = %+v; want a pass over 5 staged homes", c)
	}
}

// TestDrivesCheck_AHomeTheDatabaseNoLongerKnowsIsNotCheckedAndCoverageIsUnknown is a Docker volume drive alice and
// dave each used through a home override. Dave's allocation is removed and his last run pruned with its hold, so his
// home's bytes are still on the backend but no row names it: with alice's home staged and his not, the check passes
// on the known home, and says backend coverage is unknown. While dave's hold survives, his home is known, and the
// same set is incomplete naming it.
func TestDrivesCheck_AHomeTheDatabaseNoLongerKnowsIsNotCheckedAndCoverageIsUnknown(t *testing.T) {
	d := types.UserDrive{ID: uuid.New(), Name: "Work", Backend: types.DriveBackendDockerVolume, HomeTemplate: types.HomeTemplateHash, ObjectScheme: types.DriveObjectSchemeID}
	drives := []types.UserDriveListItem{{UserDrive: d}}
	alice := types.UserDriveGrant{DriveID: d.ID, SubjectType: types.CapabilitySubjectUser, Subject: "alice", HomeOverride: "alice-work", Enabled: true}
	backend := string(types.DriveBackendDockerVolume)
	aliceHeld := [2]string{backend, types.DriveObjectName(d, "alice-work")}
	daveHeld := [2]string{backend, types.DriveObjectName(d, "dave-work")}
	staged := map[uuid.UUID][]string{d.ID: {"alice-work"}}

	_, c := checkDrives(t, drives, []types.UserDriveGrant{alice}, [][2]string{aliceHeld}, staged)
	if c.Result != resultPass || c.Counts["staged"] != 1 || c.Counts["not_in_set"] != 0 {
		t.Errorf("removed and pruned: drives = %+v; want a pass on the known home", c)
	}
	_, c = checkDrives(t, drives, []types.UserDriveGrant{alice}, [][2]string{aliceHeld, daveHeld}, staged)
	if ref := "drive " + d.ID.String() + " home dave-work"; c.Result != resultIncomplete || !strings.Contains(c.Detail, ref) {
		t.Errorf("hold kept: drives = %+v; want incomplete naming %q", c, ref)
	}
}

// TestDrivesCheck_AGroupOrClaimsDriveWithItsNamedHomesStagedPasses: on a drive allocated to a group, or to a person
// with no home override, the database names only the homes runs held. With those staged the check passes, with
// backend coverage unknown; with a held one missing it is incomplete naming it.
func TestDrivesCheck_AGroupOrClaimsDriveWithItsNamedHomesStagedPasses(t *testing.T) {
	f := newDriveFixture(t)
	drives := []types.UserDriveListItem{{UserDrive: f.perPerson}}
	backend := string(types.DriveBackendDockerVolume)
	held := [][2]string{{backend, types.DriveObjectName(f.perPerson, f.alice)}, {backend, types.DriveObjectName(f.perPerson, f.carol)}}
	claims := []types.UserDriveGrant{{DriveID: f.perPerson.ID, SubjectType: types.CapabilitySubjectUser, Subject: "alice", Enabled: true}}
	for name, grants := range map[string][]types.UserDriveGrant{"group": f.grants, "claims": claims} {
		_, c := checkDrives(t, drives, grants, held, map[uuid.UUID][]string{f.perPerson.ID: {f.alice, f.carol}})
		if c.Result != resultPass || c.Counts["staged"] != 2 {
			t.Errorf("%s, both staged: drives = %+v; want a pass", name, c)
		}
		_, c = checkDrives(t, drives, grants, held, map[uuid.UUID][]string{f.perPerson.ID: {f.alice}})
		if ref := "drive " + f.perPerson.ID.String() + " home " + f.carol; c.Result != resultIncomplete || !strings.Contains(c.Detail, ref) {
			t.Errorf("%s, one staged: drives = %+v; want incomplete naming %q", name, c, ref)
		}
	}
}

// TestDrivesCheck_AManifestThatDoesNotSayItNamesEveryHomeIsIncomplete rehearses a complete set from a manifest
// without drive_homes_named: one an older release wrote (the field absent from its JSON), or one whose
// drive_object_holds read failed, whose detail gives the recorded error. Either is incomplete, never a pass.
func TestDrivesCheck_AManifestThatDoesNotSayItNamesEveryHomeIsIncomplete(t *testing.T) {
	f := newDriveFixture(t)
	root := stageHomes(t, map[uuid.UUID][]string{f.team.ID: {f.group, f.portal, f.removed}, f.share.ID: {f.override}, f.member.ID: {f.own}})
	got, err := stageDrives(root, f.named(), f.grants, f.held, true)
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
	if c := drivesCheck(rehearseSetOf(t.TempDir(), old), root); c.Result != resultIncomplete || c.Detail != driveHomesNotNamed || len(c.Failing) != 0 {
		t.Fatalf("drives = %+v; want incomplete saying the manifest does not name every home", c)
	}
	const reason = "read drive_object_holds: permission denied"
	unread := rehearseSet{Drives: got, DriveHomesUnread: reason}
	if c := drivesCheck(unread, root); c.Result != resultIncomplete || !strings.Contains(c.Detail, reason) || len(c.Failing) != 0 {
		t.Fatalf("drives = %+v; want incomplete giving why the holds could not be read", c)
	}
}

// TestExpectedHomes_AHeldObjectBelongsToTheDriveWithTheLongestPrefix: two drives made before object names carried the
// drive id, "data" and "data-archive", share the prefix "wardyn-drive-data-". The object held for "data-archive" is
// its home alone: "data" is not given a home "archive-<home>" that does not exist, and its own held object stays its
// own. Mutation: let every matching drive claim the object, and "data" gets the archive's home.
func TestExpectedHomes_AHeldObjectBelongsToTheDriveWithTheLongestPrefix(t *testing.T) {
	data := types.UserDrive{ID: uuid.New(), Name: "data", Backend: types.DriveBackendDockerVolume}
	archive := types.UserDrive{ID: uuid.New(), Name: "data-archive", Backend: types.DriveBackendDockerVolume}
	const archiveHome, dataHome = "d-0123456789abcdef", "d-fedcba9876543210"
	held := [][2]string{
		{string(archive.Backend), types.DriveObjectName(archive, archiveHome)},
		{string(data.Backend), types.DriveObjectName(data, dataHome)},
	}
	got := expectedHomes([]types.UserDriveListItem{{UserDrive: data}, {UserDrive: archive}}, nil, held, false)
	if homes := got[archive.ID.String()]; len(homes) != 1 || !homes[archiveHome] {
		t.Errorf("data-archive homes = %v; want only %q", homes, archiveHome)
	}
	if homes := got[data.ID.String()]; len(homes) != 1 || !homes[dataHome] {
		t.Errorf("data homes = %v; want only %q", homes, dataHome)
	}
}

// TestDriveHomesNotNamedDetail_AnUnreadableHoldsTableNamesTheGrant: a manifest taken by a role that cannot read
// drive_object_holds says so in its rehearsal detail and names the grant that fixes it; an unreadable team drives
// switch does not.
func TestDriveHomesNotNamedDetail_AnUnreadableHoldsTableNamesTheGrant(t *testing.T) {
	const hint = "grant the manifest's role SELECT on drive_object_holds"
	if d := driveHomesNotNamedDetail(rehearseSet{DriveHomesUnread: holdsUnread}); !strings.Contains(d, hint) || !strings.Contains(d, holdsUnread) {
		t.Errorf("detail for unreadable holds = %q; want it to give the cause and %q", d, hint)
	}
	if d := driveHomesNotNamedDetail(rehearseSet{DriveHomesUnread: teamSwitchUnread}); strings.Contains(d, "drive_object_holds") || !strings.Contains(d, teamSwitchUnread) {
		t.Errorf("detail for an unreadable team drives switch = %q; want no holds grant", d)
	}
}

// TestVMSnapshotsCheck: a ready VM snapshot row in the manifest or in the restored database leaves the restore
// incomplete, as does a count that is not known on either side; none ready on both sides passes. A zero in the manifest
// does not excuse a ready row in the restore. The manifest's count survives its JSON, a zero included.
func TestVMSnapshotsCheck(t *testing.T) {
	three, one, none, negative := 3, 1, 0, -1
	for name, tc := range map[string]struct {
		manifest, restored *int
		want               string
	}{
		"ready in the manifest":                      {&three, &none, resultIncomplete},
		"zero in the manifest, ready in the restore": {&none, &one, resultIncomplete},
		"ready on both sides":                        {&three, &three, resultIncomplete},
		"none on either side":                        {&none, &none, resultPass},
		"negative in the manifest":                   {&negative, &none, resultIncomplete},
		"manifest uncounted":                         {nil, &none, resultIncomplete},
		"restore uncounted":                          {&none, nil, resultIncomplete},
	} {
		if c := vmSnapshotsCheck(rehearseSet{VMSnapshotsReady: tc.manifest}, tc.restored); c.Result != tc.want {
			t.Errorf("%s: %+v; want %s", name, c, tc.want)
		}
	}
	c := vmSnapshotsCheck(rehearseSet{VMSnapshotsReady: &none}, &one)
	if c.Counts["ready"] != 1 || c.Counts["manifest_ready"] != 0 || !strings.Contains(c.Detail, "1 ready VM snapshot rows in the restored database (0 in the manifest)") {
		t.Errorf("zero in the manifest, one in the restore = %+v; want both counts named", c)
	}
	for _, n := range []*int{&none, &three} {
		body, err := json.Marshal(recoveryManifest{VMSnapshotsReady: n})
		if err != nil {
			t.Fatal(err)
		}
		var back recoveryManifest
		if err := json.Unmarshal(body, &back); err != nil {
			t.Fatal(err)
		}
		if back.VMSnapshotsReady == nil || *back.VMSnapshotsReady != *n {
			t.Errorf("manifest round trip of %d = %v", *n, back.VMSnapshotsReady)
		}
	}
}

// A mac_disk home whose directory is staged without its disk image restores nothing, so the rehearsal is incomplete and
// names the image, also when the manifest was taken with it missing.
func TestDrivesCheck_AMacDiskWithoutItsImageIsIncomplete(t *testing.T) {
	d := types.UserDrive{ID: uuid.New(), Backend: types.DriveBackendMacDisk}
	object := types.DriveObjectName(d, "alice")
	for name, tc := range map[string]struct {
		image  []byte
		result string
	}{"no image": {nil, resultIncomplete}, "empty image": {[]byte{}, resultIncomplete}, "image": {[]byte("disk"), resultPass}} {
		t.Run(name, func(t *testing.T) {
			root := stageHomes(t, map[uuid.UUID][]string{d.ID: {"alice"}})
			if tc.image != nil {
				if err := os.WriteFile(filepath.Join(root.Name(), drivesDir, d.ID.String(), "alice", object+".img"), tc.image, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			got, err := stageDrives(root, []types.UserDriveListItem{{UserDrive: d}}, nil, nil, true)
			if err != nil {
				t.Fatal(err)
			}
			var warned strings.Builder
			warnMacImagesMissing(&warned, root, got)
			if strings.Contains(warned.String(), object+".img") != (tc.result == resultIncomplete) {
				t.Errorf("warned %q while taking the manifest, want the image named only when missing", warned.String())
			}
			c := drivesCheck(rehearseSet{Drives: got, DriveHomesNamed: true}, root)
			if c.Result != tc.result || len(c.Failing) != 0 || strings.Contains(c.Detail, object+".img") != (tc.result == resultIncomplete) {
				t.Errorf("check = %+v, want %s", c, tc.result)
			}
		})
	}
}
