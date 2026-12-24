// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestApplyDrivesResult_PartialFailureReportsStepsSoFar(t *testing.T) {
	driveID := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/drives":
			writeJSON(w, http.StatusOK, client.DrivesDocument{})
		case "POST /api/v1/drives":
			writeJSON(w, http.StatusCreated, client.UserDrive{ID: driveID, Name: "home"})
		case "POST /api/v1/drives/grants":
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "boom"})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	doc := client.DrivesDocument{
		Drives: []client.UserDriveListItem{{UserDrive: client.UserDrive{Name: "home"}}},
		Grants: []client.UserDriveGrant{{SubjectType: "user", Subject: "alice@example.com", DriveID: driveID}},
	}
	res, err := newTestClient(srv).ApplyDrivesResult(context.Background(), doc)
	if err == nil {
		t.Fatal("want the grant failure")
	}
	if len(res.Steps) != 2 {
		t.Fatalf("steps = %+v, want the drive create then the failed grant", res.Steps)
	}
	drive, grant := res.Steps[0], res.Steps[1]
	if drive.Kind != "drive" || drive.Op != "create" || drive.Name != "home" || drive.Outcome != "applied" {
		t.Fatalf("drive step = %+v, want an applied create of home", drive)
	}
	if grant.Kind != "drive_grant" || grant.Op != "upsert" || grant.Outcome != "failed" || grant.Error == "" ||
		grant.ID == nil || *grant.ID != driveID {
		t.Fatalf("grant step = %+v, want a failed upsert on the drive with its error", grant)
	}
}

// A drive's second place must reach the server on every apply: the PUT replaces
// the whole row, so leaving it out clears one set in the console.
func TestApplyDrivesResult_CarriesSecondPlace(t *testing.T) {
	runnerID := uuid.New()
	want := map[string]any{
		"alt_backend":   "host_path",
		"alt_host_root": "/Users/u/team",
		"alt_runner_id": runnerID.String(),
	}
	// The export round trip: GET /drives JSON decoded and applied unchanged.
	var exported client.DrivesDocument
	exportJSON := `{"drives":[{"id":"` + uuid.NewString() + `","name":"team","backend":"share","alt_backend":"host_path",` +
		`"alt_host_root":"/Users/u/team","alt_runner_id":"` + runnerID.String() + `"}]}`
	if err := json.Unmarshal([]byte(exportJSON), &exported); err != nil {
		t.Fatal(err)
	}
	second := client.UserDrive{
		Name: "team", Backend: "share", AltBackend: client.DriveBackendHostPath,
		AltHostRoot: "/Users/u/team", AltRunnerID: &runnerID,
	}
	withID := second
	withID.ID = uuid.New()
	cases := []struct {
		name   string
		doc    client.DrivesDocument
		method string
	}{
		{"existing drive", client.DrivesDocument{Drives: []client.UserDriveListItem{{UserDrive: withID}}}, http.MethodPut},
		{"new drive", client.DrivesDocument{Drives: []client.UserDriveListItem{{UserDrive: second}}}, http.MethodPost},
		{"exported document", exported, http.MethodPut},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/drives":
					writeJSON(w, http.StatusOK, client.DrivesDocument{})
				case r.Method == tc.method && strings.HasPrefix(r.URL.Path, "/api/v1/drives"):
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
						t.Errorf("decode body: %v", err)
					}
					writeJSON(w, http.StatusOK, client.UserDrive{Name: "team"})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			if _, err := newTestClient(srv).ApplyDrivesResult(context.Background(), tc.doc); err != nil {
				t.Fatal(err)
			}
			for k, v := range want {
				if body[k] != v {
					t.Errorf("%s body %s = %v, want %v", tc.method, k, body[k], v)
				}
			}
		})
	}
}

// A document read from the server applies with no write, whole or only its allocations, also when the server would now
// refuse to write its rows: drives or team drives have been switched off since, or a portal's allocation lets members
// write to a drive that has become read-only. A changed row is still written.
func TestApplyDrivesResult_SkipsWhatTheServerHolds(t *testing.T) {
	driveID, falseVal := uuid.New(), false
	portal, portalID := client.CapabilitySubjectType("portal"), uuid.NewString()
	held := func() client.DrivesDocument {
		return client.DrivesDocument{
			Drives: []client.UserDriveListItem{{UserDrive: client.UserDrive{ID: driveID, Name: "team", Backend: client.DriveBackendDockerVolume, SizeMiB: 10, Team: true}}},
			Grants: []client.UserDriveGrant{
				{ID: uuid.New(), SubjectType: "group", Subject: "eng", DriveID: driveID, WritableOverride: &falseVal, Enabled: true},
				{ID: uuid.New(), SubjectType: portal, Subject: portalID, DriveID: driveID, MembersCanWrite: true, Enabled: true},
			},
			GrantTotal: 2,
		}
	}
	server := held()
	var writes []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			writeJSON(w, http.StatusOK, server)
			return
		}
		writes = append(writes, r.Method+" "+r.URL.Path)
		writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "Team drives are off"})
	}))
	t.Cleanup(srv.Close)
	grantsOnly := held()
	grantsOnly.Drives = nil
	for _, teamDrives := range []bool{false, true} {
		server.TeamDrives = teamDrives
		for name, doc := range map[string]client.DrivesDocument{"whole": held(), "allocations only": grantsOnly} {
			res, err := newTestClient(srv).ApplyDrivesResult(context.Background(), doc)
			if err != nil || len(writes) != 0 || len(res.Steps) != 0 || len(res.Document.Drives) != 1 || len(res.Document.Grants) != 2 {
				t.Fatalf("unchanged document (%s, team drives %v): err %v, writes %v, result %+v; want no write and the server's document", name, teamDrives, err, writes, res)
			}
			if g := res.Document.Grants[1]; !strings.HasPrefix(g.ObjectName, "wardyn-portal-") || res.Document.Grants[0].ObjectName != "" {
				t.Errorf("grants = %+v, want the portal's folder named and no other", res.Document.Grants)
			}
		}
	}
	resized := held()
	resized.Drives[0].SizeMiB = 20
	if _, err := newTestClient(srv).ApplyDrivesResult(context.Background(), resized); err == nil || len(writes) != 1 {
		t.Errorf("changed drive: err %v, writes %v; want the server's refusal of one PUT", err, writes)
	}
	writes = nil
	paused := held()
	paused.Grants[0].Enabled = false
	if _, err := newTestClient(srv).ApplyDrivesResult(context.Background(), paused); err == nil || len(writes) != 1 {
		t.Errorf("changed allocation: err %v, writes %v; want one POST", err, writes)
	}
}

