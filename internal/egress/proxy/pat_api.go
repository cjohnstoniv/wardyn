// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The git_pat forge API door: a git_pat grant with api: true reaches its forge's
// REST API through this gate and nowhere else. It sits on the MITM path at the
// serveMITMRequest seam, beside the Azure DevOps gate, because forge CLIs and
// libraries call the API host directly; a second, plain-HTTP broker route would
// leave that direct call ungoverned.
//
// THIS IS THE BOUNDARY, not a second opinion: the PAT is exactly as broad as its
// issuer made it, and these tables are the only thing narrowing what the run does
// with it. A request is judged on its effective method, its path and every field
// it names (pat_api_fields.go) BEFORE the PAT is minted and before anything is
// sent upstream, so a refused request spends neither: an approval-gated
// single-use grant keeps its one mint for the next admitted request. The door
// never registers the PAT as an injection rule, which would mint at proxy start.

import (
	"bytes"
	"cmp"
	"context"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	ruleSourcePATAPI       = "brokered:git-pat:api"
	ruleSourcePATAPIDenied = "brokered:git-pat:api:denied"

	// patAPIRefused is the `wardyn` code of every refusal the door answers.
	patAPIRefused = "git_pat_api_refused"

	// patAPIPort is the one port the door terminates: the broker re-originates
	// git to the grant's host on 443, so the API is the same service.
	patAPIPort = 443
)

// patAPIMethodMismatch reports a method override that names another method than
// the request line. The tables judge the wire method, and a framework that
// honoured the override would run another: so an override that turns a read into
// a write is not a read, and none of the admitted rows needs one.
func patAPIMethodMismatch(r *http.Request) bool {
	for h, vs := range r.Header {
		if !armscope.MethodOverrideHeader(h) { // any case, ignoring punctuation
			continue
		}
		for _, v := range vs {
			if !strings.EqualFold(strings.TrimSpace(v), r.Method) {
				return true
			}
		}
	}
	return false
}

// patAPIAdmit is the whole gate: "" admits the request, otherwise the clause that
// completes "Wardyn refused this forge API request: …". It reads and restores the
// body and mints nothing.
func patAPIAdmit(r *http.Request, g PATGrant) string {
	sc := g.scope()
	forge := patAPIForges[sc.Forge]
	if forge == nil {
		return "this grant's forge has no API table"
	}
	if patAPIMethodMismatch(r) {
		return "it carries a method override that names another method than the request line"
	}
	if len(r.Header.Values("Sudo")) > 0 {
		return "it carries a Sudo header, which acts as another user"
	}
	segs, why := patAPISplit(adoRawPath(r))
	if why != "" {
		return why
	}
	key, row, tail, why := patAPIMatch(forge, r.Method, segs)
	if why != "" {
		return why
	}
	if sc.Access == types.PATAccessRead && row.kind != patAPIRead {
		return "this run's git_pat grant is read-only"
	}
	if g.Repos != nil && !slices.ContainsFunc(*g.Repos, func(entry string) bool { return types.PATRepoCovers(entry, key) }) {
		return "the repository " + key + " is not granted to this run"
	}
	f, why := collectPATAPIFields(r)
	if why != "" {
		return why
	}
	if k := f.refusedField(); k != "" {
		return "it sets the field " + k + ", which names a target or a merge this door does not admit"
	}
	return forge.check(row, tail, key, f)
}

// gitlabCheck refuses a GitLab quick action in free text: a comment or a
// description whose line starts with "/" runs a command, and "/merge" would merge
// through a note.
func gitlabCheck(_ patAPIRow, _ []patAPISeg, _ string, f *patAPIFields) string {
	for _, name := range []string{"body", "description", "note"} {
		for _, v := range f.vals[name] {
			for line := range strings.Lines(v) {
				if strings.HasPrefix(strings.TrimLeft(line, " \t"), "/") {
					return "a line of " + name + " starts with \"/\", which GitLab runs as a quick action (merge among them)"
				}
			}
		}
	}
	return ""
}

