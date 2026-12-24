// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// fakeDriveServer models just enough of the real /drives family
// (internal/api/user_drives.go) to make a round trip through it MEAN
// something: POST /drives refuses a name another drive already holds (409,
// the real UNIQUE(name) behavior) rather than silently accepting a second
// row, and POST /drives/grants keys on (subject_type, subject, drive_id):
// with `additional` it upserts that one row, without it it REPLACES the
// subject's allocations with this one, as the real server does. A test that only echoed
// back whatever it received would pass even if ApplyDrives sent POST twice
// for an already-created drive; this one would 409.
type fakeDriveServer struct {
	drives map[uuid.UUID]sdk.UserDrive
	grants map[string]sdk.UserDriveGrant // key: subject_type+"\x00"+subject+"\x00"+drive_id
}

func newFakeDriveServer() *fakeDriveServer {
	return &fakeDriveServer{
		drives: map[uuid.UUID]sdk.UserDrive{},
		grants: map[string]sdk.UserDriveGrant{},
	}
}

func (f *fakeDriveServer) grantKey(subjectType sdk.CapabilitySubjectType, subject string, driveID uuid.UUID) string {
	return string(subjectType) + "\x00" + subject + "\x00" + driveID.String()
}

func (f *fakeDriveServer) document() sdk.DrivesDocument {
	doc := sdk.DrivesDocument{HostRootsConfigured: true, RunnerTarget: "docker"}
	for _, d := range f.drives {
		count := 0
		for _, g := range f.grants {
			if g.DriveID == d.ID {
				count++
			}
		}
		doc.Drives = append(doc.Drives, sdk.UserDriveListItem{UserDrive: d, GrantCount: count})
	}
	for _, g := range f.grants {
		doc.Grants = append(doc.Grants, g)
	}
	doc.GrantTotal = len(doc.Grants)
	// Stable order so two documents built from the same map state compare
	// equal regardless of Go's randomized map iteration.
	sortDrives(doc.Drives)
	sortGrants(doc.Grants)
	return doc
}

func sortDrives(d []sdk.UserDriveListItem) {
	for i := 1; i < len(d); i++ {
		for j := i; j > 0 && d[j].Name < d[j-1].Name; j-- {
			d[j], d[j-1] = d[j-1], d[j]
		}
	}
}

func sortGrants(g []sdk.UserDriveGrant) {
	for i := 1; i < len(g); i++ {
		for j := i; j > 0 && (g[j].Subject < g[j-1].Subject || g[j].Subject == g[j-1].Subject && g[j].DriveID.String() < g[j-1].DriveID.String()); j-- {
			g[j], g[j-1] = g[j-1], g[j]
		}
	}
}

func (f *fakeDriveServer) nameConflict(id uuid.UUID, name string) bool {
	for existingID, d := range f.drives {
		if existingID != id && d.Name == name {
			return true
		}
	}
	return false
}

