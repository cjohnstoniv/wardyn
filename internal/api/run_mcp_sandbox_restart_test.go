// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// newMCPRestartFixture is a run dispatched with its one server ready, and its sandbox up.
func newMCPRestartFixture(t *testing.T) *mcpDispatchFixture {
	t.Helper()
	f := newMCPDispatchFixture(t)
	f.dispatch()
	if f.state() != types.RunRunning || f.st.mcpRowsMem.get(0).State != store.MCPSandboxReady || f.sbx.count("create") != 1 {
		t.Fatalf("dispatch left run %s row %+v creates %d", f.state(), f.st.mcpRowsMem.get(0), f.sbx.count("create"))
	}
	return f
}

// crash is the server's sandbox dying under it.
func (f *mcpDispatchFixture) crash() {
	f.sbx.mu.Lock()
	defer f.sbx.mu.Unlock()
	f.sbx.live[0] = false
}

func (f *mcpDispatchFixture) pass() bool { return f.srv.mcpWatchPass(context.Background(), f.run.ID) }

// setRun changes the stored run as a writer would.
func (f *mcpDispatchFixture) setRun(fn func(r *types.AgentRun, state *types.RunState)) {
	f.st.dispatchTestStore.mu.Lock()
	defer f.st.dispatchTestStore.mu.Unlock()
	fn(&f.st.dispatchTestStore.run, &f.st.dispatchTestStore.state)
}

func (f *mcpDispatchFixture) lastMCPSpec() runner.MCPSandboxSpec {
	f.sbx.mu.Lock()
	defer f.sbx.mu.Unlock()
	return f.sbx.specs[len(f.sbx.specs)-1]
}

// TestMCPWatcherRestartsCrashedServer: a dead sandbox of a live run is restarted with a fresh
// MCP-audience token, the old one kept until the grace, on the same relay token and rank, so the agent's proxy
// reaches it at its pinned address; the row is ready again and counts one restart.
func TestMCPWatcherRestartsCrashedServer(t *testing.T) {
	f := newMCPRestartFixture(t)
	first, old := f.lastMCPSpec(), f.st.mcpRowsMem.get(0)
	f.crash()
	if f.pass() {
		t.Fatal("the watcher ended on a live run")
	}
	row := f.st.mcpRowsMem.get(0)
	if f.sbx.count("create") != 2 || f.sbx.left() != 1 || row.State != store.MCPSandboxReady || row.Restarts != 1 {
		t.Fatalf("creates %d left %d row %+v", f.sbx.count("create"), f.sbx.left(), row)
	}
	if row.CPTokenJTI == old.CPTokenJTI || row.PrevCPTokenJTI != old.CPTokenJTI || row.PrevCPTokenUntil == nil ||
		row.PrevCPTokenUntil.Before(time.Now().Add(terminalUploadGrace-time.Minute)) {
		t.Errorf("token jti %q prev %q until %v: want a fresh one, the old kept until the grace", row.CPTokenJTI, row.PrevCPTokenJTI, row.PrevCPTokenUntil)
	}
	again := f.lastMCPSpec()
	if again.RelayTokenSHA256 != first.RelayTokenSHA256 || again.RelayRank != first.RelayRank || row.RelayAddr != old.RelayAddr {
		t.Errorf("relay token, rank or address moved: %q/%q %d/%d %q/%q", again.RelayTokenSHA256, first.RelayTokenSHA256,
			again.RelayRank, first.RelayRank, row.RelayAddr, old.RelayAddr)
	}
	if !f.audit.has(f.run.ID, "run.mcp_sandbox.restart", "success") {
		t.Error("no run.mcp_sandbox.restart success row")
	}
}

// TestMCPRestartWindowStopsAtLimit: the watcher restarts a server at most three times in ten minutes,
// then stops its row with cause restart_limit.
func TestMCPRestartWindowStopsAtLimit(t *testing.T) {
	f := newMCPRestartFixture(t)
	for range mcpRestartMax + 1 {
		f.crash()
		f.pass()
	}
	row := f.st.mcpRowsMem.get(0)
	if f.sbx.count("create") != 1+mcpRestartMax || row.State != store.MCPSandboxStopped || row.LastCause != mcpEndLimit || f.sbx.left() != 0 {
		t.Fatalf("creates %d row %s (%q) left %d: want %d restarts, then stopped", f.sbx.count("create"), row.State, row.LastCause, f.sbx.left(), mcpRestartMax)
	}
}

