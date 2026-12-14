// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mintGroundtruthToken mints a host-sensor token bound to the SEPARATE
// groundtruth audience.
func (h *harness) mintGroundtruthToken(t *testing.T) string {
	t.Helper()
	id, err := h.idp.MintRunIdentity(context.Background(), uuid.Nil, groundtruth.SensorActor, "", groundtruthAudience, false)
	if err != nil {
		t.Fatalf("mint groundtruth token: %v", err)
	}
	return id.Token
}

func TestGroundtruthAuthRejectsBadTokens(t *testing.T) {
	h := newHarness(t)
	body := `{"events":[]}`
	// No token.
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", "", body); w.Code != http.StatusUnauthorized {
		t.Errorf("no token: code = %d, want 401", w.Code)
	}
	// Admin token must NOT pass (not a JWT for this audience).
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", adminToken, body); w.Code != http.StatusUnauthorized {
		t.Errorf("admin token: code = %d, want 401", w.Code)
	}
	// A run token (aud=wardyn-internal) must NOT pass the groundtruth endpoint:
	// audience separation is the security boundary.
	runTok := h.mintRunToken(t, uuid.New())
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", runTok, body); w.Code != http.StatusUnauthorized {
		t.Errorf("run token on groundtruth: code = %d, want 401 (audience separation)", w.Code)
	}
}

func TestGroundtruthTokenRejectedOnMintEndpoint(t *testing.T) {
	// The CONVERSE boundary: a groundtruth token must NOT be usable to mint
	// credentials. This proves the token is audit-write-only.
	h := newHarness(t)
	gtTok := h.mintGroundtruthToken(t)
	body := `{"grant_id":"` + uuid.New().String() + `"}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/credentials/mint", gtTok, body)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("groundtruth token on mint: code = %d, want 401 (audit-write-only)", w.Code)
	}
}

// TestGroundtruthTokenRejectedOnInjectionEndpoint is T-32 (#692): the same
// audience-separation boundary as TestGroundtruthTokenRejectedOnMintEndpoint,
// pinned on the credential-RESOLVE route a run's proxy actually calls
// (GET /api/v1/internal/injection/{grantID}, internalAuth's internalAudience)
// rather than the mint route. A groundtruth token grants ONLY
// wardyn-groundtruth audit-write; it must never resolve an injected
// credential VALUE.
//
// COUNTERFACTUAL: wire GET /api/v1/internal/injection/{grantID} behind
// internalAuthGroundtruth instead of internalAuth (or widen internalAuth to
// accept groundtruthAudience) and this goes green for the wrong reason —
// 401 flips to something else entirely once the audience check is bypassed.
func TestGroundtruthTokenRejectedOnInjectionEndpoint(t *testing.T) {
	h, _ := newSecretsHarness(t) // mounts GET /internal/injection/{grantID} (cfg.Secrets != nil)
	gtTok := h.mintGroundtruthToken(t)
	w := do(t, h.srv, http.MethodGet, "/api/v1/internal/injection/"+uuid.New().String(), gtTok, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("groundtruth token on injection resolve: code = %d, want 401 (audit-write-only)", w.Code)
	}
}

func TestGroundtruthHeartbeatAcceptedNullRun(t *testing.T) {
	// A heartbeat (run_id NULL) must be accepted with NO Pool wired (GetRun is
	// only called for non-NULL run ids), and recorded with forced attribution.
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 0, 0, nil)
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{hb}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusAccepted {
		t.Fatalf("heartbeat code = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	var found bool
	for _, ev := range h.audit.events {
		if ev.Action == groundtruth.ActionSensorHeartbeat {
			found = true
			if ev.ActorType != types.ActorSystem || ev.Actor != groundtruth.SensorActor {
				t.Errorf("heartbeat actor = %s/%s, want system/%s", ev.ActorType, ev.Actor, groundtruth.SensorActor)
			}
			if ev.RunID != nil {
				t.Errorf("heartbeat run id = %v, want nil", ev.RunID)
			}
		}
	}
	if !found {
		t.Fatal("heartbeat not recorded to audit (fanout path)")
	}
}

func TestGroundtruthForcesActorEvenIfSpoofed(t *testing.T) {
	// A compromised sensor that tries to set actor_type=human / actor=alice must
	// have those FORCED back to the system sensor identity server-side.
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	spoofed := types.AuditEvent{
		Action:    groundtruth.ActionProcessExec,
		ActorType: types.ActorHuman,
		Actor:     "alice@example.com",
		Target:    "/usr/bin/python3",
		Outcome:   "success",
		Data:      json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","correlation":"unmapped"}`),
		// run_id NULL so no Pool lookup is needed in this no-DB harness.
	}
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{spoofed}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	found := false
	for _, ev := range h.audit.events {
		if ev.Action == groundtruth.ActionProcessExec {
			found = true
			if ev.ActorType != types.ActorSystem {
				t.Errorf("actor_type = %s, want system (forced)", ev.ActorType)
			}
			if ev.Actor != groundtruth.SensorActor {
				t.Errorf("actor = %s, want %s (forced)", ev.Actor, groundtruth.SensorActor)
			}
		}
	}
	if !found {
		t.Fatal("process.exec event not recorded: the forced-actor checks above ran on nothing")
	}
}

