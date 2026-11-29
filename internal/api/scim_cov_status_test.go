// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const scimCovStatusPath = "/api/v1/scim/status"

type scimCovStatusBody struct {
	Configured        bool   `json:"configured"`
	LastTokenSlot     string `json:"last_token_slot"`
	PurgeAfterSeconds int64  `json:"purge_after_seconds"`
	KeepWorkspaces    bool   `json:"keep_workspaces"`
	Deactivated       []struct {
		Person        string  `json:"person"`
		DeactivatedAt string  `json:"deactivated_at"`
		PurgeAfter    *string `json:"purge_after"`
	} `json:"deactivated"`
	Pending []struct {
		Person    string `json:"person"`
		Step      string `json:"step"`
		LastError string `json:"last_error"`
	} `json:"pending"`
	Drives []struct {
		Person   string `json:"person"`
		Drive    string `json:"drive"`
		PurgedAt string `json:"purged_at"`
	} `json:"drives"`
}

func (e *scimCovEnv) status() (*httptest.ResponseRecorder, scimCovStatusBody) {
	e.t.Helper()
	w := do(e.t, e.srv, http.MethodGet, scimCovStatusPath, adminToken, "")
	var body scimCovStatusBody
	if w.Code == http.StatusOK {
		body = scimCovDecode[scimCovStatusBody](e.t, w)
	}
	return w, body
}

func scimCovAudit(action, target string, at time.Time, data string) types.AuditEvent {
	return types.AuditEvent{
		ID: uuid.New(), Time: at, ActorType: types.ActorSystem, Actor: scimActor, Action: action, Target: target, Outcome: "success",
		Data: json.RawMessage(data),
	}
}

func TestSCIMCovStatusWhenSCIMIsNotConfigured(t *testing.T) {
	for name, e := range map[string]*scimCovEnv{
		"no SCIM configuration": newSCIMCovEnv(t, newSCIMCovStore(), func(cfg *Config) { cfg.SCIM = nil }),
		"no SCIM store backend": newSCIMCovEnv(t, rbacStore{}),
	} {
		t.Run(name, func(t *testing.T) {
			w, body := e.status()
			if w.Code != http.StatusOK || body.Configured || body.PurgeAfterSeconds != 0 || body.LastTokenSlot != "" {
				t.Fatalf("status = %d %s", w.Code, w.Body.String())
			}
			for _, field := range []string{`"deactivated":[]`, `"pending":[]`, `"drives":[]`} {
				if !strings.Contains(w.Body.String(), field) {
					t.Errorf("body %s lacks %s: the console reads these as arrays", w.Body.String(), field)
				}
			}
		})
	}
}

func TestSCIMCovStatusRequiresASecurityAdmin(t *testing.T) {
	e := newSCIMCovEnv(t, newSCIMCovStore())
	for _, c := range []struct{ name, bearer, reason string }{
		{"anonymous", "", "missing_bearer_token"},
		{"the SCIM bearer", scimCovToken, "invalid_admin_token"},
	} {
		w := do(t, e.srv, http.MethodGet, scimCovStatusPath, c.bearer, "")
		if w.Code != http.StatusUnauthorized || errorReason(w) != c.reason {
			t.Errorf("%s = %d reason %q (%s), want 401 %s: the SCIM bearer is not a console credential", c.name, w.Code, errorReason(w), w.Body.String(), c.reason)
		}
	}
}

// A purge delay the sweeper honours (any value above zero) is never reported as 0, which means only a DELETE
// purges; whole seconds are otherwise unchanged.
func TestSCIMCovStatusPurgeDelayUnderASecondIsNotZero(t *testing.T) {
	for _, tc := range []struct {
		after time.Duration
		want  int64
	}{{0, 0}, {time.Nanosecond, 1}, {500 * time.Millisecond, 1}, {time.Second, 1}, {1500 * time.Millisecond, 1}, {36 * time.Hour, 129600}} {
		e := newSCIMCovEnv(t, newSCIMCovStore(), func(cfg *Config) { cfg.SCIM.PurgeAfter = tc.after })
		if w, body := e.status(); w.Code != http.StatusOK || body.PurgeAfterSeconds != tc.want {
			t.Errorf("purge delay %v: purge_after_seconds = %d (%s), want %d", tc.after, body.PurgeAfterSeconds, w.Body.String(), tc.want)
		}
	}
}

