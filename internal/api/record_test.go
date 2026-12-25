// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/recordmode"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// importStateFake implements store.Store's SetWorkspaceImportState by mutating
// a copy of the embedded workspace snapshot and recording the write. The
// scan/record test fakes below otherwise duplicated this method
// byte-for-byte, so they embed this instead.
type importStateFake struct {
	ws    types.Workspace
	state *types.Workspace // last SetWorkspaceImportState write (nil = untouched)
}

// SetWorkspaceImportState models the REAL store's fence: the write applies only
// while the import-step slot still holds expectedActive (SQL: active_run_id IS
// NOT DISTINCT FROM $4, so nil matches NULL). A guard miss returns the current
// row with applied=false and writes NOTHING — tests that assert a stale writer
// is refused depend on this, so keep it faithful to store.go.
func (s *importStateFake) SetWorkspaceImportState(_ context.Context, _ uuid.UUID, status types.WorkspaceStatus, active *uuid.UUID, expectedActive *uuid.UUID) (types.Workspace, bool, error) {
	cur := s.ws
	if s.state != nil {
		cur = *s.state // reflect any earlier applied write
	}
	if !samePtrUUID(cur.ActiveRunID, expectedActive) {
		return cur, false, nil
	}
	ws := cur
	ws.Status = status
	ws.ActiveRunID = active
	s.state = &ws
	return ws, true, nil
}

// samePtrUUID is IS NOT DISTINCT FROM for *uuid.UUID (nil == nil).
func samePtrUUID(a, b *uuid.UUID) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// recordStore fakes exactly the store surface the record lane touches.
type recordStore struct {
	unsupportedRunStore
	importStateFake
	run           types.AgentRun
	events        []types.AuditEvent
	grants        []types.CredentialGrant
	saved         json.RawMessage // current record_results blob (per-key upserts land here)
	claimedRun    *uuid.UUID      // last ClaimWorkspaceActiveRun run id
	clearedActive bool            // ClearWorkspaceActiveRun called
	// heartbeat backs LatestOrganisationAuditEvent — reconcileRecordRun's
	// ebpfGroundtruthCaveat call reads this to
	// stamp the sensor's coverage state onto the capture. nil (the default)
	// means "no heartbeat on record" (ErrNotFound), same as a host with no sensor.
	heartbeat *types.AuditEvent
	// mergeErr, when set, is what MergeWorkspaceRequirements returns instead
	// of applying `add` — the seam for a store error on the widening after
	// the promotion marker CAS already committed.
	mergeErr error
	site     types.SiteConfig
}

// GetSiteConfig backs the agent roster's launch-path read (agent_providers.go).
// The zero value is legacy open mode — no roster, nothing refused — which is the
// state every case in this file means.
func (s *recordStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return s.site, nil
}

// LatestOrganisationAuditEvent backs ebpfGroundtruthCaveat's heartbeat lookup.
// Every recordStore-based test now exercises this (reconcileRecordRun calls
// it unconditionally on every capture) — default to "no heartbeat on record" so
// the many existing tests that don't care about sensor health stay
// unaffected; a test that DOES sets s.heartbeat first.
func (s *recordStore) LatestOrganisationAuditEvent(context.Context, string, types.ActorType, string) (types.AuditEvent, error) {
	if s.heartbeat != nil {
		return *s.heartbeat, nil
	}
	return types.AuditEvent{}, store.ErrNotFound
}

// The heartbeat is also its sensor's node row, with counts that rose on it.
func (*recordStore) UpsertGroundtruthSensor(context.Context, store.GroundtruthSensor) error {
	return nil
}

func (s *recordStore) ListGroundtruthSensors(_ context.Context, since time.Time) ([]store.GroundtruthSensor, error) {
	if s.heartbeat == nil {
		return nil, nil
	}
	return beatAsNodeRow(*s.heartbeat, since), nil
}

func (s *recordStore) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	ws := s.ws
	if s.saved != nil {
		ws.RecordResults = s.saved
	}
	return ws, nil
}

// SetWorkspaceImportState resolves the otherwise-ambiguous selector between the
// embedded nil store.Store interface and importStateFake (both declare this
// method) by routing to importStateFake's shared implementation explicitly.
func (s *recordStore) SetWorkspaceImportState(ctx context.Context, id uuid.UUID, status types.WorkspaceStatus, active *uuid.UUID, expectedActive *uuid.UUID) (types.Workspace, bool, error) {
	return s.importStateFake.SetWorkspaceImportState(ctx, id, status, active, expectedActive)
}

// MergeWorkspaceRequirements mirrors the real scoped writer: atomic || into
// the overlay, guarded by the 256-key cap (ErrConflict past it).
func (s *recordStore) MergeWorkspaceRequirements(_ context.Context, _ uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, error) {
	if s.mergeErr != nil {
		return types.Workspace{}, s.mergeErr
	}
	if len(s.ws.Requirements) >= 256 {
		return types.Workspace{}, store.ErrConflict
	}
	if s.ws.Requirements == nil {
		s.ws.Requirements = map[string]types.WorkspaceRequirement{}
	}
	for k, v := range add {
		s.ws.Requirements[k] = v
	}
	return s.ws, nil
}

// PromoteWorkspaceEgress mirrors the store's one guarded statement (store.RecordPromoter): the requirements merge
// and the entry's egress_promoted marker land together, only while the entry is still `recorded` for runID and the
// merge stays within the 256-key cap. A miss changes nothing.
func (s *recordStore) PromoteWorkspaceEgress(_ context.Context, _ uuid.UUID, task string, runID uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, bool, error) {
	cur := s.saved
	if cur == nil {
		cur = s.ws.RecordResults
	}
	m := map[string]RecordTaskResult{}
	_ = json.Unmarshal(cur, &m)
	entry, ok := m[task]
	if !ok || entry.Status != recordStatusRecorded || entry.RunID != runID {
		ws := s.ws
		ws.RecordResults = cur
		return ws, false, nil
	}
	if s.mergeErr != nil {
		return types.Workspace{}, false, s.mergeErr
	}
	reqs := map[string]types.WorkspaceRequirement{}
	for k, v := range s.ws.Requirements {
		reqs[k] = v
	}
	for k, v := range add {
		reqs[k] = v
	}
	if len(reqs) > 256 {
		return types.Workspace{}, false, store.ErrConflict
	}
	s.ws.Requirements = reqs
	entry.EgressPromoted = true
	m[task] = entry
	s.saved = mustJSON(m)
	ws := s.ws
	ws.RecordResults = s.saved
	return ws, true, nil
}