func TestGroundtruthRejectsNonKernelAction(t *testing.T) {
	// The sensor must not be able to forge a non-kernel.* event (e.g. an
	// egress.deny or credential.mint).
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	forged := types.AuditEvent{
		Action:  "egress.deny", // not kernel.*
		Outcome: "denied",
	}
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{forged}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("non-kernel action: code = %d, want 400", w.Code)
	}
}

// failingRecorder records every event but returns an error on Record, modelling
// a durability failure on the "tamper-proof" audit stream.
type failingRecorder struct {
	events []types.AuditEvent
	err    error
}

func (r *failingRecorder) Record(_ context.Context, ev types.AuditEvent) error {
	r.events = append(r.events, ev)
	return r.err
}

// TestGroundtruthPartialBatchDoesNotCommitGoodEventsOnBadOne: a batch whose
// first event is valid
// (kernel.*, NULL run_id) but whose SECOND event is invalid (non-kernel action)
// must NOT silently commit the good event while returning a 400 — that loses
// events and miscounts. The whole batch is validated before anything commits, so
// a single bad event rejects the batch atomically and nothing is recorded.
func TestGroundtruthPartialBatchDoesNotCommitGoodEventsOnBadOne(t *testing.T) {
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)

	good := types.AuditEvent{
		Action:  groundtruth.ActionProcessExec, // kernel.* + NULL run_id => no DB needed
		Outcome: "success",
		Data:    json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","correlation":"unmapped"}`),
	}
	bad := types.AuditEvent{
		Action:  "egress.deny", // not kernel.* => rejected
		Outcome: "denied",
	}
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{good, bad}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("mixed batch code = %d, want 400 (whole batch rejected); body=%s", w.Code, w.Body.String())
	}
	// The GOOD event must NOT have been committed — validate-before-commit means
	// a rejected batch records nothing (no partial/lossy commit).
	for _, ev := range h.audit.events {
		if ev.Action == groundtruth.ActionProcessExec {
			t.Fatalf("good event was committed despite a bad event in the batch (partial commit / event loss)")
		}
	}
}

// TestGroundtruthAuditWriteFailureIsNon2xx: when the audit Record fails
// (durability failure on
// the tamper-proof stream), the endpoint must propagate a non-2xx so the sender
// retries (fail-closed durability) rather than reporting the events accepted.
func TestGroundtruthAuditWriteFailureIsNon2xx(t *testing.T) {
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	// Swap in a recorder that fails every write.
	fail := &failingRecorder{err: errors.New("audit store down")}
	h.srv.cfg.Audit = fail

	hb := groundtruth.HeartbeatEventWithDropped(0, 0, 0, nil) // kernel.* + NULL run_id => no DB needed
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{hb}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code/100 == 2 {
		t.Fatalf("audit write failed but endpoint reported success (code %d) — events would be silently lost; want non-2xx so the sender retries", w.Code)
	}
}