func TestSCIMCovStatusListsDeactivatedAndPending(t *testing.T) {
	st := newSCIMCovStore()
	gone := time.Now().UTC().Truncate(time.Second).In(time.FixedZone("x", 2*3600))
	purge := gone.Add(72 * time.Hour)
	scimName := st.addIdentity(store.PrincipalIdentity{Principal: "sub-a", ScimUserName: "Ann", EmailLower: "ann@corp.example", DeactivatedAt: &gone, PurgeAfter: &purge})
	st.addIdentity(store.PrincipalIdentity{Principal: "sub-b", EmailLower: "bob@corp.example", DeactivatedAt: &gone})
	st.addIdentity(store.PrincipalIdentity{Principal: "sub-c", DeactivatedAt: &gone})
	st.addIdentity(store.PrincipalIdentity{ObjectID: scimCovOID, DeactivatedAt: &gone})
	byID := st.addIdentity(store.PrincipalIdentity{DeactivatedAt: &gone})
	st.addIdentity(store.PrincipalIdentity{Principal: "sub-purged", DeactivatedAt: &gone, PurgedAt: &gone})
	unlisted := st.addIdentity(store.PrincipalIdentity{Principal: "sub-live", EmailLower: "live@corp.example"})
	st.failures = []store.DeprovisionFailure{
		{IdentityID: scimName.ID, Kind: store.JobKindSuspend, Step: "sweep", LastError: "revocation store unavailable"},
		{IdentityID: unlisted.ID, Kind: store.JobKindPurge, Step: "grants", LastError: "boom"},
		{IdentityID: unlisted.ID, Kind: store.JobKindPurge, Step: "workspaces", LastError: "boom too"},
	}
	e := newSCIMCovEnv(t, st, func(cfg *Config) {
		cfg.SCIM.PurgeAfter = 36 * time.Hour
		cfg.SCIM.KeepWorkspaces = true
	})

	w, body := e.status()
	if w.Code != http.StatusOK || !body.Configured || body.PurgeAfterSeconds != 129600 || !body.KeepWorkspaces {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	var people []string
	for _, d := range body.Deactivated {
		people = append(people, d.Person)
	}
	if want := []string{"Ann", "bob@corp.example", "sub-c", scimCovOID, byID.ID.String()}; fmt.Sprint(people) != fmt.Sprint(want) {
		t.Errorf("deactivated = %v, want %v: the SCIM name, else the email, the principal, the object id, the row id (a purged person is not listed)", people, want)
	}
	if got := body.Deactivated[0]; got.DeactivatedAt != gone.UTC().Format(time.RFC3339) || got.PurgeAfter == nil || *got.PurgeAfter != purge.UTC().Format(time.RFC3339) {
		t.Errorf("first row = %+v, want both instants in UTC", got)
	}
	if body.Deactivated[1].PurgeAfter != nil {
		t.Errorf("a person with no purge scheduled shows %v", *body.Deactivated[1].PurgeAfter)
	}
	if len(body.Pending) != 3 || body.Pending[0].Person != "Ann" || body.Pending[0].Step != "sweep" || body.Pending[0].LastError != "revocation store unavailable" ||
		body.Pending[1].Person != "live@corp.example" || body.Pending[2].Step != "workspaces" {
		t.Errorf("pending = %+v, want the failures named by person, step and error", body.Pending)
	}
	if got := st.callCount("GetIdentity"); got != 1 {
		t.Errorf("GetIdentity ran %d times, want once: the listed person's label is reused and an unlisted one is read once", got)
	}
}

// GET /scim/status lists the identities and failures of the SCIM issuer and tenant it serves, as the sweeps
// and the SCIM user routes compare rows, never every issuer's.
func TestSCIMStatus_ScopedToSCIMIssuer(t *testing.T) {
	st := newSCIMCovStore()
	e := newSCIMCovEnv(t, st)
	if w, _ := e.status(); w.Code != http.StatusOK {
		t.Fatalf("status = %d %s, want 200", w.Code, w.Body.String())
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	want := [2]string{scimCovIssuer, scimCovTenant}
	for _, m := range []string{"ListDeactivatedIdentities", "ListDeprovisionFailures", "GroupRemovalFailures"} {
		if got, ok := st.scoped[m]; !ok || got != want {
			t.Errorf("%s was scoped to %v (called %v), want issuer and tenant %v", m, got, ok, want)
		}
	}
}

func TestSCIMCovStatusStoreFailures(t *testing.T) {
	for _, c := range []struct {
		name, method string
		arm          func(*scimCovStore)
	}{
		{"listing the deactivated", "ListDeactivatedIdentities", nil},
		{"listing the failures", "ListDeprovisionFailures", nil},
		{"naming a person with a failure", "GetIdentity", func(s *scimCovStore) {
			s.failures = []store.DeprovisionFailure{{IdentityID: uuid.New(), Step: "sweep", LastError: "x"}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newSCIMCovStore()
			if c.arm != nil {
				c.arm(st)
			}
			st.failNext(c.method, errSCIMCovBoom, -1)
			e := newSCIMCovEnv(t, st)
			w, _ := e.status()
			if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "secret-dsn") {
				t.Errorf("status = %d %s, want a 500 that does not leak the driver error", w.Code, w.Body.String())
			}
		})
	}
}

func scimCovPagedEnv(t *testing.T, st *scimCovStore, audit []types.AuditEvent) (*scimCovEnv, *scimCovPaged) {
	paged := &scimCovPaged{scimCovStore: st, audit: audit}
	return newSCIMCovEnv(t, paged), paged
}

func TestSCIMCovStatusLastTokenSlotIsTheNewestWriteThatNamesOne(t *testing.T) {
	t0 := scimCovNow
	rows := []types.AuditEvent{
		scimCovAudit("scim.user.deactivate", "x", t0, `{"slot":"sweeper"}`),
		scimCovAudit("scim.user.write", "x", t0.Add(-time.Minute), `not json`),
		scimCovAudit("scim.user.write", "x", t0.Add(-2*time.Minute), `{"slot":"next"}`),
		scimCovAudit("scim.user.write", "x", t0.Add(-3*time.Minute), `{"slot":"primary"}`),
		{ID: uuid.New(), Time: t0, ActorType: types.ActorHuman, Actor: "admin", Action: "scim.user.write", Data: json.RawMessage(`{"slot":"primary"}`)},
	}
	e, paged := scimCovPagedEnv(t, newSCIMCovStore(), rows)

	w, body := e.status()
	if w.Code != http.StatusOK || body.LastTokenSlot != "next" {
		t.Fatalf("status = %d %s, want last_token_slot next", w.Code, w.Body.String())
	}
	first := paged.filters[0]
	if first.ActionPrefix != "scim." || first.Actor != scimActor || first.ActorType != types.ActorSystem || first.Origin != store.AuditOriginOrganisation {
		t.Errorf("slot filter = %+v, want the SCIM caller's own organisation rows of scim.*", first)
	}

	paged.audit = rows[:2]
	if _, body := e.status(); body.LastTokenSlot != "" {
		t.Errorf("last_token_slot = %q, want empty when no row names a bearer", body.LastTokenSlot)
	}
}

// A group member removal records the bearer slot as a user write does, so the newest of the two decides, in
// either order and for either slot; a removal row that names no slot, or another scim.* row, decides nothing.
func TestSCIMCovStatusLastTokenSlotCountsGroupRemovalsToo(t *testing.T) {
	t0 := scimCovNow
	user := func(ago time.Duration, slot string) types.AuditEvent {
		return scimCovAudit("scim.user.write", "x", t0.Add(-ago), `{"slot":"`+slot+`"}`)
	}
	group := func(ago time.Duration, slot string) types.AuditEvent {
		return scimCovAudit("scim.group.member_remove", "x", t0.Add(-ago), `{"slot":"`+slot+`","group":"g"}`)
	}
	for _, c := range []struct {
		name string
		rows []types.AuditEvent // newest first
		want string
	}{
		{"a group removal on primary after a user write on next", []types.AuditEvent{group(time.Minute, "primary"), user(2*time.Minute, "next")}, "primary"},
		{"a user write on next after a group removal on primary", []types.AuditEvent{user(time.Minute, "next"), group(2*time.Minute, "primary")}, "next"},
		{"a group removal on next after a user write on primary", []types.AuditEvent{group(time.Minute, "next"), user(2*time.Minute, "primary")}, "next"},
		{"a user write on primary after a group removal on next", []types.AuditEvent{user(time.Minute, "primary"), group(2*time.Minute, "next")}, "primary"},
		{"a group removal naming no slot, then a user write", []types.AuditEvent{scimCovAudit("scim.group.member_remove", "x", t0, `{"group":"g"}`), user(time.Minute, "next")}, "next"},
		{"another scim row, then a group removal", []types.AuditEvent{scimCovAudit("scim.group.purge", "x", t0, `{"slot":"next"}`), group(time.Minute, "primary")}, "primary"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := scimCovPagedEnv(t, newSCIMCovStore(), c.rows)
			if w, body := e.status(); w.Code != http.StatusOK || body.LastTokenSlot != c.want {
				t.Errorf("status = %d, last_token_slot %q, want %q", w.Code, body.LastTokenSlot, c.want)
			}
		})
	}
}

// The scan limit applies to rows that name a bearer: a backlog of the sweeper's own rows, newer than the
// last request a token made, does not push that request out of the read and leave the card saying no token
// was used. Catches a read that takes the newest 200 scim.* rows and filters by slot afterwards.
func TestSCIMCovStatusLastTokenSlotSurvivesASweeperBacklog(t *testing.T) {
	t0 := scimCovNow
	var rows []types.AuditEvent // newest first
	for i := 0; i < scimStatusAuditScan+50; i++ {
		rows = append(rows, scimCovAudit("scim.user.deactivate", "x", t0.Add(-time.Duration(i)*time.Second), `{"slot":"sweeper"}`))
		rows = append(rows, scimCovAudit("scim.group.member_remove", "x", t0.Add(-time.Duration(i)*time.Second), `{"slot":"sweeper","group":"g"}`))
	}
	rows = append(rows, scimCovAudit("scim.user.write", "x", t0.Add(-time.Hour), `{"slot":"next"}`))
	e, _ := scimCovPagedEnv(t, newSCIMCovStore(), rows)
	if w, body := e.status(); w.Code != http.StatusOK || body.LastTokenSlot != "next" {
		t.Errorf("status = %d, last_token_slot %q, want next: %d sweeper rows are newer than it", w.Code, body.LastTokenSlot, len(rows)-1)
	}
}

// Two rows written in the same instant are told apart by the order they were written in: the audit read is
// newest first by sequence, so the first row of either order is the newest, whichever slot it names.
func TestSCIMCovStatusLastTokenSlotTiedTimestampsFollowAuditOrder(t *testing.T) {
	at := scimCovNow
	primary := scimCovAudit("scim.user.write", "x", at, `{"slot":"primary"}`)
	next := scimCovAudit("scim.user.write", "x", at, `{"slot":"next"}`)
	for _, c := range []struct {
		name string
		rows []types.AuditEvent // newest first
		want string
	}{
		{"the next-slot row written last", []types.AuditEvent{next, primary}, "next"},
		{"the primary-slot row written last", []types.AuditEvent{primary, next}, "primary"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, _ := scimCovPagedEnv(t, newSCIMCovStore(), c.rows)
			if w, body := e.status(); w.Code != http.StatusOK || body.LastTokenSlot != c.want {
				t.Errorf("status = %d, last_token_slot %q, want %q", w.Code, body.LastTokenSlot, c.want)
			}
		})
	}
}