// giteaCheck refuses a cross-repository head or base ("owner:branch" is a fork's
// branch; a git ref name cannot contain a colon) and a cross-repository compare.
func giteaCheck(row patAPIRow, tail []patAPISeg, _ string, f *patAPIFields) string {
	if row.kind == patAPICreate {
		for _, name := range []string{"head", "base"} {
			if slices.ContainsFunc(f.vals[name], func(v string) bool { return strings.Contains(v, ":") }) {
				return "the " + name + " names a branch of another repository"
			}
		}
	}
	if len(tail) > 0 && tail[0].s == "compare" && slices.ContainsFunc(tail, func(s patAPISeg) bool { return strings.Contains(s.s, ":") }) {
		return "a compare across repositories is not available through this door"
	}
	return ""
}

// bitbucketCheck refuses a pull request whose from or to ref names another
// repository than the path's.
func bitbucketCheck(row patAPIRow, _ []patAPISeg, repo string, f *patAPIFields) string {
	if row.kind != patAPICreate {
		return ""
	}
	project, slug, _ := strings.Cut(repo, "/")
	for _, name := range []string{"fromRef", "toRef"} {
		ref, _ := f.obj[name].(map[string]any)
		repoObj, ok := ref["repository"].(map[string]any)
		if !ok {
			continue
		}
		proj, _ := repoObj["project"].(map[string]any)
		gotSlug, _ := repoObj["slug"].(string)
		gotKey, _ := proj["key"].(string)
		if !strings.EqualFold(gotSlug, slug) || !strings.EqualFold(gotKey, project) {
			return "the pull request's " + name + " names another repository"
		}
	}
	return ""
}

// patAPIHost is the grant's host, normalised as the proxy keys every lookup.
func patAPIHost(host string) string { return hostKey(host) }

// isPATAPIHost reports whether host carries a git_pat grant with api: true.
func (p *Proxy) isPATAPIHost(host string) bool {
	_, ok := p.patAPI[patAPIHost(host)]
	return ok
}

// servePATAPI is the door: judge, mint, forward. The mint is lazy: patToken runs
// only for a request the tables admitted.
func (p *Proxy) servePATAPI(w http.ResponseWriter, r *http.Request, host string, port int, grant PATGrant) {
	if why := patAPIAdmit(r, grant); why != "" {
		p.refusePATAPI(w, r, host, port, why)
		return
	}
	p.forwardAPIDoor(w, r, host, port, apiDoor{allow: ruleSourcePATAPI, denied: ruleSourcePATAPIDenied, mintFailed: "mint git_pat",
		beforeSend: p.brokerOfflineErr,
		credential: func(ctx context.Context) (string, string, error) {
			token, _, err := p.patToken(ctx, grant)
			if err != nil {
				return "", "", err
			}
			name, value := patAPIForges[grant.scope().Forge].header(token)
			return name, value, nil
		}})
}

// apiDoor is what one API door hands forwardAPIDoor: the decision sources it
// records under, and its credential, minted only for an admitted request.
type apiDoor struct {
	allow, denied string
	mintFailed    string
	// upstream is what the door's own errors call the far side; "" is "forge".
	upstream   string
	credential func(ctx context.Context) (header, value string, err error)
	// beforeSend, when set, runs after the upstream vet and before the credential header is set; an error
	// refuses the request as a failed mint does. The GitHub CLI door checks the Git broker's offline bound here.
	beforeSend func() error
	// sign, when set, authorises the built upstream request itself in place of a credential
	// header (aws_sigv4.go); credential is then nil.
	sign func(out *http.Request) error
	// stream relays the response a chunk at a time, flushing each (relayStreaming), for an
	// upstream that streams its answer (Bedrock's response streams).
	stream bool
	// rt, when set, is the door's own upstream (a cluster's CA bundle); nil is the egress transport.
	rt http.RoundTripper
	// exactRT is the door's own upstream with keep-alives off, for a request approved by its exact bytes.
	exactRT http.RoundTripper
	// gateway, when set, is the identity route the request goes out on (aws_sigv4_gateway.go): the
	// run's token is attached before sign runs, and the answer always comes back scrubbed.
	gateway *GatewayIdentityRoute
	// approvalID, when set, is the approval a person gave this exact request (kube_api_hold.go).
	approvalID *uuid.UUID
	// held, when set, is the request's body, let go once the upstream has answered (chargedBody.freeAfterAnswer).
	held *chargedBody
}

