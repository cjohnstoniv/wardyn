// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/url"
	"strings"
)

// csrf.go — the same-origin guard for a COOKIE-authenticated mutating request.
//
// A session cookie is AMBIENT authority: the browser attaches it to a request any
// page can cause, so `fetch("https://wardyn.example/api/v1/...", {method:"POST",
// credentials: "include"})` from evil.example runs as the signed-in human. A bearer
// token is not ambient, so the CLI/CI lane is exempt BY CONSTRUCTION: the guard hangs
// off the OIDC SESSION branch of humanOrAdminAuth (http.go), which a bearer caller
// never enters. SameSite=Lax is set by the BROWSER's rules, not ours (it misses some
// top-level form POSTs, the "Lax+POST" window, and a same-SITE sibling on a shared
// parent domain), so the server must decide this itself. Out of scope: the per-run
// UI-sandbox gateway cookie (`wardyn_ui_sess`, uigateway.go), a different credential
// on a different listener with its own middleware and threat model.

const (
	// csrfRefusedBody is the one sentence both guards answer with. The
	// LocalMode arm in http.go prefixes "Local mode: " and otherwise says
	// exactly this — they are one refusal, phrased once.
	csrfRefusedBody = "Cross-origin state-changing request rejected (CSRF guard)"
)

// csrfAuditReason is the `reason` both arms emit on the EXISTING auth.fail
// action (docs/AUDIT-ACTIONS.md) — no new action, no new row shape, and the
// same rate limiter and coalescer every other refusal in this middleware goes
// through (auth_failed_coalesce.go keys on actor+reason+path, not the source IP,
// so a page hammering one route folds into one row plus a summary). It is emitted
// because a security control that refuses SILENTLY cannot answer either
// question an operator has at 3am: "is someone attacking this?" and "why did
// the console stop saving?". Not a closed enum member by accident — it joins
// the enum the auth.fail row documents. Also the wire reason (attach.go,
// http.go), so it is declared in reasons_routes.go, not here (#656 review
// round: the docs guard only reads the two reasons files).

// errCrossOriginRefused is the sentinel sameOriginOrRefuse returns. Its text IS
// the 403 body, so the caller writes err.Error() and no second string exists to
// drift.
//
//lint:ignore ST1005 the text is the sentence the refused person reads
var errCrossOriginRefused = errors.New(csrfRefusedBody)

// sameOriginOrRefuse decides whether a cookie-authenticated request may change state (nil allows; errCrossOriginRefused, 403). In order:
//
//  1. A non-mutating method (GET/HEAD/OPTIONS) is never refused.
//  2. A PRESENT `Sec-Fetch-Site` other than `same-origin`/`none` refuses, checked FIRST: page
//     script cannot set it. `same-site` refuses too: SameSite=Lax does not bind a sibling host.
//  3. No Origin AND no Sec-Fetch-Site allows: a CLI/API client, the only open rule. Browsers send one or the
//     other on every mutating request, so this fallthrough is not reachable from a page.
//  4. A PRESENT Origin must name r.Host or the OIDC redirect URL's host; anything else
//     (malformed, opaque "null", host-less) is REFUSED, failing closed like originIsRequestHost.
//
// The redirect host is accepted because behind a TLS-terminating ingress Origin is the public name
// while r.Host is the proxy's; scheme is not compared; hosts compare case-insensitively with the port.
func (s *Server) sameOriginOrRefuse(r *http.Request) error {
	if !isMutatingMethod(r.Method) {
		return nil
	}
	if isForeignSiteFetch(r) {
		return errCrossOriginRefused
	}
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return nil
	}
	if s.originNamesThisDeployment(r, origin) {
		return nil
	}
	return errCrossOriginRefused
}

// originNamesThisDeployment reports whether a PRESENT Origin names one of the
// two hosts this deployment answers to: r.Host, or the host of the configured
// OIDC redirect URL (the ingress case — see why two accepted hosts above). It
// is the ONE predicate three callers share (the session guard above, the
// PTY-attach socket below, and — for its r.Host half — http.go's LocalMode
// arm), so "which origins are us" cannot diverge between them. Fails closed on
// an Origin originHost could not read.
func (s *Server) originNamesThisDeployment(r *http.Request, origin string) bool {
	host, ok := originHost(origin)
	if !ok {
		return false
	}
	if asciiEqualFold(host, r.Host) {
		return true
	}
	redirect, ok := originHost(s.cfg.OIDCRedirectURL)
	return ok && asciiEqualFold(host, redirect)
}

// originIsRequestHost is the r.Host half on its own — what LocalMode compares,
// where there is no second name and an Origin naming any OTHER loopback
// listener is another process's page, not ours.
func (s *Server) originIsRequestHost(r *http.Request, origin string) bool {
	host, ok := originHost(origin)
	return ok && asciiEqualFold(host, r.Host)
}

// asciiEqualFold is strings.EqualFold restricted to ASCII. A HOST comparison
// must not do more than it says: strings.EqualFold applies Unicode simple case
// folding, under which U+212A KELVIN SIGN folds equal to "k", so
// `https://<KELVIN>.example` compared equal to the host `k.example`. An Origin
// header is always ASCII/punycode, so nothing legitimate is lost — and nothing
// a Unicode table decides is gained.
func asciiEqualFold(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		if lowerASCII(a[i]) != lowerASCII(b[i]) {
			return false
		}
	}
	return true
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + ('a' - 'A')
	}
	return c
}