// The slot read looks at the last 30 days first and reads further back only when they name no bearer, with
// the same answer either way.
func TestSCIMCovStatusLastTokenSlotReadsTheRecentWindowFirst(t *testing.T) {
	t0 := scimCovNow
	slotReads := func(p *scimCovPaged) (n int, firstSince, lastSince time.Time) {
		for _, f := range p.filters {
			if f.DataContainsAny != "" {
				if n == 0 {
					firstSince = f.Since
				}
				lastSince = f.Since
				n++
			}
		}
		return n, firstSince, lastSince
	}
	for _, c := range []struct {
		name  string
		rows  []types.AuditEvent
		want  string
		reads int
	}{
		{"a bearer row this week", []types.AuditEvent{scimCovAudit("scim.user.write", "x", t0.Add(-time.Hour), `{"slot":"next"}`)}, "next", 1},
		{"only an old bearer row", []types.AuditEvent{scimCovAudit("scim.user.write", "x", t0.Add(-90*24*time.Hour), `{"slot":"primary"}`)}, "primary", 2},
		{"a recent sweeper row and an old bearer row", []types.AuditEvent{
			scimCovAudit("scim.user.deactivate", "x", t0, `{"slot":"sweeper"}`),
			scimCovAudit("scim.user.write", "x", t0.Add(-90*24*time.Hour), `{"slot":"next"}`),
		}, "next", 2},
		{"no bearer row at all", nil, "", 2},
		{"only a bearer row older than the history window", []types.AuditEvent{scimCovAudit("scim.user.write", "x", t0.Add(-400*24*time.Hour), `{"slot":"primary"}`)}, "", 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			e, paged := scimCovPagedEnv(t, newSCIMCovStore(), c.rows)
			if w, body := e.status(); w.Code != http.StatusOK || body.LastTokenSlot != c.want {
				t.Fatalf("status = %d, last_token_slot %q, want %q", w.Code, body.LastTokenSlot, c.want)
			}
			n, since, last := slotReads(paged)
			if n != c.reads {
				t.Errorf("%d slot read(s), want %d", n, c.reads)
			}
			if n == 2 && !last.Equal(t0.Add(-365*24*time.Hour)) {
				t.Errorf("second slot read since %v, want %v, a year before the status read", last, t0.Add(-365*24*time.Hour))
			}
			if since.IsZero() || t0.Sub(since) < 29*24*time.Hour || t0.Sub(since) > 31*24*time.Hour {
				t.Errorf("first slot read since %v, want about 30 days before %v", since, t0)
			}
		})
	}
}