func (f *fakeDriveServer) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/drives":
			_ = json.NewEncoder(w).Encode(f.document())

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/drives":
			var req sdk.DriveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if f.nameConflict(uuid.Nil, req.Name) {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "a user drive named " + req.Name + " already exists"})
				return
			}
			d := sdk.UserDrive{ID: uuid.New(), Name: req.Name, Backend: req.Backend,
				HostRoot: req.HostRoot, StorageClass: req.StorageClass, HomeTemplate: req.HomeTemplate,
				SizeMiB: req.SizeMiB, Writable: req.Writable, Reclaim: req.Reclaim, ObjectScheme: "id"}
			f.drives[d.ID] = d
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(d)

		case r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/api/v1/drives/"):
			id, err := uuid.Parse(strings.TrimPrefix(r.URL.Path, "/api/v1/drives/"))
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var req sdk.DriveRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if f.nameConflict(id, req.Name) {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "a user drive named " + req.Name + " already exists"})
				return
			}
			// The scheme is the server's: a row keeps its own, and one this PUT
			// creates gets the id naming, as store.UpsertUserDrive does.
			scheme := f.drives[id].ObjectScheme
			if scheme == "" {
				scheme = "id"
			}
			d := sdk.UserDrive{ID: id, Name: req.Name, Backend: req.Backend,
				HostRoot: req.HostRoot, StorageClass: req.StorageClass, HomeTemplate: req.HomeTemplate,
				SizeMiB: req.SizeMiB, Writable: req.Writable, Reclaim: req.Reclaim, ObjectScheme: scheme}
			f.drives[id] = d
			_ = json.NewEncoder(w).Encode(d)

		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/drives/grants":
			var req sdk.DriveGrantRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			key := f.grantKey(req.SubjectType, req.Subject, req.DriveID)
			existing, had := f.grants[key]
			if !req.Additional {
				// Replace: the subject ends with exactly this drive.
				for k, other := range f.grants {
					if other.SubjectType == req.SubjectType && other.Subject == req.Subject && k != key {
						if !had {
							existing, had = other, true
						}
						delete(f.grants, k)
					}
				}
			}
			g := sdk.UserDriveGrant{
				SubjectType: req.SubjectType, Subject: req.Subject, DriveID: req.DriveID,
				Priority: req.Priority, SizeMiBOverride: req.SizeMiBOverride,
				WritableOverride: req.WritableOverride, Enabled: req.Enabled == nil || *req.Enabled,
			}
			if req.HomeOverride != nil {
				g.HomeOverride = *req.HomeOverride
			}
			if had {
				g.ID = existing.ID
				w.WriteHeader(http.StatusOK)
			} else {
				g.ID = uuid.New()
				w.WriteHeader(http.StatusCreated)
			}
			f.grants[key] = g
			_ = json.NewEncoder(w).Encode(g)

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// runDriveGet runs `drive get` against url and returns what it printed and
// any error. `--json` output goes through emitJSON, which writes to
// cmd.OutOrStdout() (#200), so cobra's own SetOut sink captures it directly.
func runDriveGet(t *testing.T, url string) (stdout string, err error) {
	t.Helper()
	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"drive", "get", "--url", url, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	err = root.Execute()
	return out.String(), err
}

// runDriveApply marshals doc to a temp file, runs `drive set` on it, and
// returns what it printed and any error (see runDriveGet).
func runDriveApply(t *testing.T, url string, doc sdk.DrivesDocument) (stdout string, err error) {
	t.Helper()
	b, merr := json.Marshal(doc)
	if merr != nil {
		t.Fatalf("marshal doc: %v", merr)
	}
	path := filepath.Join(t.TempDir(), "drives.json")
	if werr := os.WriteFile(path, b, 0o600); werr != nil {
		t.Fatalf("write doc: %v", werr)
	}
	root := rootCmd()
	out := &strings.Builder{}
	root.SetArgs([]string{"drive", "set", path, "--url", url, "--token", "tok"})
	root.SetOut(out)
	root.SetErr(&strings.Builder{})
	err = root.Execute()
	return out.String(), err
}

// seedDrives exercises every types.DriveBackend, not just docker_volume, the
// easy one.
func seedDrives() []sdk.UserDriveListItem {
	drives := []sdk.UserDrive{
		{Name: "corp-nas", Backend: sdk.DriveBackendHostPath, HostRoot: "/srv/homes",
			HomeTemplate: sdk.HomeTemplateSub, SizeMiB: 10240, Writable: true, Reclaim: sdk.DriveReclaimRetain},
		{Name: "scratch-vol", Backend: sdk.DriveBackendDockerVolume,
			HomeTemplate: sdk.HomeTemplateHash, SizeMiB: 2048, Writable: true, Reclaim: sdk.DriveReclaimDelete},
		{Name: "k8s-managed", Backend: sdk.DriveBackendK8sPVC, StorageClass: "fast-ssd",
			HomeTemplate: sdk.HomeTemplateHash, SizeMiB: 5120, Writable: false, Reclaim: sdk.DriveReclaimDelete},
		{Name: "k8s-static-share", Backend: sdk.DriveBackendK8sPVCStatic,
			HomeTemplate: sdk.HomeTemplateEmailLocal, SizeMiB: 1024, Writable: true, Reclaim: sdk.DriveReclaimRetain},
	}
	out := make([]sdk.UserDriveListItem, len(drives))
	for i, d := range drives {
		out[i] = sdk.UserDriveListItem{UserDrive: d}
	}
	return out
}

