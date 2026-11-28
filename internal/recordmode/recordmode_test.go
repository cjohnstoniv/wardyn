// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recordmode

import (
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// audit-event builders (hand-built []types.AuditEvent, parsed via encoding/json)

// egressEvent builds an egress.<decision> audit event whose Data matches the map
// handlePostDecision marshals ({host,port,method,path,rule_source,approval_id}).
func egressEvent(decision egress.Decision, host, method, ruleSource string) types.AuditEvent {
	data, _ := json.Marshal(map[string]any{
		"host":        host,
		"port":        443,
		"method":      method,
		"path":        "/",
		"rule_source": ruleSource,
	})
	outcome := outcomeSuccess
	if decision == egress.Deny {
		outcome = "denied"
	}
	return types.AuditEvent{
		ID:        uuid.New(),
		ActorType: types.ActorAgent,
		Actor:     "spiffe://wardyn/agent-run/x",
		Action:    "egress." + string(decision),
		Target:    host,
		Outcome:   outcome,
		Data:      data,
	}
}

// mintEvent builds a credential.mint audit event (broker.auditMint shape).
func mintEvent(grantID uuid.UUID, outcome string) types.AuditEvent {
	data, _ := json.Marshal(map[string]any{
		"grant_id": grantID.String(),
		"scope":    json.RawMessage(`{"repos":["org/x"]}`),
		"jti":      "jti-" + grantID.String()[:8],
	})
	return types.AuditEvent{
		ID:        uuid.New(),
		ActorType: types.ActorAgent,
		Actor:     "spiffe://wardyn/agent-run/x",
		Action:    actionCredentialMint,
		Target:    grantID.String(),
		Outcome:   outcome,
		Data:      data,
	}
}

// kernelEvent builds a kernel.* ground-truth audit event from an EventData.
func kernelEvent(action, outcome string, d groundtruth.EventData) types.AuditEvent {
	data, _ := json.Marshal(d)
	return types.AuditEvent{
		ID:        uuid.New(),
		ActorType: types.ActorSystem,
		Actor:     groundtruth.SensorActor,
		Action:    action,
		Outcome:   outcome,
		Data:      data,
	}
}

func execEvent(argv []string, loader bool) types.AuditEvent {
	return kernelEvent(groundtruth.ActionProcessExec, outcomeSuccess, groundtruth.EventData{
		Stream: groundtruth.Stream, Subtype: groundtruth.SubtypeProcessExec,
		Argv: argv, Loader: loader, Correlation: groundtruth.CorrelationMapped,
	})
}

func connectEvent(dst string, corr groundtruth.Correlation, outcome string) types.AuditEvent {
	return kernelEvent(groundtruth.ActionNetworkConnect, outcome, groundtruth.EventData{
		Stream: groundtruth.Stream, Subtype: groundtruth.SubtypeNetworkConnect,
		Dst: dst, Correlation: corr,
	})
}

func fileWriteEvent(path string) types.AuditEvent {
	return kernelEvent(groundtruth.ActionFileWrite, outcomeSuccess, groundtruth.EventData{
		Stream: groundtruth.Stream, Subtype: groundtruth.SubtypeFileWrite,
		Path: path, Correlation: groundtruth.CorrelationMapped,
	})
}

// TestCapture: table-driven over hand-built event slices

func TestCapture(t *testing.T) {
	tests := []struct {
		name     string
		events   []types.AuditEvent
		confined bool
		kernel   KernelWindow
		check    func(t *testing.T, obs Observations)
	}{
		{
			name:   "empty input yields zero-value observations",
			events: nil,
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 0 || len(obs.MintedGrantIDs) != 0 || len(obs.ExecArgv0s) != 0 ||
					len(obs.FileWrites) != 0 || len(obs.Connects) != 0 || len(obs.Anomalies) != 0 {
					t.Fatalf("expected empty observations, got %+v", obs)
				}
			},
		},
		{
			name: "domain dedup and method union",
			events: []types.AuditEvent{
				egressEvent(egress.Allow, "api.github.com", "GET", "policy"),
				egressEvent(egress.Allow, "api.github.com", "POST", "policy"),
				egressEvent(egress.Allow, "API.GitHub.com", "get", "policy"), // case-folds to same host+method
			},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 1 {
					t.Fatalf("want 1 domain, got %d: %+v", len(obs.Domains), obs.Domains)
				}
				d := obs.Domains[0]
				if d.Host != "api.github.com" {
					t.Errorf("host = %q", d.Host)
				}
				if !reflect.DeepEqual(d.Methods, []string{"GET", "POST"}) {
					t.Errorf("methods = %v, want [GET POST]", d.Methods)
				}
				if d.AllowCount != 3 {
					t.Errorf("allow_count = %d, want 3", d.AllowCount)
				}
			},
		},
		{
			name: "deny captures anomaly and deny count, no allow",
			events: []types.AuditEvent{
				egressEvent(egress.Deny, "evil.example", "GET", "builtin:private-ip"),
			},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 1 || obs.Domains[0].DenyCount != 1 || obs.Domains[0].AllowCount != 0 {
					t.Fatalf("domain agg wrong: %+v", obs.Domains)
				}
				if !containsSubstr(obs.Anomalies, "egress.deny to evil.example") {
					t.Errorf("missing deny anomaly: %v", obs.Anomalies)
				}
				if !containsSubstr(obs.Anomalies, "rule_source=builtin:private-ip") {
					t.Errorf("anomaly missing rule_source: %v", obs.Anomalies)
				}
			},
		},
		{
			// A deny during a confined replay is the advertised
			// containment proof working as designed, not an anomaly a
			// synthesis must second-guess — it must still show up on the
			// per-host DomainObservation (nothing hidden), just not in
			// Anomalies, and never claim "during open recording" for a
			// session that was never open.
			name:     "confined deny captures deny count but NOT an anomaly",
			confined: true,
			events: []types.AuditEvent{
				egressEvent(egress.Deny, "off-policy.example", "GET", "builtin:private-ip"),
			},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 1 || obs.Domains[0].DenyCount != 1 {
					t.Fatalf("domain agg wrong: %+v", obs.Domains)
				}
				if len(obs.Anomalies) != 0 {
					t.Errorf("a confined deny must not be recorded as an anomaly, got %v", obs.Anomalies)
				}
			},
		},
		{
			name: "allow released by a live approval increments approval_count alongside allow_count",
			events: []types.AuditEvent{
				egressEvent(egress.Allow, "held.example", "GET", "approval:"+uuid.New().String()),
			},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 1 || obs.Domains[0].AllowCount != 1 || obs.Domains[0].ApprovalCount != 1 {
					t.Fatalf("domain agg wrong: %+v", obs.Domains)
				}
			},
		},
		{
			// Defensive: "approval:denied"/"approval:pending" (evaluate's
			// deny/hold arms in internal/egress/proxy/proxy.go) share the
			// "approval:" prefix with a released allow's "approval:<id>" (the
			// allow path of evaluate), but land on the deny/pending audit
			// actions, never allow — must never be miscounted.
			name: "deny/pending rule_source sharing the approval: prefix is never counted as an approval",
			events: []types.AuditEvent{
				egressEvent(egress.Deny, "denied.example", "GET", "approval:denied"),
				egressEvent(egress.Pending, "pending.example", "GET", "approval:pending"),
			},
			check: func(t *testing.T, obs Observations) {
				for _, d := range obs.Domains {
					if d.ApprovalCount != 0 {
						t.Errorf("domain %s: approval_count = %d, want 0 (deny/pending, not a released allow)", d.Host, d.ApprovalCount)
					}
				}
			},
		},
		{
			name: "successful mint captured, denied/failed mint ignored",
			events: []types.AuditEvent{
				mintEvent(fixedGrantA, outcomeSuccess),
				mintEvent(fixedGrantA, outcomeSuccess), // dup → one id
				mintEvent(fixedGrantB, "denied"),       // never minted
				mintEvent(fixedGrantC, outcomeFailure), // never minted
			},
			check: func(t *testing.T, obs Observations) {
				if !reflect.DeepEqual(obs.MintedGrantIDs, []uuid.UUID{fixedGrantA}) {
					t.Errorf("minted = %v, want [%s]", obs.MintedGrantIDs, fixedGrantA)
				}
			},
		},
		{
			name: "exec argv0 dedup; loader exec flagged anomaly",
			events: []types.AuditEvent{
				execEvent([]string{"/usr/bin/git", "status"}, false),
				execEvent([]string{"/usr/bin/git", "log"}, false), // dup argv0
				execEvent([]string{"/bin/sh", "-c", "x"}, false),
				execEvent([]string{"/lib64/ld-linux-x86-64.so.2", "./payload"}, true),
			},
			check: func(t *testing.T, obs Observations) {
				want := []string{"/bin/sh", "/lib64/ld-linux-x86-64.so.2", "/usr/bin/git"}
				if !reflect.DeepEqual(obs.ExecArgv0s, want) {
					t.Errorf("argv0s = %v, want %v", obs.ExecArgv0s, want)
				}
				if !containsSubstr(obs.Anomalies, "dynamic-linker exec") {
					t.Errorf("missing loader anomaly: %v", obs.Anomalies)
				}
			},
		},
		{
			name: "loader detected from path even when sensor loader flag is false",
			events: []types.AuditEvent{
				execEvent([]string{"/lib/ld-musl-x86_64.so.1", "./x"}, false), // flag false, path is a loader
			},
			check: func(t *testing.T, obs Observations) {
				if !containsSubstr(obs.Anomalies, "dynamic-linker exec") {
					t.Errorf("expected loader anomaly via IsDynamicLinker fallback: %v", obs.Anomalies)
				}
			},
		},
		{
			// the per-event correlation=unmapped branch is GONE. It
			// could not fire in production — an unmapped event is by definition
			// one that bound to no run, so the sidecar's gate drops it and what
			// survives carries a nil run_id, which the caller's own run-scoped
			// query excludes. Only a hand-built event like the one below ever
			// reached it. The failure anomaly, which is real, stays.
			name: "connect dedup; a failed connect is flagged, an unmapped one is not",
			events: []types.AuditEvent{
				connectEvent("10.0.0.5:443", groundtruth.CorrelationMapped, outcomeSuccess),
				connectEvent("10.0.0.5:443", groundtruth.CorrelationMapped, outcomeSuccess), // dup
				connectEvent("169.254.169.254:80", groundtruth.CorrelationUnmapped, outcomeFailure),
			},
			check: func(t *testing.T, obs Observations) {
				want := []string{"10.0.0.5:443", "169.254.169.254:80"}
				if !reflect.DeepEqual(obs.Connects, want) {
					t.Errorf("connects = %v, want %v", obs.Connects, want)
				}
				if containsSubstr(obs.Anomalies, "unmapped kernel connect") {
					t.Errorf("per-event unmapped anomaly is dead code and must not fire: %v", obs.Anomalies)
				}
				if !containsSubstr(obs.Anomalies, "outcome=failure") {
					t.Errorf("missing failure anomaly: %v", obs.Anomalies)
				}
			},
		},
		{
			// The signal that REPLACES it: the sensor correlated NOTHING while
			// dropping events. Drops alone are not it — see the next case.
			name:   "a sensor that correlated nothing while dropping is an anomaly",
			events: []types.AuditEvent{egressEvent(egress.Allow, "pypi.org", "GET", "policy")},
			kernel: KernelWindow{Beat: true, DroppedUnmapped: 7, ObservedTotal: 0},
			check: func(t *testing.T, obs Observations) {
				want := fmt.Sprintf(sensorCorrelatedNothingAnomaly, 7)
				if !containsSubstr(obs.Anomalies, want) {
					t.Errorf("missing broken-correlation anomaly: %v", obs.Anomalies)
				}
			},
		},
		{
			// SR-1: dropped_unmapped is CUMULATIVE and counts every host event
			// outside a sandbox, so it is non-zero on any host that does
			// anything. Firing on it alone stamped a proxy-bypass anomaly on
			// every clean capture. A sensor correlating events is working.
			name:   "drops on a sensor that IS correlating are ordinary host activity",
			events: []types.AuditEvent{egressEvent(egress.Allow, "pypi.org", "GET", "policy")},
			kernel: KernelWindow{Beat: true, DroppedUnmapped: 7, ObservedTotal: 12},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Anomalies) != 0 {
					t.Errorf("anomalies = %v, want none: the sensor mapped 12 events, so the 7 drops "+
						"are host activity outside any sandbox", obs.Anomalies)
				}
			},
		},
		{
			name:   "a beat with no unmapped drops is not an anomaly",
			events: []types.AuditEvent{egressEvent(egress.Allow, "pypi.org", "GET", "policy")},
			kernel: KernelWindow{Beat: true},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Anomalies) != 0 {
					t.Errorf("anomalies = %v, want none", obs.Anomalies)
				}
			},
		},
		{
			name:   "a count with no beat in the window says nothing",
			events: []types.AuditEvent{egressEvent(egress.Allow, "pypi.org", "GET", "policy")},
			kernel: KernelWindow{DroppedUnmapped: 7, ObservedTotal: 0},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Anomalies) != 0 {
					t.Errorf("anomalies = %v, want none (no heartbeat inside the capture window)", obs.Anomalies)
				}
			},
		},
		{
			name: "sensitive file writes deduped and sorted",
			events: []types.AuditEvent{
				fileWriteEvent("/etc/passwd"),
				fileWriteEvent("/root/.ssh/authorized_keys"),
				fileWriteEvent("/etc/passwd"), // dup
			},
			check: func(t *testing.T, obs Observations) {
				want := []string{"/etc/passwd", "/root/.ssh/authorized_keys"}
				if !reflect.DeepEqual(obs.FileWrites, want) {
					t.Errorf("file_writes = %v, want %v", obs.FileWrites, want)
				}
				if len(obs.Anomalies) != 0 {
					t.Errorf("file writes must not produce anomalies, got %v", obs.Anomalies)
				}
			},
		},
		{
			name: "unrelated actions are ignored",
			events: []types.AuditEvent{
				{Action: "identity.issue", Outcome: outcomeSuccess, Data: json.RawMessage(`{"x":1}`)},
				{Action: "policy.update", Outcome: outcomeSuccess, Data: json.RawMessage(`{}`)},
				egressEvent(egress.Allow, "pypi.org", "GET", "policy"),
			},
			check: func(t *testing.T, obs Observations) {
				if len(obs.Domains) != 1 || obs.Domains[0].Host != "pypi.org" {
					t.Fatalf("expected only pypi.org domain, got %+v", obs.Domains)
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tt.check(t, Capture(tt.events, tt.confined, tt.kernel))
		})
	}
}