func TestSCIMCovStatusAuditReadFailures(t *testing.T) {
	for _, c := range []struct{ name, action string }{
		{"the slot read", ""},
		{"the purge rows", "person.deprovision"},
		{"the reclaim rows", "drive.reclaim"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newSCIMCovStore()
			id := st.addIdentity(store.PrincipalIdentity{Principal: "sub-p", EmailLower: "p@corp.example"})
			st.drives = []types.UserDriveListItem{{UserDrive: types.UserDrive{Name: "home"}}}
			rows := []types.AuditEvent{scimCovAudit("person.deprovision", id.ID.String(), scimCovNow, `{"kind":"purge","drives":["home"]}`)}
			e, paged := scimCovPagedEnv(t, st, rows)
			paged.err, paged.errAction = errSCIMCovBoom, c.action
			w, _ := e.status()
			if w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "secret-dsn") {
				t.Errorf("status = %d %s, want a 500 that does not leak the driver error", w.Code, w.Body.String())
			}
		})
	}
}

func TestSCIMCovStatusDrivesToReclaim(t *testing.T) {
	st := newSCIMCovStore()
	pat := st.addIdentity(store.PrincipalIdentity{Principal: "sub-pat", EmailLower: "pat@corp.example", ScimUserName: "Pat", ObjectID: "oid-pat", TenantID: "tenant-1"})
	sam := st.addIdentity(store.PrincipalIdentity{Principal: "sub-sam", EmailLower: "sam@corp.example"})
	st.drives = []types.UserDriveListItem{
		{UserDrive: types.UserDrive{Name: "alpha"}}, {UserDrive: types.UserDrive{Name: "zeta"}}, {UserDrive: types.UserDrive{Name: "omega"}}, {UserDrive: types.UserDrive{Name: "beta"}},
	}
	t1 := time.Now().UTC().Truncate(time.Second).In(time.FixedZone("x", 3600))
	t2 := t1.Add(-24 * time.Hour)
	purge := func(target string, at time.Time, drives string) types.AuditEvent {
		return scimCovAudit("person.deprovision", target, at, `{"kind":"purge","drives":`+drives+`}`)
	}
	reclaim := func(at time.Time, drive, subject, subjectType string) types.AuditEvent {
		return types.AuditEvent{
			ID: uuid.New(), Time: at, ActorType: types.ActorHuman, Actor: "admin", Action: "drive.reclaim", Outcome: "success",
			Data: json.RawMessage(fmt.Sprintf(`{"drive":%q,"subject":%q,"subject_type":%q}`, drive, subject, subjectType)),
		}
	}
	rows := []types.AuditEvent{
		purge(pat.ID.String(), t1, `["alpha","zeta","beta","deleted-drive"]`),
		purge(sam.ID.String(), t2, `["omega","alpha"]`),
		scimCovAudit("person.deprovision", pat.ID.String(), t1, `{"kind":"suspend","drives":["omega"]}`),
		purge("not-a-uuid", t1, `["omega"]`),
		scimCovAudit("person.deprovision", pat.ID.String(), t1, `{"kind":"purge","drives":"nope"}`),
		// Reclaims: pat's alpha after the purge (done); pat's zeta before it, by another subject, of another type
		// or by a person named differently (none of them count); sam's omega after his purge by his principal (done).
		reclaim(t1.Add(time.Hour), "alpha", "PAT@corp.example", "user"),
		reclaim(t1.Add(-time.Hour), "zeta", "pat@corp.example", "user"),
		reclaim(t1.Add(time.Hour), "zeta", "sam@corp.example", "user"),
		reclaim(t1.Add(time.Hour), "zeta", "pat@corp.example", "group"),
		reclaim(t2.Add(time.Hour), "omega", "sub-sam", "user"),
		// A drive allocated under the person's object-id form is freed by a reclaim under that form.
		reclaim(t1.Add(time.Hour), "beta", "ENTRA:tenant-1:oid-pat", "user"),
	}
	e, paged := scimCovPagedEnv(t, st, rows)

	w, body := e.status()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	type drive struct{ person, drive, at string }
	var got []drive
	for _, d := range body.Drives {
		got = append(got, drive{d.Person, d.Drive, d.PurgedAt})
	}
	want := []drive{{"Pat", "zeta", t1.UTC().Format(time.RFC3339)}, {"sam@corp.example", "alpha", t2.UTC().Format(time.RFC3339)}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("drives = %v, want %v: still-live drives of each purge, newest purge first, minus what a later reclaim by that person freed", got, want)
	}
	var sawPurgeFilter, sawReclaimFilter bool
	for _, f := range paged.filters {
		switch f.Action {
		case "person.deprovision":
			sawPurgeFilter = f.DataContains == `{"kind":"purge"}` && f.Actor == scimActor &&
				f.TargetIdentityIssuer == scimCovIssuer && f.TargetIdentityTenant == scimCovTenant
		case "drive.reclaim":
			sawReclaimFilter = f.Outcome == "success" && f.Origin == store.AuditOriginOrganisation && f.Actor == ""
		}
	}
	if !sawPurgeFilter || !sawReclaimFilter {
		t.Errorf("filters = %+v, want the purge rows of the SCIM caller and the operators' successful reclaims", paged.filters)
	}
}