// seedGrants exercises every types.CapabilitySubjectType plus the tri-state
// override fields (writable_override, home_override, a disabled grant) that
// only a hand-built document can carry on a fresh allocation.
func seedGrants(driveByName map[string]uuid.UUID) []sdk.UserDriveGrant {
	falseVal := false
	return []sdk.UserDriveGrant{
		{SubjectType: sdk.CapabilitySubjectUser, Subject: "alice", DriveID: driveByName["corp-nas"],
			WritableOverride: &falseVal, HomeOverride: "alice-home", Enabled: true},
		{SubjectType: sdk.CapabilitySubjectGroup, Subject: "eng", DriveID: driveByName["k8s-managed"],
			Priority: 5, SizeMiBOverride: 4096, Enabled: true},
		{SubjectType: sdk.CapabilitySubjectAll, Subject: "", DriveID: driveByName["scratch-vol"],
			Enabled: false},
	}
}

// TestDriveApply_GetApplyRoundTripIsANoOp is the issue's stated acceptance:
// `wardyn drive get > f && wardyn drive set f` changes nothing. It proves
// this over a document that exercises every backend (docker_volume,
// host_path, k8s_pvc, k8s_pvc_static) and every subject tier (user, group,
// all), against a fake server that enforces the real conflict rules — so a
// bug that made ApplyDrives re-POST an already-created drive (rather than PUT
// it by the id `get` returned) would 409 here, not pass silently.
func TestDriveApply_GetApplyRoundTripIsANoOp(t *testing.T) {
	fake := newFakeDriveServer()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)

	// Bootstrap the drives (every id zero, so this CREATES all four), then
	// read back the real ids the server minted — the same order a human
	// authoring a brand-new file would have to follow, since a grant names
	// its drive by id and none exists before the drive does.
	if _, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Drives: seedDrives()}); err != nil {
		t.Fatalf("bootstrap drives: %v", err)
	}
	if len(fake.drives) != 4 {
		t.Fatalf("bootstrap created %d drives, want 4", len(fake.drives))
	}
	byName := map[string]uuid.UUID{}
	for id, d := range fake.drives {
		byName[d.Name] = id
	}

	// Bootstrap the grants against those real ids.
	if _, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Grants: seedGrants(byName)}); err != nil {
		t.Fatalf("bootstrap grants: %v", err)
	}
	if len(fake.grants) != 3 {
		t.Fatalf("bootstrap created %d grants, want 3", len(fake.grants))
	}

	// get: snapshot the now-real state (real ids, every field the server
	// stored).
	getOut, err := runDriveGet(t, srv.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var before sdk.DrivesDocument
	if err := json.Unmarshal([]byte(getOut), &before); err != nil {
		t.Fatalf("unmarshal get output: %v", err)
	}
	if len(before.Drives) != 4 || len(before.Grants) != 3 {
		t.Fatalf("get returned %d drives / %d grants, want 4 / 3", len(before.Drives), len(before.Grants))
	}
	for _, d := range before.Drives {
		if d.ID == uuid.Nil {
			t.Fatalf("drive %q came back with a zero id — apply cannot round-trip it", d.Name)
		}
	}

	// apply(get()): re-applying the file `get` just produced must be a no-op
	// — same drive ids (PUT, not a second POST that would 409 on the name),
	// same grant ids (upserted by natural key), same field values throughout.
	if _, err := runDriveApply(t, srv.URL, before); err != nil {
		t.Fatalf("round-trip apply: %v", err)
	}
	if len(fake.drives) != 4 {
		t.Fatalf("round-trip apply left %d drives, want 4 (a duplicate would mean apply POSTed instead of PUT)", len(fake.drives))
	}
	if len(fake.grants) != 3 {
		t.Fatalf("round-trip apply left %d grants, want 3", len(fake.grants))
	}

	afterOut, err := runDriveGet(t, srv.URL)
	if err != nil {
		t.Fatalf("post-round-trip get: %v", err)
	}
	var after sdk.DrivesDocument
	if err := json.Unmarshal([]byte(afterOut), &after); err != nil {
		t.Fatalf("unmarshal post-round-trip get output: %v", err)
	}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("get before apply(get()) != get after — the round trip changed something.\nbefore: %+v\nafter:  %+v", before, after)
	}
}