// atGeneration makes f's server a replica of the dispatching one whose store keeps the run's policy at generation
// gen. The dispatching server's completion watcher goes on reading its own store, so no store is swapped under it.
func (f *mcpDispatchFixture) atGeneration(gen int) {
	cfg := f.srv.cfg
	cfg.Store = &mcpGenStore{mcpDispatchStore: f.st, gen: gen}
	f.srv = New(cfg)
}

// mcpGenStore is the restart fixture's store with the run's policy generation.
type mcpGenStore struct {
	*mcpDispatchStore
	gen int
}

func (s *mcpGenStore) RunPolicyState(context.Context, uuid.UUID) (types.RunPolicyState, bool, error) {
	return types.RunPolicyState{Generations: []types.PolicyGeneration{{Generation: s.gen}}}, true, nil
}

func (s *mcpGenStore) AdvanceRunPolicyGeneration(context.Context, uuid.UUID, store.PolicySlot, string, []string, string, []byte) (int, error) {
	return 0, errors.New("not kept")
}

func (s *mcpGenStore) AbandonRunPolicyGeneration(context.Context, uuid.UUID, int, []byte) error {
	return errors.New("not kept")
}

func (s *mcpGenStore) MarkRunLostAtGeneration(context.Context, uuid.UUID, int, types.LostReason, time.Time, time.Duration) (bool, error) {
	return false, errors.New("not kept")
}

func (s *mcpGenStore) RunLostFate(context.Context, uuid.UUID) (store.RunLostFate, error) {
	return store.RunLostFate{}, errors.New("not kept")
}

func (s *mcpGenStore) RestoreRunLostFateAtGeneration(context.Context, uuid.UUID, int, store.RunLostFate) (bool, error) {
	return false, errors.New("not kept")
}

var _ store.RunPolicyGenerations = (*mcpGenStore)(nil)