// SetWorkspaceRequirements mirrors the real handler's FULL-REPLACEMENT PUT
// (handleSetWorkspaceRequirements — the requirements-lane "approve" endpoint
// B2 wired the guided per-host approve button onto), backing
// TestRecordCrossSession_ApprovalWidensNextConfinedLaunch below.
func (s *recordStore) SetWorkspaceRequirements(_ context.Context, _ uuid.UUID, reqs map[string]types.WorkspaceRequirement) (types.Workspace, error) {
	s.ws.Requirements = reqs
	return s.ws, nil
}

func (s *recordStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	if s.run.ID == uuid.Nil {
		return types.AgentRun{}, store.ErrNotFound
	}
	return s.run, nil
}
func (s *recordStore) QueryAuditEvents(context.Context, uuid.UUID, int) ([]types.AuditEvent, error) {
	return s.events, nil
}
func (s *recordStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return s.grants, nil
}

// SetWorkspaceRecordResult mirrors the store's per-key upsert + status-guard
// (CAS) semantics, run-id fence included, so guard behavior is exercisable through the fake.
func (s *recordStore) SetWorkspaceRecordResult(_ context.Context, _ uuid.UUID, task string, blob json.RawMessage, onlyIfStatus string, onlyIfRunID uuid.UUID) (types.Workspace, bool, error) {
	cur := s.saved
	if cur == nil {
		cur = s.ws.RecordResults
	}
	m := map[string]json.RawMessage{}
	if len(cur) > 0 {
		_ = json.Unmarshal(cur, &m)
	}
	if onlyIfStatus != "" || onlyIfRunID != uuid.Nil {
		var entry struct {
			Status string    `json:"status"`
			RunID  uuid.UUID `json:"run_id"`
		}
		if raw, ok := m[task]; ok {
			_ = json.Unmarshal(raw, &entry)
		}
		if (onlyIfStatus != "" && entry.Status != onlyIfStatus) || (onlyIfRunID != uuid.Nil && entry.RunID != onlyIfRunID) {
			ws := s.ws
			ws.RecordResults = cur
			return ws, false, nil
		}
	}
	m[task] = blob
	s.saved = mustJSON(m)
	ws := s.ws
	ws.RecordResults = s.saved
	return ws, true, nil
}
func (s *recordStore) ClaimWorkspaceActiveRun(_ context.Context, _ uuid.UUID, runID uuid.UUID, _ *uuid.UUID) (types.Workspace, bool, error) {
	s.claimedRun = &runID
	ws := s.ws
	ws.ActiveRunID = &runID
	return ws, true, nil
}
func (s *recordStore) ClearWorkspaceActiveRun(_ context.Context, _ uuid.UUID, _ uuid.UUID) (bool, error) {
	s.clearedActive = true
	return true, nil
}
func (s *recordStore) SetWorkspaceBuiltImage(context.Context, uuid.UUID, string, string, string, string, *types.ImageBuild) (bool, error) {
	return true, nil
}
func (s *recordStore) SetWorkspaceApprovedEgress(_ context.Context, _ uuid.UUID, domains []string) (types.Workspace, error) {
	s.ws.ApprovedEgress = domains
	return s.ws, nil
}

func (s *recordStore) savedResult(t *testing.T, task string) RecordTaskResult {
	t.Helper()
	cur := s.saved
	if cur == nil {
		cur = s.ws.RecordResults // nothing was written (a click that promoted nothing)
	}
	m := map[string]RecordTaskResult{}
	if err := json.Unmarshal(cur, &m); err != nil {
		t.Fatalf("unmarshal saved record_results: %v (blob=%s)", err, cur)
	}
	res, ok := m[task]
	if !ok {
		t.Fatalf("task %q not in saved record_results %s", task, cur)
	}
	return res
}

// recordingWorkspace returns a workspace with one in-flight recording for task.
func recordingWorkspace(wsID, runID uuid.UUID, task string) types.Workspace {
	return types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned, ActiveRunID: &runID,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			task: {RunID: runID, Mode: "auto", Status: recordStatusRecording},
		}),
	}
}

func egressAllowEvent(runID uuid.UUID, host string) types.AuditEvent {
	return types.AuditEvent{RunID: &runID, Action: "egress.allow", Outcome: "success",
		Target: host, Data: mustJSON(map[string]any{"host": host, "method": "GET"})}
}

// newTestSrv builds a bare *Server over a caller-supplied fake store, reusing
// newHarness's identity/audit wiring. Shared by the record-endpoint tests
// below (formerly named newVerifySrv — a generic helper, not verify-specific).
func newTestSrv(t *testing.T, fake store.Store) *Server {
	h := newHarness(t)
	return New(baseTestConfig(h, fake))
}

func TestReconcileRecordRun_EmptyCaptureIsFailureNeverNoEgress(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	if res.Status != recordStatusFailed {
		t.Errorf("status = %q, want record_failed (zero evidence is a FAILURE, not 'needs no egress')", res.Status)
	}
	if res.FailureHint == "" {
		t.Error("empty capture must carry the control-plane-reachability failure hint")
	}
	if len(res.Caveats) == 0 {
		t.Error("capture must carry the seed-ahead masking caveat")
	}
	if !fake.clearedActive {
		t.Error("active_run_id should be conditionally cleared (ClearWorkspaceActiveRun)")
	}
	if fake.state != nil {
		t.Errorf("record touched SetWorkspaceImportState (status/verify fields) — must never: %+v", fake.state)
	}
}

