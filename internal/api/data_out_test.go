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
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func dataOutPtr(r types.TransferRule) *types.TransferRule { return &r }

// withDataOut sets the data_out rule the run's recorded envelope carries.
func (e *desktopFilesEnv) withDataOut(r types.TransferRule) *desktopFilesEnv {
	e.srv.cfg.Store.(*envelopeStore).spec.DataOut = r
	return e
}

func (e *desktopFilesEnv) withoutDesktop() *desktopFilesEnv {
	e.srv.cfg.Store.(*envelopeStore).spec.UIApps = nil
	return e
}

// TestDataOutBoundarySealsRunAtRevive: the seal makes a run's data_out the stricter of its own and each outer
// layer's, records the layer that decided it, and an unread boundary or restriction seals it to blocked with
// every push refused.
func TestDataOutBoundarySealsRunAtRevive(t *testing.T) {
	boundary := sealLayer{rec: boundaryProvenance, dataOut: dataOutPtr(types.TransferBlocked), denyAllPushes: true}
	spec := types.RunPolicySpec{DataOut: types.TransferReview}
	decided := sealPolicy(&spec, []sealLayer{boundary})
	if spec.DataOut != types.TransferBlocked || len(decided) != 1 || decided[0].knob != "data_out" || decided[0].layer != boundaryProvenance {
		t.Fatalf("sealed to %q, decisions %+v; want blocked, decided by the boundary", spec.DataOut, decided)
	}
	spec = types.RunPolicySpec{DataOut: types.TransferBlocked}
	if decided := sealPolicy(&spec, []sealLayer{{rec: boundaryProvenance, dataOut: dataOutPtr(types.TransferReview)}}); spec.DataOut != types.TransferBlocked || len(decided) != 0 {
		t.Errorf("a looser layer changed a blocked run to %q, decisions %+v", spec.DataOut, decided)
	}
	spec = types.RunPolicySpec{}
	sealPolicy(&spec, []sealLayer{{rec: boundaryProvenance, dataOut: dataOutPtr(types.TransferAllowed)}})
	if spec.DataOut != "" {
		t.Errorf("an allowed layer wrote %q over an unset rule", spec.DataOut)
	}

	r := types.Restriction{Spec: types.RestrictionSpec{DataOut: dataOutPtr(types.TransferBlocked)}}
	if l := restrictionSealLayer(r); l.dataOut == nil || *l.dataOut != types.TransferBlocked || !l.denyAllPushes {
		t.Errorf("a blocked restriction's layer = %+v, want blocked and denyAllPushes", l)
	}
	r.Spec.DataOut = dataOutPtr(types.TransferReview)
	if l := restrictionSealLayer(r); l.dataOut == nil || *l.dataOut != types.TransferReview || l.denyAllPushes {
		t.Errorf("a review restriction's layer = %+v, want review and no push refusal", l)
	}
}

// TestDataOutFilesPanelReviewOnRunWithoutDesktop: under review a run with no desktop lists ~/Transfers, holds
// each download for a review, and refuses an upload.
func TestDataOutFilesPanelReviewOnRunWithoutDesktop(t *testing.T) {
	e := newDesktopFilesEnv(t, nil).withoutDesktop().withDataOut(types.TransferReview)
	w := doSSO(t, e.srv, http.MethodGet, e.path(""), e.ses["owner"], "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `{"name":"agent-report.csv","bytes":17}`) {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	w = doSSO(t, e.srv, http.MethodGet, e.path("agent-report.csv"), e.ses["owner"], "")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), reasonDesktopReviewRequired) || strings.Contains(w.Body.String(), "agent,wrote") {
		t.Fatalf("download without an approval: %d %s", w.Code, w.Body.String())
	}
	w = doSSO(t, e.srv, http.MethodPut, e.path("in.txt"), e.ses["owner"], "x")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), reasonDesktopTransferBlocked) {
		t.Fatalf("upload: %d %s, want the blocked refusal", w.Code, w.Body.String())
	}
}

// TestDataOutFilesPanelAllowedRunWithoutDesktopStill409: with the rule absent or allowed, a run with no
// desktop is refused as before.
func TestDataOutFilesPanelAllowedRunWithoutDesktopStill409(t *testing.T) {
	for _, rule := range []types.TransferRule{"", types.TransferAllowed, types.TransferBlocked} {
		e := newDesktopFilesEnv(t, nil).withoutDesktop().withDataOut(rule)
		w := doSSO(t, e.srv, http.MethodGet, e.path(""), e.ses["owner"], "")
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonDesktopTransferUnavailable) {
			t.Errorf("data_out %q: %d %s, want 409 %s", rule, w.Code, w.Body.String(), reasonDesktopTransferUnavailable)
		}
	}
}