// Two rows that name the same drive or allocation are written in turn when the second differs from the first, also when
// it states what the server held before the apply.
func TestApplyDrivesResult_ComparesWithTheRowsItWrote(t *testing.T) {
	drive := client.UserDrive{ID: uuid.New(), Name: "alpha"}
	grant := client.UserDriveGrant{ID: uuid.New(), SubjectType: "user", Subject: "alice", DriveID: drive.ID, Priority: 1, Enabled: true}
	renamed, raised := drive, grant
	renamed.Name, raised.Priority = "beta", 2
	stored := client.DrivesDocument{Drives: []client.UserDriveListItem{{UserDrive: drive}}, Grants: []client.UserDriveGrant{grant}, GrantTotal: 1}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			_ = json.NewDecoder(r.Body).Decode(&stored.Drives[0].UserDrive)
			writeJSON(w, http.StatusOK, stored.Drives[0].UserDrive)
		case http.MethodPost:
			_ = json.NewDecoder(r.Body).Decode(&stored.Grants[0])
			writeJSON(w, http.StatusOK, stored.Grants[0])
		default:
			writeJSON(w, http.StatusOK, stored)
		}
	}))
	t.Cleanup(srv.Close)
	res, err := newTestClient(srv).ApplyDrivesResult(context.Background(), client.DrivesDocument{
		Drives: []client.UserDriveListItem{{UserDrive: renamed}, {UserDrive: drive}},
		Grants: []client.UserDriveGrant{raised, grant},
	})
	if err != nil || len(res.Steps) != 4 {
		t.Fatalf("err %v, steps %+v; want two writes of the drive and two of the allocation", err, res.Steps)
	}
	if got := res.Document; got.Drives[0].Name != "alpha" || got.Grants[0].Priority != 1 {
		t.Errorf("stored %+v, want the last row of each: alpha and priority 1", got)
	}
}

// A skipped row is replaced by the server's too, so a caller sees the object naming the server gave a drive that an
// earlier apply created and never heard back about.
func TestApplyDrivesResult_SkippedRowHoldsTheServersCopy(t *testing.T) {
	server := client.UserDrive{ID: uuid.New(), Name: "home", ObjectScheme: "id"}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, client.DrivesDocument{Drives: []client.UserDriveListItem{{UserDrive: server}}})
	}))
	t.Cleanup(srv.Close)
	exported := server
	exported.ObjectScheme = "slug"
	doc := client.DrivesDocument{Drives: []client.UserDriveListItem{{UserDrive: exported}}}
	res, err := newTestClient(srv).ApplyDrivesResult(context.Background(), doc)
	if err != nil || len(res.Steps) != 0 || doc.Drives[0].ObjectScheme != "id" {
		t.Errorf("err %v, steps %+v, row %+v; want no write and the server's object_scheme", err, res.Steps, doc.Drives[0].UserDrive)
	}
}

// A change between two pages of the allocation read must refuse the document:
// fed back to ApplyDrives it would restore a partial set. One added ahead of
// the rows already read repeats a row; one removed there makes the next page
// skip a row, with nothing read twice (only grant_total moving shows it); one
// moved ahead (its priority raised) repeats a row and is itself never read,
// with grant_total unchanged (only the distinct count shows it).
func TestGetDrives_RefusesAReadThatChangedBetweenPages(t *testing.T) {
	const pageSize = 2
	all := make([]client.UserDriveGrant, 5)
	for i := range all {
		all[i] = client.UserDriveGrant{ID: uuid.New(), SubjectType: "user", Subject: string(rune('a' + i)), Enabled: true}
	}
	added := append([]client.UserDriveGrant{{ID: uuid.New(), SubjectType: "user", Subject: "0", Enabled: true}}, all...)
	moved := append([]client.UserDriveGrant{all[4]}, all[:4]...)
	for name, tc := range map[string]struct {
		later []client.UserDriveGrant
		want  string
	}{
		"added ahead":   {added, "allocations changed while being read, retry"},
		"removed ahead": {all[1:], "allocations changed while being read, retry"},
		"moved ahead":   {moved, "read 4 allocations but the server reports 5"},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				now := all
				off, _ := strconv.Atoi(r.URL.Query().Get("offset"))
				if off > 0 {
					now = tc.later
				}
				end := min(off+pageSize, len(now))
				if end < len(now) {
					w.Header().Set("X-Wardyn-Truncated", "true")
				}
				writeJSON(w, http.StatusOK, client.DrivesDocument{Grants: now[min(off, end):end], GrantTotal: len(now)})
			}))
			t.Cleanup(srv.Close)
			doc, err := newTestClient(srv).GetDrives(context.Background())
			if err == nil {
				t.Fatalf("GetDrives returned %d allocations from a read that changed between pages, want a refusal", len(doc.Grants))
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want %q", err, tc.want)
			}
		})
	}
}