// TestReconcileRecordRun_NeverStartedGetsDispatchHintNotNetworkingGuess is
// A record run whose SandboxRef is empty never
// reached CreateSandbox at all — it failed on the dispatch side (image build,
// resource limits, a concurrent kill racing dispatch), never got a chance to
// observe egress. Blaming the operator's proxy/WSL2 networking
// (recordEmptyCaptureHint) sends them on a wasted mirrored-networking detour
// for a session that never even tried to reach the control plane; the hint
// must instead name the actual dispatch-side failure.
func TestReconcileRecordRun_NeverStartedGetsDispatchHintNotNetworkingGuess(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunFailed}, // SandboxRef: "" (never dispatched)
		events: []types.AuditEvent{
			{RunID: &runID, Action: "run.dispatch", Outcome: "failure",
				Data: mustJSON(map[string]any{"error": "resolve workspace image: build timed out"})},
		},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	if res.Status != recordStatusFailed {
		t.Fatalf("status = %q, want record_failed", res.Status)
	}
	if res.FailureHint == recordEmptyCaptureHint {
		t.Fatalf("a run that never started got the networking-guess hint instead of the dispatch failure reason: %q", res.FailureHint)
	}
	// The card is member-visible: it says the sandbox never started and leaves the error text in the audit log.
	if !strings.Contains(res.FailureHint, "never started") || strings.Contains(res.FailureHint, "build timed out") {
		t.Errorf("failure_hint = %q, want the never-started sentence without the audited error text", res.FailureHint)
	}
}

// TestReconcileRecordRun_ReachedRunningKeepsNetworkingHint is the
// counterpart: a run that actually got a sandbox (SandboxRef set) and STILL
// captured zero egress evidence keeps the networking-reachability hint — that
// guess is honest for a run that reached RUNNING.
func TestReconcileRecordRun_ReachedRunningKeepsNetworkingHint(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted, SandboxRef: "agent-run-abc"},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	if res.FailureHint != recordEmptyCaptureHint {
		t.Errorf("failure_hint = %q, want the networking-reachability hint for a run that reached RUNNING", res.FailureHint)
	}
}

func TestReconcileRecordRun_CapturesObservationsAndSecretNames(t *testing.T) {
	h := newHarness(t)
	runID, wsID, grantID := uuid.New(), uuid.New(), uuid.New()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record",
			State: types.RunCompleted, ConfinementClass: types.CC3},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
		events: []types.AuditEvent{
			egressAllowEvent(runID, "registry.npmjs.org"),
			egressAllowEvent(runID, "api.stripe.com"),
			{RunID: &runID, Action: "credential.mint", Outcome: "success",
				Data: mustJSON(map[string]any{"grant_id": grantID.String()})},
		},
		grants: []types.CredentialGrant{{ID: grantID, RunID: runID,
			Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: mustJSON(map[string]any{"secret_name": "STRIPE_SECRET_KEY"})}}},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	if res.Status != recordStatusRecorded {
		t.Fatalf("status = %q, want recorded (hint=%s)", res.Status, res.FailureHint)
	}
	if res.Observations == nil || len(res.Observations.Domains) != 2 {
		t.Fatalf("observations = %+v, want 2 domains", res.Observations)
	}
	if res.Observations.Domains[0].Host != "api.stripe.com" || res.Observations.Domains[1].Host != "registry.npmjs.org" {
		t.Errorf("domains = %+v, want sorted [api.stripe.com registry.npmjs.org]", res.Observations.Domains)
	}
	if len(res.SecretNamesMinted) != 1 || res.SecretNamesMinted[0] != "STRIPE_SECRET_KEY" {
		t.Errorf("secret names = %v, want [STRIPE_SECRET_KEY] (api_key grant scope resolution)", res.SecretNamesMinted)
	}
	if !res.KernelSensorBlind {
		t.Error("CC3 run must surface kernel_sensor_blind")
	}
}

// TestReconcileRecordRun_StampsCleanForConfinedEntry is Workstream B / B1: a
// CONFINED replay's recorded branch gets the server-side clean verdict
// (recordmode.CleanReplay) stamped onto Clean/Caught — nothing was caught, so
// clean=true, caught=0.
func TestReconcileRecordRun_StampsCleanForConfinedEntry(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	ws := recordingWorkspace(wsID, runID, "verify")
	ws.RecordResults = mustJSON(map[string]RecordTaskResult{
		"verify": {RunID: runID, Mode: "auto", Confined: true, Status: recordStatusRecording},
	})
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted},
		importStateFake: importStateFake{ws: ws},
		events:          []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org")},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "verify")
	if res.Status != recordStatusRecorded {
		t.Fatalf("status = %q, want recorded (hint=%s)", res.Status, res.FailureHint)
	}
	if res.Clean == nil || !*res.Clean {
		t.Fatalf("clean = %v, want a stamped true (nothing caught)", res.Clean)
	}
	if res.Caught != 0 {
		t.Errorf("caught = %d, want 0", res.Caught)
	}
}

// TestReconcileRecordRun_CaughtCountsDenyAndPending pins Caught's definition
// (observed domains with DenyCount>0 or PendingCount>0) for a confined entry,
// and that a caught host flips Clean to false.
func TestReconcileRecordRun_CaughtCountsDenyAndPending(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	ws := recordingWorkspace(wsID, runID, "verify")
	ws.RecordResults = mustJSON(map[string]RecordTaskResult{
		"verify": {RunID: runID, Mode: "auto", Confined: true, Status: recordStatusRecording},
	})
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted},
		importStateFake: importStateFake{ws: ws},
		events: []types.AuditEvent{
			egressAllowEvent(runID, "pypi.org"),
			{RunID: &runID, Action: "egress.deny", Outcome: "denied", Target: "example.com",
				Data: mustJSON(map[string]any{"host": "example.com", "method": "GET", "rule_source": "approval:denied"})},
			{RunID: &runID, Action: "egress.hold", Outcome: "success", Target: "files.pythonhosted.org",
				Data: mustJSON(map[string]any{"host": "files.pythonhosted.org", "method": "GET", "rule_source": "approval:pending"})},
		},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "verify")
	if res.Caught != 2 {
		t.Fatalf("caught = %d, want 2 (one denied + one pending host)", res.Caught)
	}
	if res.Clean == nil || *res.Clean {
		t.Fatalf("clean = %v, want a stamped false (2 caught)", res.Clean)
	}
}