// mcpSandboxEgress is ev as an MCP server's proxy writes it: labelled with its server's key.
func mcpSandboxEgress(ev types.AuditEvent, key string) types.AuditEvent {
	var data map[string]any
	_ = json.Unmarshal(ev.Data, &data)
	data["mcp_sandbox"] = key
	ev.Data, _ = json.Marshal(data)
	return ev
}

// TestCaptureSkipsMCPSandboxEgress: an MCP server's allow, deny and pending rows are not the agent's, so the
// capture observes none of them, raises no anomaly for its deny and leaves a confined replay clean; the
// agent's own rows beside them are captured as before.
func TestCaptureSkipsMCPSandboxEgress(t *testing.T) {
	mcp := []types.AuditEvent{
		mcpSandboxEgress(egressEvent(egress.Allow, "api.vendor.test", "GET", "policy"), "files"),
		mcpSandboxEgress(egressEvent(egress.Deny, "evil.test", "GET", "policy:denied"), "files"),
		mcpSandboxEgress(egressEvent(egress.Pending, "pkg.vendor.test", "GET", "approval:pending"), "files"),
	}
	agent := egressEvent(egress.Allow, "api.github.com", "GET", "policy")
	obs := Capture(append(slices.Clone(mcp), agent), false, KernelWindow{})
	if len(obs.Domains) != 1 || obs.Domains[0].Host != "api.github.com" || len(obs.Anomalies) != 0 {
		t.Fatalf("open capture = %+v, want only the agent's api.github.com and no anomaly", obs)
	}
	if replay := Capture(mcp, true, KernelWindow{}); !CleanReplay(replay.Domains, false) {
		t.Errorf("a confined replay with only an MCP server's deny and hold is not clean: %+v", replay.Domains)
	}
	agentDeny := egressEvent(egress.Deny, "evil.test", "GET", "policy:denied")
	if obs := Capture(append(slices.Clone(mcp), agentDeny), false, KernelWindow{}); len(obs.Anomalies) == 0 || CleanReplay(obs.Domains, false) {
		t.Errorf("control: the agent's own deny is not captured: %+v", obs)
	}
}