// TestMCPWatcherNoRestartAfterCut: in each state a cut leaves the run in,
// the watcher creates nothing and a restart kills what may run; on a RUNNING run with no cut it restarts.
func TestMCPWatcherNoRestartAfterCut(t *testing.T) {
	now := time.Now()
	runner1 := uuid.New()
	for _, tc := range []struct {
		name    string
		set     func(f *mcpDispatchFixture)
		restart bool
	}{
		{"killed", func(f *mcpDispatchFixture) {
			f.setRun(func(_ *types.AgentRun, s *types.RunState) { *s = types.RunKilled })
		}, false},
		{"completed", func(f *mcpDispatchFixture) {
			f.setRun(func(_ *types.AgentRun, s *types.RunState) { *s = types.RunCompleted })
		}, false},
		{"failed", func(f *mcpDispatchFixture) {
			f.setRun(func(_ *types.AgentRun, s *types.RunState) { *s = types.RunFailed })
		}, false},
		{"lost outage", func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostOutage })
		}, false},
		{"lost reboot", func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostReboot })
		}, false},
		{"unwritten mark, generation 0", func(f *mcpDispatchFixture) { f.srv.lostCuts.Store(f.run.ID, 0) }, false},
		{"unwritten mark at generation 0, the run's generation past it", func(f *mcpDispatchFixture) {
			f.atGeneration(3)
			f.srv.lostCuts.Store(f.run.ID, 0) // lostCutHolds' g == 0 arm: an unfenced cut holds at every generation
		}, false},
		{"unwritten mark, then a revive that succeeded", func(f *mcpDispatchFixture) {
			f.srv.lostCuts.Store(f.run.ID, 0)
			f.srv.lostCuts.Delete(f.run.ID) // reviveRunProxy's delete beside leaseEnded
		}, true},
		{"cut at the current generation", func(f *mcpDispatchFixture) {
			f.atGeneration(3)
			f.srv.lostCuts.Store(f.run.ID, 3)
		}, false},
		{"older cut, the run revived past it", func(f *mcpDispatchFixture) {
			f.atGeneration(3)
			f.srv.lostCuts.Store(f.run.ID, 2)
		}, true},
		{"revive in flight", func(f *mcpDispatchFixture) { f.srv.reviving.Store(f.run.ID, struct{}{}) }, false},
		{"containment pending", func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.Placement, r.RunnerID = types.PlacementLocal, &runner1 })
			f.st.pending.Store(true)
		}, false},
		{"running, no cut", func(*mcpDispatchFixture) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			f.crash()
			tc.set(f)
			f.pass()
			if got := f.sbx.count("create") == 2; got != tc.restart {
				t.Fatalf("watcher restarted %v, want %v (creates %d)", got, tc.restart, f.sbx.count("create"))
			}
			if tc.restart {
				return
			}
			kills := f.sbx.count("kill")
			cur, _ := f.st.dispatchTestStore.GetRun(context.Background(), f.run.ID)
			if err := f.srv.restartMCPSandbox(context.Background(), cur, f.st.mcpRowsMem.get(0).ServerKey, types.ActorHuman, cur.CreatedBy, false); !errors.Is(err, errMCPRestartRunEnded) {
				t.Errorf("restart = %v, want errMCPRestartRunEnded", err)
			}
			if f.sbx.count("kill") <= kills || f.sbx.count("create") != 1 {
				t.Errorf("restart kills %d -> %d, creates %d: want a kill and no create", kills, f.sbx.count("kill"), f.sbx.count("create"))
			}
		})
	}
	t.Run("store read error", func(t *testing.T) {
		f := newMCPRestartFixture(t)
		f.crash()
		f.st.getRunErr.Store(true)
		f.pass()
		if _, ok, err := f.srv.mcpCreateAllowed(context.Background(), f.run); ok || err == nil || f.sbx.count("create") != 1 {
			t.Fatalf("a read error allowed a create (creates %d)", f.sbx.count("create"))
		}
	})
	t.Run("restart on a read error", func(t *testing.T) {
		f := newMCPRestartFixture(t)
		f.crash()
		kills := f.sbx.count("kill")
		f.st.getRunErr.Store(true)
		err := f.srv.restartMCPSandbox(context.Background(), f.run, f.st.mcpRowsMem.get(0).ServerKey, types.ActorHuman, f.run.CreatedBy, false)
		if !errors.Is(err, errMCPSandboxStore) || errors.Is(err, errMCPRestartRunEnded) {
			t.Fatalf("restart = %v, want the retryable store error, not a run that ended", err)
		}
		if f.sbx.count("create") != 1 || f.sbx.count("kill") != kills {
			t.Errorf("creates %d kills %d -> %d: a read error must create and kill nothing", f.sbx.count("create"), kills, f.sbx.count("kill"))
		}
		evs := f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.restart")
		if len(evs) != 1 || evs[0].Outcome != "denied" || !strings.Contains(string(evs[0].Data), mcpRestartUnreadable) {
			t.Errorf("audit rows %+v, want one denied with cause %s", evs, mcpRestartUnreadable)
		}
	})
	t.Run("run lock held", func(t *testing.T) {
		f := newMCPRestartFixture(t)
		f.crash()
		_, unlock, ok := f.srv.tryLockRunOp(context.Background(), f.run.ID)
		if !ok {
			t.Fatal("take the run lock")
		}
		f.pass()
		kills := f.sbx.count("kill")
		if f.sbx.count("create") != 1 {
			t.Fatalf("the watcher acted under a lock it does not hold (creates %d)", f.sbx.count("create"))
		}
		unlock()
		f.setRun(func(_ *types.AgentRun, s *types.RunState) { *s = types.RunCompleted }) // what the lock holder leaves
		f.pass()
		if f.sbx.count("create") != 1 || f.sbx.count("kill") < kills {
			t.Errorf("after the end: creates %d", f.sbx.count("create"))
		}
	})
	// A state change between the check and the start: the ready write is refused and what started
	// is killed.
	for name, change := range map[string]func(r *types.AgentRun, s *types.RunState){
		"killed":      func(_ *types.AgentRun, s *types.RunState) { *s = types.RunKilled },
		"marked lost": func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostOutage },
	} {
		t.Run("race: "+name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			f.crash()
			f.sbx.createFn = func(context.Context, runner.MCPSandboxSpec) error { f.setRun(change); return nil }
			f.pass()
			if row := f.st.mcpRowsMem.get(0); row.State == store.MCPSandboxReady || f.sbx.left() != 0 {
				t.Fatalf("row %s left %d: want none ready, none left", row.State, f.sbx.left())
			}
		})
	}
	t.Run("cut recorded between the check and the ready write", func(t *testing.T) {
		f := newMCPRestartFixture(t)
		f.crash()
		f.sbx.createFn = func(context.Context, runner.MCPSandboxSpec) error { f.srv.lostCuts.Store(f.run.ID, 0); return nil }
		f.pass()
		if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxStopped || row.LastCause != mcpEndLost || f.sbx.left() != 0 {
			t.Fatalf("row %s (%q) left %d: want ended lost", row.State, row.LastCause, f.sbx.left())
		}
	})
}