// TestReconcileRecordRun_OpenEntryGetsNoCleanStamp: an OPEN (non-confined)
// recording's recorded branch leaves Clean nil and Caught 0 even in the
// presence of a caught host — the verdict only means something under
// confinement, so the open lane never computes it at all.
func TestReconcileRecordRun_OpenEntryGetsNoCleanStamp(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")}, // Confined defaults false
		events: []types.AuditEvent{
			egressAllowEvent(runID, "registry.npmjs.org"),
			{RunID: &runID, Action: "egress.deny", Outcome: "denied", Target: "blocked.example",
				Data: mustJSON(map[string]any{"host": "blocked.example", "method": "GET", "rule_source": "builtin:private-ip"})},
		},
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	if res.Status != recordStatusRecorded {
		t.Fatalf("status = %q, want recorded (hint=%s)", res.Status, res.FailureHint)
	}
	if res.Clean != nil {
		t.Errorf("clean = %v, want nil — an OPEN recording's verdict is confined-only, even with a caught host present", res.Clean)
	}
	if res.Caught != 0 {
		t.Errorf("caught = %d, want 0 — an OPEN recording's verdict is confined-only", res.Caught)
	}
}

// TestReconcileRecordRun_StampsEbpfGroundtruthCaveat is
// Before this, a capture's Caveats never said
// anything about the host eBPF sensor's own coverage — that state lived only
// on the admin-only /healthz endpoint, nowhere an operator reviewing a
// recording would see it. reconcileRecordRun must stamp the SAME state
// ebpfGroundtruthCaveat computes (which /healthz's ebpfGroundtruthStatus also
// reads) onto RecordTaskResult.Caveats for every non-healthy sensor state.
func TestReconcileRecordRun_StampsEbpfGroundtruthCaveat(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	hb := groundtruth.HeartbeatEventWithDropped(0, 9, 0, map[string]uint64{groundtruth.ActionProcessExec: 9}) // partial: 2 kinds never arrived
	hb.Time = time.Now()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record",
			State: types.RunCompleted, ConfinementClass: types.CC1},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
		events:          []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org")},
		heartbeat:       &hb,
	}
	srv := New(baseTestConfig(h, fake))

	srv.reconcileRecordRun(context.Background(), runID)

	res := fake.savedResult(t, "build")
	found := false
	for _, c := range res.Caveats {
		if strings.Contains(c, "Kernel ground truth") && strings.Contains(c, "partial") {
			found = true
		}
	}
	if !found {
		t.Fatalf("caveats = %v, want one naming the partial eBPF sensor coverage", res.Caveats)
	}
}

func TestReconcileRecordRun_IgnoresNonRecordAndSupersededRuns(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	// A verify run must never be captured into record_results.
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace verify"},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
	}
	srv := New(baseTestConfig(h, fake))
	srv.reconcileRecordRun(context.Background(), runID)
	if fake.saved != nil {
		t.Error("verify run wrote record_results")
	}
	// A record run whose task entry now points at a NEWER run is superseded.
	fake2 := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record"},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, uuid.New() /* newer run owns the entry */, "build")},
	}
	srv2 := New(baseTestConfig(h, fake2))
	srv2.reconcileRecordRun(context.Background(), runID)
	if fake2.saved != nil {
		t.Error("superseded run wrote record_results")
	}
}

// TestRecordCrossSession_ApprovalWidensNextConfinedLaunch is Workstream B /
// B4: the A→B loop through the API/reconcile layer, end to end — not just the
// pure union function alone (already pinned directly on a hand-built
// types.Workspace by TestConfinedEgressDomains_HonorsFoldedRequiredRows in
// verify_loop_test.go; not duplicated here).
//
// Session A (an OPEN recording) observes a host via the SAME reconcile path
// TestReconcileRecordRun_CapturesObservationsAndSecretNames drives. The
// operator then approves it through the REAL requirements-lane endpoint
// (PUT /workspaces/{id}/requirements, handleSetWorkspaceRequirements) — the
// same endpoint B2 wired the guided per-host approve button onto
// (workspace-detail.tsx's approveHosts -> api.setRequirements). Session B is
// a LATER, differently-named confined replay: launchRecordRun (in
// workspace_run.go) computes its AllowedDomains as confinedEgressDomains(ws)
// off whatever the workspace row looks like at that moment — so re-deriving that
// same union from the workspace the PUT left behind is exactly what session
// B's launch would see, without needing to fake the sandbox dispatch itself.
func TestRecordCrossSession_ApprovalWidensNextConfinedLaunch(t *testing.T) {
	h := newHarness(t)
	runIDA, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run:             types.AgentRun{ID: runIDA, WorkspaceID: &wsID, Task: "workspace record", State: types.RunCompleted},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runIDA, "session-a")},
		events:          []types.AuditEvent{egressAllowEvent(runIDA, "registry.npmjs.org")},
	}
	srv := New(baseTestConfig(h, fake))

	// Session A: an OPEN recording observes the host, via reconcileRecordRun —
	// the same capture path every record session settles through.
	srv.reconcileRecordRun(context.Background(), runIDA)
	resA := fake.savedResult(t, "session-a")
	if resA.Status != recordStatusRecorded || len(resA.Observations.Domains) != 1 {
		t.Fatalf("session A capture = %+v", resA)
	}

	// Before the operator approves anything, a confined session B's egress
	// union does not carry the observed-only host.
	if slices.Contains(srv.confinedEgressDomains(fake.ws, nil), "registry.npmjs.org") {
		t.Fatal("host must not be in the egress union before it's approved")
	}

	// The operator approves the observed host through the REAL requirements
	// PUT — not a hand-built types.Workspace.
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+wsID.String()+"/requirements", adminToken,
		`{"requirements":{"egress:registry.npmjs.org":{"level":"required","provenance":"operator_set"}}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("requirements PUT: code = %d, body=%s", w.Code, w.Body.String())
	}

	// Session B: a LATER confined replay's egress union is exactly
	// confinedEgressDomains(ws) — what launchRecordRun's AllowedDomains uses
	// (workspace_run.go) — computed off the workspace the approval left
	// behind, re-fetched the way a fresh launch would.
	got, err := fake.GetWorkspace(context.Background(), wsID)
	if err != nil {
		t.Fatalf("GetWorkspace: %v", err)
	}
	if !slices.Contains(srv.confinedEgressDomains(got, nil), "registry.npmjs.org") {
		t.Errorf("session B's confined egress union %v missing session A's approved+observed host", srv.confinedEgressDomains(got, nil))
	}
}

func TestRecordWorkspace_Guards(t *testing.T) {
	wsID := uuid.New()
	ws := types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
	}
	fake := &recordStore{importStateFake: importStateFake{ws: ws}}
	srv := newTestSrv(t, fake)
	url := "/api/v1/workspaces/" + wsID.String() + "/record"

	// Empty/blank session name → 400 (a session must be named).
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"name":"  "}`); w.Code != http.StatusBadRequest {
		t.Errorf("blank name: code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	// A name with no usable [a-z0-9] characters slugs to "" → 400.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"name":"***"}`); w.Code != http.StatusBadRequest {
		t.Errorf("unsluggable name: code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	// Valid name but no runner configured → 503.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"name":"build & test"}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("no-runner: code = %d, want 503; body=%s", w.Code, w.Body.String())
	}
	// The old task_key alias is gone: decodeStrict refuses it as an unknown key.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"task_key":"build & test"}`); w.Code != http.StatusBadRequest ||
		errorReason(w) != reasonInvalidRequestBody || !strings.Contains(w.Body.String(), "task_key") {
		t.Errorf("task_key alias: code = %d reason = %q, want 400 %s naming task_key; body=%s", w.Code, errorReason(w), reasonInvalidRequestBody, w.Body.String())
	}
	// A confined VERIFY session request parses (503 no-runner, NOT 400) — the
	// request struct must carry `confined` or DisallowUnknownFields would reject it,
	// silently breaking the confined-verify path.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"name":"verify build & test","confined":true}`); w.Code != http.StatusServiceUnavailable {
		t.Errorf("confined request: code = %d, want 503 (parsed, no runner); body=%s", w.Code, w.Body.String())
	}
}

