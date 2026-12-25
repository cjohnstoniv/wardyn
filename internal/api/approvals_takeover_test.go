// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// takeoverApprovals adds the human_takeover CAS (store.PG.TakeOverApproval/HandBackApproval,
// pinned against Postgres in internal/store) to the authz approvals double.
type takeoverApprovals struct{ *authzApprovals }

func (a takeoverApprovals) TakeOver(_ context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.byID[id]
	if !ok {
		return ap, "", store.ErrNotFound
	}
	open := ap.State == types.ApprovalPending || (ap.State == types.ApprovalApproved && ap.HandedBackAt == nil)
	if ap.Kind != types.ApprovalHumanTakeover || !open || ap.TakeoverHolder == holder {
		return ap, "", store.ErrAlreadyDecided
	}
	prev := ap.TakeoverHolder
	if ap.State == types.ApprovalPending {
		now := time.Now().UTC()
		ap.State, ap.DecidedAt, ap.DecidedBy = types.ApprovalApproved, &now, holder
	}
	ap.TakeoverHolder = holder
	a.byID[id] = ap
	return ap, prev, nil
}

func (a takeoverApprovals) HandBack(_ context.Context, id uuid.UUID, holder string, at time.Time) (types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ap, ok := a.byID[id]
	if !ok {
		return ap, store.ErrNotFound
	}
	if ap.Kind != types.ApprovalHumanTakeover || ap.State != types.ApprovalApproved || ap.HandedBackAt != nil {
		return ap, store.ErrAlreadyDecided
	}
	if ap.TakeoverHolder != holder {
		return ap, store.ErrTakeoverNotHolder
	}
	ap.HandedBackAt = &at
	a.byID[id] = ap
	return ap, nil
}

const takeoverOwnerSub = "sub-takeover-owner"

type takeoverFixture struct {
	srv   *Server
	aap   takeoverApprovals
	audit *recRecorder
	owner *http.Cookie
	run   uuid.UUID
}

// newTakeoverFixture is a server with a RUNNING run owned by a member, recorded when recorded is set.
func newTakeoverFixture(t *testing.T, recorded bool) takeoverFixture {
	t.Helper()
	ast := newAuthzStore()
	aap := takeoverApprovals{newAuthzApprovals(ast)}
	h := newHarness(t)
	cfg := baseTestConfig(h, ast)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Approvals = aap
	if recorded {
		casts, err := recording.NewFSStore(t.TempDir())
		if err != nil {
			t.Fatalf("NewFSStore: %v", err)
		}
		cfg.RecordingStore = casts
	}
	srv := New(cfg)
	runID := uuid.New()
	ast.mu.Lock()
	ast.runs[runID] = types.AgentRun{ID: runID, CreatedBy: takeoverOwnerSub, State: types.RunRunning, SandboxRef: "sbx-1"}
	ast.mu.Unlock()
	return takeoverFixture{srv: srv, aap: aap, audit: h.audit,
		owner: ssoSession(t, takeoverOwnerSub, "owner@corp.example", oidc.RoleUser), run: runID}
}

func (f takeoverFixture) seed(kind types.ApprovalKind, state types.ApprovalState, holder string) uuid.UUID {
	id := uuid.New()
	f.aap.mu.Lock()
	defer f.aap.mu.Unlock()
	f.aap.byID[id] = types.ApprovalRequest{ID: id, RunID: f.run, Kind: kind, State: state, TakeoverHolder: holder,
		RequestedScope: json.RawMessage(`{"reason":"the sign-in sends a code to a phone"}`), RequestedAt: time.Now().UTC().Add(-2 * time.Minute)}
	return id
}