// TestCaptureOrderIndependent asserts the captured Observations are identical
// regardless of the order the events were recorded in (determinism guarantee).
func TestCaptureOrderIndependent(t *testing.T) {
	events := []types.AuditEvent{
		egressEvent(egress.Allow, "api.github.com", "GET", "policy"),
		egressEvent(egress.Deny, "evil.example", "POST", "policy"),
		egressEvent(egress.Allow, "api.github.com", "POST", "policy"),
		mintEvent(fixedGrantB, outcomeSuccess),
		mintEvent(fixedGrantA, outcomeSuccess),
		execEvent([]string{"/usr/bin/git"}, false),
		connectEvent("1.2.3.4:443", groundtruth.CorrelationUnmapped, outcomeSuccess),
		fileWriteEvent("/etc/hosts"),
	}
	forward := Capture(events, false, KernelWindow{})

	reversed := make([]types.AuditEvent, len(events))
	for i := range events {
		reversed[i] = events[len(events)-1-i]
	}
	backward := Capture(reversed, false, KernelWindow{})

	if !reflect.DeepEqual(forward, backward) {
		t.Fatalf("Capture is order-dependent:\n forward=%+v\nbackward=%+v", forward, backward)
	}
}

// TestCleanReplay

func TestCleanReplay(t *testing.T) {
	tests := []struct {
		name      string
		obs       []DomainObservation
		truncated bool
		want      bool
	}{
		{
			name: "clean: allow-only observations, not truncated",
			obs: []DomainObservation{
				{Host: "pypi.org", AllowCount: 3},
				{Host: "api.github.com", AllowCount: 1},
			},
			want: true,
		},
		{
			name: "empty observations, not truncated is clean",
			obs:  nil,
			want: true,
		},
		{
			name: "a deny anywhere is caught",
			obs: []DomainObservation{
				{Host: "pypi.org", AllowCount: 3},
				{Host: "evil.example", DenyCount: 1},
			},
			want: false,
		},
		{
			name: "a pending anywhere is caught",
			obs: []DomainObservation{
				{Host: "pypi.org", AllowCount: 3},
				{Host: "files.pythonhosted.org", PendingCount: 1},
			},
			want: false,
		},
		{
			name: "an allow released by a live approval must not earn a green",
			obs: []DomainObservation{
				{Host: "pypi.org", AllowCount: 1, ApprovalCount: 1},
			},
			want: false,
		},
		{
			name: "truncated capture is never clean, even with all-allow observations",
			obs: []DomainObservation{
				{Host: "pypi.org", AllowCount: 3},
			},
			truncated: true,
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := CleanReplay(tt.obs, tt.truncated); got != tt.want {
				t.Errorf("CleanReplay(%+v, truncated=%v) = %v, want %v", tt.obs, tt.truncated, got, tt.want)
			}
		})
	}
}

