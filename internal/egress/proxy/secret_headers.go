// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
)

// Secret gateway headers are extra headers whose value is held in Wardyn's secret store, not in the config
// (Config.LLMSecretHeaders). Each one is a grant the proxy resolves like its gateway's credential: at start,
// again 5 minutes before the answer's lease ends, and never past the lease rules of injEntry. The value is held
// in the proxy's memory, masked like the credential, and set only where that credential goes: the gateway's own
// host, port and scheme, on the credential's paths, on a request the credential was attached to. A sandbox
// header of the same name, ignoring punctuation and case, is removed from every request to that host. A value
// that cannot be resolved refuses the request: a call never goes out with part of its gateway's secret headers.

// secretHeader is one Config.LLMSecretHeaders rule as the injector holds it.
type secretHeader struct {
	// name is the header as the config names it; the value is set under it.
	name  string
	entry *injEntry
}

// ReservedSecretHeader returns why name may not be a secret-backed extra gateway header, or nil. own is the
// credential header names the provider and its harnesses send. The names the proxy owns, hop-by-hop and framing
// headers, Wardyn headers and method or route overrides are refused in every spelling, as for a plain extra
// header; a credential-like name is not refused, since the value lives in the secret store, not the config. A
// request id a gateway route removes after the credential (requestIDHeader) is refused too, so the save rule and
// the load rule are this one predicate.
func ReservedSecretHeader(name string, own ...string) error {
	if !egress.ValidHeaderName(name) {
		return fmt.Errorf("%q is not a valid HTTP header name", name)
	}
	if headerfold.Fold(name) == "" {
		return fmt.Errorf("%q has no letter or digit", name)
	}
	if requestIDHeader(name) {
		return fmt.Errorf("%q is a request id the proxy removes on a gateway route", name)
	}
	return reservedHeaderName(name, own, true)
}

// secretHeaderError is a secret header whose value could not be resolved for a request. It names the header,
// never the value.
type secretHeaderError struct {
	header string
	err    error
}

func (e *secretHeaderError) Error() string {
	return fmt.Sprintf("the value of the gateway's %s header could not be resolved: %v", e.header, e.err)
}

func (e *secretHeaderError) Unwrap() error { return e.err }

// validateLLMSecretHeaders holds each Config.LLMSecretHeaders rule to the rules the proxy sends it under: a
// configured gateway's host that carries the gateway's credential rule, TLS on every leg to it (no http:// upstream
// and no plaintext origin on any of its names), a name the proxy does not own or replace, none twice and none an
// llm_headers name of that host, at most MaxExtraHeaders plain and secret together per host, and the credential
// rule's own port, path prefixes and alias hosts, so every secret header of a host goes on exactly the requests its
// credential goes on.
func (c *Config) validateLLMSecretHeaders() error {
	perHost := map[string][]string{}
	for i, sh := range c.LLMSecretHeaders {
		host := hostKey(sh.Host)
		at := fmt.Sprintf("config: llm_secret_headers[%d]", i)
		cred := c.credentialRuleAt(host)
		switch {
		case sh.GrantID == uuid.Nil:
			return fmt.Errorf("%s: grant_id is missing", at)
		case host == "" || !c.isLLMGatewayHost(host):
			return fmt.Errorf("%s: host %q is not the host of any llm_upstreams entry", at, sh.Host)
		case !sh.RequireTLS:
			return fmt.Errorf("%s: require_tls is not set; a secret header is never sent in cleartext", at)
		case c.cleartextLegTo(sh.Hosts()):
			return fmt.Errorf("%s: host %q has an http:// llm_upstreams entry or a plaintext origin; a secret header is never sent in cleartext", at, sh.Host)
		case cred == nil:
			return fmt.Errorf("%s: host %q carries no injection rule; a secret header goes only with its gateway's credential", at, sh.Host)
		case cred.Placeholder != "" || sh.Placeholder != "" || sh.Pinned() || len(sh.PinQuery) > 0:
			return fmt.Errorf("%s: a secret header takes no placeholder, pin_path, pin_query or pin_routes, and its gateway's credential no placeholder", at)
		case sh.Port != cred.Port || !slices.Equal(sh.PathPrefixes, cred.PathPrefixes) ||
			!slices.Equal(hostKeys(sh.AliasHosts), hostKeys(cred.AliasHosts)):
			return fmt.Errorf("%s: port, path_prefixes and alias_hosts must be the gateway credential rule's own", at)
		}
		if err := ReservedSecretHeader(sh.Header, cred.Header); err != nil {
			return fmt.Errorf("%s: %w", at, err)
		}
		f := headerfold.Fold(sh.Header)
		plain := c.plainHeadersAt(host)
		if slices.ContainsFunc(plain, func(n string) bool { return headerfold.Fold(n) == f }) || slices.Contains(perHost[host], f) {
			return fmt.Errorf("%s: header %q is listed twice for %q (names are compared ignoring punctuation and case)", at, sh.Header, host)
		}
		perHost[host] = append(perHost[host], f)
		if n := len(plain) + len(perHost[host]); n > MaxExtraHeaders {
			return fmt.Errorf("%s: %q has %d extra headers, plain and secret together, at most %d", at, host, n, MaxExtraHeaders)
		}
	}
	return nil
}