// TestDriveApply_WarnsWhenALegacyDriveIsRecreated: a drive exported under the
// legacy slug object naming that the server no longer holds (a restore after
// `make reset`) is created again under the id naming, so `set` warns that its
// homes will get new, empty objects (#2335), and warns again when the same file is
// applied again with nothing to write. One the server still holds keeps its
// scheme and draws no warning.
func TestDriveApply_WarnsWhenALegacyDriveIsRecreated(t *testing.T) {
	fake := newFakeDriveServer()
	kept := sdk.UserDrive{ID: uuid.New(), Name: "kept-legacy", Backend: sdk.DriveBackendDockerVolume,
		HomeTemplate: sdk.HomeTemplateSub, Reclaim: sdk.DriveReclaimRetain, ObjectScheme: "slug"}
	fake.drives[kept.ID] = kept
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	gone := kept
	gone.ID, gone.Name = uuid.New(), "restored-legacy"
	b, err := json.Marshal(sdk.DrivesDocument{Drives: []sdk.UserDriveListItem{{UserDrive: kept}, {UserDrive: gone}}})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "drives.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, run := range []string{"first", "second"} {
		root := rootCmd()
		stderr := &strings.Builder{}
		root.SetArgs([]string{"drive", "set", path, "--url", srv.URL, "--token", "tok"})
		root.SetOut(&strings.Builder{})
		root.SetErr(stderr)
		if err := root.Execute(); err != nil {
			t.Fatalf("%s drive set: %v", run, err)
		}
		if got := stderr.String(); !strings.Contains(got, `warning: drive "restored-legacy" (`+gone.ID.String()+`)`) || strings.Contains(got, "kept-legacy") {
			t.Fatalf("%s run: stderr = %q; want one warning, naming the re-created legacy drive only", run, got)
		}
	}
}

// TestDriveApply_RoundTripKeepsASubjectsSeveralDrives: a subject granted two
// drives still holds both after `set` and after get followed by set. A grant
// POSTed without `additional` would replace the subject's other drive.
func TestDriveApply_RoundTripKeepsASubjectsSeveralDrives(t *testing.T) {
	fake := newFakeDriveServer()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	if _, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Drives: seedDrives()}); err != nil {
		t.Fatalf("bootstrap drives: %v", err)
	}
	var ids []uuid.UUID
	for id := range fake.drives {
		ids = append(ids, id)
	}
	grants := []sdk.UserDriveGrant{
		{SubjectType: sdk.CapabilitySubjectUser, Subject: "alice", DriveID: ids[0], Enabled: true},
		{SubjectType: sdk.CapabilitySubjectUser, Subject: "alice", DriveID: ids[1], Enabled: true},
	}
	if _, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Grants: grants}); err != nil {
		t.Fatalf("bootstrap grants: %v", err)
	}
	if len(fake.grants) != 2 {
		t.Fatalf("set left alice %d allocations, want both", len(fake.grants))
	}
	getOut, err := runDriveGet(t, srv.URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var doc sdk.DrivesDocument
	if err := json.Unmarshal([]byte(getOut), &doc); err != nil {
		t.Fatal(err)
	}
	if _, err := runDriveApply(t, srv.URL, doc); err != nil {
		t.Fatalf("round-trip apply: %v", err)
	}
	if len(fake.grants) != 2 {
		t.Fatalf("get then set left alice %d allocations, want both", len(fake.grants))
	}
}

