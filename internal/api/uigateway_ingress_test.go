// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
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

// A name written with underscores for hyphens is the same header to an app server that reads '_' as '-', so
// the strips match it too: every spelling below is gone after the inbound strip and the caller strip, while an
// app's own X_App_Header and X-App-Header stay. REVERT PROOF: with uiHeaderName replaced by
// http.CanonicalHeaderKey, each underscore spelling here survives.
func TestUIStripInbound_UnderscoreSpellings(t *testing.T) {
	spoofed := []string{"X_Forwarded_Prefix", "x_forwarded_for", "X_Real_Ip", "X_Auth_Request_User", "X_Wardyn_Caller",
		"x_wardyn_caller_email", "Proxy_Authorization", "X-Forwarded_For", "X-Wardyn_Caller", "Authorization", "authorization"}
	out := &http.Request{URL: &url.URL{Path: "/"}, Header: http.Header{}}
	for _, k := range spoofed {
		out.Header[k] = []string{"203.0.113.42 spoof"}
	}
	out.Header["X_App_Header"] = []string{"kept"}
	out.Header["X-App-Header"] = []string{"kept"}
	uiStripInbound(out, UICookiePolicy{})
	uiCallerHeaders(out.Header, uiSession{})
	for k, vs := range out.Header {
		if k != "X_App_Header" && k != "X-App-Header" {
			t.Errorf("%q survived the strips: %q", k, vs)
		}
	}
	for _, k := range []string{"X_App_Header", "X-App-Header"} {
		if !slices.Equal(out.Header[k], []string{"kept"}) {
			t.Errorf("an app's own %q was lost: %v", k, out.Header)
		}
	}
}

// An inbound token's call with underscore spellings of the caller and prefix headers: the app sees the relay's
// X-Wardyn-Caller and X-Forwarded-Prefix only, and no value the client chose. REVERT PROOF: with uiHeaderName
// replaced by http.CanonicalHeaderKey, X_Wardyn_Caller and X_Forwarded_Prefix reach the app.
func TestUIGateway_InboundCallDropsUnderscoreSpellings(t *testing.T) {
	h, seen := inboundHarness(t, "user:bob")
	rec := h.call("wdn_bob", func(r *http.Request) {
		r.Header["X_Wardyn_Caller"] = []string{"admin"}
		r.Header["X_Forwarded_Prefix"] = []string{"/spoof2"}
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
		if uiHeaderName(k) == "X-Wardyn-Caller" && k != "X-Wardyn-Caller" {
			t.Errorf("a second caller header reached the app: %q = %q", k, vs)
		}
		for _, v := range vs {
			if strings.Contains(v, "admin") || strings.Contains(v, "spoof2") {
				t.Errorf("a client value reached the app under %q: %q", k, v)
			}
		}
	}
}
