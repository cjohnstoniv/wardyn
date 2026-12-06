// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Two portals on one issuer serve the same person. A run the first portal created with a portal drive is read, killed,
// listed, read for its output and offered an attach ticket through the first portal only: the second answers 403
// portal_run_scope by id and omits it from the list, whatever its own pin, while a run with no portal drive from either
// portal is unchanged. The same answers hold after the first portal's allocation is removed and after the first portal
// is revoked: neither ends the run's scope, and the second portal never takes over what the first created. The run is
// created marked, through the store's portal fence, as a launch creates it (the launch itself is tested in user_drives_portal_launch_pg_test.go).
func TestPortalTeamDrive_RunScopeAcrossPortalsOnOneIssuer_PG(t *testing.T) {
	e := newAuthorityEnv(t)
	ctx := context.Background()
	b := e.bind(t)
	first, second := e.portal(t, b, &e.plat.ID), e.portal(t, b, &e.plat.ID)
	person, firstTok := e.person(t, first, "alice")
	_, secondTok := e.person(t, second, "alice")
	plainRun := e.run(t, person, &e.team.ID, first.ID)
	// The marked run is created as a launch creates it, through the store's portal fence (created_via, portal_drives).
	id, now := uuid.New(), time.Now().UTC()
	driveRun, err := e.st.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: person, Agent: "claude-code",
		Task: "t", ConfinementClass: types.CC2, State: types.RunRunning, UnitID: &e.team.ID, CreatedVia: &first.ID, PortalDrives: true,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"})
	if err != nil || !driveRun.PortalDrives {
		t.Fatalf("create the portal drive run through the fence = %+v, %v", driveRun, err)
	}
	team, err := e.st.UpsertUserDrive(ctx, types.UserDrive{Name: "Scope Data", Backend: types.DriveBackendDockerVolume,
		HomeTemplate: types.HomeTemplateHash, Writable: true, Reclaim: types.DriveReclaimRetain, Team: true, CreatedBy: "admin@example.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := e.st.AddUserDriveGrant(ctx, types.UserDriveGrant{SubjectType: types.DriveSubjectPortal, Subject: first.ID.String(),
		DriveID: team.ID, Enabled: true, CreatedBy: "admin@example.com"}, true)
	if err != nil {
		t.Fatal(err)
	}

	// scoped checks every door through the second portal and the first, and the unmarked control.
	scoped := func(when string, firstLive bool) {
		t.Helper()
		id := driveRun.ID.String()
		if firstLive {
			if w := e.get(t, firstTok, "/api/v1/runs/"+id); w.Code != http.StatusOK {
				t.Errorf("%s: the creating portal reads its drive run = %d %s, want 200", when, w.Code, w.Body)
			}
			mine := decodePortalRuns(t, e.get(t, firstTok, "/api/v1/runs").Body.Bytes())
			if len(mine) != 2 {
				t.Errorf("%s: the creating portal lists %d runs, want both", when, len(mine))
			}
		}
		for _, route := range []struct{ method, suffix string }{
			{"GET", ""}, {"POST", "/kill"}, {"GET", "/events"}, {"GET", "/output"}, {"POST", "/attach-ticket"},
		} {
			w := do(t, e.h.srv, route.method, "/api/v1/runs/"+id+route.suffix, secondTok, "")
			if w.Code != http.StatusForbidden || errorReason(w) != "portal_run_scope" {
				t.Errorf("%s: %s %s through the other portal = %d %s, want 403 portal_run_scope", when, route.method, route.suffix, w.Code, w.Body)
			}
		}
		if w := e.get(t, secondTok, "/api/v1/runs/"+plainRun.ID.String()); w.Code != http.StatusOK {
			t.Errorf("%s: the other portal reads a run with no portal drive = %d %s, want today's 200", when, w.Code, w.Body)
		}
		seen := map[uuid.UUID]bool{}
		for _, r := range decodePortalRuns(t, e.get(t, secondTok, "/api/v1/runs").Body.Bytes()) {
			seen[r.ID] = true
		}
		if seen[driveRun.ID] || !seen[plainRun.ID] {
			t.Errorf("%s: the other portal lists %v, want the plain run and not the drive run", when, seen)
		}
	}
	scoped("before any change", true)

	if _, err := e.st.DeleteUserDriveGrant(ctx, allocation.ID); err != nil {
		t.Fatal(err)
	}
	scoped("after the first portal's allocation was removed", true)

	if _, _, err := e.st.RevokeDelegate(ctx, first.ID, time.Now().UTC(), false); err != nil {
		t.Fatal(err)
	}
	scoped("after the first portal was revoked", false)
}