// A portal allocation's claim name is what a Kubernetes super admin provisions storage from, and a read of the drives
// does not carry it, so `drive set` prints it, for an allocation it wrote and for one it left as it was.
func TestDriveApply_PrintsAPortalAllocationsObjectName(t *testing.T) {
	fake := newFakeDriveServer()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)
	if _, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Drives: seedDrives()}); err != nil {
		t.Fatalf("bootstrap drives: %v", err)
	}
	var driveID uuid.UUID
	for id := range fake.drives {
		driveID = id
		break
	}
	portal := uuid.NewString()
	d := types.UserDrive{ID: driveID}
	want := types.DrivePortalObjectName(d, types.DrivePortalHome(d, uuid.MustParse(portal)))
	for _, run := range []string{"first", "second"} {
		out, err := runDriveApply(t, srv.URL, sdk.DrivesDocument{Grants: []sdk.UserDriveGrant{
			{SubjectType: sdk.CapabilitySubjectType("portal"), Subject: portal, DriveID: driveID, Enabled: true},
		}})
		if err != nil {
			t.Fatalf("%s set: %v", run, err)
		}
		var doc sdk.DrivesDocument
		if err := json.Unmarshal([]byte(out), &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Grants) != 1 || doc.Grants[0].ObjectName != want {
			t.Errorf("%s drive set printed grants %+v, want one portal allocation with object_name %q", run, doc.Grants, want)
		}
	}
}

// TestDriveApply_RejectsUnknownField pins the same strict-decode contract
// site-config's set has: `set` upserts exactly what the file states, so a
// typo'd key must be a parse error, not a silently dropped field.
func TestDriveApply_RejectsUnknownField(t *testing.T) {
	fake := newFakeDriveServer()
	srv := httptest.NewServer(fake.handler())
	t.Cleanup(srv.Close)

	path := filepath.Join(t.TempDir(), "drives.json")
	if err := os.WriteFile(path, []byte(`{"drivs":[]}`), 0o600); err != nil {
		t.Fatalf("write doc: %v", err)
	}
	root := rootCmd()
	root.SetArgs([]string{"drive", "set", path, "--url", srv.URL, "--token", "tok"})
	root.SetOut(&strings.Builder{})
	root.SetErr(&strings.Builder{})
	err := root.Execute()
	if err == nil {
		t.Fatal("apply with an unknown field succeeded, want a decode error")
	}
	if !strings.Contains(err.Error(), "drivs") {
		t.Errorf("error %q does not name the unknown field", err)
	}
}

// TestDriveGet_ReadsEveryAllocationPage pins issue #508 F5: GET /drives serves
// allocations one page at a time and flags the rest with X-Wardyn-Truncated.
// `drive get` sells its output as a snapshot to restore from, so it must read
// every page — and print nothing when the pages do not add up to grant_total,
// rather than a document `set` would turn into a partial restore.
func TestDriveGet_ReadsEveryAllocationPage(t *testing.T) {
	const pageSize = 2
	all := make([]sdk.UserDriveGrant, 5)
	for i := range all {
		all[i] = sdk.UserDriveGrant{ID: uuid.New(), SubjectType: "user", Subject: string(rune('a' + i)), Enabled: true}
	}
	serve := func(total int, ignoreOffset bool) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			off := 0
			if o := r.URL.Query().Get("offset"); o != "" && !ignoreOffset {
				off, _ = strconv.Atoi(o)
			}
			end := min(off+pageSize, len(all))
			if end < len(all) {
				w.Header().Set("X-Wardyn-Truncated", "true")
			}
			_ = json.NewEncoder(w).Encode(sdk.DrivesDocument{Grants: all[off:end], GrantTotal: total, RunnerTarget: "docker"})
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	out, err := runDriveGet(t, serve(len(all), false).URL)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	var doc sdk.DrivesDocument
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("unmarshal get output: %v", err)
	}
	if !reflect.DeepEqual(doc.Grants, all) {
		t.Fatalf("get printed %d allocations, want all %d in order", len(doc.Grants), len(all))
	}

	for name, srv := range map[string]*httptest.Server{
		"an allocation added while paging": serve(len(all)+1, false),
		"a server that ignores offset":     serve(len(all), true),
	} {
		out, err := runDriveGet(t, srv.URL)
		if err == nil {
			t.Errorf("%s: get succeeded, want a refusal", name)
		}
		if strings.TrimSpace(out) != "" {
			t.Errorf("%s: get printed an incomplete document:\n%s", name, out)
		}
	}
}