// checkBeforeSend runs beforeSend when the door sets one.
func (d apiDoor) checkBeforeSend() error {
	if d.beforeSend == nil {
		return nil
	}
	return d.beforeSend()
}

// sendAPIDoor sends a door's request: on the door's own transport (the kube row's CA) after the outbound
// host-rule gate, which roundTripUpstream otherwise runs.
func (p *Proxy) sendAPIDoor(d apiDoor, out *http.Request) (*http.Response, error) {
	if d.rt == nil {
		return p.roundTripUpstream(out)
	}
	out, err := p.outboundHostRuleRefused(out) // a held request waits here, bounded (host_call_hold.go)
	if err != nil {
		return nil, err
	}
	exact := isExactSend(out)
	if exact && d.exactRT == nil {
		_ = out.Body.Close() // gives the exact slot back
		return nil, errExactNoTransport
	}
	if err := p.reserveOutbound(out); err != nil {
		return nil, err
	}
	p.stampTrace(out, false)
	callOf(out.Context()).Sent(p.now())
	out = withSentTrace(out)
	var resp *http.Response
	if exact {
		resp, err = sendExactOn(d.exactRT, out)
	} else {
		resp, err = d.rt.RoundTrip(out)
	}
	noteOriginTLS(out, resp) // roundTripUpstream records it for the doors on the egress transport
	return p.traceAnswer(out, resp, err), err
}

