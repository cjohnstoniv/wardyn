// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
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

// dialThrough redeems an attach ticket the portal behind via minted for the person on run, as the terminal's own door
// does. It returns the open socket, or nil and the refusal's status.
func (rig portalDriveRig) dialThrough(t *testing.T, via types.DelegationVia, run types.AgentRun) (*websocket.Conn, int) {
	t.Helper()
	tok, err := mintAttachTicket(audit.WithDelegation(context.Background(), via), rig.srv.cfg.Store, run.ID, types.ActorHuman,
		rig.person, oidc.RoleUser, oidc.Issue{At: time.Now()})
	if err != nil {
		t.Fatalf("mint a ticket: %v", err)
	}
	url := "ws" + strings.TrimPrefix(rig.ts.URL, "http") + "/api/v1/runs/" + run.ID.String() + "/attach?ticket=" + tok
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, resp, err := websocket.Dial(ctx, url, nil)
	if err != nil {
		if resp == nil {
			t.Fatalf("dial attach: %v", err)
		}
		return nil, resp.StatusCode
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c, http.StatusSwitchingProtocols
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

// A ticket for an existing run that mounted the first portal's drive is redeemed through the creating portal and
// refused through the second, which serves the same person on the same issuer: the allocation's removal changes neither
// answer, because the run's scope is the portal that created it and not the allocation. The run's mark is read from
// Postgres, where the store's fence wrote it. The control is a run of the same person through the same portal that
// mounted no portal drive: the second portal redeems its ticket, so the refusal is the portal drive fence and nothing
// else about the second portal's ticket. The refusal is the byte-for-byte bad ticket answer (403).
func TestPortalTeamDrive_TicketRedemptionOnAnExistingRunSurvivesTheAllocationsRemoval_PG(t *testing.T) {
	rig := newPortalDriveRig(t)
	check := func(when string) {
		t.Helper()
		c, status := rig.dialThrough(t, rig.via, rig.marked)
		if c == nil {
			t.Fatalf("%s: the creating portal's ticket = %d, want it redeemed", when, status)
		}
		rig.endSocket(t, c)
		if c, status := rig.dialThrough(t, rig.secondVia, rig.marked); c != nil || status != http.StatusForbidden {
			t.Errorf("%s: the other portal's ticket on the portal drive run = %d (open %v), want 403", when, status, c != nil)
		}
		c, status = rig.dialThrough(t, rig.secondVia, rig.plain)
		if c == nil {
			t.Fatalf("%s: the other portal's ticket on a run with no portal drive = %d, want it redeemed", when, status)
		}
		rig.endSocket(t, c)
	}
	check("before the allocation is removed")
	if _, err := rig.env.st.DeleteUserDriveGrant(context.Background(), rig.allocation.ID); err != nil {
		t.Fatal(err)
	}
	check("after the allocation is removed")
}

// A terminal already open through the first portal when its allocation is removed stays open past a re-check, and the
// next re-check that finds the person suspended still ends it: the removal neither cuts the stream nor stops the
// authority checks that do. The open socket is observed through its session.detach audit row, which the server writes
// when the socket ends and whose reason names the authority's end, and through the next read on the socket failing.
// An issuer portal's cut closes the raw connection (stream_cut.go closeRawConn), so there is no close frame and no
// close code to require: the reason on the detach row is what tells a cut from a reset or a retryable 1013.
func TestPortalTeamDrive_OpenStreamSurvivesTheAllocationsRemovalAndKeepsItsCut_PG(t *testing.T) {
	rig := newPortalDriveRig(t)
	c, status := rig.dialThrough(t, rig.via, rig.marked)
	if c == nil {
		t.Fatalf("the creating portal's ticket = %d, want it redeemed", status)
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
	_, _, err := c.Read(ctx)
	if err == nil || ctx.Err() != nil {
		t.Fatalf("read on the cut socket = %v (context %v), want the socket closed", err, ctx.Err())
	}
	if got := websocket.CloseStatus(err); got == websocket.StatusTryAgainLater || got == websocket.StatusNormalClosure {
		t.Errorf("the socket closed with %d, want neither the unconfirmed-session retry (1013) nor a normal close", got)
	}
	var reason string
	for _, ev := range rig.audit.snapshot() {
		if ev.Action != "session.detach" {
			continue
		}
		var data struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("decode the detach row: %v", err)
		}
		reason = data.Reason
	}
	if reason != attachAuthEndedReason {
		t.Errorf("detach reason = %q, want %q", reason, attachAuthEndedReason)
	}
}