// reclaimOK is the 200 body the daemon answers with.
func reclaimOK(driveID uuid.UUID, object, outcome string) map[string]any {
	return map[string]any{
		"drive": "Corp NAS", "drive_id": driveID.String(), "subject_type": "user",
		"subject": "sub-bob", "backend": "docker_volume", "object": object, "outcome": outcome,
	}
}

// TestDriveReclaim_PostsTheSubjectAndPrintsWhatWent.
func TestDriveReclaim_PostsTheSubjectAndPrintsWhatWent(t *testing.T) {
	driveID := uuid.New()
	object := "wardyn-drive-corp-nas-d-9f3a1c"
	cs := newCmdServer(t, http.StatusOK, reclaimOK(driveID, object, "deleted"))

	if err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(),
		"--subject", "sub-bob", "--yes"); err != nil {
		t.Fatalf("drive reclaim: %v", err)
	}
	got := cs.last()
	if got.method != http.MethodPost || got.path != "/api/v1/drives/"+driveID.String()+"/reclaim" {
		t.Fatalf("request = %s %s, want POST /api/v1/drives/<id>/reclaim", got.method, got.path)
	}
	var sent map[string]string
	if err := json.Unmarshal(got.body, &sent); err != nil {
		t.Fatalf("decode sent body %q: %v", got.body, err)
	}
	if sent["subject"] != "sub-bob" || sent["subject_type"] != "user" {
		t.Errorf("body = %v, want the (subject_type, subject) pair the allocation is keyed on", sent)
	}
}

// TestDriveReclaim_SendsTheHomeSubject: --home-subject rides the body as
// home_subject, and without the flag the body carries no such key.
func TestDriveReclaim_SendsTheHomeSubject(t *testing.T) {
	driveID := uuid.New()
	cs := newCmdServer(t, http.StatusOK, reclaimOK(driveID, "wardyn-drive-corp-nas-d-9f3a1c", "deleted"))
	if err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(),
		"--subject", "alice@corp.example", "--home-subject", "sub-alice", "--yes"); err != nil {
		t.Fatalf("drive reclaim: %v", err)
	}
	var sent map[string]string
	if err := json.Unmarshal(cs.last().body, &sent); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if sent["subject"] != "alice@corp.example" || sent["home_subject"] != "sub-alice" {
		t.Errorf("body = %v, want subject and home_subject", sent)
	}
	if err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(), "--subject", "sub-bob", "--yes"); err != nil {
		t.Fatalf("drive reclaim: %v", err)
	}
	sent = nil
	if err := json.Unmarshal(cs.last().body, &sent); err != nil {
		t.Fatalf("decode sent body: %v", err)
	}
	if _, ok := sent["home_subject"]; ok {
		t.Errorf("body = %v, want no home_subject without the flag", sent)
	}
}

// TestDriveReclaim_RefusesWithoutYes is the CLI's own rail. A verb that
// destroys a person's data must not run off a mistyped drive id, and the flag
// is required rather than prompted so the automated offboarding path keeps the
// same guard a keyboard does.
func TestDriveReclaim_RefusesWithoutYes(t *testing.T) {
	driveID := uuid.New()
	cs := newCmdServer(t, http.StatusOK, reclaimOK(driveID, "wardyn-drive-corp-nas-d-9f3a1c", "deleted"))

	err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(), "--subject", "sub-bob")
	if err == nil {
		t.Fatal("drive reclaim ran without --yes")
	}
	if !strings.Contains(err.Error(), "--yes") {
		t.Errorf("error %q does not name the flag the operator has to add", err)
	}
	if len(cs.reqs) != 0 {
		t.Errorf("the unconfirmed command still reached the daemon: %v", cs.reqs)
	}
}

// TestDriveReclaim_RefusesWithoutASubject: a reclaim names ONE person's
// storage, and a missing subject must not become a request the server has to
// interpret.
func TestDriveReclaim_RefusesWithoutASubject(t *testing.T) {
	driveID := uuid.New()
	cs := newCmdServer(t, http.StatusOK, reclaimOK(driveID, "x", "deleted"))

	if err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(), "--yes"); err == nil {
		t.Fatal("drive reclaim ran with no --subject")
	}
	if len(cs.reqs) != 0 {
		t.Errorf("the command reached the daemon with no subject: %v", cs.reqs)
	}
}