// TestMCPRestartAfterRenewResolvesItsGrant: after a renew rotated the token, a restart mints a fresh
// one, keeps the renewed one as the previous until the grace, and the new proxy's header injection still
// names the grant the row holds, so its resolve is served.
func TestMCPRestartAfterRenewResolvesItsGrant(t *testing.T) {
	f := newMCPRestartFixture(t)
	f.st.dispatchTestStore.mu.Lock()
	f.st.dispatchTestStore.grants = []types.CredentialGrant{{ID: f.keyID, Spec: componentGrant(mcpFilesDef().Secrets[1])}}
	f.st.dispatchTestStore.mu.Unlock()
	old := f.st.mcpRowsMem.get(0)
	if ok, err := f.st.RotateMCPSandboxToken(context.Background(), f.run.ID, 0, old.CPTokenJTI, "renewed-jti", time.Now().Add(time.Minute)); err != nil || !ok {
		t.Fatalf("rotate = %v, %v", ok, err)
	}
	f.crash()
	f.pass()
	row := f.st.mcpRowsMem.get(0)
	if row.State != store.MCPSandboxReady || row.PrevCPTokenJTI != "renewed-jti" || row.CPTokenJTI == "renewed-jti" || row.CPTokenJTI == "" {
		t.Fatalf("row %+v: want ready on a fresh token, the renewed one previous", row)
	}
	var pc proxy.Config
	if err := json.Unmarshal(f.lastMCPSpec().ProxyConfig, &pc); err != nil {
		t.Fatal(err)
	}
	if len(pc.Injection) != 1 || pc.Injection[0].GrantID != f.keyID || len(row.GrantIDs) != 1 || row.GrantIDs[0] != f.keyID {
		t.Errorf("injection %+v grants %v: want the row's grant", pc.Injection, row.GrantIDs)
	}
	if pc.ControlPlaneAudience != mcpSandboxAudience || pc.RunToken == "" {
		t.Errorf("audience %q", pc.ControlPlaneAudience)
	}
}

// mcpRouteCall calls one of the run page's MCP routes as the run's owner.
func (f *mcpDispatchFixture) mcpRouteCall(t *testing.T, h http.HandlerFunc, method, key, verb string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/v1/runs/" + f.run.ID.String() + "/mcp-servers"
	if key != "" {
		path += "/" + key + "/" + verb
	}
	r := httptest.NewRequest(method, path, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", f.run.ID.String())
	if key != "" {
		rctx.URLParams.Add("key", key)
	}
	r = r.WithContext(context.WithValue(withOIDCHuman(r.Context(), f.run.CreatedBy), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

// TestMCPRestartRouteRefusedOnLostRun: the owner's Restart on a lost run (outage and reboot), and on a run
// whose containment is pending, answers 409 mcp_sandbox_run_ended and creates nothing.
func TestMCPRestartRouteRefusedOnLostRun(t *testing.T) {
	now, rn := time.Now(), uuid.New()
	for name, set := range map[string]func(f *mcpDispatchFixture){
		"outage": func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostOutage })
		},
		"reboot": func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostReboot })
		},
		"containment pending": func(f *mcpDispatchFixture) {
			f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.Placement, r.RunnerID = types.PlacementLocal, &rn })
			f.st.pending.Store(true)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			set(f)
			key := f.st.mcpRowsMem.get(0).ServerKey
			w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, key, "restart")
			if w.Code != http.StatusConflict || errorReason(w) != reasonMCPSandboxRunEnded || f.sbx.count("create") != 1 {
				t.Fatalf("restart = %d %s, creates %d: want 409 %s and no create", w.Code, w.Body.String(), f.sbx.count("create"), reasonMCPSandboxRunEnded)
			}
		})
	}
}

// TestMCPRestartRouteRestartsAStoppedServer: a server its owner stopped through the Stop route comes back
// through the Restart route: 200, a new sandbox created and started, and the row ready again.
func TestMCPRestartRouteRestartsAStoppedServer(t *testing.T) {
	f := newMCPRestartFixture(t)
	key := f.st.mcpRowsMem.get(0).ServerKey
	if w := f.mcpRouteCall(t, f.srv.handleStopRunMCPServer, http.MethodPost, key, "stop"); w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body.String())
	}
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxStopped || row.LastCause != mcpEndPerson || f.sbx.left() != 0 {
		t.Fatalf("after Stop: row %s (%q), sandboxes left %d; want stopped (person) and none", row.State, row.LastCause, f.sbx.left())
	}
	if w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, key, "restart"); w.Code != http.StatusOK {
		t.Fatalf("restart of a stopped server = %d %s", w.Code, w.Body.String())
	}
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxReady || f.sbx.count("create") != 2 || f.sbx.left() != 1 {
		t.Errorf("after Restart: row %s, creates %d, left %d; want ready, a second create, one sandbox", row.State, f.sbx.count("create"), f.sbx.left())
	}
}