func TestSCIMCovStatusDrivesNeedsNothingWhenNoPurgeListedDrives(t *testing.T) {
	st := newSCIMCovStore()
	e, _ := scimCovPagedEnv(t, st, nil)
	w, body := e.status()
	if w.Code != http.StatusOK || len(body.Drives) != 0 || !strings.Contains(w.Body.String(), `"drives":[]`) {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if st.callCount("ListUserDrives") != 0 {
		t.Error("the live drives were read although no purge listed any")
	}

	// A purge row whose person Wardyn cannot read fails the whole read rather than dropping the drive.
	st.drives = []types.UserDriveListItem{{UserDrive: types.UserDrive{Name: "home"}}}
	e2, _ := scimCovPagedEnv(t, st, []types.AuditEvent{scimCovAudit("person.deprovision", uuid.NewString(), scimCovNow, `{"kind":"purge","drives":["home"]}`)})
	if w, _ := e2.status(); w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 for a purge of a person that cannot be read", w.Code)
	}
	st.failNext("ListUserDrives", errSCIMCovBoom, -1)
	if w, _ := e2.status(); w.Code != http.StatusInternalServerError {
		t.Errorf("status = %d, want 500 when the live drives cannot be read", w.Code)
	}

	// The person is read twice, for the card's label and for the reclaim match; either read failing fails the card.
	st3 := newSCIMCovStore()
	pat := st3.addIdentity(store.PrincipalIdentity{Principal: "sub-pat"})
	st3.drives = st.drives
	e3, _ := scimCovPagedEnv(t, st3, []types.AuditEvent{scimCovAudit("person.deprovision", pat.ID.String(), scimCovNow, `{"kind":"purge","drives":["home"]}`)})
	st3.failAfter("GetIdentity", errSCIMCovBoom, 1)
	if w, _ := e3.status(); w.Code != http.StatusInternalServerError || strings.Contains(w.Body.String(), "secret-dsn") {
		t.Errorf("status = %d %s, want 500 when the person cannot be read for the reclaim match", w.Code, w.Body.String())
	}
}