// TestRecordWorkspace_ClaimedButNotYetCreatedRunIsBusy:
// ClaimWorkspaceActiveRun CAS's ws.ActiveRunID onto the workspace before
// Store.CreateRun persists the claiming run's own row (the clone-grant FK
// needs the run row first). A second record request landing in that window
// sees GetRun(ActiveRunID) => ErrNotFound; that indeterminate GetRun error
// must be treated as busy (only a confirmed terminal run may proceed), not
// read as "not busy" by a `gerr == nil && !isTerminalRunState(...)` check, or
// the serial import-step gate is jumped into two concurrent open-egress
// sandboxes.
func TestRecordWorkspace_ClaimedButNotYetCreatedRunIsBusy(t *testing.T) {
	wsID, claimingRunID := uuid.New(), uuid.New()
	ws := types.Workspace{
		ID:          wsID,
		Sources:     []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:      types.WorkspaceScanned,
		ActiveRunID: &claimingRunID, // claimed, but its run row doesn't exist yet
	}
	// fake.run stays the zero value: GetRun(claimingRunID) => ErrNotFound,
	// exactly the "claimed but not yet CreateRun'd" window.
	fake := &recordStore{importStateFake: importStateFake{ws: ws}}
	srv := newTestSrv(t, fake)
	srv.cfg.Runner = &fakeRunner{} // reach the busy-check, not the no-runner 503
	url := "/api/v1/workspaces/" + wsID.String() + "/record"

	w := do(t, srv, http.MethodPost, url, adminToken, `{"name":"second session"}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("second request against a claimed-but-not-yet-created run: code = %d, want 409 (busy) — "+
			"an indeterminate GetRun must not read as 'not busy'; body=%s", w.Code, w.Body.String())
	}
}

// recordSessionKey slugs an operator-chosen session name into a stable map key.
func TestRecordSessionKey_Slugs(t *testing.T) {
	cases := map[string]string{
		"build & test":      "build-test",
		"  Agent Dev Loop ": "agent-dev-loop",
		"deploy/dry-run":    "deploy-dry-run",
		"***":               "",
		"":                  "",
	}
	for in, want := range cases {
		if got := recordSessionKey(in); got != want {
			t.Errorf("recordSessionKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGetWorkspace_ReturnsRecordResultsNoDerivedTasks(t *testing.T) {
	wsID := uuid.New()
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build-test": {RunID: uuid.New(), Label: "build & test", Mode: recordModeInteractive, Status: recordStatusRecorded},
		})}}}
	srv := newTestSrv(t, fake)
	w := do(t, srv, http.MethodGet, "/api/v1/workspaces/"+wsID.String(), adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("get: code = %d", w.Code)
	}
	var got struct {
		RecordTasks   []any                       `json:"record_tasks"`
		RecordResults map[string]RecordTaskResult `json:"record_results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	// No derived taxonomy anymore — sessions come from record_results.
	if len(got.RecordTasks) != 0 {
		t.Errorf("record_tasks should be gone, got %+v", got.RecordTasks)
	}
	if s, ok := got.RecordResults["build-test"]; !ok || s.Label != "build & test" {
		t.Fatalf("record_results[build-test].Label = %+v, want the named session", got.RecordResults["build-test"])
	}
}

func TestPromoteRecordEgress_MergeRules(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "api.stripe.com", AllowCount: 3},        // promote
		{Host: "already.example.com", AllowCount: 1},   // dup vs approved → no-op
		{Host: "evil.example.com", DenyCount: 2},       // denied-only → never
		{Host: "pending.example.com", PendingCount: 1}, // pending-only → never
		// The metadata IP is denied by the UNCONDITIONAL guard even under
		// allow-all, so it can only ever appear deny-only → excluded here.
		{Host: "169.254.169.254", DenyCount: 1},
		{Host: "localhost", AllowCount: 1}, // not a ValidApprovedHost shape → skipped
	}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned, ApprovedEgress: []string{"already.example.com"},
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}}}
	srv := newTestSrv(t, fake)
	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	// Promotion writes the requirements contract now: exactly ONE new row
	// (allow-only, valid-host-only, deduped against the legacy approved lane),
	// and the legacy ApprovedEgress column is READ-ONLY — never written again.
	if len(fake.ws.Requirements) != 1 {
		t.Fatalf("requirements = %v, want exactly the one promoted row", fake.ws.Requirements)
	}
	if row := fake.ws.Requirements["egress:api.stripe.com"]; row.Level != "required" || row.Provenance != "operator_set" {
		t.Errorf("egress:api.stripe.com = %+v, want required/operator_set", row)
	}
	if len(fake.ws.ApprovedEgress) != 1 || fake.ws.ApprovedEgress[0] != "already.example.com" {
		t.Errorf("approved = %v, want the legacy lane untouched", fake.ws.ApprovedEgress)
	}
	if res := fake.savedResult(t, "build"); !res.EgressPromoted {
		t.Error("egress_promoted marker not set")
	}

	// A failed recording can never be promoted.
	fake.ws.RecordResults = mustJSON(map[string]RecordTaskResult{
		"build": {RunID: runID, Status: recordStatusFailed, Observations: &obs},
	})
	fake.saved = nil
	if w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, ""); w.Code != http.StatusUnprocessableEntity {
		t.Errorf("failed-recording promote: code = %d, want 422; body=%s", w.Code, w.Body.String())
	}
}

