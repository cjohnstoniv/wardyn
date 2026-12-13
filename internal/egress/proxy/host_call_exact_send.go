// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The send of a request a person approved by its exact bytes (host_call_exact.go): it reaches the host at most
// once. It goes out on a transport that never reuses a connection, carrying a body net/http cannot replay (never
// nil, never http.NoBody, GetBody nil), and is never sent again here: not over the HTTP/2 fallback, not on the
// remembered-HTTP/2 shortcut, not after an error of any kind. A send that fails closes the body, which gives the
// exact slot back; the end of the request's context gives it back on any path that does not.

import (
	"cmp"
	"errors"
	"net/http"
)

// errExactNoTransport is an exact request on a door with its own upstream but no copy of it with keep-alives off.
var errExactNoTransport = errors.New("wardyn: this route has no transport for a request approved by its exact bytes")

// sendExactOnce is roundTripUpstream's send for an exact request the gate admitted: once, on p.exactTransport. A
// peer that speaks HTTP/2 unasked is remembered for later requests and refused here, never resent.
func (p *Proxy) sendExactOnce(req *http.Request) (*http.Response, error) {
	ctx, alpnState := alpnCapture(req.Context())
	ctx, head := tapResponseHead(ctx, p.exactTransport.MaxResponseHeaderBytes)
	resp, err := sendExactOn(p.exactTransport, req.WithContext(ctx))
	if err == nil {
		if err = head.stripFolded(resp); err != nil {
			_ = resp.Body.Close()
			return nil, err
		}
		return resp, nil
	}
	sniffed := errors.Is(err, errPeerSpeaksH2)
	if !sniffed && !isH2Preface(err) {
		return nil, err
	}
	tlsLane := req.URL.Scheme == "https"
	mm := &h2MismatchError{err: err, hadTLS: tlsLane, notResent: true}
	forgetSent(req) // the HTTP/1 attempt reached a peer that speaks only HTTP/2, and it is not sent again
	if !sniffed {
		mm.alpn, _ = alpnState()
	}
	if tlsLane {
		p.h2.hosts.Store(memoKey(req.URL.Hostname(), cmp.Or(req.URL.Port(), "443")), true)
	}
	return nil, mm
}

// sendExactOn is one round trip of an exact request on rt. On an error the body is closed here as well, so the
// slot is back when this returns whatever rt did with it.
func sendExactOn(rt http.RoundTripper, req *http.Request) (*http.Response, error) {
	resp, err := rt.RoundTrip(req)
	if err != nil {
		_ = req.Body.Close()
		return nil, err
	}
	return resp, nil
}