// TestSynthesize

func TestSynthesize(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), ConfinementClass: types.CC2}

	t.Run("forced invariants always hold", func(t *testing.T) {
		// Even with allow-all-looking evidence, allow_all_egress must be false
		// and first_use_approval must be true.
		obs := Capture([]types.AuditEvent{
			egressEvent(egress.Allow, "api.anthropic.com", "POST", "policy"),
		}, false, KernelWindow{})
		spec, _ := Synthesize(obs, nil, run)
		if spec.AllowAllEgress {
			t.Error("allow_all_egress must be forced false")
		}
		if !spec.FirstUseApproval.RaisesApproval() {
			t.Error("first_use_approval must be forced true")
		}
		if len(spec.AllowedMethods) != 0 {
			t.Errorf("allowed_methods must be empty, got %v", spec.AllowedMethods)
		}
		if spec.MinConfinementClass != types.CC2 {
			t.Errorf("min_confinement_class = %q, want CC2", spec.MinConfinementClass)
		}
	})

	t.Run("allowed domains are exact, deduped, sorted; denied/pending excluded", func(t *testing.T) {
		obs := Capture([]types.AuditEvent{
			egressEvent(egress.Allow, "pypi.org", "GET", "policy"),
			egressEvent(egress.Allow, "api.github.com", "GET", "policy"),
			egressEvent(egress.Deny, "denied.example", "GET", "policy"),
			egressEvent(egress.Pending, "pending.example", "GET", "policy"),
		}, false, KernelWindow{})
		spec, warns := Synthesize(obs, nil, run)
		want := []string{"api.github.com", "pypi.org"}
		if !reflect.DeepEqual(spec.AllowedDomains, want) {
			t.Errorf("allowed_domains = %v, want %v", spec.AllowedDomains, want)
		}
		for _, d := range spec.AllowedDomains {
			if strings.Contains(d, "*") {
				t.Errorf("allowed_domains must never auto-wildcard, got %q", d)
			}
		}
		if !containsSubstr(warns, "denied.example") || !containsSubstr(warns, "pending.example") {
			t.Errorf("expected exclusion warnings for denied/pending hosts: %v", warns)
		}
	})

	t.Run("empty input denies all egress with warning", func(t *testing.T) {
		spec, warns := Synthesize(Capture(nil, false, KernelWindow{}), nil, run)
		if spec.AllowAllEgress || len(spec.AllowedDomains) != 0 {
			t.Errorf("empty recording must produce empty default-deny egress: %+v", spec)
		}
		if !spec.FirstUseApproval.RaisesApproval() {
			t.Error("first_use_approval must be true even on empty input")
		}
		if !containsSubstr(warns, "no allowed egress observed") {
			t.Errorf("expected no-egress warning: %v", warns)
		}
	})

	// F4-F1 (Appendix A V8): policy.go's AllowedDomains carries no `omitempty`,
	// so a nil slice serializes as `allowed_domains: null` — the TypeError
	// profile-review.tsx's `(inline_policy.allowed_domains ?? [])` guards
	// client-side. The Go producer should not hand a null array out in the
	// first place: an empty recording must synthesize an empty ARRAY, never a
	// nil one.
	t.Run("empty input never leaves AllowedDomains nil on the wire", func(t *testing.T) {
		spec, _ := Synthesize(Capture(nil, false, KernelWindow{}), nil, run)
		if spec.AllowedDomains == nil {
			t.Fatal("AllowedDomains must be an empty slice, not nil — it marshals to `null` on the wire")
		}
		b, err := json.Marshal(spec)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		if strings.Contains(string(b), `"allowed_domains":null`) {
			t.Errorf("allowed_domains serialized as null: %s", b)
		}
	})

	t.Run("grant lookup: minted grants included by id, github scope warned", func(t *testing.T) {
		ghSpec := types.GrantSpec{
			Kind:  types.GrantGitHubToken,
			Scope: json.RawMessage(`{"repos":["org/x"],"permissions":{"contents":"write","pull_requests":"write"}}`),
		}
		apiSpec := types.GrantSpec{
			Kind:  types.GrantAPIKey,
			Scope: json.RawMessage(`{"host":"api.example","secret_name":"k"}`),
		}
		runGrants := []types.CredentialGrant{
			{ID: fixedGrantA, RunID: run.ID, Spec: ghSpec},
			{ID: fixedGrantB, RunID: run.ID, Spec: apiSpec},
			{ID: fixedGrantC, RunID: run.ID, Spec: apiSpec}, // never minted → excluded
		}
		obs := Capture([]types.AuditEvent{
			mintEvent(fixedGrantA, outcomeSuccess),
			mintEvent(fixedGrantB, outcomeSuccess),
		}, false, KernelWindow{})
		spec, warns := Synthesize(obs, runGrants, run)
		if len(spec.EligibleGrants) != 2 {
			t.Fatalf("want 2 eligible grants (only the minted ones), got %d: %+v", len(spec.EligibleGrants), spec.EligibleGrants)
		}
		// Order follows sorted MintedGrantIDs; assert the set of kinds is present.
		kinds := map[types.GrantKind]bool{}
		for _, g := range spec.EligibleGrants {
			kinds[g.Kind] = true
		}
		if !kinds[types.GrantGitHubToken] || !kinds[types.GrantAPIKey] {
			t.Errorf("eligible grant kinds = %v, want github_token+api_key", kinds)
		}
		if !containsSubstr(warns, "contents:write") || !containsSubstr(warns, "pull_requests:write") {
			t.Errorf("expected github scope intersection warning with permissions: %v", warns)
		}
	})

	t.Run("minted grant absent from catalog warns and is omitted", func(t *testing.T) {
		obs := Capture([]types.AuditEvent{mintEvent(fixedGrantA, outcomeSuccess)}, false, KernelWindow{})
		spec, warns := Synthesize(obs, nil, run) // empty catalog
		if len(spec.EligibleGrants) != 0 {
			t.Errorf("unknown grant must be omitted, got %+v", spec.EligibleGrants)
		}
		if !containsSubstr(warns, "not found among run grants") {
			t.Errorf("expected not-found warning: %v", warns)
		}
	})

	t.Run("confinement class left empty and warns when run has none", func(t *testing.T) {
		spec, warns := Synthesize(Capture(nil, false, KernelWindow{}), nil, types.AgentRun{})
		if spec.MinConfinementClass != "" {
			t.Errorf("min_confinement_class = %q, want empty", spec.MinConfinementClass)
		}
		if !containsSubstr(warns, "left empty") {
			t.Errorf("expected left-empty confinement warning: %v", warns)
		}
	})

	t.Run("workspace mounts not synthesized; mount-target write warns", func(t *testing.T) {
		obs := Capture([]types.AuditEvent{
			fileWriteEvent("/workspace/app/secret.txt"),
			fileWriteEvent("/etc/passwd"),
		}, false, KernelWindow{})
		spec, warns := Synthesize(obs, nil, run)
		if len(spec.WorkspaceMounts) != 0 {
			t.Errorf("workspace_mounts must never be synthesized, got %+v", spec.WorkspaceMounts)
		}
		if !containsSubstr(warns, "host-mount target prefix") {
			t.Errorf("expected mount-usage warning: %v", warns)
		}
	})

	t.Run("anomalies and kernel surface flow into warnings", func(t *testing.T) {
		obs := Capture([]types.AuditEvent{
			egressEvent(egress.Deny, "evil.example", "GET", "policy"),
			execEvent([]string{"/usr/bin/curl"}, false),
			connectEvent("8.8.8.8:53", groundtruth.CorrelationUnmapped, outcomeSuccess),
		}, false, KernelWindow{})
		_, warns := Synthesize(obs, nil, run)
		if !containsSubstr(warns, "anomaly: egress.deny to evil.example") {
			t.Errorf("expected deny anomaly surfaced as warning: %v", warns)
		}
		if !containsSubstr(warns, "no exec-allowlist") {
			t.Errorf("expected exec-surface warning: %v", warns)
		}
		if !containsSubstr(warns, "connect destination(s)") {
			t.Errorf("expected connect-surface warning: %v", warns)
		}
	})
}