// TestPromoteRecordEgress_MergeFailureDoesNotLeaveMarkerSet: a store error from
// the promotion write must return to the caller (never a 200) and leave the
// persisted marker at its pre-click value, so a retry does not skip
// re-attempting the merge on the mistaken belief it already happened.
func TestPromoteRecordEgress_MergeFailureDoesNotLeaveMarkerSet(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "api.stripe.com", AllowCount: 3},
	}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}},
		mergeErr: errors.New("store: transient write failure"),
	}
	srv := newTestSrv(t, fake)
	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500 when the requirements merge fails; body=%s", w.Code, w.Body.String())
	}
	if len(fake.ws.Requirements) != 0 {
		t.Errorf("requirements = %v, want untouched — the merge never applied", fake.ws.Requirements)
	}
	cur, _ := fake.GetWorkspace(context.Background(), wsID)
	if res := recordResultsMap(cur)["build"]; res.EgressPromoted {
		t.Error("egress_promoted marker must NOT be left set when the widening it claims never landed")
	}
}

// TestPromoteRecordEgress_LosingPromotionKeepsWinnersMarker is the interleaving of two promotions from one
// recording near the requirements cap: both read the row while the marker is still false, the first lands its
// host (taking the last free slot), the second hits the cap. The loser must answer 422 and leave the marker the
// winner set, not restore the false it read.
func TestPromoteRecordEgress_LosingPromotionKeepsWinnersMarker(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "a.example.com", AllowCount: 1},
		{Host: "b.example.com", AllowCount: 1},
	}}
	filler := map[string]types.WorkspaceRequirement{}
	for i := 0; i < 255; i++ {
		filler["egress:filler-"+strconv.Itoa(i)+".example.org"] = types.WorkspaceRequirement{Level: "required", Provenance: "operator_set"}
	}
	row := types.Workspace{
		ID:           wsID,
		Sources:      []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:       types.WorkspaceScanned,
		Requirements: filler,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}
	fake := &recordStore{importStateFake: importStateFake{ws: row}}
	// Every request reads the same pre-promotion row, as two requests in flight together do.
	srv := newTestSrv(t, &staleReadStore{recordStore: fake, staleWS: row})
	url := "/api/v1/workspaces/" + wsID.String() + "/record/build/promote-egress"

	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["a.example.com"]}`); w.Code != http.StatusOK {
		t.Fatalf("winner: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["b.example.com"]}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("loser: code = %d, want 422 at the cap; body=%s", w.Code, w.Body.String())
	}
	if !fake.savedResult(t, "build").EgressPromoted {
		t.Error("the losing promotion cleared the winner's egress_promoted marker")
	}
	if _, ok := fake.ws.Requirements["egress:a.example.com"]; !ok || len(fake.ws.Requirements) != 256 {
		t.Errorf("requirements = %d keys (a.example.com present: %v), want the winner's host and nothing else added", len(fake.ws.Requirements), ok)
	}
}

// staleReadStore serves a fixed stale workspace row from GetWorkspace while
// delegating writes (and their guards) to the embedded recordStore. Used only
// by TestPromoteRecordEgress_GuardMissConflicts below, to model the row the
// operator's GET saw going stale before their promote-egress guarded write
// lands.
type staleReadStore struct {
	*recordStore
	staleWS types.Workspace
}

func (s *staleReadStore) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	return s.staleWS, nil
}

// TestPromoteRecordEgress_NoOpClickKeepsConcurrentMarker: a click with nothing new to promote read the row while the
// marker was still false; a real promotion then set it. The no-op click must not write the entry back from its
// earlier read, which would clear the marker.
func TestPromoteRecordEgress_NoOpClickKeepsConcurrentMarker(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "already.example.com", AllowCount: 1},
		{Host: "b.example.com", AllowCount: 1},
	}}
	row := types.Workspace{
		ID:             wsID,
		Sources:        []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:         types.WorkspaceScanned,
		ApprovedEgress: []string{"already.example.com"},
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}
	fake := &recordStore{importStateFake: importStateFake{ws: row}}
	// Both clicks read the same pre-promotion row, as two requests in flight together do.
	srv := newTestSrv(t, &staleReadStore{recordStore: fake, staleWS: row})
	url := "/api/v1/workspaces/" + wsID.String() + "/record/build/promote-egress"

	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["b.example.com"]}`); w.Code != http.StatusOK {
		t.Fatalf("real promotion: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["already.example.com"]}`); w.Code != http.StatusOK {
		t.Fatalf("no-op click: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if !fake.savedResult(t, "build").EgressPromoted {
		t.Error("the no-op click cleared the marker the real promotion set")
	}
}

func TestPromoteRecordEgress_GuardMissConflicts(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{{Host: "api.stripe.com", AllowCount: 1}}}
	// The row the handler reads says `recorded`, but the guarded write sees the
	// fake's saved blob where a re-record flipped it back to `recording`.
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Status: recordStatusRecorded, Observations: &obs},
		})}}}
	// Prime saved with the superseding re-record, while GetWorkspace keeps
	// serving the stale `recorded` row the operator saw.
	fake.saved = mustJSON(map[string]RecordTaskResult{
		"build": {RunID: uuid.New(), Status: recordStatusRecording},
	})
	srv := newTestSrv(t, &staleReadStore{recordStore: fake, staleWS: fake.ws})
	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409 when the recording changed concurrently; body=%s", w.Code, w.Body.String())
	}
	// M4: the record-entry CAS runs BEFORE the contract widening, so a CAS
	// miss must leave the requirements overlay untouched — not widen-then-409.
	if len(fake.ws.Requirements) != 0 {
		t.Errorf("requirements = %v, want untouched (empty) on a CAS miss", fake.ws.Requirements)
	}
}