// isForeignSiteFetch reports whether the BROWSER labelled this request as coming from
// anywhere but this very origin (Fetch Metadata). Page script cannot set Sec-Fetch-Site
// (a forbidden header name), so a present label is trustworthy; an absent header proves
// nothing (non-browser client, older browser) and never passes on its own, the Origin
// rule still runs. ONLY "same-origin" and "none" (a user-initiated navigation) pass:
// "same-site" would be left to the Origin rule, which has nothing to judge when a
// browser omits Origin on a top-level form POST, so the request would fall through the
// CLI/API arm and mutate state. An unknown future label refuses for the same reason.
func isForeignSiteFetch(r *http.Request) bool {
	fs := strings.TrimSpace(r.Header.Get("Sec-Fetch-Site"))
	return fs != "" && !strings.EqualFold(fs, "same-origin") && !strings.EqualFold(fs, "none")
}

// foreignSignInStartPage is what a sign-in start answers when another site opened it. Its link is the same address
// with the same query, relative so that a base path holds; following it from this page is a same-origin fetch.
const foreignSignInStartPage = `<!doctype html>
<html lang="en">
<head><meta charset="utf-8"><title>Continue to sign in - Wardyn</title></head>
<body>
<h1>Continue to sign in?</h1>
<p>Another site opened this page to connect an account to your Wardyn sign-in. Continue only if you meant to.</p>
<p><a href="?%s">Continue to sign in</a></p>
</body>
</html>
`

// askForeignSignInStart answers a sign-in start another site opened with a page that asks the person to continue,
// and reports whether it did. A start is a GET, so sameOriginOrRefuse lets it through, and with consent already
// given it would store a sign-in nobody chose. A link from elsewhere still works, one click later; a console link,
// a typed address and a client that sends no Sec-Fetch-Site start at once.
func askForeignSignInStart(w http.ResponseWriter, r *http.Request) bool {
	if !isForeignSiteFetch(r) {
		return false
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, foreignSignInStartPage, html.EscapeString(r.URL.RawQuery))
	return true
}

// originHost returns the comparable host[:port] of a SERIALISED ORIGIN (scheme://host[:port]),
// what the Origin header carries and the shape WARDYN_OIDC_REDIRECT_URL must also have. ok is
// false for everything else, so every caller FAILS CLOSED rather than guessing: a parse error,
// an opaque origin ("null"), a scheme with no authority ("file:///x"), a scheme-relative
// reference ("//host") and a URL carrying USERINFO ("https://user@host"). The last two are
// not browser-reachable, but attachOriginRefused and config also read this, and a shape whose
// host is not obvious has no business being silently accepted on a security path.
// A port equal to the SCHEME'S DEFAULT is dropped (https:443, http:80), so "https://console.example"
// and "https://console.example:443" compare equal. TrimSuffix, not net.SplitHostPort, because
// SplitHostPort strips the brackets an IPv6 literal needs to compare against r.Host ("[::1]:8080").
func originHost(origin string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Host == "" || u.Scheme == "" || u.User != nil {
		return "", false
	}
	switch u.Scheme {
	case "https":
		return strings.TrimSuffix(u.Host, ":443"), true
	case "http":
		return strings.TrimSuffix(u.Host, ":80"), true
	}
	return u.Host, true
}

// OriginHostReadable reports whether raw is a serialised origin (or a URL)
// whose host originHost can read — exported for cmd/wardynd's boot-time
// WARDYN_OIDC_REDIRECT_URL check, so boot and the guard fail closed on exactly
// the same shapes rather than on two hand-kept lists.
func OriginHostReadable(raw string) bool {
	_, ok := originHost(raw)
	return ok
}

// attachOriginRefused decides the PTY-attach WebSocket's ORIGIN, in place of
// coder/websocket's OriginPatterns, which are path.Match GLOBS, not literals
// (authenticateOrigin): every `*`, `?` and `[` in the configured redirect host is a
// metacharacter, and an IPv6-literal redirect URL always carries `[…]`.
// `https://[2001:db8::1]:8443` became a character class that MATCHES the foreign origin
// host `0:8443` and does NOT match the ingress host it was configured for.
// So the comparison is ours, the same one the console's CSRF guard makes: r.Host or the
// redirect host, ASCII-folded, no patterns. An ABSENT Origin is allowed (the library's own
// behaviour for a non-browser client: the CLI attaches with a bearer/ticket and no Origin);
// every other origin, including one originHost cannot read, is refused BEFORE the upgrade.
func (s *Server) attachOriginRefused(r *http.Request) bool {
	origin := strings.TrimSpace(r.Header.Get("Origin"))
	if origin == "" {
		return false
	}
	// One predicate per mode, the same split the REST surface makes: LocalMode
	// has no second name (there is no ingress and no IdP in front of a
	// single-developer daemon), so it compares r.Host alone. Without this the
	// two surfaces diverge on a deployment that runs LocalMode WITH OIDC
	// configured — the attach socket would accept a redirect host the REST
	// routes refuse, which is exactly what originNamesThisDeployment's doc
	// promises cannot happen.
	if s.cfg.LocalMode {
		return !s.originIsRequestHost(r, origin)
	}
	return !s.originNamesThisDeployment(r, origin)
}
