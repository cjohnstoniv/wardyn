// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/recordmode"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestSynthesizeProfile_StampsEbpfGroundtruthCaveat is
// other call site: a synthesized profile
// (POST /api/v1/runs/{id}/profile) must carry the SAME one-line eBPF sensor
// coverage note reconcileRecordRun stamps onto RecordTaskResult.Caveats —
// before this fix, ebpf_groundtruth's per-kind state existed only on the
// admin-only /healthz endpoint, nowhere Record Mode's own review surfaces
// (this one included) would show it.
func TestSynthesizeProfile_StampsEbpfGroundtruthCaveat(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	hb := groundtruth.HeartbeatEventWithDropped(0, 9, 0, map[string]uint64{groundtruth.ActionProcessExec: 9}) // partial: 2 kinds never arrived
	hb.Time = time.Now()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo",
			State: types.RunCompleted, ConfinementClass: types.CC2},
		events:    []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org")},
		heartbeat: &hb,
	}
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("POST .../profile code = %d, body=%s", w.Code, w.Body.String())
	}
	var resp profileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	found := false
	for _, warn := range resp.Warnings {
		if strings.Contains(warn, "Kernel ground truth") && strings.Contains(warn, "partial") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %v, want one naming the partial eBPF sensor coverage", resp.Warnings)
	}
}

// TestSynthesizeProfile_ConfinedVerifyRunDoesNotMislabelDenials:
// handleSynthesizeProfile must not hardcode confined=false for a "workspace
// record" run whose own record_results entry (keyed by RunID — the exact
// discriminator reconcileRecordRun uses in workspace_run.go) says
// Confined=true. A confined replay's denials are the advertised containment
// proof working as designed, not an anomaly — recordmode.Capture's own doc
// comment — so labelling them "during open recording" is misleading security
// copy about a session that was never open. The handler looks up the matching
// RecordTaskResult and passes its real Confined flag through.
func TestSynthesizeProfile_ConfinedVerifyRunDoesNotMislabelDenials(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record",
			Agent: "claude-code", Repo: "org/repo", State: types.RunCompleted, ConfinementClass: types.CC2},
		events: []types.AuditEvent{
			egressAllowEvent(runID, "registry.npmjs.org"),
			{RunID: &runID, Action: "egress.deny", Outcome: "denied", Target: "off-policy.example.com",
				Data: mustJSON(map[string]any{"host": "off-policy.example.com", "rule_source": "ceiling"})},
		},
		importStateFake: importStateFake{ws: types.Workspace{
			ID:      wsID,
			Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/w", Target: "/home/agent/work"}},
			Status:  types.WorkspaceScanned,
			RecordResults: mustJSON(map[string]RecordTaskResult{
				"verify": {RunID: runID, Mode: "auto", Status: recordStatusRecorded, Confined: true},
			}),
		}},
	}
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)

	w := do(t, srv, http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("POST .../profile code = %d, body=%s", w.Code, w.Body.String())
	}
	var resp profileResponse
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, a := range resp.Observations.Anomalies {
		if strings.Contains(a, "during open recording") {
			t.Errorf("anomalies = %v, must not mislabel a confined replay's containment-proof denial as an open-recording anomaly", resp.Observations.Anomalies)
		}
	}
	found := false
	for _, d := range resp.Observations.Domains {
		if d.Host == "off-policy.example.com" && d.DenyCount > 0 {
			found = true
		}
	}
	if !found {
		t.Errorf("domains = %v, the deny must still be captured on the per-host observation", resp.Observations.Domains)
	}
}

// TestSynthesizeProfile_SkipsMCPSandboxEgress: a host only an MCP server's proxy reached is not observed and
// not in the synthesized profile; the agent's own host beside it is.
func TestSynthesizeProfile_SkipsMCPSandboxEgress(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	mcp := egressAllowEvent(runID, "api.vendor.test")
	mcp.Data = mustJSON(map[string]any{"host": "api.vendor.test", "method": "GET", "mcp_sandbox": "files"})
	fake := &recordStore{
		run: types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo",
			State: types.RunCompleted, ConfinementClass: types.CC2},
		events: []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org"), mcp},
	}
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowAllEgress: true, MinConfinementClass: types.CC2}
	w := do(t, New(cfg), http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("POST .../profile code = %d, body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "api.vendor.test") || !strings.Contains(w.Body.String(), "registry.npmjs.org") {
		t.Errorf("profile = %s, want registry.npmjs.org and no trace of the MCP server's api.vendor.test", w.Body.String())
	}
}