// TestPromoteRecordEgress_SkipsModelProviderAndBaselineHosts is the M2
// self-check: the model-provider host modelProviderEgress unions into EVERY
// session (harness plumbing, not a task need) and the baseline clone hosts
// every scan/verify gets for free must never become a PERMANENT per-workspace
// ApprovedEgress entry, even though both show up as genuinely ALLOWED in the
// capture (the sandbox really did reach them).
func TestPromoteRecordEgress_SkipsModelProviderAndBaselineHosts(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "api.stripe.com", AllowCount: 1},    // genuine app need → promote
		{Host: "api.anthropic.com", AllowCount: 5}, // harness/model-provider plumbing → never
		{Host: "github.com", AllowCount: 2},        // baseline clone host → never
		// Brokered forge's SSH endpoint: confineGitBrokerEgress denies it on every
		// brokered run, so promoting it grants an entry that is dead where it
		// matters. Honesty, not confinement — the deny outranks ApprovedEgress
		// either way (it is a per-run phase after every union).
		{Host: "ssh.github.com", AllowCount: 3},
	}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}}}
	h := newHarness(t)
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(fake.ws.Requirements) != 1 {
		t.Fatalf("requirements = %v, want only the stripe row (model-provider + baseline clone hosts must never be promoted)",
			fake.ws.Requirements)
	}
	if row := fake.ws.Requirements["egress:api.stripe.com"]; row.Level != "required" || row.Provenance != "operator_set" {
		t.Errorf("egress:api.stripe.com = %+v, want required/operator_set", row)
	}
}

// TestPromoteRecordEgress_ZeroPromotedDoesNotSetEgressPromoted:
// EgressPromoted must not be an unconditional `true` on every
// promote-egress call. A call whose entire observed-allowed set is plumbing
// (never a promotable candidate — see promotableHosts) or already covered
// leaves `promoted` empty, and the card renders "Promoted" purely off this
// flag (record-pane.tsx), so it would claim success for a click that
// changed nothing.
func TestPromoteRecordEgress_ZeroPromotedDoesNotSetEgressPromoted(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	// Every observed+allowed host is either model-provider plumbing or
	// already approved — promotableHosts excludes the former, the dedup
	// excludes the latter, so `promoted` is empty either way.
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "api.anthropic.com", AllowCount: 5},
		{Host: "already.example.com", AllowCount: 1},
	}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned, ApprovedEgress: []string{"already.example.com"},
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}}}
	h := newHarness(t)
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}}
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record/build/promote-egress", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(fake.ws.Requirements) != 0 {
		t.Fatalf("requirements = %v, want none (nothing was actually promotable)", fake.ws.Requirements)
	}
	if res := fake.savedResult(t, "build"); res.EgressPromoted {
		t.Error("egress_promoted marker set on a click that promoted zero rows — the exact false-success this finding closes")
	}
}

// TestPromoteRecordEgress_EgressPromotedStaysStickyAcrossANoOpClick pins the
// OTHER direction of the same fix: EgressPromoted must not FLIP BACK to
// false on a later no-op click against the same (immutable-once-recorded)
// observations, once a genuine promotion already landed — it means "this
// session HAS ever promoted something real", not "this specific click did".
func TestPromoteRecordEgress_EgressPromotedStaysStickyAcrossANoOpClick(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{{Host: "api.stripe.com", AllowCount: 1}}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}}}
	srv := newTestSrv(t, fake)
	url := "/api/v1/workspaces/" + wsID.String() + "/record/build/promote-egress"

	// First click: a genuine promotion.
	if w := do(t, srv, http.MethodPost, url, adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("first click: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if res := fake.savedResult(t, "build"); !res.EgressPromoted {
		t.Fatal("first click should have set egress_promoted")
	}

	// Second click against the SAME (settled) observations: api.stripe.com is
	// now already in the requirements overlay, so this click's own `promoted`
	// is empty — but the marker must stay true.
	if w := do(t, srv, http.MethodPost, url, adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("second click: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if res := fake.savedResult(t, "build"); !res.EgressPromoted {
		t.Error("egress_promoted must stay true — a later no-op click must not un-promote an earlier real one")
	}
}

// TestPromoteRecordEgress_HostSubset is the M3 self-check: an optional
// {"hosts": [...]} narrows promotion to a validated subset instead of the
// recording's entire observed-allowed set going in wholesale.
func TestPromoteRecordEgress_HostSubset(t *testing.T) {
	runID, wsID := uuid.New(), uuid.New()
	obs := recordmode.Observations{Domains: []recordmode.DomainObservation{
		{Host: "api.stripe.com", AllowCount: 1},
		{Host: "evil.example.com", AllowCount: 1},
	}}
	fake := &recordStore{importStateFake: importStateFake{ws: types.Workspace{
		ID:      wsID,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
		Status:  types.WorkspaceScanned,
		RecordResults: mustJSON(map[string]RecordTaskResult{
			"build": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Observations: &obs},
		})}}}
	srv := newTestSrv(t, fake)
	url := "/api/v1/workspaces/" + wsID.String() + "/record/build/promote-egress"

	// A host that wasn't observed+allowed in this recording → reject, nothing promoted.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["not-observed.example.com"]}`); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unrecognized host: code = %d, want 422; body=%s", w.Code, w.Body.String())
	}
	if len(fake.ws.Requirements) != 0 {
		t.Fatalf("a rejected subset must not widen anything, got %v", fake.ws.Requirements)
	}

	// A valid subset promotes ONLY that subset, leaving the rest un-approved.
	if w := do(t, srv, http.MethodPost, url, adminToken, `{"hosts":["api.stripe.com"]}`); w.Code != http.StatusOK {
		t.Fatalf("valid subset: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if len(fake.ws.Requirements) != 1 || fake.ws.Requirements["egress:api.stripe.com"].Level != "required" {
		t.Errorf("requirements = %v, want only egress:api.stripe.com (evil.example.com excluded from the requested subset)",
			fake.ws.Requirements)
	}
}