// cleartextLegTo reports whether any of hosts has an http:// llm_upstreams entry or a plaintext (http://) MITM origin:
// a leg to it the proxy would run in cleartext.
func (c *Config) cleartextLegTo(hosts []string) bool {
	for _, h := range hosts {
		want := hostKey(h)
		for _, raw := range c.LLMUpstreams {
			if u, err := url.Parse(raw); err == nil && !strings.EqualFold(u.Scheme, "https") && sameHostIP(hostKey(u.Hostname()), want) {
				return true
			}
		}
		for _, e := range c.MITMHosts {
			if mh, _, plaintext := parseMITMHostPort(e); plaintext && mh == want {
				return true
			}
		}
	}
	return false
}

// requestIDHeader reports whether name is one of the request ids a gateway route removes after the credential
// (stripSandboxRequestIDs): a secret header under such a name would be set and then dropped on that route alone.
func requestIDHeader(name string) bool {
	h := http.Header{name: nil}
	stripSandboxRequestIDs(h)
	return len(h) == 0
}

// credentialRuleAt is the injection rule whose host is host (a host key), or nil.
func (c *Config) credentialRuleAt(host string) *InjectionConfig {
	for i, cred := range c.Injection {
		if hostKey(cred.Host) == host {
			return &c.Injection[i]
		}
	}
	return nil
}

// plainHeadersAt is the llm_headers names configured for host (a host key).
func (c *Config) plainHeadersAt(host string) []string {
	var out []string
	for h, hs := range c.LLMHeaders {
		if hostKey(h) == host {
			for name := range hs {
				out = append(out, name)
			}
		}
	}
	return out
}

// hostKeys is each of hosts in its host-key form.
func hostKeys(hosts []string) []string {
	out := make([]string, len(hosts))
	for i, h := range hosts {
		out[i] = hostKey(h)
	}
	return out
}

// buildSecretHeaders resolves each secret header rule once, as buildInjectorFor resolves a credential, and files it
// under its host. A host or alias outside the exact allowlist, a resolve that fails, or an answer for another header
// fails start closed. Each value is registered for masking before it is held.
func (i *injector) buildSecretHeaders(ctx context.Context, pol *Policy, rules []InjectionConfig) error {
	for _, sh := range rules {
		host := hostKey(sh.Host)
		for _, h := range sh.Hosts() {
			if !pol.AllowedExactHost(hostKey(h)) {
				return fmt.Errorf("secret header host %q is not in the exact allowlist", hostKey(h))
			}
		}
		resolved, err := resolveInjectionQuery(ctx, i.base, i.token.Get(), sh.GrantID, bootResolveQuery, i.client)
		if err != nil {
			return fmt.Errorf("resolve the %s header for %q: %w", sh.Header, host, err)
		}
		registerHeaderCredentialFor(i.maskKey, resolved.Value)
		if headerfold.Fold(resolved.Header) != headerfold.Fold(sh.Header) {
			return fmt.Errorf("resolve the %s header for %q: the answer is for another header", sh.Header, host)
		}
		if i.secretHeaders == nil {
			i.secretHeaders = map[string][]*secretHeader{}
		}
		i.secretHeaders[host] = append(i.secretHeaders[host], &secretHeader{name: sh.Header, entry: &injEntry{
			grantID:       sh.GrantID,
			header:        injectedHeader{name: resolved.Header, value: resolved.Value, jti: resolved.JTI},
			requireTLS:    true,
			rule:          sh.InjectionRule,
			expiresAt:     resolved.ExpiresAt,
			credExpiresAt: resolved.CredentialExpiresAt,
		}})
	}
	return nil
}

// secretHeadersFor is the secret headers configured for host (a gateway's own host); nil on a nil injector.
func (i *injector) secretHeadersFor(host string) []*secretHeader {
	if i == nil {
		return nil
	}
	return i.secretHeaders[hostKey(host)]
}

// stripSecretHeaderNames removes from h every spelling, ignoring punctuation and case, of a secret header name
// configured for host's gateway (host may be one of its alias hosts). It runs on every request to that host,
// whatever its port or scheme, so the sandbox can never send a value under one of those names.
func (p *Proxy) stripSecretHeaderNames(h http.Header, host string) {
	for _, s := range p.inject.secretHeadersFor(p.originHost(host)) {
		f := headerfold.Fold(s.name)
		for k := range h {
			if headerfold.Fold(k) == f {
				delete(h, k)
			}
		}
	}
}