// TestGroundtruthClampsSuppliedFutureTime: a compromised/skewed sensor posting a
// heartbeat with Time far in the
// FUTURE must not have that Time trusted. /healthz computes ebpf_groundtruth
// health as Now().Sub(latest heartbeat Time) <= TTL, so a future Time makes the
// diff negative and pins "healthy" forever even after the sensor dies. The server
// FORCES ev.Time to its own clock, so the stream can still honestly degrade.
func TestGroundtruthClampsSuppliedFutureTime(t *testing.T) {
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	pinned := time.Now().Add(-time.Hour) // the server clock, an hour behind the real one and 100 days behind the supplied time
	h.srv.cfg.Now = func() time.Time { return pinned }

	future := time.Now().Add(100 * 24 * time.Hour)            // ~100 days ahead
	hb := groundtruth.HeartbeatEventWithDropped(0, 0, 0, nil) // kernel.* + NULL run_id => no DB needed
	hb.Time = future
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{hb}})
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	var found bool
	for _, ev := range h.audit.events {
		if ev.Action == groundtruth.ActionSensorHeartbeat {
			found = true
			if !ev.Time.Equal(pinned) {
				t.Fatalf("event Time = %s, want the server's own clock %s (the supplied future %s must not be trusted, so health can still degrade)", ev.Time, pinned, future)
			}
		}
	}
	if !found {
		t.Fatal("heartbeat not recorded")
	}
}