// TestDriveReclaim_SurfacesTheConflictVerbatim: the 409 the daemon answers
// while a run still holds the object is the operator's whole remedy ("wait for
// the run"), so it reaches them as the server's own message — not as a
// fallback, and not as a generic failure.
func TestDriveReclaim_SurfacesTheConflictVerbatim(t *testing.T) {
	driveID := uuid.New()
	cs := newCmdServer(t, http.StatusConflict,
		map[string]string{"error": "reclaim refused: the drive's storage is still held by a running sandbox"})

	err := execCmd(t, "--url", cs.URL, "drive", "reclaim", driveID.String(), "--subject", "sub-bob", "--yes")
	if err == nil {
		t.Fatal("a 409 was reported as success")
	}
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("err = %v (%T), want *sdk.APIError with status 409", err, err)
	}
	if !strings.Contains(err.Error(), "still held by a running sandbox") {
		t.Errorf("the operator does not see the server's reason: %v", err)
	}
}

// TestDriveReclaim_KeepsTheRefusalReason: the reason in a refusal's body reaches the error, so the hints that
// key on it (a spent sign-in, a policy) fire for reclaim as for every wrapped call.
func TestDriveReclaim_KeepsTheRefusalReason(t *testing.T) {
	cs := newCmdServer(t, http.StatusUnauthorized,
		map[string]string{"error": "sign in again", "reason": "sign_in_required"})
	err := execCmd(t, "--url", cs.URL, "drive", "reclaim", uuid.New().String(), "--subject", "sub-bob", "--yes")
	var apiErr *sdk.APIError
	if !errors.As(err, &apiErr) || apiErr.Reason != "sign_in_required" {
		t.Fatalf("err = %v (%T), want *sdk.APIError with reason sign_in_required", err, err)
	}
}

// TestDriveReclaim_RefusesANonUUIDDriveID, the same refusal `attach` makes for
// the same reason: a mistyped id must not be posted at a path that could match
// something else.
func TestDriveReclaim_RefusesANonUUIDDriveID(t *testing.T) {
	cs := newCmdServer(t, http.StatusOK, nil)
	if err := execCmd(t, "--url", cs.URL, "drive", "reclaim", "corp-nas", "--subject", "sub-bob", "--yes"); err == nil {
		t.Fatal("drive reclaim accepted a non-uuid drive id")
	}
	if len(cs.reqs) != 0 {
		t.Errorf("a non-uuid id was still sent: %v", cs.reqs)
	}
}