// forwardAPIDoor is the forward half the API doors share (servePATAPI,
// serveGitHubAPI), for a request the door already admitted.
func (p *Proxy) forwardAPIDoor(w http.ResponseWriter, r *http.Request, host string, port int, d apiDoor) {
	far := cmp.Or(d.upstream, "forge")
	bodyReader, scanSummary, release, ok := p.scanAPIDoorRequest(w, r, host, port)
	defer release()
	if !ok {
		return
	}
	var name, value string
	if d.credential != nil {
		var err error
		name, value, err = d.credential(r.Context())
		if err != nil {
			p.emitPATAPIDecision(r, host, port, egress.Deny, d.denied)
			p.httpError(w, d.mintFailed, err, http.StatusBadGateway)
			return
		}
		registerHeaderCredentialFor(p.maskKey, value) // the rendering that leaves the process, beside the raw token the mint masked
	}

	target, _, err := p.egressTarget(host, port)
	if err != nil {
		p.emitPATAPIDecision(r, host, port, egress.Deny, vetDenySource(d.denied, err))
		p.httpError(w, "vet "+far+" host", err, http.StatusForbidden)
		return
	}
	if err := d.checkBeforeSend(); err != nil {
		p.emitPATAPIDecision(r, host, port, egress.Deny, d.denied)
		p.httpError(w, d.mintFailed, err, http.StatusBadGateway)
		return
	}
	scheme, defaultPort := p.upstreamSchemeFor(host, port)
	hostport := upstreamURLHost(host, port, defaultPort)
	// The path forwarded is the path compared: the raw, still-encoded string the
	// tables read (an encoded "/" in a GitLab project path must survive).
	raw := adoRawPath(r)
	path, _ := url.PathUnescape(raw)
	upstream := (&url.URL{Scheme: scheme, Host: hostport, Path: path, RawPath: raw, RawQuery: r.URL.RawQuery}).String()
	body := bodyReader
	var getBody func() (io.ReadCloser, error)
	if d.held != nil { // the same bytes, through the reader that lets them go
		if _, scanned := bodyReader.(*bytes.Reader); scanned { // as NewRequest gives a *bytes.Reader
			getBody = func() (io.ReadCloser, error) { return d.held.reader(), nil }
		}
		body = r.Body
	}
	if r.Body == http.NoBody {
		body = nil
	}
	out, err := http.NewRequestWithContext(context.WithValue(r.Context(), vettedIPKey{}, target), r.Method, upstream, body)
	if err != nil {
		p.emitPATAPIDecision(r, host, port, egress.Deny, d.denied)
		p.httpError(w, "build "+far+" request", err, http.StatusBadGateway)
		return
	}
	out.ContentLength = r.ContentLength
	if getBody != nil {
		out.GetBody = getBody
	}
	copyHeader(out.Header, r.Header)
	removeHopByHop(out.Header)
	p.stripGatewayHeaders(out.Header)
	stripRouteOverrides(out.Header) // the door judged the request line's method and path
	stripSandboxCredentials(out.Header, "")
	if d.credential != nil {
		out.Header.Set(name, value)
	}
	out.Host = hostport
	out.Header.Del("Host")
	callID, sentToken := "", ""
	if d.gateway != nil {
		stripSandboxRequestIDs(out.Header)
		// Before sign: the attach drops Accept-Encoding, Range and If-Range, which the sandbox may
		// have signed, so the signature covers only what is sent. A refused mint sends nothing.
		callID = uuid.NewString()
		if !p.attachGatewayIdentity(w, r, out.Header, d.gateway, host, port, d.denied, callID) {
			return
		}
		out.Header.Set(gatewayCallIDHeader, callID)
		sentToken = out.Header.Get(gatewayIdentityHeader)
	}
	if d.sign != nil {
		p.stampTrace(out, true) // before the signature, so it covers the header that is sent
		if err := d.sign(out); err != nil {
			p.emitPATAPIDecision(r, host, port, egress.Deny, d.denied)
			p.httpError(w, d.mintFailed, err, http.StatusBadGateway)
			return
		}
	}

	out, sent := markSent(out)
	resp, err := p.sendAPIDoor(d, out)
	if err != nil {
		if d.sign != nil && bedrockServiceLabel(p.sigv4.scopes[hostKey(host)].service) {
			p.chargeUnanswered(r, host, port, out.URL.Path, false, sent) // the same call meterUsage reads below
		}
		p.failUpstream(w, err, &egress.DecisionLog{Request: p.reqOf(r, host, port), GatewayCallID: callID}, host, far+" api upstream error")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	allow := decisionLog(p.reqOf(r, host, port), egress.Allow, d.allow)
	allow.Scan = scanSummary
	allow.GatewayCallID = callID
	stampGatewayRequestID(&allow, r, resp)
	allow.ApprovalID = d.approvalID
	p.emitDialledAllow(allow, host)
	if d.sign != nil && bedrockServiceLabel(p.sigv4.scopes[hostKey(host)].service) {
		p.meterUsage(r, host, port, out.URL.Path, false, resp, callID) // a re-signed Bedrock call, direct or at a gateway
	}
	if d.held != nil {
		d.held.answer()
	}
	if d.gateway != nil {
		p.relayGatewayRoute(w, r, host, port, resp, d.denied, sentToken, callID)
		return
	}
	if d.stream {
		p.relayStreaming(w, resp)
		return
	}
	p.relay(w, resp)
}

// scanAPIDoorRequest runs the content scan over an API door request's query and body, ahead of the credential
// mint. It returns the body to forward, the scan summary for the allow row, and a release the caller defers. false:
// it blocked the request and has answered.
func (p *Proxy) scanAPIDoorRequest(w http.ResponseWriter, r *http.Request, host string, port int) (bodyReader io.Reader, scanSummary *egress.ScanSummary, release func(), ok bool) {
	// The door returns before the generic forward-body scan in serveMITMRequest, so it runs the
	// same scan here: a registered secret in an MR/PR body or query (the forge reads create params
	// from either) must not leave with the credential attached. Before the mint, so a refused request
	// never redeems a token.
	bodyReader, release = r.Body, func() {}
	if p.scanner != nil && p.scanner.Mode() != contentscan.ModeOff {
		if p.scanner.InspectForwardEgress() {
			if q, err := url.QueryUnescape(r.URL.RawQuery); err == nil && q != "" {
				res, _, serr := p.scanner.ScanRequestContext(r.Context(), contentscan.ChannelGeneric, []byte(q))
				if p.scanner.ShouldBlock(res) {
					p.emitLLMDecision(r, host, port, egress.Deny, ruleSourceLLMBlocked, scanSummaryFrom(res, serr, p.scanner, "block", contentscan.ChannelGeneric))
					writeScanBlocked(w, len(res.Findings), categoriesOf(res.Findings), res.SkipReason)
					return bodyReader, scanSummary, release, false
				}
				if len(res.Findings) > 0 || res.Skipped || serr != nil {
					scanSummary = scanSummaryFrom(res, serr, p.scanner, "", contentscan.ChannelGeneric)
				}
			}
			if hasScannableBody(r) {
				var blocked bool
				var bodySummary *egress.ScanSummary
				bodyReader, bodySummary, release, blocked = p.inspectForwardBody(w, r, host, port)
				if blocked {
					return bodyReader, scanSummary, release, false
				}
				if bodySummary != nil {
					scanSummary = bodySummary
				}
			}
		} else if hasScannableBody(r) {
			// Say so on the allow row, as every other MITM'd generic host does.
			scanSummary = p.skipSummary("skip", "uninspected_channel", contentscan.ChannelGeneric)
		}
	}
	return bodyReader, scanSummary, release, true
}

func (p *Proxy) emitPATAPIDecision(r *http.Request, host string, port int, d egress.Decision, ruleSource string) {
	if p.sink != nil {
		p.sink.emit(decisionLog(p.reqOf(r, host, port), d, ruleSource))
	}
}

// refusePATAPI is the one refusal point for the door's own tables: a decision row under
// brokered:git-pat:api:denied and a 403 (never 401, which clients read as "try
// another credential") whose JSON carries the code and the sentence.
func (p *Proxy) refusePATAPI(w http.ResponseWriter, r *http.Request, host string, port int, why string) {
	p.emitPATAPIDecision(r, host, port, egress.Deny, ruleSourcePATAPIDenied)
	writeJSONStatus(w, http.StatusForbidden, "application/json", map[string]string{
		"wardyn":  patAPIRefused,
		"message": "Wardyn refused this forge API request: " + why + ".",
	})
}

// refusePATAPIPlain refuses, on the plain forward lane, every request to a host
// that carries a git_pat API grant, and reports whether it did. That lane never
// runs the door, so an absolute-form request there would otherwise be judged by
// the egress rules alone and carry no PAT; the API is reached only through the
// terminated tunnel.
func (p *Proxy) refusePATAPIPlain(w http.ResponseWriter, r *http.Request) bool {
	if len(p.patAPI) == 0 || r.URL == nil {
		return false
	}
	host, port := splitHostPort(r.URL.Host, defaultPortForScheme(r.URL.Scheme))
	if !p.isPATAPIHost(host) {
		return false
	}
	p.refusePATAPI(w, r, host, port, "this host's API is reached only through Wardyn's checked HTTPS tunnel (CONNECT), not as a plain proxy request")
	return true
}

// refusePATAPITunnel refuses a CONNECT to an API host that the proxy will not
// terminate (another port than the one the door serves): a blind tunnel would
// carry the request past the tables.
func (p *Proxy) refusePATAPITunnel(w http.ResponseWriter, r *http.Request, host string, port int) bool {
	if !p.isPATAPIHost(host) {
		return false
	}
	p.refusePATAPI(w, r, host, port, "this run reaches this host's API only through Wardyn's checked HTTPS door")
	return true
}

// newPATAPIGrants is the API grants of a run by host. It also adds each host to
// the MITM-eligible set, on port 443, unless the operator already authored an
// entry for it: only the grant's own host is terminated, never one derived from
// the forge.
func newPATAPIGrants(grants map[string]PATGrant, mitmHosts map[string]bool, mitmPorts map[string]int) map[string]PATGrant {
	out := map[string]PATGrant{}
	for host, g := range grants {
		if !g.API {
			continue
		}
		host = patAPIHost(host)
		out[host] = g
		if !mitmHosts[host] {
			mitmHosts[host], mitmPorts[host] = true, patAPIPort
		}
	}
	return out
}
