// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestProxyOutage_NilForDefault(t *testing.T) {
	if got := proxyOutage(types.DefaultOutageTerms()); got != nil {
		t.Fatalf("proxyOutage(default) = %+v, want nil", got)
	}
	got := proxyOutage(types.OutageTerms{AllowanceSec: 1800, Strict: true})
	if got == nil || got.AllowanceS != 1800 || !got.Strict {
		t.Fatalf("proxyOutage(1800 strict) = %+v", got)
	}
	if got := proxyOutage(types.OutageTerms{AllowanceSec: 7200}); got == nil || got.AllowanceS != 7200 || got.Strict {
		t.Fatalf("proxyOutage(7200) = %+v", got)
	}
}

func TestProxyOutage_NilForUnattendedOnly(t *testing.T) {
	if got := proxyOutage(types.OutageTerms{AllowanceSec: 3600, EndUnattended: true}); got != nil {
		t.Fatalf("proxyOutage(default allowance, end unattended) = %+v, want nil: the choice is the control plane's alone", got)
	}
}

func TestSidecarPolicyDropsOutage(t *testing.T) {
	in := types.RunPolicySpec{Outage: &types.OutageControls{AllowanceMinutes: 30, Strict: true}}
	if got := sidecarPolicy(in, dispatchParams{}); got.Outage != nil {
		t.Fatalf("sidecarPolicy kept outage %+v", got.Outage)
	}
	if in.Outage == nil {
		t.Fatal("sidecarPolicy cleared the caller's outage")
	}
}

// TestSidecarPolicyDropsLocalFolders: the proxy reads no local folder walls, so its config leaves the key off
// for a proxy that predates it, without editing the run's own policy.
func TestSidecarPolicyDropsLocalFolders(t *testing.T) {
	in := types.RunPolicySpec{LocalFolders: &types.LocalFolderRules{DenyPull: true}}
	if got := sidecarPolicy(in, dispatchParams{}); got.LocalFolders != nil {
		t.Fatalf("sidecarPolicy kept local_folders %+v", got.LocalFolders)
	}
	if in.LocalFolders == nil {
		t.Fatal("sidecarPolicy cleared the caller's local_folders")
	}
}