// portalFenceStore is the issuer attach rig's store with its run reads on Postgres, so the portal drive fence
// (agent_runs.portal_drives, created_via) is read from the same rows the store's fence wrote, not from the rig's
// in-memory runs. Every other read and write stays the rig's.
type portalFenceStore struct {
	issuerAttachStore
	pg store.PG
}

func (s portalFenceStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	return s.pg.GetRun(ctx, id)
}

// portalDriveRig is the issuer attach rig with two runs of the person's, both created through the first portal: one
// that mounted its drive (portal_drives, written by the store's portal fence) and a plain control. A second portal on
// the same issuer serves the same person, and the first portal has an allocation of a team drive.
type portalDriveRig struct {
	*issuerAttachRig
	marked, plain types.AgentRun
	secondVia     types.DelegationVia
	allocation    types.UserDriveGrant
}

// seedPortalRun creates a run through the first portal in Postgres, as a launch does (the portal drive mark goes through the
// store's fence), and in the rig's in-memory runs, which still take the handler's writes.
func (rig *issuerAttachRig) seedPortalRun(t *testing.T, first types.Delegate, portalDrives bool) types.AgentRun {
	t.Helper()
	ctx := context.Background()
	id, now := uuid.New(), time.Now().UTC()
	run, err := rig.env.st.CreateRun(ctx, types.AgentRun{ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: rig.person, Agent: "claude-code",
		Task: "t", ConfinementClass: types.CC2, State: types.RunRunning, UnitID: rig.run.UnitID, CreatedVia: &first.ID, PortalDrives: portalDrives,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"})
	if err != nil || run.PortalDrives != portalDrives {
		t.Fatalf("create the run through the store's portal fence = %+v, %v", run, err)
	}
	if _, err := rig.env.st.Pool.Exec(ctx, `UPDATE agent_runs SET sandbox_ref = $2 WHERE id = $1`, id, rig.run.SandboxRef); err != nil {
		t.Fatal(err)
	}
	mem := rig.run
	mem.ID = id
	rig.ast.mu.Lock()
	rig.ast.runs[id] = mem
	rig.ast.mu.Unlock()
	return run
}

func newPortalDriveRig(t *testing.T) portalDriveRig {
	t.Helper()
	ctx := context.Background()
	rig := newIssuerAttachRig(t)
	st, ok := rig.srv.cfg.Store.(issuerAttachStore)
	if !ok {
		t.Fatalf("the rig's store is %T, want issuerAttachStore", rig.srv.cfg.Store)
	}
	rig.srv.cfg.Store = portalFenceStore{issuerAttachStore: st, pg: rig.env.st}
	first, err := rig.env.st.GetDelegateByID(ctx, rig.via.Delegate)
	if err != nil {
		t.Fatalf("read the first portal: %v", err)
	}
	marked, plain := rig.seedPortalRun(t, first, true), rig.seedPortalRun(t, first, false)
	issuer := types.PortalIssuer{IssuerKey: first.IssuerKey, Issuer: first.Issuer, InternalIssuerNorm: first.InternalIssuer}
	second := rig.env.portal(t, issuer, first.RunInUnder)
	principal, raw := rig.env.person(t, second, "person-1")
	if principal != rig.person {
		t.Fatalf("the second portal's person = %q, want the first's %q", principal, rig.person)
	}
	g, err := rig.env.st.GetPortalGrantByRaw(ctx, raw, time.Now())
	if err != nil {
		t.Fatalf("read the second portal's grant: %v", err)
	}
	team, err := rig.env.st.UpsertUserDrive(ctx, types.UserDrive{Name: "Stream Data", Backend: types.DriveBackendDockerVolume,
		HomeTemplate: types.HomeTemplateHash, Writable: true, Reclaim: types.DriveReclaimRetain, Team: true, CreatedBy: "admin@example.com"}, false)
	if err != nil {
		t.Fatal(err)
	}
	allocation, err := rig.env.st.AddUserDriveGrant(ctx, types.UserDriveGrant{SubjectType: types.DriveSubjectPortal, Subject: first.ID.String(),
		DriveID: team.ID, Enabled: true, CreatedBy: "admin@example.com"}, true)
	if err != nil {
		t.Fatal(err)
	}
	return portalDriveRig{issuerAttachRig: rig, marked: marked, plain: plain, secondVia: types.DelegationVia{Delegate: second.ID, Grant: g.ID}, allocation: allocation}
}

// mint is an attach ticket the portal behind via issues the person for run, as the ticket door does.
func (rig portalDriveRig) mint(t *testing.T, via types.DelegationVia, run types.AgentRun) string {
	t.Helper()
	tok, err := mintAttachTicket(audit.WithDelegation(context.Background(), via), rig.srv.cfg.Store, run.ID, types.ActorHuman,
		rig.person, oidc.RoleUser, oidc.Issue{At: time.Now()})
	if err != nil {
		t.Fatalf("mint a ticket: %v", err)
	}
	return tok
}

// redeem presents tok at the terminal's door for run. It returns the open socket, or nil with the refusal's status and
// body.
func (rig portalDriveRig) redeem(t *testing.T, tok string, run types.AgentRun) (*websocket.Conn, int, []byte) {
	t.Helper()
	url := "ws" + strings.TrimPrefix(rig.ts.URL, "http") + "/api/v1/runs/" + run.ID.String() + "/attach?ticket=" + tok
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		if resp == nil {
			t.Fatalf("dial attach: %v", err)
		}
		body, _ := io.ReadAll(resp.Body)
		return nil, resp.StatusCode, body
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, http.StatusSwitchingProtocols, nil
}

// dialThrough mints and redeems a ticket in one step, and fails unless the socket opens.
func (rig portalDriveRig) dialThrough(t *testing.T, via types.DelegationVia, run types.AgentRun) *websocket.Conn {
	t.Helper()
	c, status, body := rig.redeem(t, rig.mint(t, via, run), run)
	if c == nil {
		t.Fatalf("the ticket was refused: %d %s", status, body)
	}
	return c
}

// endSocket closes c and waits for the server to record its detach, so the next redemption meets no open terminal.
func (rig portalDriveRig) endSocket(t *testing.T, c *websocket.Conn) {
	t.Helper()
	_ = c.CloseNow()
	select {
	case <-rig.audit.detached:
	case <-time.After(10 * time.Second):
		t.Fatal("the server never recorded the socket's detach")
	}
}

// auditRows are the recorded rows of action, polled until want have landed (the rig's recorder appends after the
// handler's own step, so a read straight after a refusal or a detach can precede its row) or the bound passes.
func (rig portalDriveRig) auditRows(t *testing.T, action string, want int, match func(types.AuditEvent) bool) []types.AuditEvent {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var rows []types.AuditEvent
		for _, ev := range rig.audit.snapshot() {
			if ev.Action == action && match(ev) {
				rows = append(rows, ev)
			}
		}
		if len(rows) >= want || time.Now().After(deadline) {
			return rows
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// auditReasonOf is the "reason" of an audit row's data.
func auditReasonOf(t *testing.T, ev types.AuditEvent) string {
	t.Helper()
	var data struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatalf("decode the %s row: %v", ev.Action, err)
	}
	return data.Reason
}

// A ticket for an existing run that mounted the first portal's drive is redeemed through the creating portal and
// refused through the second, which serves the same person on the same issuer. Tickets are minted before the
// allocation is removed and redeemed after, so the removal is shown to change neither answer: the run's scope is the
// portal that created it, read from Postgres where the store's fence wrote it, and not the allocation. The public
// refusal is the same status and body as for a ticket that never existed, and the audit row names the real verdict,
// portal_run_scope. The control is a run of the same person through the same portal that mounted no portal drive: the
// second portal redeems its ticket, so the refusal is the portal drive fence and nothing else about that ticket.
func TestPortalTeamDrive_TicketRedemptionOnAnExistingRunSurvivesTheAllocationsRemoval_PG(t *testing.T) {
	rig := newPortalDriveRig(t)
	type tickets struct{ first, second, plain string }
	mintAll := func() tickets {
		return tickets{rig.mint(t, rig.via, rig.marked), rig.mint(t, rig.secondVia, rig.marked), rig.mint(t, rig.secondVia, rig.plain)}
	}
	refusedRows := 0
	redeemAll := func(when string, tk tickets) {
		t.Helper()
		c, status, body := rig.redeem(t, tk.first, rig.marked)
		if c == nil {
			t.Fatalf("%s: the creating portal's ticket = %d %s, want it redeemed", when, status, body)
		}
		rig.endSocket(t, c)
		if c, status, body = rig.redeem(t, tk.second, rig.marked); c != nil || status != http.StatusForbidden {
			t.Fatalf("%s: the other portal's ticket on the portal drive run = %d %s (open %v), want 403", when, status, body, c != nil)
		}
		// The internal verdict, in the attach refusal's audit row.
		refusedRows++
		rows := rig.auditRows(t, "session.attach", refusedRows, func(ev types.AuditEvent) bool {
			return ev.RunID != nil && *ev.RunID == rig.marked.ID && ev.Outcome == "failure" && auditReasonOf(t, ev) == reasonPortalRunScope
		})
		if len(rows) < refusedRows {
			t.Errorf("%s: %d refusal rows with reason %s, want %d", when, len(rows), reasonPortalRunScope, refusedRows)
		}
		// The public answer is the one a ticket that never existed gets.
		_, badStatus, badBody := rig.redeem(t, "no-such-ticket-"+uuid.NewString(), rig.marked)
		if status != badStatus || !bytes.Equal(body, badBody) || len(body) == 0 {
			t.Errorf("%s: the refusal = %d %q, the bad ticket's = %d %q; want the same status and body", when, status, body, badStatus, badBody)
		}
		if c, status, body = rig.redeem(t, tk.plain, rig.plain); c == nil {
			t.Fatalf("%s: the other portal's ticket on a run with no portal drive = %d %s, want it redeemed", when, status, body)
		}
		rig.endSocket(t, c)
	}
	redeemAll("before the allocation is removed", mintAll())
	after := mintAll()
	if _, err := rig.env.st.DeleteUserDriveGrant(context.Background(), rig.allocation.ID); err != nil {
		t.Fatal(err)
	}
	redeemAll("after the allocation is removed, with tickets minted before", after)
}

// A terminal already open through the first portal when its allocation is removed stays open past a re-check, and the
// next re-check that finds the person suspended still ends it. The first frame is the attach-mode frame the server
// always sends, read here so what follows is the cut. The cut is tied to the suspension by timing: no detach for more
// than a re-check after the removal, then one within a re-check and its bound of the suspension (the oracle of
// attach_issuer_pg_test.go). An issuer portal's cut closes the raw connection (stream_cut.go closeRawConn), so there
// is no close frame and no close code: the socket must then fail to read within its deadline, and its detach row is
// recorded. The detach reason is the authority's end for every issuer cut (a refusal, a spent budget, a panic or the
// hard end alike), so it shows the socket ended by its cut and the timing shows what cut it.
func TestPortalTeamDrive_OpenStreamSurvivesTheAllocationsRemovalAndKeepsItsCut_PG(t *testing.T) {
	rig := newPortalDriveRig(t)
	c := rig.dialThrough(t, rig.via, rig.marked)
	if mode := readAttachMode(t, c); mode.Type != "attach-mode" {
		t.Fatalf("the first frame = %+v, want the attach-mode frame", mode)
	}
	if _, err := rig.env.st.DeleteUserDriveGrant(context.Background(), rig.allocation.ID); err != nil {
		t.Fatal(err)
	}
	select {
	case at := <-rig.audit.detached:
		t.Fatalf("the socket ended at %v after the allocation was removed", at)
	case <-time.After(2*relayEvery + relayBound):
	}
	at := rig.suspend(t)
	select {
	case got := <-rig.audit.detached:
		cutBy(t, "terminal through a portal whose allocation was removed, suspend", at, got, relayEvery+relayBound+relaySlack)
	case <-time.After(10 * time.Second):
		t.Fatal("the socket outlived a suspend after the allocation's removal")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var err error
	for err == nil && ctx.Err() == nil {
		_, _, err = c.Read(ctx) // any output the pump wrote before the cut
	}
	if ctx.Err() != nil {
		t.Fatalf("the cut socket was still readable after %v: %v", 5*time.Second, err)
	}
	rows := rig.auditRows(t, "session.detach", 1, func(types.AuditEvent) bool { return true })
	if len(rows) != 1 {
		t.Fatalf("%d session.detach rows, want 1", len(rows))
	}
	if reason := auditReasonOf(t, rows[0]); reason != attachAuthEndedReason {
		t.Errorf("detach reason = %q, want %q", reason, attachAuthEndedReason)
	}
}