// TestDataOutFilesPanelBlockedRefusesEveryDownload: blocked refuses the download even where the run's own
// desktop rules allow it.
func TestDataOutFilesPanelBlockedRefusesEveryDownload(t *testing.T) {
	e := newDesktopFilesEnv(t, &types.DesktopControls{Download: types.TransferAllowed}).withDataOut(types.TransferBlocked)
	w := doSSO(t, e.srv, http.MethodGet, e.path("agent-report.csv"), e.ses["owner"], "")
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), reasonDesktopTransferBlocked) || strings.Contains(w.Body.String(), "agent,wrote") {
		t.Fatalf("download under blocked: %d %s", w.Code, w.Body.String())
	}
	if rows := e.transferRows("download"); len(rows) != 1 || rows[0].Outcome != "denied" {
		t.Fatalf("the refused download is audited once as desktop.file.transfer: %+v", rows)
	}
}

// TestDataOutClipboardCopyOutBlockedUnderReview: the rules the desktop relay builds its filter from have copy
// out off under review and blocked, and are untouched with the rule absent.
func TestDataOutClipboardCopyOutBlockedUnderReview(t *testing.T) {
	for _, tc := range []struct {
		rule    types.TransferRule
		copyOut types.TransferRule
	}{{"", types.TransferAllowed}, {types.TransferAllowed, types.TransferAllowed}, {types.TransferReview, types.TransferBlocked}, {types.TransferBlocked, types.TransferBlocked}} {
		e := newDesktopFilesEnv(t, &types.DesktopControls{CopyOut: types.TransferAllowed}).withDataOut(tc.rule)
		_, rules, rule, err := e.srv.runDesktopPolicy(context.Background(), e.run.ID)
		if err != nil || rules.CopyOut != tc.copyOut || rules.PasteIn != types.TransferAllowed || rule != tc.rule.DataOut() {
			t.Errorf("data_out %q: rules %+v, rule %q, err %v; want copy out %q, paste in allowed", tc.rule, rules, rule, err, tc.copyOut)
		}
	}
}

// TestDataOutFilesPanelReviewUnavailableOnAMachineWithoutExecStreams: a runner with no exec stream answers
// 409 data_out_review_unavailable at the list.
func TestDataOutFilesPanelReviewUnavailableOnAMachineWithoutExecStreams(t *testing.T) {
	e := newDesktopFilesEnv(t, nil).withoutDesktop().withDataOut(types.TransferReview)
	e.srv.cfg.Runner = &sshFakeRunner{}
	w := doSSO(t, e.srv, http.MethodGet, e.path(""), e.ses["owner"], "")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonDataOutReviewUnavailable) {
		t.Fatalf("list on a machine with no exec stream: %d %s", w.Code, w.Body.String())
	}
}

func dataOutRunOutput(t *testing.T, rule types.TransferRule, readErr error) (*Server, uuid.UUID) {
	t.Helper()
	srv, _, seed := runOutputServer(t)
	srv.cfg.Store = &envelopeStore{Store: srv.cfg.Store, spec: types.RunPolicySpec{DataOut: rule}, readErr: readErr}
	return srv, seed(types.AgentRun{State: types.RunCompleted})
}

// TestDataOutRunOutputSecurityOnly: under review or blocked the owner is refused and audited, and a security
// admin is let through to the output's own answers.
func TestDataOutRunOutputSecurityOnly(t *testing.T) {
	for _, rule := range []types.TransferRule{types.TransferReview, types.TransferBlocked} {
		srv, id := dataOutRunOutput(t, rule, nil)
		code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t))
		if code != http.StatusForbidden || refusal.Reason != reasonDataOutBlocked {
			t.Errorf("%s: owner = %d %q, want 403 %s", rule, code, refusal.Reason, reasonDataOutBlocked)
		}
		code, _, refusal = getRunOutput(t, srv, id, "", ssoSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin))
		if code == http.StatusForbidden && refusal.Reason == reasonDataOutBlocked {
			t.Errorf("%s: a security admin was refused by the rule", rule)
		}
	}
}

// dataOutRecording is a stopped run owned by owner, with a stored cast and an envelope store that carries
// rule (or fails to read with readErr), and the path of its replay.
func dataOutRecording(t *testing.T, owner string, rule types.TransferRule, readErr error) (*Server, uuid.UUID, string) {
	t.Helper()
	srv, ast, _, rs := newAuthzMatrixServer(t)
	srv.cfg.Store = &envelopeStore{Store: srv.cfg.Store, spec: types.RunPolicySpec{DataOut: rule}, readErr: readErr}
	id := uuid.New()
	ast.mu.Lock()
	ast.runs[id] = types.AgentRun{ID: id, CreatedBy: owner, State: types.RunStopped, Agent: "claude-code"}
	ast.mu.Unlock()
	if err := rs.SaveCast(context.Background(), id.String(), strings.NewReader(`{"version":2}`+"\n")); err != nil {
		t.Fatal(err)
	}
	return srv, id, "/api/v1/runs/" + id.String() + "/recording/" + id.String()
}