func TestGroundtruthEmptyBatch(t *testing.T) {
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, `{"events":[]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("empty batch: code = %d, want 202", w.Code)
	}
}

func TestHealthzEbpfUnavailableWithoutSensor(t *testing.T) {
	// With no Pool wired (and thus no heartbeat on record), /healthz must report the
	// ground-truth stream as unavailable — honest degradation, never a silent
	// claim that the stream exists.
	h := newHarness(t)
	w := do(t, h.srv, http.MethodGet, "/healthz", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("healthz code = %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	gt, ok := body["ebpf_groundtruth"].(map[string]any)
	if !ok {
		t.Fatalf("healthz missing ebpf_groundtruth object: %v", body["ebpf_groundtruth"])
	}
	if gt["state"] != "unavailable" {
		t.Errorf("ebpf_groundtruth.state = %v, want unavailable", gt["state"])
	}
}

// stubHeartbeatStore returns a fixed heartbeat from LatestOrganisationAuditEvent, and
// the same beat as its sensor's node row with counts that rose on it, so
// /healthz's ground-truth state can be exercised without a real Store/Pool. It
// embeds store.Store (nil) and overrides only the reads /healthz makes.
type stubHeartbeatStore struct {
	unsupportedRunStore
	ev types.AuditEvent
}

func (s stubHeartbeatStore) LatestOrganisationAuditEvent(context.Context, string, types.ActorType, string) (types.AuditEvent, error) {
	return s.ev, nil
}

func (stubHeartbeatStore) UpsertGroundtruthSensor(context.Context, store.GroundtruthSensor) error {
	return nil
}

func (s stubHeartbeatStore) ListGroundtruthSensors(_ context.Context, since time.Time) ([]store.GroundtruthSensor, error) {
	return beatAsNodeRow(s.ev, since), nil
}

// beatAsNodeRow is ev as its sensor's node row, with evidence at the beat (its
// counts rose on it), or none when ev is not after since.
func beatAsNodeRow(ev types.AuditEvent, since time.Time) []store.GroundtruthSensor {
	if !ev.Time.After(since) {
		return nil
	}
	var hb groundtruthBeat
	_ = json.Unmarshal(ev.Data, &hb)
	at := ev.Time
	return []store.GroundtruthSensor{{LastBeat: ev.Time, DroppedTotal: hb.DroppedTotal, ObservedTotal: hb.ObservedTotal,
		DroppedUnmapped: hb.DroppedUnmapped, ObservedByKind: hb.ObservedByKind, EvidenceAt: &at}}
}

// GetSiteConfig answers /healthz's other read (the sign-in help pair) with
// nothing configured.
func (stubHeartbeatStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}

// healthzEbpf GETs /healthz and returns its ebpf_groundtruth object.
func healthzEbpf(t *testing.T, h *harness) map[string]any {
	t.Helper()
	w := do(t, h.srv, http.MethodGet, "/healthz", "", "")
	if w.Code != http.StatusOK {
		t.Fatalf("healthz code = %d", w.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	gt, ok := body["ebpf_groundtruth"].(map[string]any)
	if !ok {
		t.Fatalf("healthz missing ebpf_groundtruth object: %v", body["ebpf_groundtruth"])
	}
	return gt
}

// TestHealthzEbpfIdleWhenNoEventsObserved: a fresh heartbeat proves the sidecar
// process is alive and reaching the control
// plane, but if it has mapped zero kernel events (Tetragon dead / wrong export
// path / no TracingPolicy) the stream is BLIND. /healthz must report "idle", not
// "healthy" — "heartbeat arriving" is not "kernel ground truth arriving".
func TestHealthzEbpfIdleWhenNoEventsObserved(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 0, 0, nil) // fresh beat, observed_total==0
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "idle" {
		t.Fatalf("ebpf_groundtruth.state = %v, want idle (heartbeat alive but zero kernel events observed = blind, not healthy)", gt["state"])
	}
	if gt["reason"] != "No kernel events observed" {
		t.Errorf("reason = %v, want the blind-sensor reason", gt["reason"])
	}
}

// TestHealthzEbpfIdleNamesBrokenCorrelation: a sensor that saw kernel events
// but could bind none of them to a run (a frozen correlator counter) must not
// report the same idle/observed_total:0 as a sensor seeing nothing at all —
// one is a quiet host, the other is a broken pipeline no amount of waiting
// fixes. The reason must say which of the two failures this is, and the count
// stays on the operator-gated /metrics, never in the anonymous body.
func TestHealthzEbpfIdleNamesBrokenCorrelation(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 0, 4812, nil) // saw 4,812, correlated none
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "idle" {
		t.Fatalf("ebpf_groundtruth.state = %v, want idle", gt["state"])
	}
	reason, _ := gt["reason"].(string)
	if !strings.Contains(reason, "none correlated") || strings.ContainsAny(reason, "0123456789") {
		t.Errorf("reason = %q, want it to name the correlation failure with no count", reason)
	}
	if body := do(t, h.srv, http.MethodGet, "/healthz", "", "").Body.String(); strings.Contains(body, "4812") {
		t.Errorf("anonymous /healthz carries the unmapped count:\n%s", body)
	}
	var m strings.Builder
	h.srv.writeEbpfGroundtruthCounters(context.Background(), &m)
	if !strings.Contains(m.String(), "wardyn_groundtruth_dropped_unmapped_total{node=\"\"} 4812\n") {
		t.Errorf("the gated scrape lacks the unmapped count:\n%s", m.String())
	}
}

// TestHealthzEbpfHealthyWhenEventsObserved is the companion: once real kernel
// events have been observed (observed_total>0) within the TTL, the stream is
// genuinely healthy.
func TestHealthzEbpfHealthyWhenEventsObserved(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 5, 0, nil)
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "healthy" {
		t.Fatalf("ebpf_groundtruth.state = %v, want healthy (events observed within TTL)", gt["state"])
	}
}

// TestHealthzEbpfDegradedWhenHeartbeatStale: /healthz is the operator's only
// liveness signal for ground truth, so a heartbeat older than ebpfHeartbeatTTL
// must read "degraded" even when it carried real kernel events (a reordered
// arm would let "healthy" win), a fresh one must not, and an hour-old beat is
// degraded whatever the TTL constant says (a TTL raised to "never stale").
func TestHealthzEbpfDegradedWhenHeartbeatStale(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name string
		age  time.Duration
		want string
	}{
		{"just inside the TTL", ebpfHeartbeatTTL - time.Second, "healthy"},
		{"just past the TTL", ebpfHeartbeatTTL + time.Second, "degraded"},
		{"an hour old", time.Hour, "degraded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.srv.cfg.Now = func() time.Time { return now }
			hb := groundtruth.HeartbeatEventWithDropped(0, 5, 0, nil) // events observed: healthy if fresh
			hb.Time = now.Add(-tc.age)
			h.srv.cfg.Store = stubHeartbeatStore{ev: hb}
			if got := healthzEbpf(t, h)["state"]; got != tc.want {
				t.Fatalf("ebpf_groundtruth.state = %v, want %s (heartbeat %s old)", got, tc.want, tc.age)
			}
		})
	}
}

// TestHealthzEbpfFutureDatedHeartbeatStillDegrades ties the clamp to its stated
// purpose: a heartbeat posted with a far-future Time is recorded at the
// server's clock, so once that clock passes the TTL the stream reads "degraded"
// instead of "healthy" forever.
func TestHealthzEbpfFutureDatedHeartbeatStillDegrades(t *testing.T) {
	h := newHarness(t)
	tok := h.mintGroundtruthToken(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 5, 0, nil)
	hb.Time = time.Now().Add(100 * 24 * time.Hour)
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{hb}})
	if w := do(t, h.srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body)); w.Code != http.StatusAccepted {
		t.Fatalf("code = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	var recorded types.AuditEvent
	for _, ev := range h.audit.events {
		if ev.Action == groundtruth.ActionSensorHeartbeat {
			recorded = ev
		}
	}
	if recorded.Action == "" {
		t.Fatal("the heartbeat was not recorded")
	}
	h.srv.cfg.Store = stubHeartbeatStore{ev: recorded}
	if got := healthzEbpf(t, h)["state"]; got != "healthy" {
		t.Fatalf("right after the post: state = %v, want healthy", got)
	}
	h.srv.cfg.Now = func() time.Time { return time.Now().Add(ebpfHeartbeatTTL + time.Minute) }
	if got := healthzEbpf(t, h)["state"]; got != "degraded" {
		t.Fatalf("past the TTL: state = %v, want degraded (a future-dated beat must not pin healthy)", got)
	}
}

// TestHealthzEbpfPartialWhenOneKindNeverArrives: a sensor that has mapped
// real events (observed_total>0) but only ever for one kind (a mis-scoped
// TracingPolicy that never fires for network.connect, say) must not read
// "healthy" like one seeing every required kind — the aggregate alone cannot
// tell them apart. With the per-kind breakdown published, this must report
// "partial" and name the missing kind. kernel.file.write is not in the
// required set (it fires only on a narrow credential-path write, so its
// absence is not a coverage gap — see
// TestHealthzEbpfHealthyWithoutFileWrite) and so is never named here.
func TestHealthzEbpfPartialWhenOneKindNeverArrives(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 9, 0, map[string]uint64{
		groundtruth.ActionProcessExec: 9, // network.connect NEVER arrived
	})
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "partial" {
		t.Fatalf("ebpf_groundtruth.state = %v, want partial (a REQUIRED kernel event kind never arrived)", gt["state"])
	}
	missing, ok := gt["missing_kinds"].([]any)
	if !ok || len(missing) != 1 || missing[0] != groundtruth.ActionNetworkConnect {
		t.Fatalf("missing_kinds = %v, want exactly [%s]", gt["missing_kinds"], groundtruth.ActionNetworkConnect)
	}
}

// TestHealthzEbpfHealthyWhenAllKindsArrive is the companion: once every
// required kernel event kind has been observed at least once, the stream is
// genuinely healthy — not merely "some events flowed".
func TestHealthzEbpfHealthyWhenAllKindsArrive(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 3, 0, map[string]uint64{
		groundtruth.ActionProcessExec:    1,
		groundtruth.ActionNetworkConnect: 1,
		groundtruth.ActionFileWrite:      1,
	})
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "healthy" {
		t.Fatalf("ebpf_groundtruth.state = %v, want healthy (every kind has arrived)", gt["state"])
	}
}

// TestHealthzEbpfHealthyWithoutFileWrite: requiring all three kernel event
// kinds — including kernel.file.write — before reporting "healthy" is wrong,
// because sensitive.go's own allowlist filter means file.write fires only on
// a write to a narrow credential-shaped path (~/.ssh, ~/.aws, ...), which
// most captures never touch; "healthy" would be chronically unreachable and
// nearly every capture would carry a spurious "partial coverage" caveat.
// exec+connect (both near-universal) having arrived must report healthy on
// their own, with zero file.write observed.
func TestHealthzEbpfHealthyWithoutFileWrite(t *testing.T) {
	h := newHarness(t)
	hb := groundtruth.HeartbeatEventWithDropped(0, 2, 0, map[string]uint64{
		groundtruth.ActionProcessExec:    1,
		groundtruth.ActionNetworkConnect: 1,
		// groundtruth.ActionFileWrite deliberately absent (0/never observed).
	})
	hb.Time = time.Now()
	h.srv.cfg.Store = stubHeartbeatStore{ev: hb}

	gt := healthzEbpf(t, h)
	if gt["state"] != "healthy" {
		t.Fatalf("ebpf_groundtruth.state = %v, want healthy (exec+connect arrived; file.write is not required)", gt["state"])
	}
	if _, has := gt["missing_kinds"]; has {
		t.Errorf("missing_kinds = %v, want absent on a healthy verdict", gt["missing_kinds"])
	}
}

// TestEbpfGroundtruthCaveat_OneLinePerState is
// other half: before this, the per-kind coverage state ebpfGroundtruthStatus
// computes existed ONLY on the admin-only /healthz endpoint — nowhere a
// Record Mode capture or a synthesized profile (the surfaces an operator
// actually reviews) would ever show it. ebpfGroundtruthCaveat is the shared
// one-liner reconcileRecordRun (RecordTaskResult.Caveats) and
// handleSynthesizeProfile (profileResponse.Warnings) each stamp — reading the
// SAME state ebpfGroundtruthStatus reports, so the two surfaces can never
// disagree about what "healthy" means. Only "healthy" (or no Store at all,
// though that path is untestable via the harness) omits a caveat.
func TestEbpfGroundtruthCaveat_OneLinePerState(t *testing.T) {
	cases := []struct {
		name      string
		noStore   bool // leave h.srv.cfg.Store nil (no sensor configured)
		hb        types.AuditEvent
		wantEmpty bool
		wantState string // substring the caveat must name
	}{
		{
			name:      "unavailable (no sensor configured at all)",
			noStore:   true,
			wantState: "unavailable",
		},
		{
			name: "idle (fresh heartbeat, zero events)",
			hb: func() types.AuditEvent {
				e := groundtruth.HeartbeatEventWithDropped(0, 0, 0, nil)
				e.Time = time.Now()
				return e
			}(),
			wantState: "idle",
		},
		{
			name: "partial (one kind never arrived)",
			hb: func() types.AuditEvent {
				e := groundtruth.HeartbeatEventWithDropped(0, 9, 0, map[string]uint64{groundtruth.ActionProcessExec: 9})
				e.Time = time.Now()
				return e
			}(),
			wantState: "partial",
		},
		{
			name: "healthy (every kind arrived) -> no caveat",
			hb: func() types.AuditEvent {
				e := groundtruth.HeartbeatEventWithDropped(0, 3, 0, map[string]uint64{
					groundtruth.ActionProcessExec:    1,
					groundtruth.ActionNetworkConnect: 1,
					groundtruth.ActionFileWrite:      1,
				})
				e.Time = time.Now()
				return e
			}(),
			wantEmpty: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			if !c.noStore {
				h.srv.cfg.Store = stubHeartbeatStore{ev: c.hb}
			}
			got := h.srv.hostSensorCaveat(context.Background())
			if c.wantEmpty {
				if got != "" {
					t.Fatalf("hostSensorCaveat = %q, want empty (healthy sensor has nothing to caveat)", got)
				}
				return
			}
			if got == "" || !strings.Contains(got, "Kernel ground truth") || !strings.Contains(got, c.wantState) {
				t.Fatalf("hostSensorCaveat = %q, want a one-line note naming %q", got, c.wantState)
			}
		})
	}
}

// notFoundStore is a minimal store.Store whose GetRun always reports
// ErrNotFound — modelling a stale/orphaned run_id (a DB reset/re-point, a
// purged run row, or a forged id) that names no real run.
type notFoundStore struct {
	unsupportedRunStore
}

func (notFoundStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, store.ErrNotFound
}

// TestGroundtruthUnknownRunIDDowngradesNotRejectsBatch: a batch with
// one event whose run_id is
// present-but-unknown (e.g. an orphaned container after a DB reset/re-point)
// must NOT 400 the whole batch — the sensor treats a 4xx as a non-retryable
// whole-batch drop, so every co-batched event would be permanently lost. The
// bad run_id is downgraded to unmapped instead, and the whole batch,
// including the co-batched good event, is accepted and recorded.
func TestGroundtruthUnknownRunIDDowngradesNotRejectsBatch(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, notFoundStore{}))
	tok := h.mintGroundtruthToken(t)

	staleRun := uuid.New() // present but names no real run per notFoundStore
	stale := types.AuditEvent{
		Action:  groundtruth.ActionProcessExec,
		RunID:   &staleRun,
		Target:  "/usr/bin/python3",
		Outcome: "success",
		Data:    json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","container_id":"abc123","correlation":"mapped"}`),
	}
	good := types.AuditEvent{
		Action:  groundtruth.ActionProcessExec, // NULL run_id, co-batched
		Target:  "/bin/true",
		Outcome: "success",
		Data:    json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","correlation":"unmapped"}`),
	}
	body, _ := json.Marshal(groundtruthBatch{Events: []types.AuditEvent{stale, good}})
	w := do(t, srv, http.MethodPost, "/api/v1/internal/groundtruth", tok, string(body))
	if w.Code != http.StatusAccepted {
		t.Fatalf("batch with a present-but-unknown run_id: code = %d, want 202 (downgrade, not reject); body=%s", w.Code, w.Body.String())
	}

	var sawStale, sawGood bool
	for _, ev := range h.audit.events {
		switch ev.Target {
		case "/usr/bin/python3":
			sawStale = true
			if ev.RunID != nil {
				t.Errorf("downgraded event run_id = %v, want nil (cleared)", *ev.RunID)
			}
			var data map[string]any
			if err := json.Unmarshal(ev.Data, &data); err != nil {
				t.Fatalf("decode downgraded event data: %v", err)
			}
			if data["correlation"] != "unmapped" {
				t.Errorf("downgraded event data.correlation = %v, want unmapped", data["correlation"])
			}
			if data["reason"] != "run_id_not_found" {
				t.Errorf("downgraded event data.reason = %v, want run_id_not_found", data["reason"])
			}
			if data["container_id"] != "abc123" {
				t.Errorf("downgraded event data.container_id = %v, want abc123 preserved", data["container_id"])
			}
		case "/bin/true":
			sawGood = true
		}
	}
	if !sawStale {
		t.Fatal("event with a present-but-unknown run_id was dropped, not downgraded and recorded")
	}
	if !sawGood {
		t.Fatal("co-batched good event was lost (would indicate the whole batch was still rejected)")
	}
}