// Each synthesis holds the run's audit trail in memory, so only maxProfileSyntheses run at once on a
// replica: the next is refused with 429 (and Retry-After), and a refused or finished call gives its
// slot back.
func TestSynthesizeProfile_BoundsConcurrentSyntheses(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	fake := &recordStore{
		run:    types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo", State: types.RunCompleted, ConfinementClass: types.CC2},
		events: []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org")},
	}
	cfg := baseTestConfig(h, fake)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com"}, MinConfinementClass: types.CC2}
	srv := New(cfg)
	call := func() *httptest.ResponseRecorder {
		return do(t, srv, http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile", adminToken, "")
	}

	srv.profileSynth.Store(maxProfileSyntheses) // two syntheses already running
	w := call()
	if w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), reasonProfileSynthesisBusy) || w.Header().Get("Retry-After") == "" {
		t.Fatalf("a third synthesis = %d %s (Retry-After %q), want 429 %s", w.Code, w.Body.String(), w.Header().Get("Retry-After"), reasonProfileSynthesisBusy)
	}
	if n := srv.profileSynth.Load(); n != maxProfileSyntheses {
		t.Fatalf("a refused call changed the running count to %d, want %d", n, maxProfileSyntheses)
	}

	srv.profileSynth.Store(maxProfileSyntheses - 1) // one running: room for this one
	if w := call(); w.Code != http.StatusOK {
		t.Fatalf("a second synthesis = %d %s, want 200", w.Code, w.Body.String())
	}
	if n := srv.profileSynth.Load(); n != maxProfileSyntheses-1 {
		t.Fatalf("a finished call left the running count at %d, want %d", n, maxProfileSyntheses-1)
	}
}

// mcpReadStore is a recording's store with the run_mcp_sandboxes reader the PG store has, so a synthesis knows
// which grants the run's MCP servers hold.
type mcpReadStore struct {
	*recordStore
	*mcpRowsMem
}

// mcpSpyStore is mcpReadStore counting the run_mcp_sandboxes reads. With deleteOnRead the run is gone from the
// first read on, as retention deleting it, and its server rows with it, between a synthesis's reads leaves it.
type mcpSpyStore struct {
	mcpReadStore
	deleteOnRead bool
	reads        atomic.Int32
	deleted      atomic.Bool
}

func (s *mcpSpyStore) ListRunMCPSandboxes(ctx context.Context, runID uuid.UUID) ([]store.RunMCPSandbox, error) {
	s.reads.Add(1)
	if s.deleteOnRead {
		s.deleted.Store(true)
	}
	return s.mcpRowsMem.ListRunMCPSandboxes(ctx, runID)
}

func (s *mcpSpyStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	if s.deleted.Load() {
		return types.AgentRun{}, store.ErrNotFound
	}
	return s.recordStore.GetRun(ctx, id)
}

// synthMint is a successful credential.mint row of grantID on runID, stamped with server when it is not "".
func synthMint(runID, grantID uuid.UUID, server string) types.AuditEvent {
	data := map[string]any{"grant_id": grantID.String()}
	if server != "" {
		data["mcp_sandbox"] = server
	}
	return types.AuditEvent{RunID: &runID, Action: "credential.mint", Outcome: "success", Data: mustJSON(data)}
}

// synthAPIKeyGrant is runID's api_key grant id for host, valid in a synthesized profile.
func synthAPIKeyGrant(runID, id uuid.UUID, host string) types.CredentialGrant {
	return types.CredentialGrant{ID: id, RunID: runID, Spec: types.GrantSpec{Kind: types.GrantAPIKey, TTLSeconds: 3600,
		Scope: mustJSON(map[string]any{"host": host, "header": "Authorization", "format": "Bearer %s", "require_tls": true, "secret_name": host + "-key"})}}
}

// synthesizeFrom posts a profile synthesis of fake's run on st and decodes the 200 answer.
func synthesizeFrom(t *testing.T, fake *recordStore, st store.Store) profileResponse {
	t.Helper()
	cfg := baseTestConfig(newHarness(t), st)
	cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "agent-api.example", "vendor-api.example"},
		MinConfinementClass: types.CC2, EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}
	w := do(t, New(cfg), http.MethodPost, "/api/v1/runs/"+fake.run.ID.String()+"/profile", adminToken, "")
	var resp profileResponse
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
		t.Fatalf("POST .../profile = %d %s, want 200", w.Code, w.Body)
	}
	return resp
}

