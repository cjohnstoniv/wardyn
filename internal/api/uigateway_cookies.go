// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/headerfold"
)

// UICookiePolicy is WARDYN_UI_SANDBOX_STRIP_COOKIES parsed: which inbound
// cookies, beyond the wardyn_* namespace that is stripped unconditionally, the
// relay forwards to a sandbox app. The zero value is the default and forwards
// every other cookie.
//
// It exists for a relay host under a registrable domain shared with other
// applications: a browser attaches a sibling host's Domain= cookies to the
// relay's requests, and the Cookie header carries only name=value, so a
// cookie's origin cannot be recovered — the operator names the cookies instead.
type UICookiePolicy struct {
	// Allow true forwards ONLY the cookies Names matches; false strips them.
	Allow bool
	// Names are exact cookie names, or prefixes when they end in "*".
	// Matching is case-sensitive, as browsers treat cookie names.
	Names []string
}

// ParseUICookiePolicy parses "allow:<names>" or "deny:<names>", a
// comma-separated list of cookie names or "prefix*" entries. Empty is the
// default policy. Boot refuses anything else (cmd/wardynd,
// validateUISandboxConfig), including an allow entry inside the wardyn_*
// namespace: those cookies are never forwarded, and a policy that reads as
// if it forwarded one is a misconfiguration to name, not to ignore.
func ParseUICookiePolicy(raw string) (UICookiePolicy, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return UICookiePolicy{}, nil
	}
	mode, list, _ := strings.Cut(raw, ":")
	var p UICookiePolicy
	switch mode {
	case "allow":
		p.Allow = true
	case "deny":
	default:
		return UICookiePolicy{}, fmt.Errorf("WARDYN_UI_SANDBOX_STRIP_COOKIES %q: want \"allow:<names>\" or \"deny:<names>\"", raw)
	}
	for _, n := range strings.Split(list, ",") {
		n = strings.TrimSpace(n)
		body := strings.TrimSuffix(n, "*")
		if n == "" || (body == "" && n != "*") || strings.ContainsFunc(body, uiNotCookieNameRune) {
			return UICookiePolicy{}, fmt.Errorf("WARDYN_UI_SANDBOX_STRIP_COOKIES %q: entry %q is not a cookie name or \"prefix*\"", raw, n)
		}
		if p.Allow && uiIsWardynCookie(body) {
			return UICookiePolicy{}, fmt.Errorf("WARDYN_UI_SANDBOX_STRIP_COOKIES %q: %q names a Wardyn cookie, which is never forwarded to a sandbox app", raw, n)
		}
		p.Names = append(p.Names, n)
	}
	return p, nil
}

// uiNotCookieNameRune is what a cookie name, as a browser splits the Cookie
// header, cannot contain — and '*', which in a policy entry means "prefix" only
// at the end.
func uiNotCookieNameRune(r rune) bool {
	return r <= ' ' || r == 0x7f || r == ';' || r == '=' || r == ',' || r == '*'
}

// forwards reports whether an inbound cookie named name reaches the app.
func (p UICookiePolicy) forwards(name string) bool {
	if uiIsWardynCookie(name) {
		return false
	}
	matched := slices.ContainsFunc(p.Names, func(n string) bool {
		if prefix, ok := strings.CutSuffix(n, "*"); ok {
			return strings.HasPrefix(name, prefix)
		}
		return n == name
	})
	return matched == p.Allow
}

// uiSetCookieAllowed decides one upstream Set-Cookie. It splits the way a
// browser does (RFC 6265 §5.2: on every ';', quoted or not), so an attribute
// hidden inside a quoted value is seen exactly where the browser would see it,
// and a "Domain=" that is only value text is not.
//
// Dropped:
//   - a wardyn_* name (cookie tossing onto the relay's own credential);
//   - a pair with no '=' or an empty name. RFC 6265bis stores it as a NAMELESS
//     cookie whose value is sent back verbatim, so "=wardyn_ui_sess=x" would
//     come back as a wardyn_ui_sess cookie the name check above never saw;
//   - any Domain attribute, whatever its case or value. An app confined to its
//     own origin never needs one, and with one a sandbox could set a cookie
//     every sibling host under the parent domain receives.
func uiSetCookieAllowed(sc string) bool {
	pair, attrs, _ := strings.Cut(sc, ";")
	name, _, ok := strings.Cut(pair, "=")
	name = strings.TrimSpace(name)
	if !ok || name == "" || uiIsWardynCookie(name) {
		return false
	}
	for _, a := range strings.Split(attrs, ";") {
		attr, _, _ := strings.Cut(a, "=")
		if strings.EqualFold(strings.TrimSpace(attr), "domain") {
			return false
		}
	}
	return true
}

// uiInterimWriter filters Set-Cookie on a 1xx (a 103 Early Hints, say). ReverseProxy copies an interim
// response's headers straight onto the writer and never runs ModifyResponse for it, so without this
// uiStripOutbound's rules would not apply to a sandbox's 1xx at all. Unwrap keeps flush and hijack
// reachable through http.ResponseController.
type uiInterimWriter struct{ http.ResponseWriter }