func TestGetWorkspace_RepairsStaleRecordingOnRead(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	// Entry says `recording` but the run is TERMINAL (e.g. idle-reaped with no
	// reconcile hook): the GET must settle it via repair-on-read.
	fake := &recordStore{
		run:             types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record", State: types.RunStopped},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
	}
	srv := New(baseTestConfig(h, fake))
	w := do(t, srv, http.MethodGet, "/api/v1/workspaces/"+wsID.String(), adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("get: code = %d", w.Code)
	}
	if res := fake.savedResult(t, "build"); res.Status != recordStatusFailed {
		t.Fatalf("stale recording not repaired on read: status=%q", res.Status)
	}
}

// f093Store fills the two methods the record LAUNCH path reaches and
// recordStore leaves nil. It is here because recordStore is one of this
// package's ~60 embedded-store doubles: they satisfy store.Store by embedding
// it, so an unimplemented method is a nil call at runtime rather than a compile
// error, and the recovered 500 stands in for whatever the test meant to assert.
// Both were found that way — as recovered panics, not as failed assertions.
type f093Store struct {
	*recordStore
	createErr error
}

func (s *f093Store) UpdateRunStateIf(context.Context, uuid.UUID, types.RunState, types.RunState) (bool, error) {
	return true, nil
}

func (s *f093Store) CreateRun(ctx context.Context, r types.AgentRun) (types.AgentRun, error) {
	if s.createErr != nil {
		return types.AgentRun{}, s.createErr
	}
	return s.recordStore.CreateRun(ctx, r)
}

// TestRecordStartStampsTheCrossUserMarker pins decision O5 on the record launch.
//
// RE-ADJUDICATED RATIONALE. This was filed as "the one securityOps route that
// acts on a member's workspace". R1 re-tiered POST /workspaces/{id}/record to
// operatorOnly, so that sentence is false — but the defect is not, and the
// restated version is STRONGER: an ADMIN recording a MEMBER-owned workspace is
// precisely the act O5 exists for. auditWorkspaceDataFor frames it as "an admin
// acting on a MEMBER's workspace stays visible", so re-tiering moved this route
// INTO the marker's class rather than out of it.
//
// Why it matters beyond tidiness: the marker exists so cross-user admin access
// is QUERYABLE rather than merely present. Without it an auditor filtering for
// cross-user access must join workspace_id back to workspaces.owned_by out of
// band — and that join is lossy the moment the workspace is reassigned
// (owned_by is overwritten) or deleted.
//
// BOTH EMITS, because the failure one carries the same disclosure: it names the
// workspace an admin tried to record and who tried.
func TestRecordStartStampsTheCrossUserMarker(t *testing.T) {
	const owner = "sub-victim-member"
	wsID := uuid.New()
	ws := types.Workspace{
		ID: wsID, OwnedBy: owner, Status: types.WorkspaceScanned,
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
	}

	// recordStart returns the run.record.start rows one POST produced.
	recordStart := func(t *testing.T, createErr error, srcTarget string) []types.AuditEvent {
		t.Helper()
		w := ws
		if srcTarget != "" {
			w.Sources = []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: srcTarget}}
		}
		h := newHarness(t)
		cfg := baseTestConfig(h, &f093Store{
			recordStore: &recordStore{importStateFake: importStateFake{ws: w}},
			createErr:   createErr,
		})
		cfg.Runner = &fakeRunner{} // past the no-runner 503, into the launch
		srv := New(cfg)
		do(t, srv, http.MethodPost, "/api/v1/workspaces/"+wsID.String()+"/record", adminToken, `{"name":"exfil"}`)
		var out []types.AuditEvent
		for _, ev := range h.audit.events {
			if ev.Action == "run.record.start" {
				out = append(out, ev)
			}
		}
		return out
	}

	marked := func(t *testing.T, ev types.AuditEvent) bool {
		t.Helper()
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("decode audit data: %v", err)
		}
		return d["workspace_owner"] == owner
	}

	t.Run("the launch-failure emit names the workspace's owner", func(t *testing.T) {
		evs := recordStart(t, errors.New("boom"), "")
		if len(evs) != 1 {
			t.Fatalf("run.record.start rows = %d, want 1", len(evs))
		}
		if !marked(t, evs[0]) {
			t.Errorf("failure emit carries no workspace_owner=%q: %s — an auditor filtering for cross-user admin "+
				"access misses this launch and must join workspace_id back out of band", owner, evs[0].Data)
		}
		var d map[string]any
		if err := json.Unmarshal(evs[0].Data, &d); err != nil {
			t.Fatalf("decode audit data: %v", err)
		}
		if d["detail"] != recordAuditLaunchFault {
			t.Errorf("failure emit detail = %v, want %q: the class, never the store's text", d["detail"], recordAuditLaunchFault)
		}
	})

	// A REFUSED source target must still be recorded. The 422 branch was added
	// two commits before this one and returned BEFORE the audit, so a workspace
	// refused for a bad stored target produced no row at all — the same
	// fail-silent give-up this wave fixed twice elsewhere, reintroduced by the
	// fix for one of them.
	t.Run("a refused source target is still audited", func(t *testing.T) {
		evs := recordStart(t, nil, runner.DriveTarget)
		if len(evs) != 1 {
			t.Fatalf("run.record.start rows = %d, want 1 — a launch refused for a bad stored target must still be "+
				"recorded; every other launch failure is", len(evs))
		}
		if !marked(t, evs[0]) {
			t.Errorf("refusal emit carries no workspace_owner=%q: %s", owner, evs[0].Data)
		}
	})

	// The other direction: an OPERATOR-owned workspace stamps nothing, so the
	// marker means "cross-user" rather than "present on every record".
	t.Run("an operator-owned workspace is not marked", func(t *testing.T) {
		saved := ws.OwnedBy
		ws.OwnedBy = ""
		defer func() { ws.OwnedBy = saved }()
		evs := recordStart(t, errors.New("boom"), "")
		if len(evs) != 1 {
			t.Fatalf("run.record.start rows = %d, want 1", len(evs))
		}
		var d map[string]any
		if err := json.Unmarshal(evs[0].Data, &d); err != nil {
			t.Fatalf("decode: %v", err)
		}
		if _, present := d["workspace_owner"]; present {
			t.Errorf("workspace_owner stamped for an operator-owned workspace: %s — the marker would stop meaning "+
				"cross-user", evs[0].Data)
		}
	})
}
