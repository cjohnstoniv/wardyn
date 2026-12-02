// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/headerfold"
)

// The browser's address and the sign-in a front proxy vouched for stay with the operator: no
// X-Forwarded-* name, X-Real-IP, or listed caller-address or access-proxy header reaches the sandbox,
// while the declared caller headers still do and an app's own header passes. REVERT PROOF: without
// uiStripIngressHeaders, X-Real-Ip and every vendor name below reach the app; stripping every X-
// header instead loses X-Wardyn-Caller and X-App-Trace.
func TestUIGateway_IngressHeadersNeverReachTheSandbox(t *testing.T) {
	sent := []string{"X-Real-Ip", "True-Client-Ip", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "Fastly-Client-Ip", "X-Client-Ip",
		"X-Cluster-Client-Ip", "X-Original-Forwarded-For", "X-Azure-Clientip", "X-Azure-Socketip", "X-Envoy-External-Address",
		"X-Goog-Iap-Jwt-Assertion", "X-Forwarded-User", "X-Forwarded-Email", "X-Forwarded-Port", "X-Auth-Request-Email",
		"X-Ms-Client-Principal-Name", "X-Amzn-Oidc-Identity", "Cf-Access-Authenticated-User-Email", "X-Goog-Authenticated-User-Email"}
	h, seen := inboundHarness(t, "user:bob")
	rec := h.call("wdn_bob", func(r *http.Request) {
		for _, name := range sent {
			r.Header.Set(name, "203.0.113.42")
		}
		r.Header.Set("X-App-Trace", "kept")
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
	}
	got := <-seen
	for _, name := range sent {
		if v := got.Values(name); len(v) != 0 {
			t.Errorf("%s reached the sandbox: %q", name, v)
		}
	}
	if got.Get("X-Wardyn-Caller") != "bob" || got.Get("X-Wardyn-Caller-Email") != "bob@example.com" {
		t.Errorf("caller headers = %q / %q, want bob", got.Get("X-Wardyn-Caller"), got.Get("X-Wardyn-Caller-Email"))
	}
	if got.Get("X-App-Trace") != "kept" {
		t.Errorf("an app's own header was lost: %v", got)
	}
}

// An inbound token's call gets the same X-Forwarded-Prefix as a browser's: the gateway's value for the app, with the
// caller's own removed, and the caller header still set. REVERT PROOF: without the Set the header is absent; set
// before uiStripInbound it is deleted.
func TestUIGateway_InboundCallGetsThePrefix(t *testing.T) {
	h, seen := inboundHarness(t, "user:bob")
	rec := h.call("wdn_bob", func(r *http.Request) {
		r.Header.Set("X-Forwarded-Prefix", "/spoof")
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
	}
	got := <-seen
	want := []string{h.srv.uiBasePath() + uiRelayPrefix(h.run.ID, "code")}
	if v := got.Values("X-Forwarded-Prefix"); !slices.Equal(v, want) {
		t.Errorf("X-Forwarded-Prefix at the app = %q, want %q", v, want)
	}
	if got.Get("X-Wardyn-Caller") != "bob" {
		t.Errorf("X-Wardyn-Caller = %q, want bob", got.Get("X-Wardyn-Caller"))
	}
}

// A name written with other punctuation for its hyphens is the same header to an app server that folds it, so the
// strips compare names ignoring punctuation and case: every spelling below is gone after the inbound strip and
// the caller strip, while an app's own X.App.Header, X_App_Header and X-App-Header stay. REVERT PROOF: with the
// fold replaced by http.CanonicalHeaderKey, each spelling here but Authorization survives.
func TestUIStripInbound_PunctuationSpellings(t *testing.T) {
	spoofed := []string{"X_Forwarded_Prefix", "X.Forwarded.Prefix", "X~Forwarded~Prefix", "X+Forwarded+Prefix", "x_forwarded_for",
		"X_Real_Ip", "X.Real.Ip", "X_Auth_Request_User", "X_Wardyn_Caller", "X.Wardyn.Caller", "X~Wardyn~Caller", "X+Wardyn+Caller",
		"x_wardyn_caller_email", "Proxy_Authorization", "Proxy.Authorization", "X-Forwarded_For", "X-Wardyn.Caller", "Authorization", "authorization"}
	kept := []string{"X.App.Header", "X_App_Header", "X-App-Header"}
	out := &http.Request{URL: &url.URL{Path: "/"}, Header: http.Header{}}
	for _, k := range spoofed {
		out.Header[k] = []string{"203.0.113.42 spoof"}
	}
	for _, k := range kept {
		out.Header[k] = []string{"kept"}
	}
	uiStripInbound(out, UICookiePolicy{})
	uiCallerHeaders(out.Header, uiSession{})
	for k, vs := range out.Header {
		if !slices.Contains(kept, k) {
			t.Errorf("%q survived the strips: %q", k, vs)
		}
	}
	for _, k := range kept {
		if !slices.Equal(out.Header[k], []string{"kept"}) {
			t.Errorf("an app's own %q was lost: %v", k, out.Header)
		}
	}
}

// The desktop's extension strip folds the name too: no spelling of Sec-WebSocket-Extensions reaches the desktop, and
// a neighbouring header stays. REVERT PROOF: with h.Del("Sec-WebSocket-Extensions") in its place, the three
// other spellings survive.
func TestUIDeleteNamed_ExtensionSpellings(t *testing.T) {
	h := http.Header{}
	for _, k := range []string{"Sec-WebSocket-Extensions", "Sec_WebSocket_Extensions", "Sec.WebSocket.Extensions", "sec~websocket~extensions"} {
		h[k] = []string{"permessage-deflate"}
	}
	h["Sec-Websocket-Protocol"] = []string{"binary"}
	uiDeleteNamed(h, "Sec-WebSocket-Extensions")
	if len(h) != 1 || !slices.Equal(h["Sec-Websocket-Protocol"], []string{"binary"}) {
		t.Errorf("headers after the strip = %v, want only Sec-Websocket-Protocol", h)
	}
}

// An inbound token's call with other spellings of the caller and prefix headers: the app sees the relay's
// X-Wardyn-Caller and X-Forwarded-Prefix only, and no value the client chose. REVERT PROOF: with the fold
// replaced by http.CanonicalHeaderKey, each spelling of X-Wardyn-Caller and X-Forwarded-Prefix reaches the app.
func TestUIGateway_InboundCallDropsPunctuationSpellings(t *testing.T) {
	h, seen := inboundHarness(t, "user:bob")
	rec := h.call("wdn_bob", func(r *http.Request) {
		for _, k := range []string{"X_Wardyn_Caller", "X.Wardyn.Caller", "X~Wardyn~Caller", "X+Wardyn+Caller", "X-Wardyn.Caller"} {
			r.Header[k] = []string{"admin"}
		}
		for _, k := range []string{"X_Forwarded_Prefix", "X.Forwarded.Prefix", "X~Forwarded~Prefix", "X+Forwarded+Prefix"} {
			r.Header[k] = []string{"/spoof2"}
		}
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("call = %d %s, want 200", rec.Code, rec.Body.String())
	}
	got := <-seen
	if v := got.Values("X-Wardyn-Caller"); !slices.Equal(v, []string{"bob"}) {
		t.Errorf("X-Wardyn-Caller = %q, want exactly [bob]", v)
	}
	want := []string{h.srv.uiBasePath() + uiRelayPrefix(h.run.ID, "code")}
	if v := got.Values("X-Forwarded-Prefix"); !slices.Equal(v, want) {
		t.Errorf("X-Forwarded-Prefix = %q, want exactly %q", v, want)
	}
	for k, vs := range got {
		if f := headerfold.Fold(k); (f == "xwardyncaller" && k != "X-Wardyn-Caller") || (f == "xforwardedprefix" && k != "X-Forwarded-Prefix") {
			t.Errorf("a second %s header reached the app: %q = %q", f, k, vs)
		}
		for _, v := range vs {
			if strings.Contains(v, "admin") || strings.Contains(v, "spoof2") {
				t.Errorf("a client value reached the app under %q: %q", k, v)
			}
		}
	}
}