func dataOutRefusal(t *testing.T, w *httptest.ResponseRecorder) errorBody {
	t.Helper()
	var refusal errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &refusal); err != nil {
		t.Fatalf("decode %d body %q: %v", w.Code, w.Body, err)
	}
	return refusal
}

// TestDataOutRecordingOwnerRefused: the owner's replay is a 403 data_out_blocked with the recording's sentence
// and the audit row; a super admin's replay is served and audited as recording.read.
func TestDataOutRecordingOwnerRefused(t *testing.T) {
	for _, rule := range []types.TransferRule{types.TransferReview, types.TransferBlocked} {
		srv, id, path := dataOutRecording(t, "sub-member", rule, nil)
		rec := srv.cfg.Audit.(*recRecorder)
		w := doSSO(t, srv, http.MethodGet, path, outputOwnerCookie(t), "")
		if w.Code != http.StatusForbidden {
			t.Fatalf("%s: owner replay = %d %s, want 403", rule, w.Code, w.Body.String())
		}
		if refusal := dataOutRefusal(t, w); refusal.Reason != reasonDataOutBlocked || refusal.Error != dataOutRecordingMsg {
			t.Errorf("%s: owner replay = %q %q, want %s and %q", rule, refusal.Reason, refusal.Error, reasonDataOutBlocked, dataOutRecordingMsg)
		}
		if ev := findAudit(rec.snapshot(), id, "run.data_out.deny", "denied"); ev == nil || !strings.Contains(string(ev.Data), `"path":"recording"`) {
			t.Errorf("%s: no run.data_out.deny row for the recording: %+v", rule, ev)
		}
		if w := doSSO(t, srv, http.MethodGet, path, ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin), ""); w.Code != http.StatusOK {
			t.Fatalf("%s: super admin replay = %d %s, want 200", rule, w.Code, w.Body.String())
		}
		if ev := findAudit(rec.snapshot(), id, auditRecordingRead, "success"); ev == nil {
			t.Errorf("%s: the operator's replay was not audited as recording.read", rule)
		}
	}
}

// TestDataOutRecordingUnreadable: a rule that cannot be read refuses the owner's replay with 503.
func TestDataOutRecordingUnreadable(t *testing.T) {
	srv, _, path := dataOutRecording(t, "sub-member", "", errors.New("audit store unavailable"))
	w := doSSO(t, srv, http.MethodGet, path, outputOwnerCookie(t), "")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("owner replay with an unreadable rule = %d %s, want 503", w.Code, w.Body.String())
	}
	if refusal := dataOutRefusal(t, w); refusal.Reason != reasonDataOutUnreadable || refusal.Error != dataOutUnreadableMsg {
		t.Errorf("owner replay = %q %q, want %s and %q", refusal.Reason, refusal.Error, reasonDataOutUnreadable, dataOutUnreadableMsg)
	}
}

// TestDataOutRecordingForeignStill404: another member's run answers the plain 404 under every rule, with no
// reason and no data_out audit row, so the refusal tells nobody the run exists.
func TestDataOutRecordingForeignStill404(t *testing.T) {
	for _, rule := range []types.TransferRule{"", types.TransferReview, types.TransferBlocked} {
		srv, id, path := dataOutRecording(t, "sub-other", rule, nil)
		rec := srv.cfg.Audit.(*recRecorder)
		w := doSSO(t, srv, http.MethodGet, path, outputOwnerCookie(t), "")
		if w.Code != http.StatusNotFound {
			t.Fatalf("%q: foreign replay = %d %s, want 404", rule, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "data_out") {
			t.Errorf("%q: foreign replay body %q names data_out", rule, w.Body.String())
		}
		if ev := findAudit(rec.snapshot(), id, "run.data_out.deny", "denied"); ev != nil {
			t.Errorf("%q: a foreign replay wrote a data_out row: %+v", rule, ev)
		}
	}
}

// TestDataOutUnreadableFailsClosed: a rule that cannot be read refuses the output with 503.
func TestDataOutUnreadableFailsClosed(t *testing.T) {
	srv, id := dataOutRunOutput(t, "", errors.New("audit store unavailable"))
	code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t))
	if code != http.StatusServiceUnavailable || refusal.Reason != reasonDataOutUnreadable {
		t.Errorf("output with an unreadable rule = %d %q, want 503 %s", code, refusal.Reason, reasonDataOutUnreadable)
	}
}

