// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/doctor"
	"github.com/cjohnstoniv/wardyn/internal/pqposture"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// The Post-quantum section prints one ok line per link in the server's order, each with configured, observed
// and cert-auth, a classical algorithm flagged as such, an unseen one said to be unseen, and the group this
// replica saw added to the connection link.
func TestDoctorPostQuantumStagesPrintOneLinePerLink(t *testing.T) {
	links := pqposture.Links(pqposture.Deployment{HybridGroups: []string{"X25519MLKEM768"}, EgressRequire: true, SSHEnabled: true, AuditHybridCapable: true, Request: pqposture.Request{TLS: true}})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/post-quantum/posture" || r.Header.Get("Authorization") != "Bearer "+doctorToken {
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(pqposture.NewPosture(links, pqposture.Request{TLS: true, Group: "X25519MLKEM768"}))
	}))
	defer srv.Close()
	stages := postQuantumStages(t.Context(), sdk.New(srv.URL, doctorToken), true)
	if len(stages) != len(links) {
		t.Fatalf("%d stages, want one per link (%d)", len(stages), len(links))
	}
	for i, st := range stages {
		if st.Name != "pq-"+links[i].ID || st.Status != doctor.StatusOK {
			t.Errorf("stage %d = %s %s, want ok pq-%s", i, st.Name, st.Status, links[i].ID)
		}
		for _, part := range []string{"configured: ", "observed: ", "cert-auth: "} {
			if !strings.Contains(st.Detail, part) {
				t.Errorf("%s detail lacks %q: %s", st.Name, part, st.Detail)
			}
		}
	}
	by := map[string]string{}
	for _, st := range stages {
		by[st.Name] = st.Detail
	}
	if d := by["pq-wardyn-peers"]; !strings.HasSuffix(d, "(classical)") || !strings.Contains(d, "require hybrid: X25519MLKEM768") {
		t.Errorf("peers line = %s, want the hybrid requirement and a classical flag", d)
	}
	if d := by["pq-egress-opaque-connect"]; !strings.HasSuffix(d, "(not visible to Wardyn)") || !strings.Contains(d, "observed: unknown") {
		t.Errorf("opaque line = %s, want unknown and not visible", d)
	}
	if d := by["pq-audit-checkpoints"]; !strings.HasSuffix(d, "(hybrid-capable)") {
		t.Errorf("audit line = %s, want hybrid-capable, not a hybrid claim", d)
	}
	if d := by["pq-wardynd-connection"]; !strings.Contains(d, "this replica saw X25519MLKEM768") {
		t.Errorf("connection line = %s, want the observed group", d)
	}
	off := pqposture.Links(pqposture.Deployment{HybridGroups: []string{"X25519MLKEM768"}})
	offSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(pqposture.NewPosture(off, pqposture.Request{}))
	}))
	defer offSrv.Close()
	for _, st := range postQuantumStages(t.Context(), sdk.New(offSrv.URL, doctorToken), true) {
		if st.Name == "pq-ssh-gateway" && (!strings.HasSuffix(st.Detail, "(disabled)") || strings.Contains(st.Detail, "mlkem768")) {
			t.Errorf("disabled gateway line = %s", st.Detail)
		}
	}
	var out strings.Builder
	if err := (doctor.Report{Stages: stages}).WriteText(&out); err != nil || strings.Count(out.String(), "\n") != len(links) {
		t.Errorf("text output = %q, %v, want one line per link", out.String(), err)
	}
}

// A person who is not an administrator, a server without the route, and a failed connection each get one skip
// line, never a failure: doctor's exit code does not depend on this section.
func TestDoctorPostQuantumStagesSkipWhenUnreadable(t *testing.T) {
	for status, want := range map[int]string{http.StatusForbidden: "security administrator", http.StatusNotFound: "older than"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "no", status) }))
		got := postQuantumStages(t.Context(), sdk.New(srv.URL, doctorToken), true)
		srv.Close()
		if len(got) != 1 || got[0].Status != doctor.StatusSkip || !strings.Contains(got[0].Detail, want) {
			t.Errorf("status %d: %+v, want one skip naming %q", status, got, want)
		}
	}
	got := postQuantumStages(t.Context(), sdk.New("http://127.0.0.1:1", doctorToken), false)
	if len(got) != 1 || got[0].Status != doctor.StatusSkip {
		t.Errorf("not connected: %+v, want one skip", got)
	}
}