func (w uiInterimWriter) WriteHeader(code int) {
	if code >= 100 && code < 200 {
		uiFilterSetCookie(w.Header())
		w.Header().Del("Clear-Site-Data")
	} else {
		// ReverseProxy clears the header map after each 1xx, which takes the
		// gateway's own Referrer-Policy with it; put it back on the final response.
		w.Header().Set("Referrer-Policy", "no-referrer")
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w uiInterimWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// uiStripInbound is the sandbox-ward half of the header hygiene. Cookies are
// not port-scoped, so a browser attaches EVERY wardyn_* cookie for this
// hostname — including the console's session on a shared-host deployment — to
// a request bound for sandbox-authored code. They come off here, along with
// Authorization (same reason) and any ?ticket (single-use, but a ticket in an
// app's access log is still a ticket in a log). Every other cookie is the
// operator's policy (UICookiePolicy; the default forwards it).
func uiStripInbound(out *http.Request, policy UICookiePolicy) {
	uiDeleteNamed(out.Header, "Authorization", "Proxy-Authorization")
	uiStripIngressHeaders(out.Header)
	// Filtered off the RAW header, never rebuilt from out.Cookies(): net/http's
	// parser silently DROPS any cookie whose value is not RFC-6265-valid (a
	// space, a comma, a quote), so re-serialising through it ate a sandbox
	// app's own non-conforming cookies as a side effect of stripping ours.
	// This relay is supposed to be a pass-through for everything that is not
	// a wardyn_* credential, so only those segments come off and the rest goes
	// on to the app as it arrived.
	if raw := strings.Join(out.Header.Values("Cookie"), "; "); raw != "" {
		kept := make([]string, 0, strings.Count(raw, ";")+1)
		for _, seg := range strings.Split(raw, ";") {
			seg = strings.TrimSpace(seg)
			// A segment with no '=' is a NAMELESS cookie (RFC 6265bis sends
			// just its value), so it matches only what the policy says of "".
			name, _, ok := strings.Cut(seg, "=")
			if !ok {
				name = ""
			}
			if seg != "" && policy.forwards(name) {
				kept = append(kept, seg)
			}
		}
		if len(kept) == 0 {
			out.Header.Del("Cookie")
		} else {
			out.Header.Set("Cookie", strings.Join(kept, "; "))
		}
	}
	if q := out.URL.Query(); q.Has("ticket") {
		q.Del("ticket")
		out.URL.RawQuery = q.Encode()
	}
}

// uiIngressHeaderPrefixes and uiIngressHeaders are the names a front proxy or an access proxy uses
// to tell its backend the browser's address or the person it signed in. httputil removes only
// Forwarded and three X-Forwarded-* names, so every X-Forwarded-* name is listed by prefix.
var (
	uiIngressHeaderPrefixes = []string{"X-Forwarded-", "X-Auth-Request-", "X-Ms-Client-Principal", "X-Amzn-Oidc-", "Cf-Access-", "X-Goog-Authenticated-User-"}
	uiIngressHeaders        = []string{"Forwarded", "X-Real-Ip", "True-Client-Ip", "Cf-Connecting-Ip", "Cf-Connecting-Ipv6", "Fastly-Client-Ip",
		"X-Client-Ip", "X-Cluster-Client-Ip", "X-Original-Forwarded-For", "X-Azure-Clientip", "X-Azure-Socketip", "X-Envoy-External-Address",
		"X-Goog-Iap-Jwt-Assertion"}
)

// uiDeleteNamed removes every raw key of h whose name, compared ignoring punctuation and case
// (headerfold), is one of names, so an app server that reads X_Real_Ip or X.Real.Ip as X-Real-Ip
// finds neither.
func uiDeleteNamed(h http.Header, names ...string) {
	folded := uiFoldAll(names)
	for k := range h {
		if slices.Contains(folded, headerfold.Fold(k)) {
			delete(h, k)
		}
	}
}

// uiFoldAll is each of names after headerfold.Fold.
func uiFoldAll(names []string) []string {
	out := make([]string, len(names))
	for i, n := range names {
		out[i] = headerfold.Fold(n)
	}
	return out
}

var (
	uiIngressPrefixFolds = uiFoldAll(uiIngressHeaderPrefixes)
	uiIngressNameFolds   = uiFoldAll(uiIngressHeaders)
)

// uiStripIngressHeaders removes the caller's address and the front proxy's sign-in headers from a
// request bound for sandbox-authored code: they are the operator's, and an inbound app learns its
// caller from uiCallerHeaders, which runs after this. Names are compared ignoring punctuation and case, so
// X_Forwarded_For and X.Forwarded.For go the same as X-Forwarded-For. A front proxy that names the caller
// under a header not listed here passes it on to the app.
func uiStripIngressHeaders(h http.Header) {
	for k := range h {
		f := headerfold.Fold(k)
		if slices.ContainsFunc(uiIngressPrefixFolds, func(p string) bool { return strings.HasPrefix(f, p) }) || slices.Contains(uiIngressNameFolds, f) {
			delete(h, k)
		}
	}
}
