// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"crypto/tls"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// newPQH2TestProxy is newH2TestProxy under egress.tls.post_quantum: require.
func newPQH2TestProxy(t *testing.T, peer *h2Peer) (*Proxy, func() []egress.DecisionLog) {
	t.Helper()
	p := newProxy(Options{
		RunID:              uuid.New(),
		Policy:             CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"h2.test"}}),
		Sink:               &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 64)},
		Resolver:           publicResolver{},
		Upstream:           mustUpstream(t, peer.addr()),
		TLSClientConfig:    testInsecureTLSConfig,
		ControlTLS:         testInsecureTLSConfig,
		PostQuantumRequire: true,
	})
	return p, func() []egress.DecisionLog { return pqRows(p) }
}

// The HTTP/2 lane holds require as the HTTP/1.1 lane does: a host already known to speak HTTP/2 without ALPN goes
// straight to the HTTP/2 transport, whose handshake refuses a classical origin before any frame; and a hybrid origin
// that answers HTTP/2 unasked is retried over HTTP/2 and served.
func TestPQRequire_HTTP2LaneRefusesAClassicalOrigin(t *testing.T) {
	var classical h2Counts
	cfg := noALPNConfig(t)
	cfg.CurvePreferences = []tls.CurveID{tls.X25519, tls.CurveP256}
	p, rows := newPQH2TestProxy(t, startTunnel(t, startTLSPeer(t, cfg, serveH2Unasked(&classical))))
	p.h2.hosts.Store(memoKey("h2.test", "443"), true) // the HTTP/2 transport, not the retry
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "https://h2.test/thing"))
	if rec.Code != http.StatusForbidden || classical.h1.Load()+classical.h2.Load() != 0 {
		t.Fatalf("classical HTTP/2 origin under require: status %d, served h1=%d h2=%d; want 403 and none", rec.Code, classical.h1.Load(), classical.h2.Load())
	}
	var denies int
	for _, d := range rows() {
		if d.Decision == egress.Deny && d.RuleSource == ruleSourcePostQuantum && d.OriginTLSGroup == "X25519" {
			denies++
		}
	}
	if denies != 1 {
		t.Fatalf("rows = %+v, want one policy:post-quantum deny naming X25519", rows())
	}

	var hybrid h2Counts
	p2, _ := newPQH2TestProxy(t, startTunnel(t, startTLSPeer(t, noALPNConfig(t), serveH2Unasked(&hybrid))))
	rec = httptest.NewRecorder()
	p2.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "https://h2.test/thing"))
	if rec.Code != http.StatusOK || hybrid.h2.Load() != 1 {
		t.Fatalf("hybrid HTTP/2-unasked origin under require: status %d, h2 %d; want 200 over the retry", rec.Code, hybrid.h2.Load())
	}
}