// A drive a person's reclaim freed after their purge stays off the list however many reclaims follow it:
// a page of newer reclaims of other drives, and a page of newer reclaims of the same drive by other people,
// never push the person's own reclaim out of the read.
func TestSCIMCovStatusDrivesReclaimSurvivesNewerReclaims(t *testing.T) {
	st := newSCIMCovStore()
	pat := st.addIdentity(store.PrincipalIdentity{Principal: "sub-pat", EmailLower: "pat@corp.example", ScimUserName: "Pat"})
	st.drives = []types.UserDriveListItem{{UserDrive: types.UserDrive{Name: "alpha"}}, {UserDrive: types.UserDrive{Name: "zeta"}}}
	t0 := time.Now().UTC().Truncate(time.Second)
	reclaim := func(at time.Time, drive, subject string) types.AuditEvent {
		return types.AuditEvent{
			ID: uuid.New(), Time: at, ActorType: types.ActorHuman, Actor: "admin", Action: "drive.reclaim", Outcome: "success",
			Data: json.RawMessage(fmt.Sprintf(`{"drive":%q,"subject":%q,"subject_type":"user"}`, drive, subject)),
		}
	}
	// Newest first, as the store reads them.
	var rows []types.AuditEvent
	for i := range scimStatusAuditScan {
		rows = append(rows, reclaim(t0.Add(3*time.Hour+time.Duration(scimStatusAuditScan-i)*time.Second), "other-drive", "someone@corp.example"))
	}
	for i := range scimStatusAuditScan {
		rows = append(rows, reclaim(t0.Add(2*time.Hour+time.Duration(scimStatusAuditScan-i)*time.Second), "alpha", "someone@corp.example"))
	}
	rows = append(rows, reclaim(t0.Add(time.Hour), "alpha", "PAT@corp.example"),
		scimCovAudit("person.deprovision", pat.ID.String(), t0, `{"kind":"purge","drives":["alpha","zeta"]}`))
	e, paged := scimCovPagedEnv(t, st, rows)

	w, body := e.status()
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d %s", w.Code, w.Body.String())
	}
	if len(body.Drives) != 1 || body.Drives[0].Person != "Pat" || body.Drives[0].Drive != "zeta" {
		t.Errorf("drives = %+v, want only Pat's zeta: alpha was reclaimed after the purge", body.Drives)
	}
	var reads int
	for _, f := range paged.filters {
		if f.Action == "drive.reclaim" {
			reads++
			if f.Since.IsZero() || !strings.Contains(f.DataContainsAny, `"alpha"`) || strings.Contains(f.DataContainsAny, "other-drive") {
				t.Errorf("reclaim filter %+v, want the purge's own drives from the purge on", f)
			}
		}
	}
	if reads < 2 {
		t.Errorf("reclaim reads = %d, want the read to page past the newer reclaims of the same drive", reads)
	}
	// The deep read continues from the previous page's last seq, never by an offset.
	if len(paged.afters) < 2 || paged.afters[0] != 0 || slices.Contains(paged.afters[1:], 0) {
		t.Errorf("keyset cursors = %v, want a first read from the start and every later one past a seq", paged.afters)
	}
	for i := 1; i < len(paged.afters); i++ {
		if paged.afters[i] >= paged.afters[i-1] && paged.afters[i-1] != 0 {
			t.Errorf("keyset cursors = %v, want each page below the last", paged.afters)
		}
	}
	if slices.ContainsFunc(paged.offsets, func(o int) bool { return o > 0 }) {
		t.Errorf("page offsets = %v, want no read past the first page by offset", paged.offsets)
	}
}