// TestEncodeRevivedConfigDropsEveryControlPlaneKey: a revive leaves off the same policy keys dispatch does
// (stripControlPlanePolicy), on the copy it marshals, never on the caller's config.
func TestEncodeRevivedConfigDropsEveryControlPlaneKey(t *testing.T) {
	cfg := &proxy.Config{RunID: uuid.New(), RunToken: "tok", ControlPlaneURL: "https://wardynd:8443",
		ControlPlaneCAPEM: string(testHopCA(t).CertPEM)}
	cfg.Policy = types.RunPolicySpec{
		Recording: types.RecordingTerminal, RecordingOutput: types.RecordingOutputOnly, DataOut: types.TransferBlocked,
		Outage:       &types.OutageControls{AllowanceMinutes: 30},
		LocalFolders: &types.LocalFolderRules{DenyPull: true},
		Kernel:       &types.KernelControls{Enforce: types.KernelEnforceOn},
	}
	b, rerr := encodeRevivedConfig(context.Background(), cfg)
	if rerr != nil {
		t.Fatalf("encode: %+v", rerr)
	}
	var doc struct {
		Policy map[string]json.RawMessage `json:"policy"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"recording", "recording_output", "data_out", "outage", "local_folders", "kernel"} {
		if _, ok := doc.Policy[k]; ok {
			t.Errorf("the revived proxy config carries policy.%s: %s", k, b)
		}
	}
	if cfg.Policy.Outage == nil || cfg.Policy.LocalFolders == nil || cfg.Policy.Kernel == nil || cfg.Policy.RecordingOutput == "" {
		t.Errorf("encoding blanked the caller's policy: %+v", cfg.Policy)
	}
}

// TestSidecarPolicyAndRevivedConfigStripTheSameKeys: dispatch (sidecarPolicy) and a revive (encodeRevivedConfig)
// hand the proxy the same policy for the same run policy, so neither path can keep a key the other leaves off. The
// policy sets every key the control plane keeps for itself, with the owner-only refs of a grant among them, and one
// key the proxy reads (allowed_domains) to show the strip is not a blanking of the policy.
func TestSidecarPolicyAndRevivedConfigStripTheSameKeys(t *testing.T) {
	in := types.RunPolicySpec{
		AllowedDomains: []string{"api.example"},
		Recording:      types.RecordingTerminal, RecordingOutput: types.RecordingOutputOnly, DataOut: types.TransferBlocked,
		Outage:         &types.OutageControls{AllowanceMinutes: 30},
		LocalFolders:   &types.LocalFolderRules{DenyPull: true},
		Kernel:         &types.KernelControls{Enforce: types.KernelEnforceOn},
		EligibleGrants: []types.GrantSpec{{Kind: types.GrantSSHKey, Scope: json.RawMessage(`{}`), OwnerOnlyRefs: []string{"key"}}},
	}
	dispatched, err := json.Marshal(sidecarPolicy(in, dispatchParams{}))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &proxy.Config{RunID: uuid.New(), RunToken: "tok", ControlPlaneURL: "https://wardynd:8443",
		ControlPlaneCAPEM: string(testHopCA(t).CertPEM), Policy: in}
	b, rerr := encodeRevivedConfig(context.Background(), cfg)
	if rerr != nil {
		t.Fatalf("encode: %+v", rerr)
	}
	var doc struct {
		Policy json.RawMessage `json:"policy"`
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		t.Fatal(err)
	}
	var viaDispatch, viaRevive map[string]any
	if err := json.Unmarshal(dispatched, &viaDispatch); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(doc.Policy, &viaRevive); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(viaDispatch, viaRevive) {
		t.Errorf("dispatch and revive write different policies:\n dispatch %s\n revive   %s", dispatched, doc.Policy)
	}
	for _, k := range []string{"recording", "recording_output", "data_out", "outage", "local_folders", "kernel"} {
		if _, ok := viaDispatch[k]; ok {
			t.Errorf("the proxy's policy carries %s: %s", k, dispatched)
		}
	}
	if strings.Contains(string(dispatched), "owner_only_refs") || strings.Contains(string(doc.Policy), "owner_only_refs") {
		t.Errorf("the proxy's policy carries owner_only_refs:\n dispatch %s\n revive   %s", dispatched, doc.Policy)
	}
	if _, ok := viaDispatch["allowed_domains"]; !ok {
		t.Errorf("the strip dropped allowed_domains: %s", dispatched)
	}
	if !slices.Equal(in.EligibleGrants[0].OwnerOnlyRefs, []string{"key"}) || !slices.Equal(cfg.Policy.EligibleGrants[0].OwnerOnlyRefs, []string{"key"}) {
		t.Errorf("a strip blanked the owner-only refs of the caller's grants: %+v", in.EligibleGrants)
	}
}

func TestValidatePolicySpec_OutageBounds(t *testing.T) {
	for _, tc := range []struct {
		name string
		o    types.OutageControls
		ok   bool
	}{
		{"29", types.OutageControls{AllowanceMinutes: 29}, false},
		{"30", types.OutageControls{AllowanceMinutes: 30}, true},
		{"1440", types.OutageControls{AllowanceMinutes: 1440, Strict: true, Unattended: types.OutageUnattendedEnd}, true},
		{"1441", types.OutageControls{AllowanceMinutes: 1441}, false},
		{"unattended x", types.OutageControls{Unattended: "x"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := tc.o
			err := validatePolicySpec(types.RunPolicySpec{MinConfinementClass: types.CC2, Outage: &o})
			if (err == nil) != tc.ok {
				t.Fatalf("validatePolicySpec(outage %+v) = %v, want ok %v", tc.o, err, tc.ok)
			}
		})
	}
}

func TestValidateSiteConfig_OutageAllowanceBounds(t *testing.T) {
	if err := validateSiteConfig(types.SiteConfig{}); err != nil {
		t.Fatalf("validateSiteConfig(no outage_allowance_minutes) = %v, want ok", err)
	}
	for _, tc := range []struct {
		minutes int
		ok      bool
	}{{0, true}, {59, false}, {60, true}, {1440, true}, {1441, false}} {
		err := validateSiteConfig(types.SiteConfig{OutageAllowanceMinutes: ptr(tc.minutes)})
		if (err == nil) != tc.ok {
			t.Fatalf("validateSiteConfig(outage_allowance_minutes %d) = %v, want ok %v", tc.minutes, err, tc.ok)
		}
	}
}

func TestRecordOutageTerms_FailedSiteReadTakesDefault(t *testing.T) {
	h := newHarness(t)
	fake := &killCASStore{casApplied: true}
	cfg := baseTestConfig(h, fake)
	cfg.Broker = h.broker
	srv := New(cfg)
	run := types.AgentRun{ID: uuid.New(), State: types.RunStarting}
	got, ok := srv.recordOutageTerms(context.Background(), run, types.SiteConfig{OutageAllowanceMinutes: ptr(240)}, errors.New("site read failed"), types.RunPolicySpec{})
	if !ok || got != types.DefaultOutageTerms() {
		t.Fatalf("recordOutageTerms after a failed site read = %+v %v, want the default terms and the run kept", got, ok)
	}
	if revoked(h.broker.revoked, run.ID) {
		t.Fatal("a run with default terms was failed")
	}
}

func TestRecordOutageTerms_UnrecordableNonDefaultRefusesRun(t *testing.T) {
	h := newHarness(t)
	fake := &killCASStore{casApplied: true}
	cfg := baseTestConfig(h, fake)
	cfg.Broker = h.broker
	srv := New(cfg)
	run := types.AgentRun{ID: uuid.New(), State: types.RunStarting}
	policy := types.RunPolicySpec{Outage: &types.OutageControls{AllowanceMinutes: 30, Strict: true}}
	got, ok := srv.recordOutageTerms(context.Background(), run, types.SiteConfig{}, nil, policy)
	if ok {
		t.Fatalf("recordOutageTerms on a store that cannot record terms = %+v, kept; want the run refused", got)
	}
	if !revoked(h.broker.revoked, run.ID) {
		t.Fatalf("the refused run was not failed and revoked; broker.revoked=%v", h.broker.revoked)
	}
	var found bool
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "run.create" && ev.Outcome == "failure" && strings.Contains(string(ev.Data), "outage terms") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no run.create failure row naming the outage terms; events=%+v", h.audit.snapshot())
	}
}

func TestSiteConfigPut_OutageAllowanceCarriedWhenUnnamed(t *testing.T) {
	fake := &fakeSiteConfigStore{cfg: types.SiteConfig{OutageAllowanceMinutes: ptr(240)}}
	srv, audit := newSiteConfigHarness(t, fake)
	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{"unnamed keeps the stored allowance", `{}`, 240},
		{"a null keeps the stored allowance", `{"outage_allowance_minutes": null}`, 240},
		{"an explicit 0 resets it", `{"outage_allowance_minutes": 0}`, 0},
		{"a named value sets it", `{"outage_allowance_minutes": 120}`, 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, tc.body)
			if w.Code != http.StatusOK {
				t.Fatalf("PUT %s = %d; body=%s", tc.body, w.Code, w.Body.String())
			}
			if fake.putSeen == nil || fake.putSeen.OutageAllowanceMinutes == nil || *fake.putSeen.OutageAllowanceMinutes != tc.want {
				t.Fatalf("PUT %s stored %+v, want outage_allowance_minutes %d", tc.body, fake.putSeen, tc.want)
			}
			var last *types.AuditEvent
			events := audit.snapshot()
			for i, ev := range events {
				if ev.Action == "site_config.write" {
					last = &events[i]
				}
			}
			if last == nil {
				t.Fatal("no site_config.write row")
			}
			var datum map[string]any
			if err := json.Unmarshal(last.Data, &datum); err != nil {
				t.Fatalf("decode datum: %v; raw=%s", err, last.Data)
			}
			if got, ok := datum["outage_allowance_minutes"].(float64); !ok || int(got) != tc.want {
				t.Fatalf("site_config.write datum outage_allowance_minutes = %v, want %d", datum["outage_allowance_minutes"], tc.want)
			}
		})
	}
}