// TestDataOutAbsentChangesNothing: with the rule absent, the owner's output and replay answer as before.
func TestDataOutAbsentChangesNothing(t *testing.T) {
	srv, id := dataOutRunOutput(t, "", nil)
	if code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); code == http.StatusForbidden || code == http.StatusServiceUnavailable {
		t.Errorf("output with no data_out rule = %d %q, want the output's own answer", code, refusal.Reason)
	}
	for _, rule := range []types.TransferRule{"", types.TransferAllowed} {
		e := newDesktopFilesEnv(t, &types.DesktopControls{Download: types.TransferAllowed}).withDataOut(rule)
		if w := doSSO(t, e.srv, http.MethodGet, e.path("agent-report.csv"), e.ses["owner"], ""); w.Code != http.StatusOK {
			t.Errorf("download with data_out %q = %d, want 200", rule, w.Code)
		}
	}
}

// TestDataOutWebAppRefusedDesktopOpen: under review a web app other than the desktop is refused with an audit
// row, and the desktop is not.
func TestDataOutWebAppRefusedDesktopOpen(t *testing.T) {
	h := newUIHarness(t, okBackend())
	h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{DataOut: types.TransferReview})
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+h.run.ID.String()+"/ui/code/session", nil)
	if h.srv.refuseAppDataOut(w, r, h.run, "code") != true || w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), reasonDataOutBlocked) {
		t.Fatalf("a web app under review: refused %d %s", w.Code, w.Body.String())
	}
	if rows := h.audit.auditRows("run.data_out.deny", "denied"); len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"path":"app"`) {
		t.Errorf("run.data_out.deny rows = %+v, want one for the app", rows)
	}
	for _, app := range []string{"novnc", desktopSigninApp} {
		w = httptest.NewRecorder()
		if h.srv.refuseAppDataOut(w, r, h.run, app) {
			t.Errorf("the desktop %q was refused under review", app)
		}
	}
}

// TestDataOutComputerFolderBothRefused: a computer folder that syncs back is refused at create (422) under
// review or blocked, and copy in is not.
func TestDataOutComputerFolderBothRefused(t *testing.T) {
	runner := uuid.New()
	for _, tc := range []struct {
		rule      types.TransferRule
		direction string
		refused   bool
	}{
		{types.TransferReview, types.ComputerFolderBoth, true},
		{types.TransferBlocked, types.ComputerFolderBoth, true},
		{types.TransferReview, types.ComputerFolderIn, false},
		{"", types.ComputerFolderBoth, false},
		{types.TransferAllowed, types.ComputerFolderBoth, false},
	} {
		w := httptest.NewRecorder()
		f := &runFold{w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil), spec: types.RunPolicySpec{DataOut: tc.rule},
			req: &createRunRequest{LocalFolder: &types.RunLocalFolder{RunnerID: &runner, Direction: tc.direction}}}
		got := !(&Server{}).stepComputerFolderDataOut(f, nil)
		if got != tc.refused || (got && (w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), reasonComputerFolderDataOut))) {
			t.Errorf("data_out %q, direction %q: refused %v (%d %s), want %v", tc.rule, tc.direction, got, w.Code, w.Body.String(), tc.refused)
		}
	}
}

// TestDataOutBringBackRefused: the person's bring-back is refused 403 with an audit row under review, and the
// run's end skips the automatic one.
func TestDataOutBringBackRefused(t *testing.T) {
	s, cs, audit, run, _, _ := bringBackFixture(t)
	s.cfg.Store = dataOutFolderStore{refStore: s.cfg.Store.(refStore), spec: types.RunPolicySpec{DataOut: types.TransferReview}}
	res := bringBack(t, s, bringBackOwnerSession(t), run)
	if res.code != http.StatusForbidden || res.reason() != reasonDataOutBlocked {
		t.Fatalf("bring-back under review = %d %s, want 403 %s", res.code, res.body, reasonDataOutBlocked)
	}
	if ev := findAudit(audit.snapshot(), run.ID, "run.data_out.deny", "denied"); ev == nil || !strings.Contains(string(ev.Data), `"path":"computer_folder"`) {
		t.Errorf("no run.data_out.deny row for the folder: %+v", ev)
	}
	if s.bringComputerFolderBack(context.Background(), run.ID, "sbx") {
		t.Error("the run's end brought the folder back under review")
	}
	if cs.status.Back != nil {
		t.Errorf("a pass back ran: %+v", cs.status.Back)
	}
}

// dataOutFolderStore is a computer-folder store whose run records a policy envelope with spec. It keeps the
// run row's data_out rule (store.RunDataOuts): row is that rule, nil for a run from before the column.
type dataOutFolderStore struct {
	refStore
	spec       types.RunPolicySpec
	readErr    error // every read fails with it
	noEnvelope bool  // the run's log holds no envelope
	row        *types.TransferRule
}

func (s dataOutFolderStore) QueryAuditEvents(_ context.Context, runID uuid.UUID, _ int) ([]types.AuditEvent, error) {
	if s.readErr != nil || s.noEnvelope {
		return nil, s.readErr
	}
	data, _ := json.Marshal(s.spec)
	return []types.AuditEvent{{ID: uuid.New(), RunID: &runID, Action: "run.policy.resolve", Outcome: "success", Data: data}}, nil
}

func (s dataOutFolderStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.refStore.GetRun(ctx, id)
	if s.row != nil {
		run.DataOut = s.row
	}
	return run, err
}

func (dataOutFolderStore) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

// dataOutRowStore is a store that keeps the run row's data_out rule (store.RunDataOuts): every run it reads
// carries row, nil for a run from before the column.
type dataOutRowStore struct {
	store.Store
	row *types.TransferRule
}

func (s *dataOutRowStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.Store.GetRun(ctx, id)
	run.DataOut = s.row
	return run, err
}

func (*dataOutRowStore) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

// dataOutDoors asks the three doors the rule closes: the owner's output read, a web app other than the desktop,
// and the owner's computer-folder bring-back. env is the recorded envelope's rule, nil for a run whose policy
// rows retention pruned; row is the run row's rule, nil for a run from before the column; keeps is whether the
// store keeps the column. It returns whether each door was refused by the rule.
func dataOutDoors(t *testing.T, env, row *types.TransferRule, keeps bool) (output, app, folder bool) {
	t.Helper()
	spec := types.RunPolicySpec{}
	if env != nil {
		spec.DataOut = *env
	}
	wrap := func(st store.Store) store.Store {
		if keeps {
			return &dataOutRowStore{Store: st, row: row}
		}
		return st
	}

	srv, _, seed := runOutputServer(t)
	srv.cfg.Store = wrap(&envelopeStore{Store: srv.cfg.Store, spec: spec, noEnvelope: env == nil})
	id := seed(types.AgentRun{State: types.RunCompleted})
	code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t))
	output = code == http.StatusForbidden && refusal.Reason == reasonDataOutBlocked

	h := newUIHarness(t, okBackend())
	h.srv.cfg.Store = wrap(&envelopeStore{Store: h.srv.cfg.Store, spec: spec, noEnvelope: env == nil})
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+h.run.ID.String()+"/ui/code/session", nil)
	w := httptest.NewRecorder()
	app = h.srv.refuseAppDataOut(w, r, h.run, "code") && w.Code == http.StatusForbidden

	if keeps {
		s, _, _, run, _, _ := bringBackFixture(t)
		s.cfg.Store = dataOutFolderStore{refStore: s.cfg.Store.(refStore), spec: spec, noEnvelope: env == nil, row: row}
		folder = bringBack(t, s, bringBackOwnerSession(t), run).reason() == reasonDataOutBlocked
	}
	return output, app, folder
}

// TestDataOutRunRowRuleOutlivesRetention: the run row keeps the data_out rule, so a run whose policy rows
// retention pruned keeps it on output, web apps and the bring-back (review and blocked refuse, allowed opens),
// and the row wins over an envelope that says otherwise. A run with no rule on its row reads its envelope. A
// store that keeps no column reads the envelope alone, as before.
func TestDataOutRunRowRuleOutlivesRetention(t *testing.T) {
	rule := func(r types.TransferRule) *types.TransferRule { return &r }
	allowed, review, blocked := rule(types.TransferAllowed), rule(types.TransferReview), rule(types.TransferBlocked)
	for _, tc := range []struct {
		name     string
		env, row *types.TransferRule
		keeps    bool
		refused  bool
	}{
		{"row blocked, envelope pruned", nil, blocked, true, true},
		{"row review, envelope pruned", nil, review, true, true},
		{"row allowed, envelope pruned", nil, allowed, true, false},
		{"row blocked, envelope allowed", allowed, blocked, true, true},
		{"no row, envelope blocked", blocked, nil, true, true},
		{"no row, envelope review", review, nil, true, true},
		{"no row, envelope allowed", allowed, nil, true, false},
		{"no column, envelope pruned", nil, nil, false, false},
		{"no column, envelope blocked", blocked, nil, false, true},
	} {
		output, app, folder := dataOutDoors(t, tc.env, tc.row, tc.keeps)
		if output != tc.refused || app != tc.refused {
			t.Errorf("%s: output refused %v, web app refused %v, want %v", tc.name, output, app, tc.refused)
		}
		if tc.keeps && folder != tc.refused {
			t.Errorf("%s: bring-back refused %v, want %v", tc.name, folder, tc.refused)
		}
	}
}

// TestDataOutRunNeverStampedReadsAllowed: a run whose row and audit log hold no rule, on a store that keeps the
// column, and that has not reached a sandbox, never reached dispatch's stamp, which writes the row before any
// sandbox exists: it is queued or building, or it failed or was killed with no sandbox ref and no policy digest,
// which dispatch records just before the stamp. It holds no content, so it reads as allowed, as a run with no
// recorded policy always has, and an ended one's output door does not answer data_out_unreadable.
func TestDataOutRunNeverStampedReadsAllowed(t *testing.T) {
	for _, state := range []types.RunState{types.RunQueued, types.RunPending, types.RunFailed, types.RunKilled} {
		srv, _, seed := runOutputServer(t)
		srv.cfg.Store = &dataOutRowStore{Store: &envelopeStore{Store: srv.cfg.Store, noEnvelope: true}}
		id := seed(types.AgentRun{State: state})
		if rule, found, err := srv.runDataOutRule(context.Background(), id); err != nil || found || rule != types.TransferAllowed {
			t.Errorf("a %s run's rule = %q found %v err %v, want allowed, not found, no error", state, rule, found, err)
		}
		if !state.IsTerminal() {
			continue
		}
		if code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); refusal.Reason == reasonDataOutUnreadable {
			t.Errorf("a %s run's output read = %d %q, want no %s", state, code, refusal.Reason, reasonDataOutUnreadable)
		}
	}
}

// TestDataOutDispatchedRunWithoutARuleIsUnreadable: a run that reached a sandbox (a recorded sandbox ref, a state
// past dispatch, or a failed or killed run whose terminal tail cleared its ref but which holds the policy digest
// dispatch records) and holds no rule on its row or in its log has lost what said what it enforced, so its rule
// is unreadable: the content doors answer 503 and none opens it.
func TestDataOutDispatchedRunWithoutARuleIsUnreadable(t *testing.T) {
	for name, run := range map[string]types.AgentRun{
		"a failed run with a sandbox ref":       {State: types.RunFailed, SandboxRef: "sbx-1"},
		"a failed run with a digest and no ref": {State: types.RunFailed, PolicyDigest: "d1"},
		"a killed run with a digest and no ref": {State: types.RunKilled, PolicyDigest: "d1"},
		"a running run":                         {State: types.RunRunning},
		"a completed run":                       {State: types.RunCompleted},
	} {
		t.Run(name, func(t *testing.T) {
			srv, _, seed := runOutputServer(t)
			srv.cfg.Store = &dataOutRowStore{Store: &envelopeStore{Store: srv.cfg.Store, noEnvelope: true}}
			id := seed(run)
			if rule, found, err := srv.runDataOutRule(context.Background(), id); !errors.Is(err, errDataOutGenerationUnread) || found || rule != types.TransferAllowed {
				t.Errorf("rule = %q found %v err %v, want errDataOutGenerationUnread", rule, found, err)
			}
			if !run.State.IsTerminal() {
				return
			}
			if code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); code != http.StatusServiceUnavailable || refusal.Reason != reasonDataOutUnreadable {
				t.Errorf("output read = %d %q, want 503 %s", code, refusal.Reason, reasonDataOutUnreadable)
			}
		})
	}
}

// dataOutKeepStore is dispatchTestStore with the agent_runs.data_out column. Each raise records the rule it
// asked for and how many run.policy.resolve rows rec held for the run then; raiseErr fails every raise.
type dataOutKeepStore struct {
	*dispatchTestStore
	rec      *recRecorder
	raiseErr error
	mu       sync.Mutex
	raised   []types.TransferRule
	resolved []int
}

var _ store.RunDataOuts = (*dataOutKeepStore)(nil)

func (s *dataOutKeepStore) RaiseRunDataOut(_ context.Context, id uuid.UUID, rule types.TransferRule) error {
	n := 0
	for _, ev := range s.rec.snapshot() {
		if ev.Action == "run.policy.resolve" && ev.RunID != nil && *ev.RunID == id {
			n++
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.raised, s.resolved = append(s.raised, rule), append(s.resolved, n)
	return s.raiseErr
}

// TestDispatchStoresDataOutBeforeTheResolveRow: dispatch stores the sealed data_out rule on the run's row before
// it writes run.policy.resolve, so a run with a resolve row always has its rule on the row. A row that cannot
// be written fails the run before the resolve row and before any sandbox is created.
func TestDispatchStoresDataOutBeforeTheResolveRow(t *testing.T) {
	for _, raiseErr := range []error{nil, errors.New("data_out column unavailable")} {
		rn := &killRaceRunner{fakeRunner: &fakeRunner{}}
		srv, st, rec, run := dispatchTeardownFixture(t, rn, types.RunPending)
		ks := &dataOutKeepStore{dispatchTestStore: st, rec: rec, raiseErr: raiseErr}
		srv.cfg.Store = ks
		srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
			RunToken: "run-token", Image: "wardyn/claude-code:latest",
			Policy: types.RunPolicySpec{MinConfinementClass: types.CC1, AllowedDomains: []string{"api.example.com"}, DataOut: types.TransferBlocked},
		})
		ks.mu.Lock()
		raised, resolved := ks.raised, ks.resolved
		ks.mu.Unlock()
		if len(raised) != 1 || raised[0] != types.TransferBlocked || resolved[0] != 0 {
			t.Fatalf("raise err %v: raises %v with %v resolve rows already written; want one raise to blocked before any", raiseErr, raised, resolved)
		}
		row := findAudit(rec.snapshot(), run.ID, "run.policy.resolve", "success")
		rn.fakeRunner.mu.Lock()
		creates := rn.createCalls
		rn.fakeRunner.mu.Unlock()
		got, _ := st.GetRun(context.Background(), run.ID)
		if raiseErr == nil && row == nil {
			t.Errorf("the rule was stored but no run.policy.resolve row followed")
		}
		if raiseErr != nil && (row != nil || creates != 0 || got.State != types.RunFailed) {
			t.Errorf("a failed raise: resolve row %v, creates %d, state %s; want no row, no create, FAILED", row != nil, creates, got.State)
		}
	}
}

// TestDataOutReadErrorIs503: a store that cannot answer refuses output, web apps and the bring-back with 503
// data_out_unreadable.
func TestDataOutReadErrorIs503(t *testing.T) {
	readErr := errors.New("audit store unavailable")

	srv, id := dataOutRunOutput(t, types.TransferBlocked, readErr)
	if code, _, refusal := getRunOutput(t, srv, id, "", outputOwnerCookie(t)); code != http.StatusServiceUnavailable || refusal.Reason != reasonDataOutUnreadable {
		t.Errorf("output with a read error = %d %q, want 503 %s", code, refusal.Reason, reasonDataOutUnreadable)
	}

	h := newUIHarness(t, okBackend())
	h.srv.cfg.Store = &envelopeStore{Store: h.srv.cfg.Store, readErr: readErr}
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+h.run.ID.String()+"/ui/code/session", nil)
	w := httptest.NewRecorder()
	if !h.srv.refuseAppDataOut(w, r, h.run, "code") || w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), reasonDataOutUnreadable) {
		t.Errorf("a web app with a read error: %d %s, want 503 %s", w.Code, w.Body.String(), reasonDataOutUnreadable)
	}

	s, _, _, run, _, _ := bringBackFixture(t)
	s.cfg.Store = dataOutFolderStore{refStore: s.cfg.Store.(refStore), readErr: readErr}
	if res := bringBack(t, s, bringBackOwnerSession(t), run); res.code != http.StatusServiceUnavailable || res.reason() != reasonDataOutUnreadable {
		t.Errorf("bring-back with a read error = %d %s, want 503 %s", res.code, res.body, reasonDataOutUnreadable)
	}
}

// TestDataOutRevivedProxyConfigCarriesNoRule: a revive seals data_out into the run's policy, but the bytes it
// hands the new proxy leave the key off, so a previous release's proxy still loads them, and the caller's
// policy keeps the rule for the generation the doors read.
func TestDataOutRevivedProxyConfigCarriesNoRule(t *testing.T) {
	// The fields a proxy needs to load at all: encodeRevivedConfig loads the bytes before it answers.
	cfg := &proxy.Config{RunID: uuid.New(), RunToken: "tok", ControlPlaneURL: "https://wardynd:8443",
		ControlPlaneCAPEM: string(testHopCA(t).CertPEM)}
	cfg.Policy.DataOut, cfg.Policy.Recording = types.TransferBlocked, types.RecordingTerminal
	b, rerr := encodeRevivedConfig(context.Background(), cfg)
	if rerr != nil {
		t.Fatalf("encode: %+v", rerr)
	}
	if strings.Contains(string(b), "data_out") || strings.Contains(string(b), `"recording"`) {
		t.Errorf("the revived proxy config carries data_out or recording: %s", b)
	}
	if bad := refusedByPreviousProxy(t, b); bad != "" {
		t.Errorf("a previous release's proxy refuses %q in the revived config", bad)
	}
	if cfg.Policy.DataOut != types.TransferBlocked || cfg.Policy.Recording != types.RecordingTerminal {
		t.Errorf("encoding blanked the caller's rules: %q %q", cfg.Policy.DataOut, cfg.Policy.Recording)
	}
}

// TestDataOutReviveKeepsTheRunsOwnRules: the stored proxy config leaves data_out and recording off, so a
// revive starts them from the policy the run is recorded under: the new generation row keeps them, and the
// config handed to the new proxy does not. A recorded policy that cannot be read refuses the revive.
func TestDataOutReviveKeepsTheRunsOwnRules(t *testing.T) {
	f, gs, _ := newGenerationFixture(t)
	runID := f.run.ID
	data, _ := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: types.TransferBlocked, Recording: types.RecordingScreenActions}})
	gs.recorded = []types.AuditEvent{{ID: uuid.New(), RunID: &runID, Action: "run.policy.resolve", Outcome: "success", Data: data}}
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive: code %d, want 200", code)
	}
	gens := f.audit.eventsFor(runID, "run.policy.generation")
	if len(gens) != 1 {
		t.Fatalf("run.policy.generation rows = %d, want 1", len(gens))
	}
	var rec struct {
		Policy types.RunPolicySpec `json:"policy"`
	}
	if err := json.Unmarshal(gens[0].Data, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Policy.DataOut != types.TransferBlocked || rec.Policy.Recording != types.RecordingScreenActions {
		t.Errorf("the new generation holds data_out %q and recording %q, want blocked and screen_actions", rec.Policy.DataOut, rec.Policy.Recording)
	}
	if raw := f.rr.replaced[0]; strings.Contains(string(raw), "data_out") || strings.Contains(string(raw), `"recording"`) {
		t.Errorf("the new proxy's config carries data_out or recording: %s", raw)
	}

	f, gs, _ = newGenerationFixture(t)
	gs.readErr = errors.New("audit store unavailable")
	if code := f.revive(t); code != http.StatusServiceUnavailable {
		t.Errorf("revive with an unreadable recorded policy: code %d, want 503", code)
	}
	if len(f.rr.replaced) != 0 || len(f.audit.eventsFor(f.run.ID, "run.policy.generation")) != 0 {
		t.Errorf("an unreadable recorded policy still replaced the proxy (%d) or wrote a generation", len(f.rr.replaced))
	}
}

// dataOutGenerationStore is the revive fixture's generation store with the agent_runs.data_out column: every
// run it reads carries row, nil for none.
type dataOutGenerationStore struct {
	*generationStore
	row *types.TransferRule
}

var _ store.RunDataOuts = (*dataOutGenerationStore)(nil)

func (s *dataOutGenerationStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.generationStore.GetRun(ctx, id)
	run.DataOut = s.row
	return run, err
}

func (*dataOutGenerationStore) RaiseRunDataOut(context.Context, uuid.UUID, types.TransferRule) error {
	return nil
}

// TestDataOutReviveCarriesTheStricterRule: on a store that keeps the column, a revive's new generation takes
// the stricter of the run row's data_out and the recorded policy's, and the recorded policy's recording. A run
// with neither carries blocked: it was dispatched, and its rule is unknown. A pruned recorded policy leaves
// the recording the stored config holds, which is none.
func TestDataOutReviveCarriesTheStricterRule(t *testing.T) {
	rule := func(r types.TransferRule) *types.TransferRule { return &r }
	allowed, review, blocked := rule(types.TransferAllowed), rule(types.TransferReview), rule(types.TransferBlocked)
	rec := types.RecordingScreenActions
	for _, tc := range []struct {
		name     string
		row, env *types.TransferRule
		want     types.TransferRule
		wantRec  types.RecordingLevel
	}{
		{"no row, envelope pruned", nil, nil, types.TransferBlocked, ""},
		{"no row, envelope allowed", nil, allowed, types.TransferAllowed, rec},
		{"no row, envelope review", nil, review, types.TransferReview, rec},
		{"row allowed, envelope pruned", allowed, nil, types.TransferAllowed, ""},
		{"row allowed, envelope allowed", allowed, allowed, types.TransferAllowed, rec},
		{"row allowed, envelope review", allowed, review, types.TransferReview, rec},
		{"row blocked, envelope pruned", blocked, nil, types.TransferBlocked, ""},
		{"row blocked, envelope allowed", blocked, allowed, types.TransferBlocked, rec},
		{"row blocked, envelope review", blocked, review, types.TransferBlocked, rec},
	} {
		f, gs, _ := newGenerationFixture(t)
		runID := f.run.ID
		if tc.env != nil {
			data, _ := json.Marshal(effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{DataOut: *tc.env, Recording: rec}})
			gs.recorded = []types.AuditEvent{{ID: uuid.New(), RunID: &runID, Action: "run.policy.resolve", Outcome: "success", Data: data}}
		}
		f.srv.cfg.Store = &dataOutGenerationStore{generationStore: gs, row: tc.row}
		if code := f.revive(t); code != http.StatusOK {
			t.Errorf("%s: revive code %d, want 200", tc.name, code)
			continue
		}
		gens := f.audit.eventsFor(runID, "run.policy.generation")
		if len(gens) != 1 {
			t.Errorf("%s: run.policy.generation rows = %d, want 1", tc.name, len(gens))
			continue
		}
		var got struct {
			Policy types.RunPolicySpec `json:"policy"`
		}
		if err := json.Unmarshal(gens[0].Data, &got); err != nil {
			t.Fatal(err)
		}
		if got.Policy.DataOut.DataOut() != tc.want || got.Policy.Recording != tc.wantRec {
			t.Errorf("%s: the new generation holds data_out %q and recording %q, want %q and %q",
				tc.name, got.Policy.DataOut, got.Policy.Recording, tc.want, tc.wantRec)
		}
	}
}
