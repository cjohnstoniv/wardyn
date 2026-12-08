// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The git_pat broker: git-over-HTTPS to a NON-GitHub forge with the PAT held
// proxy-side and never resident in the sandbox. agent-run rewrites granted
// hosts to a plain-HTTP broker path (.insteadOf https://<host>/), so the
// proxy terminates the request, mints server-side, and sets Basic auth on
// the outbound leg — the sandbox never holds the credential.
//
// This makes the credential NON-RESIDENT, and the RUN narrowable, not the PAT:
// a PAT carries whatever scope the operator issued it with and Wardyn can't
// narrow it. The allowlist is per-HOST, and a narrowed grant adds a repository
// set and a read-only axis that this route enforces before it mints
// (pat_scope.go), so a run reaches only what its grant names.

import (
	"cmp"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// routePATBroker is the sandbox-facing prefix: /wardyn/git/<host>/<rest>.
const routePATBroker = "/wardyn/git/"

const (
	ruleSourcePAT         = "brokered:git-pat"
	ruleSourcePATDenied   = "brokered:git-pat:denied"
	ruleSourcePATRepo     = "brokered:git-pat:repo"
	ruleSourcePATReadOnly = "brokered:git-pat:read-only"
)

// parsePATBrokerPath splits /wardyn/git/<host>/<rest> into a lower-cased host
// and the remaining upstream path. The allowlist lookup IS the validation:
// anything that is not a plain host (traversal, userinfo, smuggled port)
// simply fails to match a grant.
func parsePATBrokerPath(p string) (host, rest string, ok bool) {
	trimmed := strings.TrimPrefix(p, routePATBroker)
	if trimmed == p {
		return "", "", false
	}
	host, rest, found := strings.Cut(trimmed, "/")
	if !found || host == "" {
		return "", "", false
	}
	return strings.ToLower(host), "/" + rest, true
}

// emitPATDecision records a git_pat broker decision against the FORGE, the way
// the GitHub lane's emitGitDecision records github.com:443 — NOT through
// emitLocalDecision, whose "host:port is the control plane's" premise is false
// here (this route re-originates to the granted forge). host is "" only when
// the request named no forge this proxy could parse.
func (p *Proxy) emitPATDecision(r *http.Request, host string, decision egress.Decision, ruleSource string) {
	if p.sink == nil {
		return
	}
	p.sink.emit(decisionLog(p.reqOf(r, host, 443), decision, ruleSource))
}

// patForwardSafe reports whether a sandbox-supplied upstream path and query
// can be forwarded as the SAME value the smart-HTTP verb check ran on. The
// verb check reads the DECODED path, so '#'/'?' (start a fragment/query and
// let "/api/v4/user#/info/refs" pass the suffix check while forwarding a
// bare "/api/v4/user"), backslash, control characters, and "."/".." segments
// are all refused — the widest predicate under which the checked and
// forwarded paths stay one string.
func patForwardSafe(rest, rawQuery string) bool {
	for _, s := range []string{rest, rawQuery} {
		for _, c := range s {
			if c < 0x20 || c == 0x7f || c == '#' || c == '?' || c == '\\' {
				return false
			}
		}
	}
	for _, seg := range strings.Split(rest, "/") {
		if isDotSegment(seg) {
			return false
		}
	}
	return true
}

// isDotSegment reports whether a decoded path segment is "." or "..", reading
// it up to its first ";": some servers drop ";" path parameters before they
// resolve dot-segments.
func isDotSegment(seg string) bool {
	s, _, _ := strings.Cut(seg, ";")
	return s == "." || s == ".."
}

// handlePATBroker serves /wardyn/git/<host>/<rest> for a git_pat-granted host.
func (p *Proxy) handlePATBroker(w http.ResponseWriter, r *http.Request) {
	host, rest, ok := parsePATBrokerPath(r.URL.Path)
	if !ok {
		p.emitPATDecision(r, "", egress.Deny, ruleSourcePATDenied)
		http.Error(w, "invalid git broker path", http.StatusNotFound)
		return
	}
	// The allowlist lookup is the authorization gate: an ungranted host 403s
	// before any upstream URL is formed.
	grant, granted := p.patGrants[host]
	ado, adoLane := p.adoGitGrant(host)
	if !granted && !adoLane {
		p.emitPATDecision(r, host, egress.Deny, ruleSourcePATDenied)
		p.denyAttributed(w, "host not granted to this run", http.StatusForbidden)
		return
	}
	// Git never carries the run's identity, so a host an identity route has is sent none: refused here,
	// before the push rules can read the forge or hold the push and before a credential is resolved.
	if p.gatewayUnsignedRefused(w, r, host, 443, ruleSourcePATDenied) {
		return
	}
	// Same smart-HTTP surface the GitHub lane admits: refs discovery and the
	// two pack endpoints, nothing else, or this broker becomes a credentialed
	// proxy to the whole forge. The forge path is arbitrarily deep (gitlab
	// subgroups, ADO's "o/p/_git/r"), so the verb is the last segment, and
	// patGitPath, below, judges the repository path before it: a forge API
	// route that ends in a verb is refused.
	verb := rest[strings.LastIndex(rest, "/")+1:]
	if strings.HasSuffix(rest, "/info/refs") {
		verb = "info/refs"
	}
	// patForwardSafe first: it must run before the verb check can be bypassed
	// by a rest that re-splits the rebuilt URL differently.
	if !patForwardSafe(rest, r.URL.RawQuery) || !validGitRest(r.Method, verb, r.URL.Query().Get("service")) {
		p.emitPATDecision(r, host, egress.Deny, ruleSourcePATDenied)
		http.Error(w, "unsupported git request", http.StatusForbidden)
		return
	}
	// A host the run's Azure DevOps Entra grant covers takes that lane instead
	// (pat_broker_entra.go), which admits only Azure DevOps' own _git paths. The
	// lane is handed the grant's key (hostKey), never the request's spelling of
	// it: the entry's push rules, the audit rows and the upstream URL all read
	// the host, and another spelling of it would be held to the base rules.
	if adoLane {
		p.serveADOGit(w, r, hostKey(host), rest, verb, ado)
		return
	}
	if !patGitPath(grant.scope().Forge, rest, verb) {
		p.emitPATDecision(r, host, egress.Deny, ruleSourcePATDenied)
		http.Error(w, "unsupported git request", http.StatusForbidden)
		return
	}
	// The grant's own narrowing, past the hand-off (an Azure DevOps host may have
	// no grant here) and before anything can spend the credential: the push rules
	// below may read the forge or hold for review, and patToken mints. A push the
	// run's capabilities withhold is refused first, in its own words.
	if p.refuseWithheldPush(w, r, host, verb, func(src string) { p.emitPATDecision(r, host, egress.Deny, src) }) ||
		!p.patScopeAllows(w, r, host, rest, verb, grant) {
		return
	}

	// Push branch-namespace confinement, OFF unless the operator opted this
	// proxy in with WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS (PATBranchNSEnforced;
	// #203 folds the standalone WARDYN_GIT_PAT_BROKER_ENFORCE_BRANCH_NS into
	// it). Opted in, it's the SAME confinement the App lane applies
	// (confinePush, same rule sources), so git_push_any_branch still opts
	// out. A refusal happens BEFORE patToken, so it mints nothing.
	var reqBody io.Reader = r.Body
	allowSrc := ruleSourcePAT
	if verb == "git-receive-pack" && PATBranchNSEnforced() {
		if p.policy.GitPushAnyBranch() {
			allowSrc = ruleSourceGitNSOff
		} else {
			body, ok := p.confinePush(w, r, slog.String("host", host),
				func(ruleSource string) { p.emitPATDecision(r, host, egress.Deny, ruleSource) })
			if !ok {
				return
			}
			reqBody = body
		}
	}
	// CONTENT rules, on the SAME terms as the App lane, entered independently
	// of the branch-namespace block above — gating content on a switch the
	// operator may never have enabled would make the policy enforce nothing.
	// A refused push is never forwarded.
	if verb == "git-receive-pack" {
		rules, entryErr := p.rulesForRemote(host, rest)
		body, release, ok := p.applyPushRules(w, r, reqBody, slog.String("host", host),
			func(ruleSource string) { p.emitPATDecision(r, host, egress.Deny, ruleSource) },
			p.patForge(host, rest, grant), patPushTarget(host, rest, grant, p.canonicalPushRepos), rules, entryErr)
		defer release()
		if !ok {
			return
		}
		reqBody = body
	}

	token, username, err := p.patToken(r.Context(), grant)
	if err != nil {
		p.emitPATDecision(r, host, egress.Deny, ruleSourcePATDenied)
		p.httpError(w, "mint git_pat", err, http.StatusBadGateway)
		return
	}

	// The advertisement this lane relays gets the same no-thin rewrite the App
	// lane's does, under the same condition (push_advert.go): the advertisement
	// must be PARSEABLE to be rewritten, so identity is requested explicitly.
	noThin := p.noThinAdvert(r, verb)
	xfer := newGitTransfer(host)
	resp, ok := p.forwardBrokeredGit(w, r, host, rest, reqBody, allowSrc, ruleSourcePATDenied, xfer,
		func(out *http.Request) error {
			// The vet in forwardBrokeredGit can wait on DNS: the credential goes on only while the bound holds.
			if err := p.brokerOfflineErr(); err != nil {
				return err
			}
			if noThin {
				out.Header.Set("Accept-Encoding", "identity")
			}
			out.SetBasicAuth(username, token)
			return nil
		})
	if !ok {
		return
	}
	defer p.endGitTransfer(r, xfer, allowSrc) // after the relay, the byte counts
	defer func() { _ = resp.Body.Close() }()

	if noThin {
		p.relayNoThinAdvert(w, resp) // relay(), with no-thin added to the advertisement
		return
	}
	p.relay(w, resp)
}

// forwardBrokeredGit is the outbound leg both /wardyn/git/ lanes share: it
// re-originates the validated request to the granted forge over HTTPS with
// the sandbox's own credential headers stripped and the lane's credential
// set by authorize, whose error refuses the request (502). On ok=false it has already answered the sandbox.
// xfer counts the bytes sent and read back; the caller writes its row once the answer has been relayed.
func (p *Proxy) forwardBrokeredGit(w http.ResponseWriter, r *http.Request, host, rest string, reqBody io.Reader,
	allowSrc, denySrc string, xfer *gitTransfer, authorize func(*http.Request) error,
) (*http.Response, bool) {
	// Build the upstream URL from the MATCHED allowlist key + the validated
	// rest and let net/url do the escaping — never a raw concatenation of the
	// decoded path (git_broker.go: "never the raw request path").
	hostHeader := upstreamURLHost(host, 443, 443) // an IPv6 literal is bracketed in a URL host and in a Host header
	// Refs discovery forwards exactly the one service value the checks read,
	// rebuilt, so a repeated key cannot hand the forge a different one; a pack
	// POST takes no query.
	rawQuery := ""
	if strings.HasSuffix(rest, "/info/refs") {
		rawQuery = url.Values{"service": {r.URL.Query().Get("service")}}.Encode()
	}
	upstream := (&url.URL{Scheme: "https", Host: hostHeader, Path: rest, RawQuery: rawQuery}).String()
	// Vet the destination through the SAME guard every other egress takes: the
	// broker is a credential path, not a bypass of the IP guard.
	target, _, err := p.egressTarget(host, 443)
	if err != nil {
		if p.sink != nil {
			dl := decisionLog(p.reqOf(r, host, 443), egress.Deny, vetDenySource(denySrc, err))
			dl.Cause = liftHintOf(err) // the remedy on the row: a git client shows the 403 body, a console reader the row
			p.sink.emit(dl)
		}
		p.httpError(w, "vet git host", err, http.StatusForbidden)
		return nil, false
	}

	outReq, err := http.NewRequestWithContext(
		context.WithValue(r.Context(), vettedIPKey{}, target),
		r.Method, upstream, reqBody)
	if err != nil {
		p.emitPATDecision(r, host, egress.Deny, denySrc)
		p.httpError(w, "build git request", err, http.StatusBadGateway)
		return nil, false
	}
	xfer.sends(outReq)
	outReq.ContentLength = r.ContentLength
	copyHeader(outReq.Header, r.Header)
	removeHopByHop(outReq.Header)
	p.stripGatewayHeaders(outReq.Header)
	stripRouteOverrides(outReq.Header)
	// Strip any sandbox-supplied credential BEFORE injecting ours, through
	// stripSandboxCredentials (inject.go, the ONE definition) — a local
	// Header.Del("Authorization") would leave Private-Token, X-Api-Key,
	// Api-Key, X-Auth-Token and Cookie for the forge to choose between.
	stripSandboxCredentials(outReq.Header, "")
	if err := authorize(outReq); err != nil {
		p.emitPATDecision(r, host, egress.Deny, denySrc)
		p.httpError(w, "git credential unavailable", err, http.StatusBadGateway)
		return nil, false
	}
	outReq.Host = hostHeader
	outReq.Header.Del("Host")

	// roundTripUpstream, not the transport directly: the same HTTP/2 fallback
	// as the GitHub lane (git_broker.go) applies to a forge.
	resp, err := p.roundTripUpstream(outReq)
	if err != nil {
		p.failUpstream(w, err, &egress.DecisionLog{Request: p.reqOf(r, host, 443)}, host, "git upstream error")
		return nil, false
	}
	p.emitDialledAllow(decisionLog(p.reqOf(r, host, 443), egress.Allow, allowSrc), host)
	xfer.answer(resp)
	return resp, true
}

// stripRouteOverrides drops the method- and path-override headers from a
// brokered git request: the checks judged the request line's method and path,
// and a forge that honoured an override would run another route.
func stripRouteOverrides(h http.Header) {
	for k := range h { // every spelling, so by the header's own key
		if armscope.MethodOverrideHeader(k) || armscope.RouteOverrideHeader(k) {
			delete(h, k)
		}
	}
}

// patToken returns the brokered PAT with the git username the host expects.
// It goes through brokeredToken — the SAME per-grant cache, single-flight and
// 409-pending wait the GitHub lane uses — since one clone is TWO sub-requests
// (GET info/refs, then POST git-upload-pack) against a single-use grant, and
// a first mint's 409-pending must be waited out rather than returned as a 502.
//
// The username falls back to the grant's configured value and then to "pat"
// (ADO ignores it, GitLab wants "oauth2"); an EMPTY username fails on every
// forge, so it is never sent.
func (p *Proxy) patToken(ctx context.Context, g PATGrant) (token, username string, err error) {
	// The mask must be registered under the username THIS lane sends, so the
	// fallback chain is handed to brokeredToken rather than re-derived after it.
	wireUser := func(mintUser string) string { return cmp.Or(mintUser, g.Username, "pat") }
	tok, user, err := p.brokeredToken(ctx, g.GrantID, wireUser)
	if err != nil {
		return "", "", err
	}
	username = wireUser(user)
	// Register the brokered PAT with the process-global mask registry (the
	// raw token AND the base64(username+":"+tok) SetBasicAuth puts on the
	// wire) before it can reach any output stream. registerBasicAuthCredential
	// (inject.go) is the one definition.
	registerBasicAuthCredential(p.maskKey, username, tok)
	return tok, username, nil
}

// canonicalPATGrants keys the git_pat grants by lower-cased host and drops an entry with no
// host or no grant id. The proxy and Config.TerminatesTLS read the same set.
func canonicalPATGrants(in map[string]PATGrant) map[string]PATGrant {
	out := make(map[string]PATGrant, len(in))
	for k, g := range in {
		if k = strings.ToLower(strings.TrimSpace(k)); k != "" && g.GrantID != uuid.Nil {
			out[k] = g
		}
	}
	return out
}