// takeoverRows is every takeover.* and recording.* row, in order: action and its data keys.
func takeoverRows(t *testing.T, a *recRecorder) [][2]string {
	t.Helper()
	var out [][2]string
	for _, ev := range a.snapshot() {
		if !strings.HasPrefix(ev.Action, "takeover.") && !strings.HasPrefix(ev.Action, "recording.") {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("%s data: %v", ev.Action, err)
		}
		keys := make([]string, 0, len(data))
		for k := range data {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out = append(out, [2]string{ev.Action + "/" + string(ev.ActorType) + ":" + ev.Actor, strings.Join(keys, ",")})
	}
	return out
}

// TestTakeover_RaiseWritesTheRequestRow: the agent's raise (through the proxy, run token) is stored
// with its canonical {reason} scope and audited as takeover.request; a scope with anything else is
// refused before anything is stored.
func TestTakeover_RaiseWritesTheRequestRow(t *testing.T) {
	h, srv, runID := newTakeoverRaiseFixture(t, "")
	tok := h.mintRunToken(t, runID)
	for _, bad := range []string{`{"reason":"   "}`, `{"reason":"x","cmd":"rm -rf /"}`, `{"reason":"` + strings.Repeat("y", types.MaxTakeoverReason+40) + `"}`} {
		w := do(t, srv, http.MethodPost, "/api/v1/internal/approvals", tok, `{"kind":"human_takeover","requested_scope":`+bad+`}`)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("scope %.40s: status = %d, want 400", bad, w.Code)
		}
	}
	if len(h.approvals.requested) != 0 {
		t.Fatal("a refused takeover scope was stored")
	}
	w := do(t, srv, http.MethodPost, "/api/v1/internal/approvals", tok,
		`{"kind":"human_takeover","requested_scope":{"reason":"  I can't finish the sign-in  "}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("raise: status = %d body=%s", w.Code, w.Body.String())
	}
	got := h.approvals.requested[0]
	if got.Kind != types.ApprovalHumanTakeover || got.RunID != runID || string(got.RequestedScope) != `{"reason":"I can't finish the sign-in"}` {
		t.Fatalf("stored %+v scope=%s", got, got.RequestedScope)
	}
	rows := takeoverRows(t, h.audit)
	if len(rows) != 1 || !strings.HasPrefix(rows[0][0], "takeover.request/agent:") || rows[0][1] != "approval_id,reason" {
		t.Fatalf("audit rows = %v, want one takeover.request by the agent with approval_id,reason", rows)
	}
}

// newTakeoverRaiseFixture is a server whose store holds one running run of the given experience,
// for the agent's raise through the internal route.
func newTakeoverRaiseFixture(t *testing.T, experience types.RunExperience) (*harness, *Server, uuid.UUID) {
	t.Helper()
	h := newHarness(t)
	ast := newAuthzStore()
	cfg := baseTestConfig(h, ast)
	cfg.Approvals = h.approvals
	runID := uuid.New()
	ast.runs[runID] = types.AgentRun{ID: runID, CreatedBy: takeoverOwnerSub, State: types.RunRunning, SandboxRef: "sbx-1",
		Experience: experience}
	return h, New(cfg), runID
}

// TestTakeover_BackgroundRunRaisesNothing: a Background run's agent asking for a person is refused at
// the raise with the takeover verbs' own 409 (run_background_only, the sentence `wardyn needs-you`
// prints), so no request is stored, no takeover.request row is written and no banner asks anyone.
func TestTakeover_BackgroundRunRaisesNothing(t *testing.T) {
	h, srv, runID := newTakeoverRaiseFixture(t, types.ExperienceBackground)
	w := do(t, srv, http.MethodPost, "/api/v1/internal/approvals", h.mintRunToken(t, runID),
		`{"kind":"human_takeover","requested_scope":{"reason":"I can't finish the sign-in"}}`)
	var got struct{ Error, Reason string }
	if w.Code != http.StatusConflict || json.Unmarshal(w.Body.Bytes(), &got) != nil ||
		got.Reason != reasonRunBackgroundOnly || got.Error != runBackgroundOnlyMsg("terminal") {
		t.Fatalf("raise on a background run: %d %s, want 409 %s", w.Code, w.Body.String(), reasonRunBackgroundOnly)
	}
	if len(h.approvals.requested) != 0 {
		t.Fatalf("a background run's takeover request was stored: %+v", h.approvals.requested)
	}
	if rows := takeoverRows(t, h.audit); len(rows) != 0 {
		t.Fatalf("audit rows = %v, want none", rows)
	}
}

// TestTakeover_TakeAndHandBackAuditInOrder pins the five rows of one takeover on a recorded run
// (mock M8-HandBack): request is the raise's; then takeover.begin, recording.pause, recording.resume,
// takeover.close, each with a closed set of keys, so nothing typed, no clipboard and no screen can
// ride along.
func TestTakeover_TakeAndHandBackAuditInOrder(t *testing.T) {
	f := newTakeoverFixture(t, true)
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("take over: %d %s", w.Code, w.Body.String())
	}
	var took takeoverResponse
	if err := json.Unmarshal(w.Body.Bytes(), &took); err != nil || took.State != types.ApprovalApproved ||
		took.TakeoverHolder != takeoverOwnerSub || took.Surface != "terminal" {
		t.Fatalf("take over answer: %+v %v", took, err)
	}
	w = doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("hand back: %d %s", w.Code, w.Body.String())
	}
	want := [][2]string{
		{"takeover.begin/human:" + takeoverOwnerSub, "after_ms,approval_id,surface"},
		{"recording.pause/system:wardyn", "approval_id,reason"},
		{"recording.resume/system:wardyn", "approval_id,gap_ms,reason"},
		{"takeover.close/human:" + takeoverOwnerSub, "approval_id,held_ms"},
	}
	if got := takeoverRows(t, f.audit); !slices.Equal(got, want) {
		t.Fatalf("audit rows =\n%v\nwant\n%v", got, want)
	}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, ""); w.Code != http.StatusConflict {
		t.Fatalf("second hand back: %d, want 409", w.Code)
	}
}

// TestTakeover_UnrecordedRunHasNothingToPause (mock M8-States 10): no recording, no pause rows.
func TestTakeover_UnrecordedRunHasNothingToPause(t *testing.T) {
	f := newTakeoverFixture(t, false)
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	for _, verb := range []string{"/take-over", "/hand-back"} {
		if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, f.owner, ""); w.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", verb, w.Code, w.Body.String())
		}
	}
	for _, r := range takeoverRows(t, f.audit) {
		if strings.HasPrefix(r[0], "recording.") {
			t.Fatalf("an unrecorded run wrote %v", r)
		}
	}
}

// TestTakeover_MacOSVMHoldsTheDesktopAndKeepsTheTerminalGap: a macOS VM run's desktop is recorded at
// Screen and actions as a Linux VM's is, so a take over holds its desktop recording, and the terminal's
// gap rows stay (its console and SSH sessions are recorded).
func TestTakeover_MacOSVMHoldsTheDesktopAndKeepsTheTerminalGap(t *testing.T) {
	for _, tc := range []struct {
		kind               types.MachineKind
		desktopPauses, res int
	}{{types.MachineMacOSVM, 1, 1}, {types.MachineLinuxVM, 1, 1}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newTakeoverFixture(t, true)
			ast := f.srv.cfg.Store.(*authzStore)
			ast.mu.Lock()
			run := ast.runs[f.run]
			run.MachineKind, run.RecordingLevel = tc.kind, types.RecordingScreenActions
			ast.runs[f.run] = run
			ast.mu.Unlock()
			id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
			for _, verb := range []string{"/take-over", "/hand-back"} {
				if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, f.owner, ""); w.Code != http.StatusOK {
					t.Fatalf("%s: %d %s", verb, w.Code, w.Body.String())
				}
			}
			want := [][2]string{
				{"takeover.begin/human:" + takeoverOwnerSub, "after_ms,approval_id,surface"},
				{"recording.pause/system:wardyn", "approval_id,reason"},
				{"recording.resume/system:wardyn", "approval_id,gap_ms,reason"},
				{"takeover.close/human:" + takeoverOwnerSub, "approval_id,held_ms"},
			}
			if got := takeoverRows(t, f.audit); !slices.Equal(got, want) {
				t.Fatalf("audit rows =\n%v\nwant\n%v", got, want)
			}
			if p, r := desktopRows(f.audit); p != tc.desktopPauses || r != tc.res {
				t.Errorf("desktop.recording rows: %d pause, %d resume, want %d and %d", p, r, tc.desktopPauses, tc.res)
			}
		})
	}
}

// takeoverUnitStore serves a run's governance profile chain and its recorded policy envelope on top of authzStore.
type takeoverUnitStore struct {
	*authzStore
	profiles []types.GovernanceUnit
	events   []types.AuditEvent
}

func (s *takeoverUnitStore) GetGovernanceUnitChain(_ context.Context, id uuid.UUID) ([]types.GovernanceUnit, error) {
	return unitChainOf(s.profiles, nil, id)
}

func (s *takeoverUnitStore) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return s.events, nil
}

// TestTakeover_SurfaceForAVMRun pins where a take over puts the person (UXR-16): a VM run with the gateway on
// drives the gateway's built-in desktop, a macOS VM run whose desktop is view only in the browser (no runner
// caps say control) keeps the terminal, and so does a run with the gateway off, no VM at all, a background VM
// run, or one whose governance profile denies UI apps (the desktop door would refuse it).
func TestTakeover_SurfaceForAVMRun(t *testing.T) {
	denyUI := types.GovernanceUnit{ID: uuid.New(), Name: "no-ui", Limits: types.GovernanceLimits{DenyUIApps: true}}
	novnc, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{UIApps: []types.UIApp{{Name: "novnc", Port: 6080}}}})
	if err != nil {
		t.Fatal(err)
	}
	desk, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{UIApps: []types.UIApp{{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}}}})
	if err != nil {
		t.Fatal(err)
	}
	deskReview, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferReview, UIApps: []types.UIApp{{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}}}})
	if err != nil {
		t.Fatal(err)
	}
	novncReview, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferReview, UIApps: []types.UIApp{{Name: "novnc", Port: 6080}}}})
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{UIApps: []types.UIApp{{Name: "desk", Port: 6080}}}})
	if err != nil {
		t.Fatal(err)
	}
	deskAllowed, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferAllowed, UIApps: []types.UIApp{{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}}}})
	if err != nil {
		t.Fatal(err)
	}
	both, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferReview, UIApps: []types.UIApp{
		{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}, {Name: "novnc", Port: 6081}}}})
	if err != nil {
		t.Fatal(err)
	}
	bothAllowed, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferAllowed, UIApps: []types.UIApp{
		{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}, {Name: "novnc", Port: 6081}}}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		kind    types.MachineKind
		gateway bool
		prep    func(t *testing.T, f takeoverFixture, run *types.AgentRun)
		want    string
		wantApp string
	}{
		{"linux vm, gateway on", types.MachineLinuxVM, true, nil, "desktop", uiDesktopAppName},
		{"linux vm, gateway off", types.MachineLinuxVM, false, nil, "terminal", ""},
		{"macos vm, view only", types.MachineMacOSVM, true, nil, "terminal", ""},
		{"no vm", "", true, nil, "terminal", ""},
		{"linux vm, profile denies ui apps", types.MachineLinuxVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore), profiles: []types.GovernanceUnit{denyUI}}
			run.UnitID = &denyUI.ID
		}, "terminal", ""},
		{"linux vm, background run", types.MachineLinuxVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			run.Experience = types.ExperienceBackground
		}, "terminal", ""},
		{"declared novnc app, gateway off", types.MachineLinuxVM, false, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: novnc}}}
		}, "terminal", ""},
		{"declared desktop app under another name, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: desk}}}
		}, "desktop", "desk"},
		{"declared desktop app under another name, data_out allowed, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			allowed, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferAllowed, UIApps: []types.UIApp{{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}}}})
			if err != nil {
				t.Fatal(err)
			}
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: allowed}}}
		}, "desktop", "desk"},
		{"declared desktop app under another name, data_out review, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: deskReview}}}
		}, "terminal", ""},
		{"declared novnc app, data_out review, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: novncReview}}}
		}, "desktop", "novnc"},
		{"declared app of no kind under another name, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: plain}}}
		}, "terminal", ""},
		{"linux vm, declared desktop app under another name, data_out review", types.MachineLinuxVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: deskReview}}}
		}, "desktop", uiDesktopAppName},
		{"linux vm, declared desktop app under another name, data_out allowed", types.MachineLinuxVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: deskAllowed}}}
		}, "desktop", "desk"},
		{"linux vm, novnc and another desktop app declared", types.MachineLinuxVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: both}}}
		}, "desktop", "novnc"},
		{"novnc listed after another desktop app, both admitted, no vm", "", true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			f.srv.cfg.Store = &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: bothAllowed}}}
		}, "desktop", "novnc"},
		{"macos vm, runner caps say control", types.MachineMacOSVM, true, func(t *testing.T, f takeoverFixture, run *types.AgentRun) {
			data, err := json.Marshal(runnerwire.Caps{MacOSVM: &runnerwire.MacVMCaps{Desktop: runnerwire.MacVMDesktopControl}})
			if err != nil {
				t.Fatal(err)
			}
			id := uuid.New()
			sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
			sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
			f.srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{id: {sub: sub, link: &remote.Link{}}}
			run.RunnerID = &id
		}, "desktop", uiDesktopAppName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTakeoverFixture(t, false)
			if tc.gateway {
				f.srv.cfg.UIListenAddr, f.srv.cfg.UISessionKey = ":8081", make([]byte, 32)
			}
			run := types.AgentRun{ID: f.run, CreatedBy: takeoverOwnerSub, State: types.RunRunning, MachineKind: tc.kind}
			if tc.prep != nil {
				tc.prep(t, f, &run)
			}
			if got, app := f.srv.takeoverSurface(context.Background(), run); got != tc.want || app != tc.wantApp {
				t.Fatalf("takeoverSurface = %q, %q, want %q, %q", got, app, tc.want, tc.wantApp)
			}
		})
	}
}

// vmDesktopFixture is a takeover fixture whose run is a Linux VM with the UI gateway on, and whose recorded policy
// declares a desktop app named desk under data_out rule (empty for none declared).
func vmDesktopFixture(t *testing.T, kind types.MachineKind, declare bool, rule types.TransferRule) takeoverFixture {
	t.Helper()
	f := newTakeoverFixture(t, false)
	f.srv.cfg.UIListenAddr, f.srv.cfg.UISessionKey = ":8081", make([]byte, 32)
	ast := f.srv.cfg.Store.(*authzStore)
	ast.mu.Lock()
	run := ast.runs[f.run]
	run.MachineKind = kind
	ast.runs[f.run] = run
	ast.mu.Unlock()
	if declare {
		data, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: rule,
			UIApps: []types.UIApp{{Name: "desk", Port: 6080, Kind: types.UIAppKindDesktop}}}})
		if err != nil {
			t.Fatal(err)
		}
		f.srv.cfg.Store = &takeoverUnitStore{authzStore: ast, events: []types.AuditEvent{{Action: "run.policy.resolve", Data: data}}}
	}
	return f
}

// dataOutReads counts the run reads the data_out rule makes (storedRunDataOut reads the run's row only for a store
// that keeps the column).
type dataOutReads struct {
	*takeoverUnitStore
	reads int
}

func (s *dataOutReads) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

func (s *dataOutReads) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.reads++
	return s.takeoverUnitStore.GetRun(ctx, id)
}

// The take over surface reads the run's data_out rule only to decide whether a desktop app under another name is
// open: a run that declares novnc, or no desktop app, enters what it enters without that read.
func TestTakeover_SurfaceReadsDataOutOnlyForAnotherDesktop(t *testing.T) {
	spec := func(apps ...types.UIApp) []byte {
		data, err := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferAllowed, UIApps: apps}})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	novnc := types.UIApp{Name: "novnc", Port: 6080}
	desk := types.UIApp{Name: "desk", Port: 6081, Kind: types.UIAppKindDesktop}
	for _, tc := range []struct {
		name      string
		data      []byte
		want, app string
		reads     int
	}{
		{"novnc only", spec(novnc), "desktop", "novnc", 0},
		{"another desktop listed before novnc", spec(desk, novnc), "desktop", "novnc", 0},
		{"no desktop app", spec(types.UIApp{Name: "web", Port: 8080}), "terminal", "", 0},
		{"another desktop only", spec(desk), "desktop", "desk", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTakeoverFixture(t, false)
			f.srv.cfg.UIListenAddr, f.srv.cfg.UISessionKey = ":8081", make([]byte, 32)
			st := &dataOutReads{takeoverUnitStore: &takeoverUnitStore{authzStore: f.srv.cfg.Store.(*authzStore),
				events: []types.AuditEvent{{Action: "run.policy.resolve", Data: tc.data}}}}
			f.srv.cfg.Store = st
			run := types.AgentRun{ID: f.run, CreatedBy: takeoverOwnerSub, State: types.RunRunning}
			if got, app := f.srv.takeoverSurface(context.Background(), run); got != tc.want || app != tc.app {
				t.Fatalf("takeoverSurface = %q, %q, want %q, %q", got, app, tc.want, tc.app)
			}
			if st.reads != tc.reads {
				t.Errorf("data_out run reads = %d, want %d", st.reads, tc.reads)
			}
		})
	}
}

// TestTakeover_ResponseCarriesTheApp: the take over answer names the UI app the desktop surface enters, on the wire,
// not only through takeoverSurface.
func TestTakeover_ResponseCarriesTheApp(t *testing.T) {
	for _, tc := range []struct {
		name         string
		kind         types.MachineKind
		declare      bool
		rule         types.TransferRule
		surface, app string
	}{
		{"declared desktop app, data_out allowed", "", true, types.TransferAllowed, "desktop", "desk"},
		{"declared desktop app, data_out review, no vm", "", true, types.TransferReview, "terminal", ""},
		{"declared desktop app, data_out review, vm", types.MachineLinuxVM, true, types.TransferReview, "desktop", uiDesktopAppName},
		{"vm with nothing declared", types.MachineLinuxVM, false, "", "desktop", uiDesktopAppName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := vmDesktopFixture(t, tc.kind, tc.declare, tc.rule)
			id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
			w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, "")
			if w.Code != http.StatusOK {
				t.Fatalf("take over: %d %s", w.Code, w.Body.String())
			}
			var got map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			app, _ := got["app"].(string)
			if got["surface"] != tc.surface || app != tc.app {
				t.Fatalf("take over answer surface=%v app=%q, want %q %q", got["surface"], app, tc.surface, tc.app)
			}
		})
	}
}

// TestTakeover_ListRowCarriesTheServedSurface: while a person holds control the approvals list gives the held row the
// surface and app the take over answered with, so a reload does not fall back to a guess; other rows carry none.
func TestTakeover_ListRowCarriesTheServedSurface(t *testing.T) {
	list := func(t *testing.T, f takeoverFixture) map[string]map[string]any {
		t.Helper()
		w := doSSO(t, f.srv, http.MethodGet, "/api/v1/approvals?run_id="+f.run.String(), f.owner, "")
		if w.Code != http.StatusOK {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		var rows []map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string]map[string]any{}
		for _, row := range rows {
			out[row["id"].(string)] = row
		}
		return out
	}
	for _, tc := range []struct {
		name         string
		kind         types.MachineKind
		declare      bool
		rule         types.TransferRule
		surface, app string
	}{
		{"declared desktop app, data_out review, vm: the built-in desktop", types.MachineLinuxVM, true, types.TransferReview, "desktop", uiDesktopAppName},
		{"declared desktop app, data_out review, no vm: the terminal", "", true, types.TransferReview, "terminal", ""},
		{"declared desktop app, data_out allowed: the declared app", "", true, types.TransferAllowed, "desktop", "desk"},
		{"vm with nothing declared: the built-in desktop", types.MachineLinuxVM, false, "", "desktop", uiDesktopAppName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := vmDesktopFixture(t, tc.kind, tc.declare, tc.rule)
			held := f.seed(types.ApprovalHumanTakeover, types.ApprovalApproved, takeoverOwnerSub)
			pending := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
			back := f.seed(types.ApprovalHumanTakeover, types.ApprovalApproved, takeoverOwnerSub)
			f.aap.mu.Lock()
			at := time.Now().UTC()
			ap := f.aap.byID[back]
			ap.HandedBackAt = &at
			f.aap.byID[back] = ap
			f.aap.mu.Unlock()
			rows := list(t, f)
			if got, _ := rows[held.String()]["app"].(string); rows[held.String()]["surface"] != tc.surface || got != tc.app {
				t.Fatalf("held row = %v, want surface %q app %q", rows[held.String()], tc.surface, tc.app)
			}
			for name, id := range map[string]uuid.UUID{"pending": pending, "handed back": back} {
				if _, ok := rows[id.String()]["surface"]; ok {
					t.Fatalf("%s row carries a surface: %v", name, rows[id.String()])
				}
				if _, ok := rows[id.String()]["app"]; ok {
					t.Fatalf("%s row carries an app: %v", name, rows[id.String()])
				}
			}
		})
	}
}

// TestTakeover_Refusals: a takeover request is never approved or denied (every tier), the verbs
// refuse another kind and a stranger, only the holder hands back, and decline is a recorded DENIED.
func TestTakeover_Refusals(t *testing.T) {
	f := newTakeoverFixture(t, true)
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	for _, verb := range []string{"/approve", "/deny"} {
		w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, f.owner, "")
		if w.Code != http.StatusConflict || reasonOf(t, w) != reasonTakeoverNotDecidable {
			t.Errorf("owner %s: %d %s, want 409 %s", verb, w.Code, w.Body.String(), reasonTakeoverNotDecidable)
		}
		w = do(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, adminToken, "")
		if w.Code != http.StatusConflict || reasonOf(t, w) != reasonTakeoverNotDecidable {
			t.Errorf("admin token %s: %d %s, want 409 %s", verb, w.Code, w.Body.String(), reasonTakeoverNotDecidable)
		}
	}
	// A stranger's answer is the byte-identical 404 a missing approval gets: no oracle on the id.
	stranger := ssoSession(t, "sub-stranger", "stranger@corp.example", oidc.RoleUser)
	for _, verb := range []string{"/take-over", "/hand-back", "/decline"} {
		w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, stranger, "")
		missing := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+uuid.New().String()+verb, stranger, "")
		if w.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("stranger %s: %d %q, want the missing approval's %d %q", verb, w.Code, w.Body.String(), missing.Code, missing.Body.String())
		}
	}
	tool := f.seed(types.ApprovalToolCall, types.ApprovalPending, "")
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+tool.String()+"/take-over", f.owner, ""); w.Code != http.StatusConflict ||
		reasonOf(t, w) != reasonNotATakeoverRequest {
		t.Errorf("take over a tool_call: %d %s", w.Code, w.Body.String())
	}
	held := f.seed(types.ApprovalHumanTakeover, types.ApprovalApproved, "someone-else")
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+held.String()+"/hand-back", f.owner, ""); w.Code != http.StatusConflict ||
		reasonOf(t, w) != reasonTakeoverNotHolder {
		t.Errorf("hand back by a non-holder: %d %s", w.Code, w.Body.String())
	}
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/decline", f.owner, "")
	var got types.ApprovalRequest
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &got) != nil || got.State != types.ApprovalDenied || got.DecidedBy != takeoverOwnerSub {
		t.Fatalf("decline: %d %s", w.Code, w.Body.String())
	}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, ""); w.Code != http.StatusConflict {
		t.Fatalf("take over a declined request: %d, want 409", w.Code)
	}
}

// TestTakeover_DeclineRefusesEveryOtherKind: decline decides through Approvals.Decide directly, so it
// must refuse any approval that is not a takeover request, and leave it PENDING. (That a decline is a
// DENIED is TestTakeover_Refusals' last assertions.)
func TestTakeover_DeclineRefusesEveryOtherKind(t *testing.T) {
	f := newTakeoverFixture(t, true)
	for _, k := range types.ApprovalKinds {
		if k == types.ApprovalHumanTakeover {
			continue
		}
		id := f.seed(k, types.ApprovalPending, "")
		w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/decline", f.owner, "")
		if w.Code != http.StatusConflict || reasonOf(t, w) != reasonNotATakeoverRequest {
			t.Errorf("decline a %s: %d %s, want 409 %s", k, w.Code, w.Body.String(), reasonNotATakeoverRequest)
		}
		if got, err := f.aap.Get(context.Background(), id); err != nil || got.State != types.ApprovalPending {
			t.Errorf("decline a %s left it %v (%v), want PENDING", k, got.State, err)
		}
	}
}

// noAuditQuery is a pauseStore that answers the audit query a take over's surface reads (it has none).
type noAuditQuery struct{ *pauseStore }

func (noAuditQuery) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return nil, nil
}

// pausedTakeover is a run paused waiting on a takeover request, with the member who owns it signed in.
func pausedTakeover(t *testing.T) (*pauseFixture, takeoverApprovals, uuid.UUID, *http.Cookie) {
	t.Helper()
	aap := takeoverApprovals{newAuthzApprovals(newAuthzStore())}
	f := newPauseFixture(t, time.Hour, func(c *Config) { c.Approvals, c.Store = aap, noAuditQuery{c.Store.(*pauseStore)} })
	paused := time.Now().UTC()
	f.st.run.PausedAt, f.st.run.PausedReason = &paused, types.PauseWaiting
	id := uuid.New()
	aap.mu.Lock()
	aap.byID[id] = types.ApprovalRequest{ID: id, RunID: f.run.ID, Kind: types.ApprovalHumanTakeover, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(`{"reason":"the sign-in sends a code to a phone"}`), RequestedAt: time.Now().UTC().Add(-2 * time.Minute)}
	aap.mu.Unlock()
	return f, aap, id, ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)
}

func approvalsCounted(f *pauseFixture, decision string) int64 {
	f.srv.metrics.mu.Lock()
	defer f.srv.metrics.mu.Unlock()
	return f.srv.metrics.approvals[decision]
}

// TestTakeover_DeclineThawsAPausedRunAndCounts: declining the request a run is paused on is a decision
// like any other. It persists DENIED, counts as one, and thaws the run, as decide() does for its own.
func TestTakeover_DeclineThawsAPausedRunAndCounts(t *testing.T) {
	f, aap, id, owner := pausedTakeover(t)
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/decline", owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("decline = %d %s", w.Code, w.Body.String())
	}
	if got, err := aap.Get(context.Background(), id); err != nil || got.State != types.ApprovalDenied {
		t.Errorf("declined request = %v (%v), want DENIED", got.State, err)
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d after a decline, want 1: the run stayed paused on an answered request", thaws)
	}
	if n := approvalsCounted(f, "denied"); n != 1 {
		t.Errorf("denied decisions counted = %d, want 1", n)
	}
}

// TestTakeover_TakeOverThawsAPausedRunAndCountsOnce: the first take over answers the request (counted, run
// thawed, row APPROVED and held by the taker); a later take over that replaces the holder decides nothing, and
// a hand back closes no request.
func TestTakeover_TakeOverThawsAPausedRunAndCountsOnce(t *testing.T) {
	f, aap, id, owner := pausedTakeover(t)
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("take over = %d %s", w.Code, w.Body.String())
	}
	if got, err := aap.Get(context.Background(), id); err != nil || got.State != types.ApprovalApproved || got.TakeoverHolder != pauseOwner {
		t.Errorf("taken-over request = %v held by %q (%v), want APPROVED held by %q", got.State, got.TakeoverHolder, err, pauseOwner)
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d after the first take over, want 1", thaws)
	}
	if n := approvalsCounted(f, "approved"); n != 1 {
		t.Errorf("approved decisions counted = %d, want 1", n)
	}
	// A second person takes over, then the owner takes it back: each replaces a holder and decides nothing.
	if _, prev, err := aap.TakeOver(context.Background(), id, "sub-second"); err != nil || prev != pauseOwner {
		t.Fatalf("second person's take over: replaced %q (%v), want %q", prev, err, pauseOwner)
	}
	w = doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", owner, "")
	var back takeoverResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &back) != nil || back.TakeoverHolder != pauseOwner {
		t.Fatalf("replacing take over = %d %s", w.Code, w.Body.String())
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d after a replacing take over, want still 1", thaws)
	}
	if n := approvalsCounted(f, "approved"); n != 1 {
		t.Errorf("approved decisions counted = %d after a replacing take over, want still 1", n)
	}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("hand back = %d %s", w.Code, w.Body.String())
	}
	if n := approvalsCounted(f, "approved") + approvalsCounted(f, "denied"); n != 1 {
		t.Errorf("decisions counted = %d after a hand back, want still 1", n)
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d after a hand back, want still 1", thaws)
	}
}

// TestTakeover_HandBackThawsARunFrozenIdleWhileHeld: an idle freeze is admitted while a person holds control
// (a held takeover is no open request), so the hand back thaws the run, or the agent's `wardyn needs-you`
// would wait in a frozen sandbox until someone pressed Resume. It counts no second decision.
func TestTakeover_HandBackThawsARunFrozenIdleWhileHeld(t *testing.T) {
	f, _, id, owner := pausedTakeover(t)
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over = %d %s", w.Code, w.Body.String())
	}
	f.st.mu.Lock()
	frozen := time.Now().UTC()
	f.st.run.PausedAt, f.st.run.PausedReason = &frozen, types.PauseIdle
	f.st.mu.Unlock()
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("hand back = %d %s", w.Code, w.Body.String())
	}
	if at, _ := f.st.paused(); at != nil {
		t.Errorf("run still paused at %v after the hand back", at)
	}
	if _, thaws := f.rn.counts(); thaws != 2 {
		t.Errorf("thaws = %d, want 2 (the take over's and the hand back's)", thaws)
	}
	if n := approvalsCounted(f, "approved") + approvalsCounted(f, "denied"); n != 1 {
		t.Errorf("decisions counted = %d after the hand back, want still 1", n)
	}
}

// TestTakeover_HandBackThawsARunWhoseOwnThawIsBackingOff: the hand back's presence stamp thaws nothing while
// an earlier failed thaw of the run is backing off, so approvalClosed is what wakes the run. Without it the
// run stays frozen idle until the backoff has passed and someone touches it.
func TestTakeover_HandBackThawsARunWhoseOwnThawIsBackingOff(t *testing.T) {
	f, _, id, owner := pausedTakeover(t)
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over = %d %s", w.Code, w.Body.String())
	}
	f.st.mu.Lock()
	frozen := time.Now().UTC()
	f.st.run.PausedAt, f.st.run.PausedReason = &frozen, types.PauseIdle
	f.st.mu.Unlock()
	// Seven failed thaws put the backoff at its 60 s cap, well past this test's run time.
	for range 7 {
		f.srv.pause.thawFailed(f.run.ID, f.srv.cfg.Now())
	}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("hand back = %d %s", w.Code, w.Body.String())
	}
	if at, _ := f.st.paused(); at != nil {
		t.Errorf("run still paused at %v after the hand back", at)
	}
	if _, thaws := f.rn.counts(); thaws != 2 {
		t.Errorf("thaws = %d, want 2 (the take over's and the hand back's)", thaws)
	}
	if rows := f.rows("run.resume", "success"); len(rows) != 2 || rows[1].Actor != "wardynd" {
		t.Errorf("run.resume rows = %+v, want the second by wardynd (request_closed), not the person's presence", rows)
	}
}

// TestTakeover_HandBackDuringASweepPassLeavesTheRunRunning: a sweep pass lists the run as idle while the
// person holds control, and the hand back lands between its freeze and its mark. The hand back finds the
// run not paused, so it thaws nothing; its presence stamp makes the mark fail, and the sweep undoes its
// freeze. Without the stamp the run stays frozen idle with nothing to wake it: its pause began after the
// hand back.
func TestTakeover_HandBackDuringASweepPassLeavesTheRunRunning(t *testing.T) {
	f, _, id, owner := pausedTakeover(t)
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over = %d %s", w.Code, w.Body.String())
	}
	f.st.mu.Lock()
	f.st.run.RunLimits.PauseIdleAfterSec = 60
	f.st.mu.Unlock()
	f.rn.cpu = pct(0)
	f.rn.onFreeze = func() {
		if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", owner, ""); w.Code != http.StatusOK {
			t.Errorf("hand back = %d %s", w.Code, w.Body.String())
		}
	}
	f.sweep(t)
	freezes, thaws := f.rn.counts()
	if at, reason := f.st.paused(); at != nil || freezes != 1 || thaws != 2 {
		t.Fatalf("paused %v %q, freezes %d thaws %d; want the freeze undone (thaws: the take over's and the undo)", at, reason, freezes, thaws)
	}
	if rows := f.rows("run.pause", "success"); len(rows) != 0 {
		t.Errorf("run.pause rows = %+v, want none", rows)
	}
}

// TestTakeover_EntryShapes: the three verbs keep the attach ticket's entry shapes. A super admin on
// a run that is not theirs gets the 403 naming why; a security admin, who also sees every run, gets
// the missing approval's 404 like any stranger; and a Background run's owner gets 409
// run_background_only, so a takeover never opens a door the run's shape closes.
func TestTakeover_EntryShapes(t *testing.T) {
	f := newTakeoverFixture(t, true)
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	verbs := []string{"/take-over", "/hand-back", "/decline"}
	admin := ssoSession(t, "sub-super-admin", "admin@corp.example", oidc.RoleAdmin)
	security := ssoSession(t, "sub-security-admin", "security@corp.example", oidc.RoleSecurityAdmin)
	for _, verb := range verbs {
		if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, admin, ""); w.Code != http.StatusForbidden ||
			reasonOf(t, w) != runOwnerOnlyReason {
			t.Errorf("super admin %s: %d %s, want 403 %s", verb, w.Code, w.Body.String(), runOwnerOnlyReason)
		}
		w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, security, "")
		missing := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+uuid.New().String()+verb, security, "")
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("security admin %s: %d %q, want the missing approval's %d %q", verb, w.Code, w.Body.String(), missing.Code, missing.Body.String())
		}
	}
	ast := f.srv.cfg.Store.(*authzStore)
	ast.mu.Lock()
	run := ast.runs[f.run]
	run.Experience = types.ExperienceBackground
	ast.runs[f.run] = run
	ast.mu.Unlock()
	for _, verb := range verbs {
		if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+verb, f.owner, ""); w.Code != http.StatusConflict ||
			reasonOf(t, w) != reasonRunBackgroundOnly {
			t.Errorf("owner %s on a background run: %d %s, want 409 %s", verb, w.Code, w.Body.String(), reasonRunBackgroundOnly)
		}
	}
	f.aap.mu.Lock()
	got := f.aap.byID[id]
	f.aap.mu.Unlock()
	if got.State != types.ApprovalPending || got.TakeoverHolder != "" {
		t.Fatalf("a refused verb changed the request: %+v", got)
	}
}

// TestTakeover_InputIsNotTeedToTheAttachRecorder: what the person types into the console terminal
// while they drive is not teed to the console's per-attach session recorder; only what the terminal
// shows is. The boot seed's cast is wardyn-rec's (cmd/wardyn-rec TestRec_TypedInputIsNotRecorded).
func TestTakeover_InputIsNotTeedToTheAttachRecorder(t *testing.T) {
	srv, fr, _, run, ts, returned := attachSlotsTestServer(t)
	dir := t.TempDir()
	casts, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatalf("NewFSStore: %v", err)
	}
	srv.cfg.RecordingStore = casts
	c := dialAttach(t, ts, srv, run.ID, holderOwner, "")
	readAttachMode(t, c)
	sess := waitForSession(t, fr, 0)
	const typed = "hunter2-typed-by-the-person"
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := c.Write(ctx, websocket.MessageBinary, []byte(typed+"\r")); err != nil {
		t.Fatalf("type: %v", err)
	}
	waitFor(t, "the keystrokes to reach the terminal", func() bool {
		sess.mu.Lock()
		defer sess.mu.Unlock()
		for _, w := range sess.writes {
			if strings.Contains(string(w), typed) {
				return true
			}
		}
		return false
	})
	sess.feed("Code: shown-on-screen\r\n")
	if _, _, err := c.Read(ctx); err != nil {
		t.Fatalf("read output: %v", err)
	}
	_ = c.Close(websocket.StatusNormalClosure, "")
	recvSlotEvent(t, returned, "the attach handler to return")
	var cast strings.Builder
	_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			b, _ := os.ReadFile(p)
			cast.Write(b)
		}
		return nil
	})
	if !strings.Contains(cast.String(), "shown-on-screen") {
		t.Fatalf("no recording of the session was written (%d bytes)", cast.Len())
	}
	if strings.Contains(cast.String(), typed) {
		t.Fatal("the person's keystrokes were teed to the per-attach recording")
	}
}

// TestAttention_TakeoverLeadsAndIsTheOwners: a PENDING takeover request puts its run under
// "Needs you" as kind takeover, ahead of a held approval on the same run, and is the owner's to act on.
func TestAttention_TakeoverLeadsAndIsTheOwners(t *testing.T) {
	s := attentionFixture(t)
	runID := uuid.New()
	run := types.AgentRun{ID: runID, State: types.RunRunning, CreatedBy: "sub-owner"}
	pending := []types.ApprovalRequest{
		pendingRow(runID, types.ApprovalToolCall, `{"tool":"Bash","cmd":"ls"}`, nil),
		pendingRow(runID, types.ApprovalHumanTakeover, `{"reason":"x"}`, nil),
	}
	s.projectHolds(context.Background(), pending)
	owner := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil).WithContext(memberCtxFor("sub-owner"))
	if got := s.attention(owner, run, pending, false); got == nil || got.Kind != types.AttentionTakeover || got.By != types.AttentionYou {
		t.Fatalf("owner: attention = %+v, want takeover by you", got)
	}
	admin := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil).WithContext(adminCtx())
	if got := s.heldCandidates(admin, run, pending, true); len(got) == 0 || got[0].kind != types.AttentionTakeover || got[0].by != types.AttentionOwner {
		t.Fatalf("admin view: candidates = %+v, want takeover by owner first", got)
	}
}

// TestTakeover_HolderHandsBackAfterLosingEntry: entry withdrawn while a person holds control (the run now belongs to
// someone else) still lets the holder hand back: the hold closes and the recording resumes. A fresh take over by the
// same person is refused.
func TestTakeover_HolderHandsBackAfterLosingEntry(t *testing.T) {
	f := newTakeoverFixture(t, true)
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over: %d %s", w.Code, w.Body.String())
	}
	ast := f.srv.cfg.Store.(*authzStore)
	ast.mu.Lock()
	run := ast.runs[f.run]
	run.CreatedBy = "sub-new-owner"
	ast.runs[f.run] = run
	ast.mu.Unlock()
	fresh := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+fresh.String()+"/take-over", f.owner, ""); w.Code != http.StatusNotFound {
		t.Fatalf("take over after entry was withdrawn: %d %s, want 404", w.Code, w.Body.String())
	}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, ""); w.Code != http.StatusOK {
		t.Fatalf("the holder's hand back after entry was withdrawn: %d %s, want 200", w.Code, w.Body.String())
	}
	got := takeoverRows(t, f.audit)
	if n := len(got); n < 2 || got[n-2][0] != "recording.resume/system:wardyn" || got[n-1][0] != "takeover.close/human:"+takeoverOwnerSub {
		t.Fatalf("audit rows = %v, want the hand back's recording.resume then takeover.close last", got)
	}
}

// handBackDuringTakeOver commits a hand back right after the take over commits, before the take over's handler
// writes its rows: a hand back on another replica landing in that window.
type handBackDuringTakeOver struct{ takeoverApprovals }

func (a handBackDuringTakeOver) TakeOver(ctx context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error) {
	got, prev, err := a.takeoverApprovals.TakeOver(ctx, id, holder)
	if err == nil {
		_, err = a.HandBack(ctx, id, holder, time.Now().UTC())
	}
	return got, prev, err
}

// TestTakeover_AHandBackDuringTheTakeOverEndsItsGap: a pause the take over writes after a hand back already
// committed is ended at once, so no desktop hold outlives the hand back. The take over writes no recording.resume:
// the hand back's request writes the gap's one row.
func TestTakeover_AHandBackDuringTheTakeOverEndsItsGap(t *testing.T) {
	f := newTakeoverFixture(t, true)
	ast := f.srv.cfg.Store.(*authzStore)
	ast.mu.Lock()
	run := ast.runs[f.run]
	run.RecordingLevel = types.RecordingScreenActions
	ast.runs[f.run] = run
	ast.mu.Unlock()
	liveDesktopRecorder(f.srv, f.run)
	f.srv.cfg.Approvals = handBackDuringTakeOver{f.aap}
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over: %d %s", w.Code, w.Body.String())
	}
	if f.srv.desktopRecs.holds(f.run, takeoverHold(id)) {
		t.Fatal("the take over's desktop hold outlived a hand back that committed first")
	}
	for _, row := range takeoverRows(t, f.audit) {
		if strings.HasPrefix(row[0], "recording.resume") {
			t.Fatalf("the take over wrote the hand back's recording.resume: rows %v", takeoverRows(t, f.audit))
		}
	}
}

// handBackOnAnotherReplica starts a hand back request as soon as a take over commits.
type handBackOnAnotherReplica struct {
	takeoverApprovals
	handBack func()
}

func (a handBackOnAnotherReplica) TakeOver(ctx context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error) {
	got, prev, err := a.takeoverApprovals.TakeOver(ctx, id, holder)
	go a.handBack()
	return got, prev, err
}

// lateBeginRecorder holds a takeover.begin row back for a while, or until a takeover.close is recorded before it.
type lateBeginRecorder struct{ *recRecorder }

func (r lateBeginRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == "takeover.begin" {
		closed := func(ev types.AuditEvent) bool { return ev.Action == "takeover.close" }
		for end := time.Now().Add(300 * time.Millisecond); time.Now().Before(end) && !slices.ContainsFunc(r.snapshot(), closed); {
			time.Sleep(5 * time.Millisecond)
		}
	}
	return r.recRecorder.Record(ctx, ev)
}

// TestTakeover_AHandBackRecordsAfterTheTakeOver: a hand back that commits while the take over is still writing its
// rows waits for them, so the trail reads begin, pause, one resume, close.
func TestTakeover_AHandBackRecordsAfterTheTakeOver(t *testing.T) {
	f := newTakeoverFixture(t, true)
	f.srv.cfg.Audit = lateBeginRecorder{f.audit}
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalPending, "")
	handedBack := make(chan int, 1)
	f.srv.cfg.Approvals = handBackOnAnotherReplica{f.aap, func() {
		handedBack <- doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, "").Code
	}}
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", f.owner, ""); w.Code != http.StatusOK {
		t.Fatalf("take over: %d %s", w.Code, w.Body.String())
	}
	if code := <-handedBack; code != http.StatusOK {
		t.Fatalf("hand back = %d, want 200", code)
	}
	var got []string
	for _, row := range takeoverRows(t, f.audit) {
		got = append(got, strings.SplitN(row[0], "/", 2)[0])
	}
	if want := []string{"takeover.begin", "recording.pause", "recording.resume", "takeover.close"}; !slices.Equal(got, want) {
		t.Fatalf("rows = %v, want %v", got, want)
	}
}

// slowSlotLocker gives a take over's turn a lock connection only after slot, then finds the lock held for as long as
// it may wait, as the Postgres locker does under both kinds of load. cut is set when the caller's context ended that
// wait before the lock's own did.
type slowSlotLocker struct {
	db.Locker
	slot time.Duration
	cut  bool
}

func (l *slowSlotLocker) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k.Class != db.TakeoverLockClass {
		return l.Locker.Lock(ctx, k, wait)
	}
	time.Sleep(l.slot)
	select {
	case <-ctx.Done():
		l.cut = true
	case <-time.After(wait):
	}
	return ctx, nil, db.ErrLockBusy
}

// TestTakeover_AHandBackWaitsOnceForItsTurn: a hand back waits takeoverTurnWait in all, for a lock connection and for
// the lock together, then goes on without its turn and records its rows.
func TestTakeover_AHandBackWaitsOnceForItsTurn(t *testing.T) {
	was := takeoverTurnWait
	takeoverTurnWait = 400 * time.Millisecond
	t.Cleanup(func() { takeoverTurnWait = was })
	f := newTakeoverFixture(t, true)
	l := &slowSlotLocker{Locker: db.NewLocalLocker(), slot: 200 * time.Millisecond}
	f.srv.locks.override = l
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalApproved, takeoverOwnerSub)
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, ""); w.Code != http.StatusOK {
		t.Fatalf("hand back: %d %s", w.Code, w.Body.String())
	}
	if !l.cut {
		t.Fatal("the wait for the lock did not count the wait for its connection")
	}
	if rows := takeoverRows(t, f.audit); len(rows) != 2 || !strings.HasPrefix(rows[1][0], "takeover.close/") {
		t.Fatalf("rows = %v, want recording.resume then takeover.close", rows)
	}
}

// slowReleaseLocker gives a take over's turn at once and takes its time to take it back: until free is closed, or two
// seconds, which late notes.
type slowReleaseLocker struct {
	db.Locker
	free chan struct{}
	late atomic.Bool
}

func (l *slowReleaseLocker) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k.Class != db.TakeoverLockClass {
		return l.Locker.Lock(ctx, k, wait)
	}
	return ctx, func() {
		select {
		case <-l.free:
		case <-time.After(2 * time.Second):
			l.late.Store(true)
		}
	}, nil
}

// TestTakeover_AHandBackDoesNotWaitToGiveItsTurnBack: the recording resumes and the hand back answers while its turn
// is still being given back.
func TestTakeover_AHandBackDoesNotWaitToGiveItsTurnBack(t *testing.T) {
	f := newTakeoverFixture(t, true)
	l := &slowReleaseLocker{Locker: db.NewLocalLocker(), free: make(chan struct{})}
	f.srv.locks.override = l
	id := f.seed(types.ApprovalHumanTakeover, types.ApprovalApproved, takeoverOwnerSub)
	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", f.owner, "")
	close(l.free)
	f.srv.bg.Wait()
	if w.Code != http.StatusOK || l.late.Load() {
		t.Fatalf("hand back: %d, waited for its turn's end %v; want 200 and no wait", w.Code, l.late.Load())
	}
}