// TestSynthesizeDeterministic asserts the same Observations yield byte-identical
// spec + warnings on repeated calls (no map-iteration nondeterminism).
func TestSynthesizeDeterministic(t *testing.T) {
	run := types.AgentRun{ID: uuid.New(), ConfinementClass: types.CC1}
	runGrants := []types.CredentialGrant{
		{ID: fixedGrantA, Spec: types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{"permissions":{"contents":"write","issues":"read"}}`)}},
		{ID: fixedGrantB, Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"h"}`)}},
	}
	obs := Capture([]types.AuditEvent{
		egressEvent(egress.Allow, "b.example", "GET", "policy"),
		egressEvent(egress.Allow, "a.example", "POST", "policy"),
		egressEvent(egress.Deny, "c.example", "GET", "policy"),
		mintEvent(fixedGrantA, outcomeSuccess),
		mintEvent(fixedGrantB, outcomeSuccess),
		execEvent([]string{"/usr/bin/git"}, false),
		fileWriteEvent("/work/out"),
	}, false, KernelWindow{})

	spec1, warns1 := Synthesize(obs, runGrants, run)
	for i := 0; i < 25; i++ {
		spec2, warns2 := Synthesize(obs, runGrants, run)
		if !reflect.DeepEqual(spec1, spec2) {
			t.Fatalf("spec not deterministic on iter %d:\n%+v\n%+v", i, spec1, spec2)
		}
		if !reflect.DeepEqual(warns1, warns2) {
			t.Fatalf("warnings not deterministic on iter %d:\n%v\n%v", i, warns1, warns2)
		}
	}
	// Sanity: the github permission summary is itself sorted.
	if got := githubPermSummary(runGrants[0].Spec.Scope); got != "{contents:write, issues:read}" {
		t.Errorf("githubPermSummary = %q, want sorted {contents:write, issues:read}", got)
	}
}

