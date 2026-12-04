// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

// The values of Config.TLSPostQuantum, the organisation's egress.tls.post_quantum. report (the default, sent
// as no key) records each leg's group; require also refuses every origin the proxy cannot see negotiate a
// hybrid group, which leaves only terminated (MITM) hosts reachable over CONNECT.
const (
	PostQuantumReport  = "report"
	PostQuantumRequire = "require"
)

// ruleSourcePostQuantum marks a refusal under egress.tls.post_quantum: require — a `policy:` value since the
// organisation's setting denied it, not the evaluator.
const ruleSourcePostQuantum = "policy:post-quantum"

// opaqueTunnelPQRefusal is the sentence a refused opaque tunnel carries.
const opaqueTunnelPQRefusal = "this organisation requires a post-quantum key exchange on every origin connection, and " +
	"the proxy cannot see the key exchange inside this tunnel; only hosts the proxy terminates are reachable"

// errPlaintextOrigin refuses a cleartext origin under require, before any byte is written. The "tls:" prefix
// makes the row's cause name the TLS stage (dialStage).
var errPlaintextOrigin = errors.New("tls: origin refused: egress.tls.post_quantum is require and this origin is plain HTTP")

// requireHybridOrigin returns a copy of cfg (nil: Go's defaults) whose handshake refuses an origin that
// negotiated no hybrid group, in VerifyConnection: before the request line, any header or an injected
// credential is written. Go's default list offers the hybrids first, so a hybrid-capable origin picks one.
func requireHybridOrigin(cfg *tls.Config) *tls.Config {
	if cfg == nil {
		cfg = &tls.Config{MinVersion: hoptls.MinClientTLSVersion}
	} else {
		cfg = cfg.Clone()
	}
	next := cfg.VerifyConnection
	cfg.VerifyConnection = func(cs tls.ConnectionState) error {
		if !hoptls.IsHybrid(cs.CurveID) {
			return fmt.Errorf("tls: origin refused: egress.tls.post_quantum is require and the origin negotiated %s, "+
				"not a hybrid post-quantum group", hoptls.GroupName(cs.CurveID))
		}
		if next != nil {
			return next(cs)
		}
		return nil
	}
	return cfg
}

// refuseOpaqueUnderPQRequire refuses an opaque tunnel under require, before its slot or its dial: no byte
// reaches the origin. True when it refused (and answered).
func (p *Proxy) refuseOpaqueUnderPQRequire(w http.ResponseWriter, r *http.Request, host string, port int) bool {
	if !p.pqRequire {
		return false
	}
	if p.sink != nil {
		log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourcePostQuantum)
		log.Cause = opaqueTunnelPQRefusal
		log.AgentTLSGroup, log.OriginTLSGroup = egress.TLSGroupUnknown, egress.TLSGroupUnknown
		p.sink.emit(log)
	}
	setEgressRefusalHeadersWithReason(w, egressRefusalDenied, p.sandboxHost(host), ruleSourcePostQuantum)
	w.Header().Set(egressHeaderDetail, opaqueTunnelPQRefusal)
	w.Header().Set(egressHeaderWardynReason, reasonEgressDenied)
	writeJSONStatus(w, http.StatusForbidden, "application/json", map[string]any{"wardyn": map[string]string{
		"reason": reasonEgressDenied, "host": p.sandboxHost(host), "rule_source": ruleSourcePostQuantum, "detail": opaqueTunnelPQRefusal}})
	return true
}

type tlsEvidenceKey struct{}

// withTLSEvidence gives one request inside a terminated tunnel its own evidence, seeded with the tunnel's
// agent-leg group.
func withTLSEvidence(r *http.Request, agentGroup string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), tlsEvidenceKey{}, &egress.TLSEvidence{Agent: agentGroup}))
}

func tlsEvidenceOf(ctx context.Context) *egress.TLSEvidence {
	e, _ := ctx.Value(tlsEvidenceKey{}).(*egress.TLSEvidence)
	return e
}

// agentTLSGroup is the group the sandbox's client negotiated with the proxy on a terminated tunnel, or
// TLSGroupPlaintext for a client that spoke plain HTTP inside it.
func agentTLSGroup(served net.Conn) string {
	if tc, ok := served.(*tls.Conn); ok {
		return hoptls.GroupName(tc.ConnectionState().CurveID)
	}
	return egress.TLSGroupPlaintext
}

// noteOriginTLS records the group of the origin connection that answered req: the response's own
// connection, so a request on a reused connection records that connection's group.
func noteOriginTLS(req *http.Request, resp *http.Response) {
	e := tlsEvidenceOf(req.Context())
	if e == nil || resp == nil {
		return
	}
	if resp.TLS == nil {
		e.SetOrigin(egress.TLSGroupPlaintext)
		return
	}
	e.SetOrigin(hoptls.GroupName(resp.TLS.CurveID))
}