// TestMCPRestartRefusedAfterKill: a killed run's Restart and Stop each answer 409 mcp_sandbox_run_ended and
// create nothing; an unknown key answers 404 mcp_sandbox_unknown; the owner's Restart of a live run restarts.
func TestMCPRestartRefusedAfterKill(t *testing.T) {
	f := newMCPRestartFixture(t)
	key := f.st.mcpRowsMem.get(0).ServerKey
	if w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "nope", "restart"); w.Code != http.StatusNotFound || errorReason(w) != reasonMCPSandboxUnknown {
		t.Errorf("unknown key = %d %s", w.Code, w.Body.String())
	}
	if w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, key, "restart"); w.Code != http.StatusOK || f.sbx.count("create") != 2 {
		t.Fatalf("live restart = %d %s, creates %d", w.Code, w.Body.String(), f.sbx.count("create"))
	}
	f.setRun(func(_ *types.AgentRun, s *types.RunState) { *s = types.RunKilled })
	for _, verb := range []string{"restart", "stop"} {
		h := f.srv.handleRestartRunMCPServer
		if verb == "stop" {
			h = f.srv.handleStopRunMCPServer
		}
		// The handler reads the run as the request's load does: the store's.
		if w := f.mcpRouteCall(t, h, http.MethodPost, key, verb); w.Code != http.StatusConflict || errorReason(w) != reasonMCPSandboxRunEnded {
			t.Errorf("%s on a killed run = %d %s", verb, w.Code, w.Body.String())
		}
	}
	if f.sbx.count("create") != 2 {
		t.Errorf("creates %d after the kill, want none more", f.sbx.count("create"))
	}
	if !f.audit.has(f.run.ID, "run.mcp_sandbox.restart", "denied") {
		t.Error("the refused Restart wrote no run.mcp_sandbox.restart denied row")
	}
}