// TestSynthesizeProfile_AttributesMints: the profile's observations and eligible grants hold only the mints
// proven the agent's. A server's stamped mint and an unstamped mint of a grant a server holds are left out, with
// a warning; a store that cannot say which grants its servers hold proves none, and the synthesis still answers.
func TestSynthesizeProfile_AttributesMints(t *testing.T) {
	runID, agentGrant, serverGrant := uuid.New(), uuid.New(), uuid.New()
	mint := func(id uuid.UUID, server string) types.AuditEvent { return synthMint(runID, id, server) }
	grant := func(id uuid.UUID, host string) types.CredentialGrant { return synthAPIKeyGrant(runID, id, host) }
	servers := newMCPRowsMem(runID, "files")
	servers.rows[0].GrantIDs = []uuid.UUID{serverGrant}
	unreadable := newMCPRowsMem(runID)
	unreadable.listErr = errors.New("connection refused")
	for _, tc := range []struct {
		name  string
		store func(*recordStore) store.Store
		want  []uuid.UUID
		warn  string
	}{
		{"known server grants", func(f *recordStore) store.Store { return mcpReadStore{f, servers} }, []uuid.UUID{agentGrant}, serverGrant.String()},
		{"a store that keeps no MCP server rows", func(f *recordStore) store.Store { return f }, nil, "this store keeps no MCP server records"},
		{"a failed read", func(f *recordStore) store.Store { return mcpReadStore{f, unreadable} }, nil, "could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &recordStore{
				run: types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo",
					State: types.RunCompleted, ConfinementClass: types.CC2},
				events: []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org"),
					mint(agentGrant, ""), mint(serverGrant, "files"), mint(serverGrant, "")},
				grants: []types.CredentialGrant{grant(agentGrant, "agent-api.example"), grant(serverGrant, "vendor-api.example")},
			}
			resp := synthesizeFrom(t, fake, tc.store(fake))
			if !slices.Equal(resp.Observations.MintedGrantIDs, tc.want) {
				t.Errorf("observed minted grants = %v, want %v", resp.Observations.MintedGrantIDs, tc.want)
			}
			offered := resp.Proposed.InlinePolicy.EligibleGrants
			if strings.Contains(string(mustJSON(offered)), "vendor-api.example") || tc.want == nil && len(offered) != 0 {
				t.Errorf("eligible grants = %s, want none of the server's (and none at all when no mint is proven)", mustJSON(offered))
			}
			if !slices.ContainsFunc(resp.Warnings, func(warn string) bool { return strings.Contains(warn, tc.warn) }) {
				t.Errorf("warnings = %v, want one holding %q", resp.Warnings, tc.warn)
			}
			if len(resp.Observations.Domains) != 1 || resp.Observations.Domains[0].Host != "registry.npmjs.org" {
				t.Errorf("observed domains = %+v, want the agent's registry.npmjs.org kept", resp.Observations.Domains)
			}
		})
	}
}

// TestSynthesizeProfile_RunGoneAfterAnEmptyServerRead: an empty read of the run's MCP server rows proves the run
// has no server only while the run is there. Retention can delete the run, and its server rows with it, between
// the synthesis's reads; an old unstamped mint then proves nothing and is neither observed nor offered. A run
// still there with no server keeps its agent's mint.
func TestSynthesizeProfile_RunGoneAfterAnEmptyServerRead(t *testing.T) {
	runID, grantID := uuid.New(), uuid.New()
	for _, tc := range []struct {
		name    string
		deleted bool
		want    []uuid.UUID
	}{
		{"the run is deleted between the reads", true, nil},
		{"the run is still there", false, []uuid.UUID{grantID}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &recordStore{
				run: types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo",
					State: types.RunCompleted, ConfinementClass: types.CC2},
				events: []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org"), synthMint(runID, grantID, "")},
				grants: []types.CredentialGrant{synthAPIKeyGrant(runID, grantID, "agent-api.example")},
			}
			spy := &mcpSpyStore{mcpReadStore: mcpReadStore{fake, newMCPRowsMem(runID)}, deleteOnRead: tc.deleted}
			resp := synthesizeFrom(t, fake, spy)
			if n := spy.reads.Load(); n != 1 {
				t.Errorf("server row reads = %d, want 1", n)
			}
			if !slices.Equal(resp.Observations.MintedGrantIDs, tc.want) {
				t.Errorf("observed minted grants = %v, want %v", resp.Observations.MintedGrantIDs, tc.want)
			}
			gone := slices.ContainsFunc(resp.Warnings, func(warn string) bool { return strings.Contains(warn, "could not be found again") })
			if gone != tc.deleted || tc.deleted && len(resp.Proposed.InlinePolicy.EligibleGrants) != 0 {
				t.Errorf("warnings = %v, eligible grants = %s: want the unproven mint withheld, and said to be, only when the run is gone",
					resp.Warnings, mustJSON(resp.Proposed.InlinePolicy.EligibleGrants))
			}
		})
	}
}

// TestSynthesizeProfile_NoUnstampedMintReadsNoServers: with no unstamped mint to attribute, a synthesis reads
// none of the run's MCP server rows, and its observations are the capture's.
func TestSynthesizeProfile_NoUnstampedMintReadsNoServers(t *testing.T) {
	runID := uuid.New()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, Agent: "claude-code", Repo: "org/repo",
			State: types.RunCompleted, ConfinementClass: types.CC2},
		events: []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org"), synthMint(runID, uuid.New(), "files")},
	}
	spy := &mcpSpyStore{mcpReadStore: mcpReadStore{fake, newMCPRowsMem(runID, "files")}}
	resp := synthesizeFrom(t, fake, spy)
	if n := spy.reads.Load(); n != 0 {
		t.Errorf("server row reads = %d, want none with no unstamped mint", n)
	}
	if got, want := mustJSON(resp.Observations), mustJSON(recordmode.Capture(fake.events, false, recordmode.KernelWindow{})); string(got) != string(want) {
		t.Errorf("observations = %s, want the capture's %s", got, want)
	}
}