// applySecretHeaders sets host's secret headers on h, last, after the credential and the plain extra headers. The
// caller has already removed the sandbox's spellings of their names (stripSecretHeaderNames), before the credential
// went on. A header is set only when attached (the gateway's credential is on this request), the leg is TLS and the
// configured gateway's own (extraHeadersTarget), and its rule's origin binding passes for wirePath (originAllows).
// One whose name is ownedHeader, the header the credential went under, refuses the request rather than replace the
// credential or go without it. Every value is resolved before any is set: an error leaves h without any of them and
// names the header, and the caller refuses the request. It reports whether it set any.
func (p *Proxy) applySecretHeaders(ctx context.Context, h http.Header, host string, port int, tls bool, wirePath string, attached bool, ownedHeader string) (bool, error) {
	origin := p.originHost(host)
	list := p.inject.secretHeadersFor(origin)
	if len(list) == 0 {
		return false, nil
	}
	if !attached || !tls || !p.extraHeadersTarget(host, port, tls) {
		return false, nil
	}
	values := make([]string, len(list))
	for n, s := range list {
		if ownedHeader != "" && headerfold.Fold(s.name) == headerfold.Fold(ownedHeader) {
			return false, &secretHeaderError{header: s.name, err: errors.New("its name is the header the gateway's credential is sent under")}
		}
		if !originAllows(s.entry.rule, port, tls, wirePath) {
			continue
		}
		got, _, err := p.inject.resolveEntry(ctx, s.entry, hostKey(origin), false)
		if err == nil && headerfold.Fold(got.name) != headerfold.Fold(s.name) {
			err = errors.New("the answer is for another header")
		}
		if err != nil {
			return false, &secretHeaderError{header: s.name, err: err}
		}
		values[n] = got.value
	}
	set := false
	for n, s := range list {
		if values[n] != "" {
			h.Set(s.name, values[n])
			set = true
		}
	}
	return set, nil
}

// emitSecretHeaderDeny writes the deny row for a request refused because err is a secretHeaderError: the row's
// cause names the header, never its value. It reports false, writing nothing, for any other error.
func (p *Proxy) emitSecretHeaderDeny(r *http.Request, host string, port int, ruleSource string, err error) bool {
	var se *secretHeaderError
	if !errors.As(err, &se) {
		return false
	}
	if p.sink != nil {
		log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSource)
		log.Cause = "credential refresh failed for the gateway's " + se.header + " header: " + p.dialFailureCause(se.err)
		p.sink.emit(log)
	}
	return true
}

// refuseSecretHeader answers a brokered or terminated-tunnel request whose gateway secret header could not be
// resolved: a deny row naming the header and a 502 in the route's error shape, nothing sent upstream. A caller
// that hung up was never refused, so it is answered with nothing.
func (p *Proxy) refuseSecretHeader(w http.ResponseWriter, r *http.Request, host string, port int, ruleSource string, err error) {
	if r.Context().Err() != nil {
		return
	}
	p.emitSecretHeaderDeny(r, host, port, ruleSource, err)
	p.httpErrorShaped(w, p.shapeOf(r, host), host, "llm credential refresh failed", err, http.StatusBadGateway,
		brokeredFault{port: port, ruleSource: ruleSource, reason: reasonCredentialUnavailable})
}

// opaqueSecretHeaderTunnelRefusal is the detail of a CONNECT refused by refuseOpaqueSecretHeaderTunnel.
const opaqueSecretHeaderTunnelRefusal = "this model gateway takes headers the run proxy sets, and this connection to it can't carry them"

// refuseOpaqueSecretHeaderTunnel refuses a CONNECT to a gateway host (or alias) with secret headers that the proxy
// would pass as an opaque tunnel: it could neither remove the sandbox's spelling of their names inside it nor set
// them, so the gateway would get the sandbox's own values under those names.
func (p *Proxy) refuseOpaqueSecretHeaderTunnel(w http.ResponseWriter, r *http.Request, host string, port int) bool {
	if len(p.inject.secretHeadersFor(p.originHost(host))) == 0 {
		return false
	}
	if p.sink != nil {
		log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourceLLMBlind)
		log.Cause = opaqueSecretHeaderTunnelRefusal
		p.sink.emit(log)
	}
	setEgressRefusalHeadersWithReason(w, egressRefusalDenied, p.sandboxHost(host), ruleSourceLLMBlind)
	w.Header().Set(egressHeaderDetail, opaqueSecretHeaderTunnelRefusal)
	w.Header().Set(egressHeaderWardynReason, reasonEgressDenied)
	writeJSONStatus(w, http.StatusForbidden, "application/json", map[string]any{"wardyn": map[string]string{
		"reason": reasonEgressDenied, "host": p.sandboxHost(host), "rule_source": ruleSourceLLMBlind, "detail": opaqueSecretHeaderTunnelRefusal}})
	return true
}