// TestMCPStopRoute: a person's Stop stops the row (person) before it kills the sandbox, writes its
// end row as that person, and the watcher never restarts a stopped row.
func TestMCPStopRoute(t *testing.T) {
	f := newMCPRestartFixture(t)
	key := f.st.mcpRowsMem.get(0).ServerKey
	w := f.mcpRouteCall(t, f.srv.handleStopRunMCPServer, http.MethodPost, key, "stop")
	if w.Code != http.StatusOK {
		t.Fatalf("stop = %d %s", w.Code, w.Body.String())
	}
	row := f.st.mcpRowsMem.get(0)
	if row.State != store.MCPSandboxStopped || row.LastCause != mcpEndPerson || f.sbx.left() != 0 {
		t.Fatalf("row %s (%q) left %d", row.State, row.LastCause, f.sbx.left())
	}
	ends := f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.end")
	if len(ends) == 0 || ends[len(ends)-1].ActorType != types.ActorHuman || ends[len(ends)-1].Actor != f.run.CreatedBy {
		t.Errorf("end rows %+v: want the person's", ends)
	}
	f.pass()
	if f.sbx.count("create") != 1 {
		t.Errorf("the watcher restarted a stopped row")
	}
	if w := f.mcpRouteCall(t, f.srv.handleListRunMCPServers, http.MethodGet, "", ""); w.Code != http.StatusOK {
		t.Errorf("list = %d", w.Code)
	} else {
		var body struct {
			Servers []mcpServerView `json:"mcp_servers"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Servers) != 1 || body.Servers[0].State != store.MCPSandboxStopped {
			t.Errorf("list body %s", w.Body.String())
		}
	}
}

// TestMCPSettleStartingRow: a starting row whose sandbox is live goes ready; one not live past the
// wait goes failed (readiness) and is killed.
func TestMCPSettleStartingRow(t *testing.T) {
	f := newMCPRestartFixture(t)
	row := f.st.mcpRowsMem.get(0)
	if ok, err := f.st.ReopenMCPSandboxIfLive(context.Background(), f.run.ID, 0, row.UpdatedAt, "jti-x", time.Now()); err != nil || !ok {
		t.Fatalf("reopen = %v, %v", ok, err)
	}
	f.pass()
	if got := f.st.mcpRowsMem.get(0).State; got != store.MCPSandboxReady {
		t.Fatalf("live starting row settled to %s, want ready", got)
	}
	row = f.st.mcpRowsMem.get(0)
	if ok, _ := f.st.ReopenMCPSandboxIfLive(context.Background(), f.run.ID, 0, row.UpdatedAt, "jti-y", time.Now()); !ok {
		t.Fatal("reopen")
	}
	f.crash()
	wait := mcpReadyWait
	mcpReadyWait = -time.Hour // past the wait whatever the fake store's clock reads
	t.Cleanup(func() { mcpReadyWait = wait })
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || row.LastCause != mcpFailReadiness || f.sbx.left() != 0 {
		t.Fatalf("dead starting row = %s (%q) left %d, want failed readiness", row.State, row.LastCause, f.sbx.left())
	}
}

// TestMCPWatcherFailsARestartThatNeverEnded: a row left restarting past a restart's bound is failed and its
// sandbox killed; one still inside it is left to the restart that holds it.
func TestMCPWatcherFailsARestartThatNeverEnded(t *testing.T) {
	f := newMCPRestartFixture(t)
	set := func(at time.Time) {
		f.st.mcpRowsMem.mu.Lock()
		defer f.st.mcpRowsMem.mu.Unlock()
		f.st.mcpRowsMem.rows[0].State, f.st.mcpRowsMem.rows[0].UpdatedAt = store.MCPSandboxRestarting, at
	}
	set(time.Now())
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxRestarting {
		t.Fatalf("a restart within its bound: row %+v, want it left alone", row)
	}
	set(time.Now().Add(-2 * mcpSandboxEndTimeout))
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || row.LastCause != mcpFailReadiness || f.sbx.left() != 0 {
		t.Fatalf("a restart past its bound: row %+v, %d sandboxes left; want it failed and nothing left", row, f.sbx.left())
	}
}

// TestMCPWatcherTearsDownFailedRow: a stopped row whose kill failed keeps a live proxy; the next
// pass kills it, so no failed or stopped row keeps a proxy that renews its token.
func TestMCPWatcherTearsDownFailedRow(t *testing.T) {
	f := newMCPRestartFixture(t)
	key := f.st.mcpRowsMem.get(0).ServerKey
	f.sbx.mu.Lock()
	f.sbx.killErr = errors.New("engine busy")
	f.sbx.mu.Unlock()
	f.mcpRouteCall(t, f.srv.handleStopRunMCPServer, http.MethodPost, key, "stop")
	if f.st.mcpRowsMem.get(0).State != store.MCPSandboxStopped || f.sbx.left() != 1 {
		t.Fatalf("row %s left %d: want stopped with its sandbox still up", f.st.mcpRowsMem.get(0).State, f.sbx.left())
	}
	f.sbx.mu.Lock()
	f.sbx.killErr = nil
	f.sbx.mu.Unlock()
	f.pass()
	if f.sbx.left() != 0 || f.sbx.count("create") != 1 {
		t.Fatalf("left %d creates %d: want the stopped row's sandbox killed and nothing created", f.sbx.left(), f.sbx.count("create"))
	}
	if !f.audit.has(f.run.ID, "run.mcp_sandbox.end", "success") {
		t.Error("the watcher's kill wrote no run.mcp_sandbox.end success row")
	}
}

// TestMCPSettleOnLostRunKillsAndRecords: a starting server whose sandbox came up on a run lost meanwhile is
// not moved to ready; the settle kills it and writes its end row (superseded).
func TestMCPSettleOnLostRunKillsAndRecords(t *testing.T) {
	f := newMCPRestartFixture(t)
	row := f.st.mcpRowsMem.get(0)
	if ok, err := f.st.ReopenMCPSandboxIfLive(context.Background(), f.run.ID, 0, row.UpdatedAt, "jti-x", time.Now()); err != nil || !ok {
		t.Fatalf("reopen = %v, %v", ok, err)
	}
	now := time.Now()
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostOutage })
	f.pass()
	if got := f.st.mcpRowsMem.get(0).State; got == store.MCPSandboxReady || f.sbx.left() != 0 {
		t.Fatalf("row %s left %d: want it never ready and its sandbox killed", got, f.sbx.left())
	}
	if !f.audit.has(f.run.ID, "run.mcp_sandbox.end", "success") {
		t.Error("the settle's kill wrote no run.mcp_sandbox.end row")
	}
}

// TestNoRouteTakesASandboxRef (I7): no route names a sandbox or container by its ref, and the run page's MCP
// server rows name a server by its key and carry no ref.
func TestNoRouteTakesASandboxRef(t *testing.T) {
	for route := range routeMatrix {
		for _, p := range []string{"{ref}", "{sandbox_ref}", "{sandbox}", "{container}"} {
			if strings.Contains(route, p) {
				t.Errorf("%s takes %s", route, p)
			}
		}
	}
	b, err := json.Marshal(mcpServerView{Key: "files"})
	if err != nil || strings.Contains(string(b), "ref") {
		t.Errorf("an MCP server row = %s (%v), want no ref", b, err)
	}
}

// TestMCPRestartStopDuringCreateStartsNothing: a person's Stop that lands while a Restart creates the server
// makes the record refused, so what was created is killed and never started, and the Restart answers 409.
func TestMCPRestartStopDuringCreateStartsNothing(t *testing.T) {
	f := newMCPRestartFixture(t)
	f.crash()
	f.sbx.createFn = func(context.Context, runner.MCPSandboxSpec) error {
		if _, err := f.st.mcpRowsMem.StopMCPSandboxRow(context.Background(), f.run.ID, 0, mcpEndPerson); err != nil {
			t.Errorf("stop: %v", err)
		}
		return nil
	}
	w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart")
	if w.Code != http.StatusConflict || errorReason(w) != reasonMCPSandboxRunEnded {
		t.Fatalf("restart = %d %s, want 409 %s", w.Code, w.Body.String(), reasonMCPSandboxRunEnded)
	}
	if f.sbx.count("create") != 2 || f.sbx.count("start") != 1 || f.sbx.left() != 0 {
		t.Fatalf("creates %d starts %d left %d: want the second create killed, never started", f.sbx.count("create"), f.sbx.count("start"), f.sbx.left())
	}
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxStopped || row.LastCause != mcpEndPerson {
		t.Errorf("row %s (%q), want stopped by the person", row.State, row.LastCause)
	}
}

// TestMCPRestartOfStartingRowOrStoreError: a person's Restart of a server still starting answers 409
// mcp_sandbox_starting and kills nothing; a Restart whose read or write of the rows fails answers 503
// mcp_sandbox_unavailable, never the run-ended answer.
func TestMCPRestartOfStartingRowOrStoreError(t *testing.T) {
	for name, tc := range map[string]struct {
		set    func(f *mcpDispatchFixture)
		code   int
		reason string
	}{
		"starting": {func(f *mcpDispatchFixture) {
			f.st.mcpRowsMem.mu.Lock()
			f.st.mcpRowsMem.rows[0].State = store.MCPSandboxStarting
			f.st.mcpRowsMem.mu.Unlock()
		}, http.StatusConflict, reasonMCPSandboxStarting},
		"rows unreadable": {func(f *mcpDispatchFixture) { f.st.mcpRowsMem.listErr = errors.New("store down") },
			http.StatusServiceUnavailable, reasonMCPSandboxUnavailable},
		"restart write fails": {func(f *mcpDispatchFixture) { f.st.mcpRowsMem.restartErr = errors.New("store down") },
			http.StatusServiceUnavailable, reasonMCPSandboxUnavailable},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			tc.set(f)
			kills := f.sbx.count("kill")
			w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart")
			if w.Code != tc.code || errorReason(w) != tc.reason {
				t.Fatalf("restart = %d %s, want %d %s", w.Code, w.Body.String(), tc.code, tc.reason)
			}
			if f.sbx.count("create") != 1 {
				t.Errorf("creates %d, want none past the dispatch's", f.sbx.count("create"))
			}
			if name == "starting" && (f.sbx.count("kill") != kills || f.sbx.left() != 1) {
				t.Errorf("kills %d -> %d left %d: a starting server's Restart killed it", kills, f.sbx.count("kill"), f.sbx.left())
			}
		})
	}
}

// TestMCPRestartPastItsBoundLeavesNoRestartingRow: a restart whose bound ends during the create (an image
// pull that took it all) kills what it made and fails the row on a bound of its own, so the row does not
// stay restarting with a container running.
func TestMCPRestartPastItsBoundLeavesNoRestartingRow(t *testing.T) {
	f := newMCPRestartFixture(t)
	f.crash()
	f.sbx.honourCtx, f.st.mcpRowsMem.honourCtx = true, true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.sbx.createFn = func(context.Context, runner.MCPSandboxSpec) error {
		cancel() // the bound ends as the create returns
		return nil
	}
	_ = f.srv.restartMCPSandbox(ctx, f.current(), "files", types.ActorSystem, "wardynd", true)
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed {
		t.Fatalf("row %s (%q), want failed", row.State, row.LastCause)
	}
	if f.sbx.left() != 0 || !f.audit.has(f.run.ID, "run.mcp_sandbox.restart", "failure") {
		t.Errorf("left %d, restart failure row %v: want what was made killed and the failure written", f.sbx.left(),
			f.audit.has(f.run.ID, "run.mcp_sandbox.restart", "failure"))
	}
}

// TestMCPWatcherFailsAnUnpreparableServer: a watcher restart that cannot prepare the server's sandbox (here
// the run records no image) fails the row, so the next pass leaves it: two passes write one restart failure
// row, create nothing and leave the row failed.
func TestMCPWatcherFailsAnUnpreparableServer(t *testing.T) {
	f := newMCPRestartFixture(t)
	f.crash()
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.Image = "" })
	f.pass()
	f.pass()
	if n := len(f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.restart")); n != 1 || !f.audit.has(f.run.ID, "run.mcp_sandbox.restart", "failure") {
		t.Errorf("restart rows %d, want one failure row", n)
	}
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || row.LastCause != mcpFailCreate || f.sbx.count("create") != 1 {
		t.Errorf("row %s (%q), creates %d: want failed (create) and no new create", row.State, row.LastCause, f.sbx.count("create"))
	}
}

// TestMCPWatcherTwoReplicas: each replica's cut set is its own. Replica A is the fixture's server, replica B
// a second server over the same store; B's revive is the store's state after it (lost_at null, the run's
// generation advanced, or put back where an untouched failure abandoned it).
func TestMCPWatcherTwoReplicas(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gen     int
		a, b    []int // the cut entries A and B hold, if any (one generation each)
		restart bool
	}{
		{"lost on A by an ordinary loss (no entry), revived through B", 4, nil, nil, true},
		{"A holds an older fenced cut, the run revived through B past it", 4, []int{3}, nil, true},
		{"B cut the run at its current generation; A did not", 4, nil, []int{4}, true},
		{"B's revive failed untouched after its advance on A's unwritten-mark cut", 3, []int{0}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			f.atGeneration(tc.gen)
			b := New(f.srv.cfg)
			for _, g := range tc.a {
				f.srv.lostCuts.Store(f.run.ID, g)
			}
			for _, g := range tc.b {
				b.lostCuts.Store(f.run.ID, g)
			}
			if _, ok, err := f.srv.mcpCreateAllowed(context.Background(), f.current()); ok != tc.restart || err != nil {
				t.Fatalf("A's mcpCreateAllowed = %v, want %v", ok, tc.restart)
			}
			if len(tc.b) > 0 {
				if _, ok, _ := b.mcpCreateAllowed(context.Background(), f.current()); ok {
					t.Error("B's mcpCreateAllowed = true under B's own cut")
				}
			}
			f.crash()
			f.pass()
			if got := f.sbx.count("create") == 2; got != tc.restart {
				t.Errorf("A's watcher restarted %v, want %v (creates %d)", got, tc.restart, f.sbx.count("create"))
			}
		})
	}
}

// TestMCPCutEntryClearedOnceTheRunIsOver: mcpCreateAllowed drops this replica's cut entry for a run that is
// over or marked lost, whose store state is then the guard, and keeps it for a run still RUNNING.
func TestMCPCutEntryClearedOnceTheRunIsOver(t *testing.T) {
	now := time.Now()
	for name, tc := range map[string]struct {
		set  func(r *types.AgentRun, s *types.RunState)
		kept bool
	}{
		"killed": {func(_ *types.AgentRun, s *types.RunState) { *s = types.RunKilled }, false},
		"lost":   {func(r *types.AgentRun, _ *types.RunState) { r.LostAt, r.LostReason = &now, types.LostOutage }, false},
		"live":   {func(*types.AgentRun, *types.RunState) {}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPRestartFixture(t)
			f.srv.lostCuts.Store(f.run.ID, 0)
			f.setRun(tc.set)
			if _, ok, _ := f.srv.mcpCreateAllowed(context.Background(), f.current()); ok {
				t.Fatal("a create was allowed under a cut")
			}
			if _, held := f.srv.lostCuts.Load(f.run.ID); held != tc.kept {
				t.Errorf("cut entry held %v, want %v", held, tc.kept)
			}
		})
	}
}
