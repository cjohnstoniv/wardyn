// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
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

// TestSynthesizeProfile_AttributesMints: the profile's observations and eligible grants hold only the mints
// proven the agent's. A server's stamped mint and an unstamped mint of a grant a server holds are left out, with
// a warning; a store that cannot say which grants its servers hold proves none, and the synthesis still answers.
func TestSynthesizeProfile_AttributesMints(t *testing.T) {
	runID, agentGrant, serverGrant := uuid.New(), uuid.New(), uuid.New()
	mint := func(id uuid.UUID, server string) types.AuditEvent {
		data := map[string]any{"grant_id": id.String()}
		if server != "" {
			data["mcp_sandbox"] = server
		}
		return types.AuditEvent{RunID: &runID, Action: "credential.mint", Outcome: "success", Data: mustJSON(data)}
	}
	grant := func(id uuid.UUID, host string) types.CredentialGrant {
		return types.CredentialGrant{ID: id, RunID: runID, Spec: types.GrantSpec{Kind: types.GrantAPIKey, TTLSeconds: 3600,
			Scope: mustJSON(map[string]any{"host": host, "header": "Authorization", "format": "Bearer %s", "require_tls": true, "secret_name": host + "-key"})}}
	}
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
			cfg := baseTestConfig(newHarness(t), tc.store(fake))
			cfg.DefaultPolicy = types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org", "agent-api.example", "vendor-api.example"},
				MinConfinementClass: types.CC2, EligibleGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}
			w := do(t, New(cfg), http.MethodPost, "/api/v1/runs/"+runID.String()+"/profile", adminToken, "")
			var resp profileResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
				t.Fatalf("POST .../profile = %d %s, want 200", w.Code, w.Body)
			}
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
