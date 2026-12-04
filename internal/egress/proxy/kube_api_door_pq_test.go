// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// kubeRows sends one GET through the door (on the cluster-CA transport, caPEM) with the agent leg's group
// in the request's evidence, and returns the status and the decision rows.
func kubeRows(t *testing.T, o kubeOpts) (int, []egress.DecisionLog) {
	t.Helper()
	o.caPEM = true
	h := newKubeHarness(t, o)
	raw := "GET /api/v1/namespaces/team-a/pods HTTP/1.1\r\nHost: " + kubeHost + ":6443\r\nAuthorization: " + kubeSentinel + "\r\n\r\n"
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(raw)))
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	h.p.serveMITMRequest(rec, withTLSEvidence(req, "X25519MLKEM768"), kubeHost, kubePort)
	var rows []egress.DecisionLog
	for _, line := range strings.Split(strings.TrimSpace(h.log()), "\n") {
		var d egress.DecisionLog
		if line != "" && json.Unmarshal([]byte(line), &d) == nil {
			rows = append(rows, d)
		}
	}
	return rec.Code, rows
}

// The cluster API door's own transport (its cluster CA, its server name) carries require's check: a classical
// API server is refused with the policy:post-quantum 403 before any request byte, and a hybrid one is reached.
func TestKubeAPI_PostQuantumRequireCoversTheDoorTransport(t *testing.T) {
	code, rows := kubeRows(t, kubeOpts{pqRequire: true, groups: []tls.CurveID{tls.X25519, tls.CurveP256}})
	var denies []egress.DecisionLog
	for _, d := range rows {
		if d.Decision == egress.Deny {
			denies = append(denies, d)
		}
	}
	if code != http.StatusForbidden || len(denies) != 1 || denies[0].RuleSource != ruleSourcePostQuantum || denies[0].OriginTLSGroup != "X25519" {
		t.Fatalf("classical API server under require: status %d, denies %+v; want one policy:post-quantum 403 row, origin X25519", code, denies)
	}
	if code, _ := kubeRows(t, kubeOpts{pqRequire: true}); code != http.StatusOK {
		t.Fatalf("hybrid API server under require: status %d", code)
	}
}

// Under report the door records the API server connection's group on its allow row, as the other legs do.
func TestKubeAPI_PostQuantumReportRecordsTheOriginGroup(t *testing.T) {
	code, rows := kubeRows(t, kubeOpts{groups: []tls.CurveID{tls.CurveP256}})
	if code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	for _, d := range rows {
		if d.Decision == egress.Allow && d.RuleSource == ruleSourceKubeAPI {
			if d.OriginTLSGroup != "CurveP256" || d.AgentTLSGroup != "X25519MLKEM768" {
				t.Fatalf("allow row groups: agent %q origin %q", d.AgentTLSGroup, d.OriginTLSGroup)
			}
			return
		}
	}
	t.Fatalf("no %s allow row in %+v", ruleSourceKubeAPI, rows)
}