// TestOperatorOtherSetCommandsIgnoreTrailingDocument is #1491's second
// reproduction, flipped: `{}` followed by the requested additions used to be
// applied as an empty document, silently dropping the additions. drive set
// and preset set now refuse it before any request.
func TestOperatorOtherSetCommandsIgnoreTrailingDocument(t *testing.T) {
	for _, tc := range []struct{ name, desired string }{
		{"drive", `{"drives":[{"name":"new","backend":"docker_volume"}]}`},
		{"preset", `{"presets":[{"name":"new","request":{"agent":"claude-code"}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, seen := countingServer(t)
			_, err := operatorCommand(t, srv.URL, "{}\n"+tc.desired, tc.name, "set", "-")
			if err == nil || !strings.Contains(err.Error(), "exactly one document") {
				t.Fatalf("err = %v, want the exactly-one-document refusal", err)
			}
			if got := seen(); len(got) != 0 {
				t.Errorf("requests were made before the input was refused: %q", got)
			}
		})
	}
}

// TestDriveMemberDelete_RefusesWithoutYes: deleting a person's drive destroys
// their files, so the flag is required and nothing reaches the daemon without it.
func TestDriveMemberDelete_RefusesWithoutYes(t *testing.T) {
	cs := newCmdServer(t, http.StatusOK, map[string]any{})
	err := execCmd(t, "--url", cs.URL, "drive", "member", "delete", uuid.NewString())
	if err == nil || !strings.Contains(err.Error(), "--yes") || !strings.Contains(err.Error(), "a Mac disk image may stay") {
		t.Fatalf("err = %v, want a refusal naming --yes and that a Mac disk image may stay", err)
	}
	if len(cs.reqs) != 0 {
		t.Errorf("the unconfirmed command reached the daemon: %v", cs.reqs)
	}
}

// TestDriveMemberDelete_HelpNamesWhatAMacKeeps: a Mac deletes its own disk
// image, so the help names the outcomes that leave the files in place.
func TestDriveMemberDelete_HelpNamesWhatAMacKeeps(t *testing.T) {
	out, err := execCmdCapture(t, "drive", "member", "delete", "--help")
	if err != nil {
		t.Fatalf("drive member delete --help: %v", err)
	}
	for _, want := range []string{"Mac disk", "deferred", "record_only", "a Mac disk image may stay", "everyone in the unit"} {
		if !strings.Contains(out, want) {
			t.Errorf("help lacks %q:\n%s", want, out)
		}
	}
}

// TestDriveMemberDelete_DeletesAndPrintsWhatWent sends DELETE
// /api/v1/drives/member/{id} and prints the outcome and the object.
func TestDriveMemberDelete_DeletesAndPrintsWhatWent(t *testing.T) {
	id := uuid.New()
	cs := newCmdServer(t, http.StatusOK, map[string]any{
		"drive": "Notes", "drive_id": id.String(), "owner": "sub-alice", "backend": "docker_volume",
		"object": "wardyn-drive-abc-d-123", "outcome": "deleted",
	})
	out, err := execCmdCapture(t, "--url", cs.URL, "drive", "member", "delete", id.String(), "--yes")
	if err != nil {
		t.Fatalf("drive member delete: %v", err)
	}
	if got := cs.last(); got.method != http.MethodDelete || got.path != "/api/v1/drives/member/"+id.String() {
		t.Fatalf("request = %s %s", got.method, got.path)
	}
	if !strings.Contains(out, "deleted: wardyn-drive-abc-d-123") || !strings.Contains(out, "sub-alice") {
		t.Errorf("output = %q", out)
	}
}

// TestDriveMemberList_PrintsOwnersAndObjects reads GET /api/v1/drives/member.
func TestDriveMemberList_PrintsOwnersAndObjects(t *testing.T) {
	unit := uuid.NewString()
	row := func(name string, team map[string]any) map[string]any {
		r := map[string]any{"id": uuid.NewString(), "name": name, "owner": "sub-alice", "backend": "docker_volume",
			"object": "wardyn-drive-abc-d-123", "created_at": "2026-10-12T00:00:00Z", "deleting": false}
		maps.Copy(r, team)
		return r
	}
	cs := newCmdServer(t, http.StatusOK, map[string]any{"total": 4, "drives": []map[string]any{
		row("Notes", nil),
		row("Named", map[string]any{"team": true, "team_unit_id": unit, "team_unit_name": "Research"}),
		row("ByID", map[string]any{"team": true, "team_unit_id": unit}),
		row("NoUnit", map[string]any{"team": true}),
	}})
	out, err := execCmdCapture(t, "--url", cs.URL, "drive", "member", "list")
	if err != nil {
		t.Fatalf("drive member list: %v", err)
	}
	if got := cs.last(); got.method != http.MethodGet || got.path != "/api/v1/drives/member" {
		t.Fatalf("request = %s %s", got.method, got.path)
	}
	if !strings.Contains(out, "sub-alice") || !strings.Contains(out, "wardyn-drive-abc-d-123") {
		t.Errorf("output = %q", out)
	}
	for name, team := range map[string]string{"Notes": "-", "Named": "Research", "ByID": unit, "NoUnit": "(unit deleted)"} {
		if !regexp.MustCompile(name + `\b.* ready +` + regexp.QuoteMeta(team) + `\n`).MatchString(out) {
			t.Errorf("the TEAM column of %s is not %q:\n%s", name, team, out)
		}
	}
}