// groundtruthRunReads answers GetRun for one known run and ErrNotFound for every other id, counting the reads per id.
type groundtruthRunReads struct {
	unsupportedRunStore
	known uuid.UUID
	mu    sync.Mutex
	reads map[uuid.UUID]int
}

func (c *groundtruthRunReads) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	c.mu.Lock()
	c.reads[id]++
	c.mu.Unlock()
	if id != c.known {
		return types.AgentRun{}, store.ErrNotFound
	}
	return types.AgentRun{ID: id}, nil
}

// A batch naming the same runs many times reads each distinct run once; an id with no row is still downgraded
// to unmapped and a known run's events keep their run.
func TestGroundtruthBatchReadsEachDistinctRunOnce(t *testing.T) {
	h := newHarness(t)
	st := &groundtruthRunReads{known: uuid.New(), reads: map[uuid.UUID]int{}}
	srv := New(baseTestConfig(h, st))
	stale := uuid.New()
	event := func(run uuid.UUID, target string) types.AuditEvent {
		return types.AuditEvent{Action: groundtruth.ActionProcessExec, RunID: &run, Target: target, Outcome: "success",
			Data: json.RawMessage(`{"stream":"ebpf","subtype":"process_exec","correlation":"mapped"}`)}
	}
	events := []types.AuditEvent{event(st.known, "/known/1"), event(stale, "/stale/1"), event(st.known, "/known/2"), event(stale, "/stale/2"), event(st.known, "/known/3")}
	body, _ := json.Marshal(groundtruthBatch{Events: events})
	if w := do(t, srv, http.MethodPost, "/api/v1/internal/groundtruth", h.mintGroundtruthToken(t), string(body)); w.Code != http.StatusAccepted {
		t.Fatalf("batch code = %d, want 202; body=%s", w.Code, w.Body.String())
	}
	if st.reads[st.known] != 1 || st.reads[stale] != 1 || len(st.reads) != 2 {
		t.Fatalf("run reads = %v, want one read for each of the two distinct ids", st.reads)
	}
	kept, dropped := 0, 0
	for _, ev := range h.audit.snapshot() {
		switch {
		case strings.HasPrefix(ev.Target, "/known/") && ev.RunID != nil && *ev.RunID == st.known:
			kept++
		case strings.HasPrefix(ev.Target, "/stale/") && ev.RunID == nil:
			dropped++
		}
	}
	if kept != 3 || dropped != 2 {
		t.Fatalf("recorded %d known-run events with their run and %d stale ones unmapped, want 3 and 2", kept, dropped)
	}
}
