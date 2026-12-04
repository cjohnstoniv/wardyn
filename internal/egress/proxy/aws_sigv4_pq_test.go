// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// Under require a classical AWS sign-in portal is refused in its handshake, before the person's bearer is sent:
// the re-signing door answers the policy refusal, not a sign-in fault, and the proxy's own send writes the one
// policy:post-quantum row with the portal's group.
func TestAWSSigV4_PostQuantumRequireRefusesAClassicalPortal(t *testing.T) {
	var hits atomic.Int32
	classical := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	classical.TLS = &tls.Config{CurvePreferences: []tls.CurveID{tls.X25519, tls.CurveP256}}
	classical.StartTLS()
	defer classical.Close()
	h := newSigV4HarnessWith(t, func(o *Options) {
		o.PostQuantumRequire = true
		o.Dial = redirectDial(upstreamAddr(classical))
	})
	rec := h.send(t, sandboxRequest(t, "POST", sigv4Bedrock, "/model/m/converse", `{}`, nil, "", "bedrock", "us-east-1", ""), sigv4Bedrock)
	if rec.Code != http.StatusForbidden || rec.Header().Get("X-Wardyn-Reason") == awsSigV4Credentials {
		t.Fatalf("status %d reason %q body %s, want the post-quantum 403", rec.Code, rec.Header().Get("X-Wardyn-Reason"), rec.Body)
	}
	if strings.Contains(rec.Body.String(), "sign in to AWS again") {
		t.Fatalf("the refusal blames the sign-in: %s", rec.Body)
	}
	if hits.Load() != 0 {
		t.Fatalf("the classical portal served %d request(s)", hits.Load())
	}
	var pq []egress.DecisionLog
	for _, line := range strings.Split(strings.TrimSpace(h.log()), "\n") {
		var d egress.DecisionLog
		if json.Unmarshal([]byte(line), &d) == nil && d.RuleSource == ruleSourcePostQuantum {
			pq = append(pq, d)
		}
	}
	if len(pq) != 1 || pq[0].Decision != egress.Deny || pq[0].OriginTLSGroup != "X25519" || pq[0].Request.Host != sigv4Portal {
		t.Fatalf("policy:post-quantum rows = %+v, want one deny for %s with origin_tls_group X25519", pq, sigv4Portal)
	}
}