// helpers + fixed ids (kept stable so sorted-order assertions are reproducible)

var (
	fixedGrantA = uuid.MustParse("11111111-1111-1111-1111-111111111111")
	fixedGrantB = uuid.MustParse("22222222-2222-2222-2222-222222222222")
	fixedGrantC = uuid.MustParse("33333333-3333-3333-3333-333333333333")
)

// containsSubstr reports whether any element of ss contains sub.
func containsSubstr(ss []string, sub string) bool {
	for _, s := range ss {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// TestMintedGrantIDsSorted pins the by-string sort order of minted grant ids.
func TestMintedGrantIDsSorted(t *testing.T) {
	obs := Capture([]types.AuditEvent{
		mintEvent(fixedGrantC, outcomeSuccess),
		mintEvent(fixedGrantA, outcomeSuccess),
		mintEvent(fixedGrantB, outcomeSuccess),
	}, false, KernelWindow{})
	got := make([]string, len(obs.MintedGrantIDs))
	for i, id := range obs.MintedGrantIDs {
		got[i] = id.String()
	}
	want := []string{fixedGrantA.String(), fixedGrantB.String(), fixedGrantC.String()}
	if !sort.StringsAreSorted(got) || !reflect.DeepEqual(got, want) {
		t.Errorf("minted ids = %v, want sorted %v", got, want)
	}
}

// TestAttributeMints: a minted grant is observed and offered as the agent's only when proven so. A mint an MCP
// server's proxy stamped never is. An unstamped mint of a grant one of the run's servers holds is ambiguous and
// left out, with a warning. With the servers' grants unknown no mint is proven. Every other observation stays.
func TestAttributeMints(t *testing.T) {
	agent, server := fixedGrantA, fixedGrantB
	grant := func(id uuid.UUID, host string) types.CredentialGrant {
		return types.CredentialGrant{ID: id, Spec: types.GrantSpec{Kind: types.GrantAPIKey,
			Scope: json.RawMessage(`{"host":"` + host + `","require_tls":true,"secret_name":"` + host + `-key"}`)}}
	}
	grants := []types.CredentialGrant{grant(agent, "agent-api.test"), grant(server, "vendor-api.test")}
	agentMint := mintEvent(agent, outcomeSuccess)
	serverMint := mcpSandboxEgress(mintEvent(server, outcomeSuccess), "files")
	unstamped := mintEvent(server, outcomeSuccess) // a server's mint written before the broker stamped mints
	others := []types.AuditEvent{egressEvent(egress.Allow, "api.github.com", "GET", "policy"), execEvent([]string{"/usr/bin/git"}, false)}
	events := func(evs ...types.AuditEvent) []types.AuditEvent { return append(evs, others...) }

	if got := Capture([]types.AuditEvent{serverMint}, false, KernelWindow{}).MintedGrantIDs; len(got) != 0 {
		t.Fatalf("a stamped server mint was captured as the agent's: %v", got)
	}
	for _, tc := range []struct {
		name     string
		events   []types.AuditEvent
		attr     MintAttribution
		want     []uuid.UUID // the minted ids, and the grants offered in eligible_grants
		wantWarn string      // a warning holding this; "" wants no warning about an MCP server
	}{
		{"(a) agent and server mints of different grants", events(agentMint, serverMint),
			KnownServerGrants([]uuid.UUID{server}), []uuid.UUID{agent}, ""},
		{"(b) a stamped and an unstamped mint of a server's grant", events(agentMint, serverMint, unstamped),
			KnownServerGrants([]uuid.UUID{server}), []uuid.UUID{agent}, server.String()},
		{"(c) an unstamped mint of a server's grant, no stamped sibling", events(agentMint, unstamped),
			KnownServerGrants([]uuid.UUID{server}), []uuid.UUID{agent}, server.String()},
		{"(d) known empty: every unstamped mint is the agent's", events(agentMint, unstamped),
			KnownServerGrants(nil), []uuid.UUID{agent, server}, ""},
		{"(e) unknown: the store keeps no MCP server rows", events(agentMint, unstamped),
			UnknownServerGrants("this store keeps no MCP server records"), nil, "this store keeps no MCP server records"},
		{"(f) unknown: the read failed", events(agentMint, unstamped),
			UnknownServerGrants("the run's MCP server records could not be read"), nil, "the run's MCP server records could not be read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs, warns := AttributeMints(Capture(tc.events, false, KernelWindow{}), tc.attr)
			spec, synthWarns := Synthesize(obs, grants, types.AgentRun{ID: uuid.New(), ConfinementClass: types.CC2})
			warns = append(warns, synthWarns...)
			if !slices.Equal(obs.MintedGrantIDs, tc.want) {
				t.Errorf("minted ids = %v, want %v", obs.MintedGrantIDs, tc.want)
			}
			var offered []string
			for _, g := range spec.EligibleGrants {
				offered = append(offered, string(g.Scope))
			}
			var wantOffered []string
			for _, g := range grants {
				if slices.Contains(tc.want, g.ID) {
					wantOffered = append(wantOffered, string(g.Spec.Scope))
				}
			}
			if !slices.Equal(offered, wantOffered) {
				t.Errorf("eligible grants = %v, want %v", offered, wantOffered)
			}
			if tc.wantWarn == "" && containsSubstr(warns, "MCP server") || tc.wantWarn != "" && !containsSubstr(warns, tc.wantWarn) {
				t.Errorf("warnings = %v, want one holding %q", warns, tc.wantWarn)
			}
			if len(obs.Domains) != 1 || obs.Domains[0].Host != "api.github.com" || !slices.Equal(spec.AllowedDomains, []string{"api.github.com"}) ||
				!slices.Equal(obs.ExecArgv0s, []string{"/usr/bin/git"}) {
				t.Errorf("the other observations were not kept: %+v, allowed_domains %v", obs, spec.AllowedDomains)
			}
		})
	}
}
