// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// artifactRedirectPlan carries the dispatch-time artifact-redirect wiring derived
// from the operator-wide site-config (NEVER from sandbox input): per-tool config
// files (delivered to the sandbox via WARDYN_ARTIFACT_CONFIG_B64), go's registry
// env, proxy-side token injections, and the corp hosts that must be TLS-MITM'd so
// a token can be injected on the wire (the sandbox never holds it). A zero plan
// means "no redirect configured" — dispatch is unchanged.
type artifactRedirectPlan struct {
	env       map[string]string // go GOPROXY/GOSUMDB (env-honoring)
	configB64 string            // per-tool config files, agent-run materializes
	// otherEnv and otherB64 are the same for the ecosystems the run's egress does not name (splitMirrorsByReach).
	otherEnv   map[string]string
	otherB64   string
	injections []runner.InjectionGrant // proxy-side token injections (api_key grants)
	// mitmHosts is "host:port" (net.JoinHostPort) — NOT a bare host — for each
	// corp mirror to TLS-MITM for token injection, so the proxy's MITM-eligibility
	// and its post-decrypt dial are both scoped to the port this redirect
	// actually names rather than always assuming 443.
	mitmHosts []string
}

// redirectPublicHosts is the set of public hosts one redirect fronts: an
// ecosystem row's whole public-registry table, or a network-only row's single
// From host. Empty for a malformed From on a network-only row (the caller then
// treats the row as contributing nothing — fail safe).
func redirectPublicHosts(r types.EgressRedirect) []string {
	if r.Ecosystem != "" {
		return hostrules.PublicRegistryHosts(r.Ecosystem)
	}
	if from := strings.ToLower(hostrules.HostOf(r.From)); from != "" {
		return []string{from}
	}
	return nil
}

// redirectEndpointPort reads the port a redirect endpoint (a full URL or a bare
// "host[:port][/path]", per validSiteURLOrHost) SPELLS, off the same authority
// hostrules.HostOf reads its host from, so the two parsers cannot disagree; the
// authority ends at IndexAny("/?#") so a query never reaches strconv.
//
//	(p, true, true)   a port is spelled and is a decimal 1-65535
//	(0, false, true)  no port is spelled — the caller applies its scheme default
//	(0, true, false)  spelled but unusable: validateSiteConfig REFUSES it at PUT, never coerced
//
// The FIRST ':' reads a bracketed IPv6 authority as unusable: inert, since
// validSiteURLOrHost refuses IPv6 redirect endpoints, but a future IPv6 story
// must teach BOTH parsers at once.
func redirectEndpointPort(rawURL string) (port int, spelled, ok bool) {
	s := strings.TrimSpace(rawURL)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	i := strings.IndexByte(s, ':')
	if i < 0 {
		return 0, false, true
	}
	p, err := strconv.Atoi(s[i+1:])
	if err != nil || p < 1 || p > 65535 {
		return 0, true, false
	}
	return p, true, true
}

// redirectPort is the port a redirect's To endpoint NAMES: the one it spells,
// else the default of the SCHEME it spells — 80 for an explicit "http://",
// 443 otherwise (a bare host and an "https://" URL are both dialed as a CONNECT
// tunnel the proxy TLS-terminates). Being scheme-blind would probe a plain-http
// mirror's 443 and report it blocked. planArtifactRedirect puts "host:port" in
// mitmHosts so TLS termination dials the mirror's REAL port; an http:// To goes
// through the proxy's handlePlain, never a CONNECT, so its 80 default narrows
// that MITM entry to a port no CONNECT arrives on rather than widening anything.
// A spelled-but-unusable port is refused at PUT (validateSiteConfig), so the
// scheme default also covers an older row, fail-safe. A Bedrock provider's
// data-plane authority (bedrock.base_url) uses this too, so both MITM-authoring
// lanes derive their port by the SAME rule.
func redirectPort(rawURL string) int {
	if p, spelled, ok := redirectEndpointPort(rawURL); ok && spelled {
		return p
	}
	if redirectIsCleartext(rawURL) {
		return 80
	}
	return 443
}

// redirectToEntry is the port-qualified egress entry for a redirect's To host
// (see substituteArtifactEgress): what a run reaches the mirror by, and the
// redirect Test too, so both present its token on the same terms.
func redirectToEntry(host, rawTo string) string {
	return net.JoinHostPort(host, strconv.Itoa(redirectPort(rawTo)))
}

// redirectIsCleartext reports whether a redirect `to` asks for PLAIN HTTP — the
// operator spelled `http://`. One predicate, two readers (redirectPort's 80/443
// default and the injection scope's require_tls), because two hand-rolled
// scheme tests over one operator-authored field is how the port and the
// transport intent drift apart.
func redirectIsCleartext(rawURL string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(rawURL)), "http://")
}

// artifactRunHostSet is the lowercased bare-host set of a run's egress entries,
// for deciding which redirects are in scope for it (artifactRedirectApplies /
// runReachesAny).
func artifactRunHostSet(domains []string) map[string]bool {
	have := make(map[string]bool, len(domains))
	for _, d := range domains {
		have[egressEntryHost(d)] = true
	}
	return have
}

// runReachesAny reports whether a run whose egress host set is `have` reaches any
// bare host in pub — exactly (the host is listed) or via a "*." wildcard entry the
// run declared. Mirrors gitBrokerManaged's wildcard normalization.
func runReachesAny(have map[string]bool, pub []string) bool {
	for _, h := range pub {
		hl := strings.ToLower(h)
		if have[hl] {
			return true
		}
		for entry := range have {
			if suffix, wild := strings.CutPrefix(entry, "*"); wild && strings.HasSuffix(hl, suffix) {
				return true
			}
		}
	}
	return false
}

// artifactRedirectApplies reports whether redirect r is in scope for a run whose
// pre-substitution egress host set is `have` — the run named the From host or (for
// an ecosystem row) any of that ecosystem's public registry hosts. The same
// predicate scopes both the To-host add (substituteArtifactEgress) and the corp
// token injection (planArtifactRedirect), so the two can never disagree about
// which runs a redirect touches.
func artifactRedirectApplies(r types.EgressRedirect, have map[string]bool) bool {
	return runReachesAny(have, redirectPublicHosts(r))
}

// entryCoversAny reports whether ONE egress-allowlist entry names (or, via a "*."
// wildcard, covers) any bare host in drop — the port/wildcard-aware match the
// ecosystem substitution drop needs so a "*.pythonhosted.org" or "pypi.org:443"
// entry is subtracted like a bare "pypi.org" is.
func entryCoversAny(entry string, drop map[string]bool) bool {
	h := egressEntryHost(entry)
	if suffix, wild := strings.CutPrefix(h, "*"); wild {
		for dh := range drop {
			if strings.HasSuffix(dh, suffix) {
				return true
			}
		}
		return false
	}
	return drop[h]
}

// artifactBaseURLs extracts ecosystem -> base URL (URL-only, no token) from a
// SiteConfig's EgressRedirects, skipping every NETWORK-ONLY row (Ecosystem ==
// ""), or nil when nothing is configured. This is the sole ecosystem-scoped
// filter both EmitArtifactConfig callers (planArtifactRedirect below,
// workspace_envcode.go's envAsCodeFor) go through, so a network-only redirect
// can never accidentally grow a package-manager config file.
//
// artifactBaseURLs is the site-level selection, from the stored rows alone: what a generic workspace export
// (envAsCodeFor) has, since it has no run. A run's dispatch has the run's own verdicts and takes
// artifactBaseURLsFor with them instead.
func artifactBaseURLs(sc types.SiteConfig) map[string]string {
	return artifactBaseURLsFor(sc, decideRedirects(sc, nil))
}

// artifactBaseURLsFor is artifactBaseURLs under decisions, the verdicts decideRedirects gave sc's rows.
func artifactBaseURLsFor(sc types.SiteConfig, decisions []redirectDecision) map[string]string {
	rows := mirrorRowsFor(sc, decisions)
	if len(rows) == 0 {
		return nil
	}
	out := make(map[string]string, len(rows))
	for eco, r := range rows {
		out[eco] = r.To
	}
	return out
}

// splitMirrorsByReach splits bases (ecosystem -> mirror URL) by whether have, the run's egress host set, names one of
// the ecosystem's public registries or the mirror itself.
func splitMirrorsByReach(bases map[string]string, have map[string]bool) (reached, other map[string]string) {
	reached, other = map[string]string{}, map[string]string{}
	for eco, to := range bases {
		if runReachesAny(have, hostrules.PublicRegistryHosts(eco)) || runReachesAny(have, []string{hostrules.HostOf(to)}) {
			reached[eco] = to
		} else {
			other[eco] = to
		}
	}
	return reached, other
}

// redirectVerdict is what the stored redirects' readers decide about one row. There is one answer per row,
// from decideRedirects, and every reader takes it: the tool config, the checksum-database setting, the egress,
// the placement intents, the injection and its audit.
type redirectVerdict uint8

const (
	// redirectUsed: the row is eligible and applies as configured.
	redirectUsed redirectVerdict = iota
	// redirectInert: a URL with userinfo, a query string or a fragment (unsafeRedirectReason).
	redirectInert
	// redirectConflict: a token-bearing row whose origin an earlier token-bearing row reaches with another
	// credential (conflictingCredentialRedirects).
	redirectConflict
	// redirectSecondPort: a token-bearing row in scope for the run on another port of a host an earlier eligible
	// row of the run fronts (secondPortTokenRedirects).
	redirectSecondPort
)

type redirectDecision struct {
	verdict   redirectVerdict
	firstPort int // redirectSecondPort: the earlier row's port
}

// decideRedirects is the verdict of every row of sc, index for index. Inert comes first, then a conflicting
// credential, which is a property of the stored rows alone, and only then the second-port refusal, which is
// scoped to a run by have (the run's host set): a row already refused for its credential never reserves a port.
// With a nil have no row is in scope for a run, so the result is the stored rows' own: what the tool config and
// the checksum-database setting read.
func decideRedirects(sc types.SiteConfig, have map[string]bool) []redirectDecision {
	out := make([]redirectDecision, len(sc.EgressRedirects))
	conflicts := conflictingCredentialRedirects(sc)
	for i, r := range sc.EgressRedirects {
		if unsafeRedirectReason(r) != "" {
			out[i].verdict = redirectInert
		} else if _, no := conflicts[i]; no {
			out[i].verdict = redirectConflict
		}
	}
	for i, first := range secondPortTokenRedirects(sc, have) {
		if out[i].verdict == redirectUsed {
			out[i] = redirectDecision{verdict: redirectSecondPort, firstPort: first}
		}
	}
	return out
}

// redirectRefusal is why dispatch refuses the stored row findEgressRedirect returns for from, on a run that
// names that row's public hosts, or "" when it does not.
func redirectRefusal(sc types.SiteConfig, from string) string {
	i := slices.IndexFunc(sc.EgressRedirects, func(r types.EgressRedirect) bool { return strings.EqualFold(r.From, from) })
	if i < 0 {
		return ""
	}
	r := sc.EgressRedirects[i]
	switch d := decideRedirects(sc, artifactRunHostSet(redirectPublicHosts(r)))[i]; d.verdict {
	case redirectConflict:
		return redirectConflictRefusal
	case redirectSecondPort:
		return fmt.Sprintf(redirectSecondPortRefusal, d.firstPort, redirectPort(r.To))
	}
	return ""
}

// mirrorRowsFor picks the one row per ecosystem whose To becomes that ecosystem's tool config, under decisions, the
// verdicts decideRedirects gave sc's rows. The console suggests several hosts per ecosystem (pypi.org and
// files.pythonhosted.org; proxy.golang.org and sum.golang.org; crates.io, static.crates.io and index.crates.io), each
// stamped with the same ecosystem; only a row for the host with the index role (hostrules.RoleOfRegistryHost) names the
// mirror's index, so it wins over its companion hosts, which stay network-only. With no index row at all, the last row of
// the ecosystem wins. Candidates are the rows in use: an inert row leaves its ecosystem without a mirror; a row refused for
// a conflicting credential, or for a second port on this run, is not a candidate, and when it is the ecosystem's index host
// row with no other used index row the ecosystem has no mirror, since a companion (download or checksum host) does not
// implement an index. The companion's own network entry and token are not touched.
func mirrorRowsFor(sc types.SiteConfig, decisions []redirectDecision) map[string]types.EgressRedirect {
	rows := map[string][]types.EgressRedirect{}
	inert := map[string]bool{}
	indexRefused := map[string]bool{}
	hasIndex := map[string]bool{}
	for i, r := range sc.EgressRedirects {
		if r.Ecosystem == "" {
			continue // network-only: no per-tool config file
		}
		isIndex := hostrules.RoleOfRegistryHost(r.Ecosystem, r.From) == hostrules.RoleIndex
		switch decisions[i].verdict {
		case redirectConflict, redirectSecondPort:
			indexRefused[r.Ecosystem] = indexRefused[r.Ecosystem] || isIndex
			continue
		case redirectInert:
			inert[r.Ecosystem] = true // an inert row leaves its ecosystem without a mirror, not with a sibling's
			continue
		}
		hasIndex[r.Ecosystem] = hasIndex[r.Ecosystem] || isIndex
		rows[r.Ecosystem] = append(rows[r.Ecosystem], r)
	}
	out := map[string]types.EgressRedirect{}
	for eco, rs := range rows {
		if inert[eco] || (indexRefused[eco] && !hasIndex[eco]) {
			continue
		}
		froms := make([]string, len(rs))
		for i, r := range rs {
			froms[i] = r.From
		}
		out[eco] = rs[hostrules.MirrorRowIndex(eco, froms)]
	}
	return out
}

// conflictingCredentialRedirects maps the index of each token-bearing redirect that fronts the same origin
// (host and port, as the proxy injects for it) as an earlier token-bearing redirect, with a different configured
// credential, to that earlier redirect's index. One injection serves a host, so the later feed would be sent the
// earlier feed's identity, or none: it is refused, and the earlier one keeps working as it did. Rows with the
// same secret and integration are compatible and are not listed. It reads the stored rows alone, and it is the one
// answer every reader takes: the tool config (mirrorRowsFor), the injection and its audit row
// (planArtifactRedirect), the run's egress (substituteArtifactEgress, appendNetworkRedirectDenials) and the
// placement intents (localRedirectIntents). A refused row is read as an inert one there: it adds no entry and
// gets no token and no config of its own.
func conflictingCredentialRedirects(sc types.SiteConfig) map[int]int {
	type cred struct{ secret, integration string }
	type first struct {
		at int
		c  cred
	}
	seen := map[string]first{}
	var out map[int]int
	for i, r := range sc.EgressRedirects {
		if (r.TokenSecretRef == "" && r.TokenIntegrationRef == "") || unsafeRedirectReason(r) != "" {
			continue
		}
		host := strings.ToLower(hostrules.HostOf(r.To))
		if host == "" {
			continue
		}
		key := redirectToEntry(host, r.To)
		c := cred{r.TokenSecretRef, r.TokenIntegrationRef}
		f, ok := seen[key]
		if !ok {
			seen[key] = first{i, c}
			continue
		}
		if f.c != c {
			if out == nil {
				out = map[int]int{}
			}
			out[i] = f.at
		}
	}
	return out
}

// redirectConflictRefusal is the denied row's detail for a redirect conflictingCredentialRedirects refuses.
const redirectConflictRefusal = "Refused: another redirect for this host and port carries a different token, and a token is injected per host, " +
	"never per feed, so this redirect gets no mirror entry, no token and no tool config of its own, and the public hosts it replaces are not " +
	"allowed through it; give each feed its own host, or the same token"

// artifactGoSumDBOff reports whether the LAST eligible go row opts out of checksum-database
// verification, as the last go row always did; the row that names the mirror (mirrorRowsFor)
// does not decide it. A row that is not used (inert, or refused for a conflicting credential) decides nothing:
// its setting is never paired with another row's mirror. This is the site-level answer, from the stored rows
// alone, for a generic workspace export and for the setup report; a run's dispatch takes
// artifactGoSumDBOffFor with the run's own verdicts.
func artifactGoSumDBOff(sc types.SiteConfig) bool {
	return artifactGoSumDBOffFor(sc, decideRedirects(sc, nil))
}

// artifactGoSumDBOffFor is artifactGoSumDBOff under decisions, the verdicts decideRedirects gave sc's rows: a
// go row refused on the run (a second port) decides nothing either.
func artifactGoSumDBOffFor(sc types.SiteConfig, decisions []redirectDecision) bool {
	off := false
	for i, r := range sc.EgressRedirects {
		if r.Ecosystem == "go" && decisions[i].verdict == redirectUsed {
			off = r.GoChecksumDBOff
		}
	}
	return off
}

// goSumDBOffSetting is one go redirect that, in effect, turns checksum-database verification off: the redirect
// that sets the flag (its from), the go mirror whose modules go unchecked (its to), and which kinds of run it holds for.
type goSumDBOffSetting struct {
	From, Mirror string
	Scopes       []string // the kinds of run it holds for, as phrases
	// Unresolved: no kind of run read states it, but the flag is on a used go row and which rows a run uses depends
	// on its egress (a second port of a token host), so some run may have the check off. Scopes and Mirror are
	// empty: which mirror a run uses is as unresolved as whether it is affected, and the flag's own row may not be it.
	Unresolved bool
}

// effectiveGoSumDBOffSettings is the posture the setup report states, which depends on the run: what dispatch
// writes (artifactGoSumDBOffFor) follows the run's own verdicts, and a second port of a host an earlier row
// fronts is refused only for a run that reaches both. So it is read for three kinds of run: the site-level answer
// (no run), a run that reaches only the Go registries, and a run that reaches every redirected registry. Each
// setting names the redirect that sets the flag, which need not be the mirror's row. Empty when GOSUMDB=off is
// written for no kind of run; a run with no go mirror writes no GOSUMDB at all.
//
// Which rows a run uses is not monotone in the registries it reaches, so these three kinds do not cover every
// subset. Where a second-port verdict exists at all, every used go row that carries the flag and is not named
// above is reported as Unresolved rather than enumerating the subsets: some run may have the check off.
func effectiveGoSumDBOffSettings(sc types.SiteConfig) []goSumDBOffSetting {
	var all []string
	for _, r := range sc.EgressRedirects {
		all = append(all, redirectPublicHosts(r)...)
	}
	scenarios := []struct {
		have  map[string]bool
		scope string
	}{
		{nil, "in the workspace export, which has no run"},
		{artifactRunHostSet(hostrules.PublicRegistryHosts("go")), "on a run that reaches only the Go registries"},
		{artifactRunHostSet(all), "on a run that reaches every redirected registry"},
	}
	var out []goSumDBOffSetting
	var flagged []goSumDBOffSetting // the used go rows carrying the flag, in any kind of run
	portDependent := false
	for _, sn := range scenarios {
		decisions := decideRedirects(sc, sn.have)
		for i, r := range sc.EgressRedirects {
			if decisions[i].verdict == redirectSecondPort {
				portDependent = true
			}
			if r.Ecosystem == "go" && r.GoChecksumDBOff && decisions[i].verdict == redirectUsed &&
				!slices.ContainsFunc(flagged, func(f goSumDBOffSetting) bool { return f.From == r.From }) {
				flagged = append(flagged, goSumDBOffSetting{From: r.From, Unresolved: true})
			}
		}
		mirror, ok := mirrorRowsFor(sc, decisions)["go"]
		if !ok {
			continue
		}
		setter := -1
		for i, r := range sc.EgressRedirects {
			if r.Ecosystem == "go" && decisions[i].verdict == redirectUsed {
				setter = i
			}
		}
		if setter < 0 || !sc.EgressRedirects[setter].GoChecksumDBOff {
			continue
		}
		from := sc.EgressRedirects[setter].From
		if j := slices.IndexFunc(out, func(o goSumDBOffSetting) bool { return o.From == from && o.Mirror == mirror.To }); j >= 0 {
			out[j].Scopes = append(out[j].Scopes, sn.scope)
		} else {
			out = append(out, goSumDBOffSetting{From: from, Mirror: mirror.To, Scopes: []string{sn.scope}})
		}
	}
	if portDependent {
		for _, f := range flagged {
			if !slices.ContainsFunc(out, func(o goSumDBOffSetting) bool { return o.From == f.From }) {
				out = append(out, f)
			}
		}
	}
	return out
}

// planArtifactRedirect builds the dispatch-time egress-redirect plan for a run from the operator-wide site-config: each
// Ecosystem-tier redirect's per-tool config (URL-only) as a base64 env payload agent-run materializes under $HOME, and,
// for each To host (BOTH tiers; a network-only row contributes no file) whose token secret EXISTS, a stored-secret api_key
// grant + injection rule with the host marked for TLS-MITM (the injector cannot rewrite an opaque CONNECT). No token, a
// dangling token ref or a failed (audited) grant create degrades to redirect-only, never failing the run: anonymous-read
// mirrors need no token.
//
// preDomains is the run's PRE-substitution allowlist: injection + TLS-MITM only when the run reaches a public host the
// redirect fronts (artifactRedirectApplies, as substituteArtifactEgress), so no run gets the token on a host it never named.
// laneHosts is the hosts the per-person Azure DevOps lane credentials on this run, nil when it does not resolve; a redirect
// whose target is one of them is applied without its token (laneCarriesHost), since a host carries one credential.
// proxyURL is the run's proxy as the sandbox names it; Maven's settings.xml carries it.
func (s *Server) planArtifactRedirect(ctx context.Context, run types.AgentRun, sc types.SiteConfig, preDomains, laneHosts []string, proxyURL string) artifactRedirectPlan {
	var plan artifactRedirectPlan
	if len(sc.EgressRedirects) == 0 {
		return plan
	}
	have := artifactRunHostSet(preDomains)
	s.auditInertRedirects(ctx, run, sc, have)
	// The run's verdicts decide its tool config and checksum-database setting too, not the stored rows alone: a
	// row refused on this run supplies neither a mirror nor a GOSUMDB.
	decisions := decideRedirects(sc, have)
	reached, other := splitMirrorsByReach(artifactBaseURLsFor(sc, decisions), have)
	goSumDBOff := artifactGoSumDBOffFor(sc, decisions)
	files, env := hostrules.EmitArtifactConfig(reached, goSumDBOff, proxyURL)
	plan.env, plan.configB64 = env, encodeArtifactConfig(files)
	files, env = hostrules.EmitArtifactConfig(other, goSumDBOff, proxyURL)
	plan.otherEnv, plan.otherB64 = env, encodeArtifactConfig(files)

	// Which stored secrets exist: token injection degrades to redirect-only when
	// the referenced secret is absent (never fail the run on a dangling ref).
	// Operator namespace: an artifact-registry token ref is site-config, not a
	// member's own row.
	present := map[string]bool{}
	secretListFailed := false
	if s.cfg.Secrets != nil {
		names, err := s.cfg.Secrets.List(ctx)
		if err != nil {
			// A transient store failure must not read as "your secret is missing":
			// log it once, and let the denied row below say the store could not be
			// listed. The run still degrades to redirect-only, as before.
			secretListFailed = true
			slog.ErrorContext(ctx, "wardynd: could not list the secret store for artifact-redirect token injection; redirects apply without a token",
				slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
		for _, n := range names {
			present[n] = true
		}
	}

	// Dedupe token injection by TO host — one corp mirror/relay commonly backs
	// several redirects (ecosystem or network-only alike). EgressRedirects is a
	// stored SLICE (operator-authored order, already deterministic), so a
	// shared host with divergent token refs resolves first-sighted-wins stably
	// without needing a sort.
	seenHost := map[string]int{} // host -> the port its token was injected for
	for i, r := range sc.EgressRedirects {
		if r.TokenSecretRef == "" && r.TokenIntegrationRef == "" {
			continue // no token configured for this redirect
		}
		if decisions[i].verdict == redirectInert {
			continue // inert: no token goes to a host this row names (auditInertRedirects says so)
		}
		// Scope: inject the corp token only for a run that actually
		// reaches the public host this redirect fronts — never a run whose reviewed
		// egress named neither the From host nor the ecosystem.
		if !artifactRedirectApplies(r, have) {
			continue
		}
		host := strings.ToLower(hostrules.HostOf(r.To))
		if host == "" {
			continue
		}
		if decisions[i].verdict == redirectSecondPort {
			first := decisions[i].firstPort
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "denied", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host, "port": redirectPort(r.To),
					"detail": fmt.Sprintf(redirectSecondPortRefusal, first, redirectPort(r.To)),
				})))
			continue
		}
		if decisions[i].verdict == redirectConflict {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "denied", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host, "port": redirectPort(r.To), "reason": "credential_conflict",
					"detail": redirectConflictRefusal,
				})))
			continue
		}
		if _, dup := seenHost[host]; dup {
			continue // the injection is keyed by bare host: a second redirect to it on the same port shares the first's token
		}
		// Veto a To that is a model provider's host or a public model-provider
		// host: proxy.buildInjector's byHost map is last-write-wins, so a colliding
		// row would swap an artifact token onto model traffic. modelServingHosts,
		// NOT isModelProviderHost: a Bedrock provider's hosts (and its
		// bedrock.base_url) carry proxy-side bearer injection too (authorBedrockBearerInjection), so they are the
		// SAME collision, as is every model provider row's own host
		// (modelServingHosts).
		if s.modelServingHosts(sc)(host) {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "denied", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host,
					"detail": "refused: To names a model-provider or configured gateway host, which would collide with the LLM injection route",
				})))
			continue
		}
		if laneCarriesHost(laneHosts, host) {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "denied", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host,
					"detail": "the per-person Azure DevOps lane carries this host's credential; redirect applied without token injection",
				})))
			continue
		}
		// The redirect's REAL port travels with the host into
		// plan.mitmHosts (below) so the proxy's TLS-MITM allowlist — and the dial
		// it performs once it has decrypted the tunnel — are scoped to the mirror
		// this redirect actually names, not always port 443.
		port := redirectPort(r.To)
		tok, why := s.resolveRedirectToken(ctx, r, present)
		if why != "" {
			if secretListFailed && (strings.HasSuffix(why, "not found") || strings.HasSuffix(why, "is not in the store")) {
				why = "the secret store could not be listed (transient store error), so the token secret's presence is unknown"
			}
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "denied", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host,
					"detail": why + "; redirect applied without token injection",
				})))
			continue
		}
		seenHost[host] = port
		grantID := uuid.New()
		// require_tls: the redirect's OWN transport intent, declared by the one
		// producer that knows it. An `https://` To is TLS by construction (the proxy
		// injects on the decrypted leg), so a cleartext request to the mirror is the
		// SANDBOX choosing the transport and the corp token must be refused (403,
		// policy:require-tls), not silently withheld. It also keeps this from
		// widening the cleartext door: the port-qualified allowlist entry this
		// authors reads as declared intent (proxy's AuthoredPortFor). An explicit
		// `http://` To is the operator asking for cleartext, so it does NOT set the
		// flag; there proxy.injectableTransport's port-80 arm is the right answer.
		scope, _ := json.Marshal(map[string]any{
			"host":        host,
			"header":      tok.header,
			"format":      tok.format,
			"secret_name": tok.secretName,
			"require_tls": !redirectIsCleartext(r.To),
		})
		if _, gerr := s.createDispatchGrant(ctx, run, types.CredentialGrant{
			ID: grantID, RunID: run.ID, CreatedAt: s.cfg.Now().UTC(),
			Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: scope, TTLSeconds: 3600},
		}, true); gerr != nil {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
				run.ID.String(), "failure", mustJSON(map[string]any{
					"ecosystem": r.Ecosystem, "host": host, "error": auditStep(ctx, auditStepRecordGrant, gerr, slog.String("run_id", run.ID.String())),
				})))
			continue
		}
		rule, rerr := injectionRuleFromScope(scope)
		if rerr != nil {
			continue
		}
		plan.injections = append(plan.injections, runner.InjectionGrant{GrantID: grantID, Rule: rule})
		// host:port, NOT bare host: the proxy's mitmHosts/mitmPorts matching (and
		// therefore its dial once it has TLS-terminated the tunnel) is scoped to
		// exactly this port. The injection scope/rule above stays a BARE host —
		// buildInjector requires that — only the MITM-eligibility set carries the
		// port.
		plan.mitmHosts = append(plan.mitmHosts, net.JoinHostPort(host, strconv.Itoa(port)))
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
			run.ID.String(), "success", mustJSON(map[string]any{
				"ecosystem": r.Ecosystem, "host": host, "port": port, "tls_mitm": true, "secret_name": tok.secretName,
				"integration_id": r.TokenIntegrationRef,
				"detail":         "corporate mirror/relay token injected proxy-side; sandbox never holds it",
			})))
	}
	return plan
}

// secondPortTokenRedirects maps the index of each token-bearing redirect in scope that fronts a host an earlier
// token-bearing one fronts on another port to that earlier port (#2118). The injection is keyed by bare host, so
// such a redirect is refused outright: the plan injects nothing for it and substituteArtifactEgress adds no allow
// entry for its host:port, so the first port's token is not carried to it by a redirect. Both read it, so they
// cannot disagree. It covers token-bearing redirects only: a second port with no token, or a port the run's own
// policy authors, is not refused here. A row refused for a conflicting credential neither reserves a port nor is
// refused here; decideRedirects puts the two together.
func secondPortTokenRedirects(sc types.SiteConfig, have map[string]bool) map[int]int {
	first := map[string]int{}
	var out map[int]int
	conflicts := conflictingCredentialRedirects(sc)
	for i, r := range sc.EgressRedirects {
		if _, refused := conflicts[i]; refused {
			continue // already refused for its credential: it reserves no port
		}
		if (r.TokenSecretRef == "" && r.TokenIntegrationRef == "") || unsafeRedirectReason(r) != "" || !artifactRedirectApplies(r, have) {
			continue
		}
		host := strings.ToLower(hostrules.HostOf(r.To))
		if host == "" {
			continue
		}
		port := redirectPort(r.To)
		if p, seen := first[host]; !seen {
			first[host] = port
		} else if p != port {
			if out == nil {
				out = map[int]int{}
			}
			out[i] = p
		}
	}
	return out
}

// secondPortLosses maps the index of each row in use that secondPortTokenRedirects refuses on some run to whether it
// is refused on every run that reaches its public hosts. The first row in scope with the same To host decides a row,
// and it still decides on a run cut down to one host of the row and one host of that first row, so the pairs of hosts
// stand for every run.
func secondPortLosses(sc types.SiteConfig) map[int]bool {
	out := map[int]bool{}
	site := decideRedirects(sc, nil)
	byHost := map[string][]types.EgressRedirect{} // the token rows in use so far, by To host
	for i, r := range sc.EgressRedirects {
		host := strings.ToLower(hostrules.HostOf(r.To))
		if site[i].verdict != redirectUsed || (r.TokenSecretRef == "" && r.TokenIntegrationRef == "") || host == "" {
			continue
		}
		rows := append(byHost[host], r)
		byHost[host] = rows
		if !slices.ContainsFunc(rows, func(e types.EgressRedirect) bool { return redirectPort(e.To) != redirectPort(r.To) }) {
			continue
		}
		var reach []string
		for _, e := range rows {
			reach = append(reach, redirectPublicHosts(e)...)
		}
		slices.Sort(reach)
		reach = slices.Compact(reach)
		lost, kept := false, false
		for _, own := range redirectPublicHosts(r) {
			for _, other := range reach {
				if lost && kept {
					break
				}
				_, refused := secondPortTokenRedirects(types.SiteConfig{EgressRedirects: rows}, artifactRunHostSet([]string{own, other}))[len(rows)-1]
				lost, kept = lost || refused, kept || !refused
			}
		}
		if lost {
			out[i] = !kept
		}
	}
	return out
}

// redirectSecondPortRefusal is the denied row's detail for the redirect secondPortTokenRedirects refuses. It holds
// whether or not the first redirect's token resolved or was vetoed. Arguments: the first redirect's port, this one's.
const redirectSecondPortRefusal = "Refused: another redirect for this host on port %d carries a token, and a token is injected per host, " +
	"never per host:port, so the redirect on port %d is not applied: it gets no mirror entry, no tool config and no token, and the public " +
	"hosts it replaces are not allowed through it (an ecosystem's public hosts are denied on every run unless another redirect gives that " +
	"ecosystem a mirror on the run); give each mirror its own host"

// redirectToken is one redirect's resolved credential presentation: which
// stored secret, in which header, wrapped how.
type redirectToken struct{ secretName, header, format string }

// resolveRedirectToken resolves a redirect row's token to the three facts the
// injection scope needs, from whichever of the two sources the row names.
// A non-empty `why` means no token — the caller applies the redirect WITHOUT
// injection and audits that reason.
//   - TokenSecretRef: a bare secret presented as "Authorization: Bearer <secret>",
//     byte-for-byte unchanged for every existing row.
//   - TokenIntegrationRef: the INTEGRATION owns the credential, so its Header and
//     Format come with the secret name (e.g. "X-JFrog-Art-Api" or a bare token).
//
// Every failure (unconfigured or disabled integration, no header credential, a
// missing secret) degrades to redirect-only rather than failing the run.
func (s *Server) resolveRedirectToken(ctx context.Context, r types.EgressRedirect, present map[string]bool) (redirectToken, string) {
	if r.TokenIntegrationRef != "" {
		integ, found := s.resolveIntegrationRef(ctx, "", r.TokenIntegrationRef)
		switch {
		case !found:
			return redirectToken{}, "token_integration_ref names no configured integration"
		case integ.Disabled:
			return redirectToken{}, "the integration named by token_integration_ref is disabled"
		case slices.Contains(integ.DisabledCapabilities, "credential"):
			// This is the read matrix's dispatch-side sibling: the read matrix
			// reports this integration's "credential" cell off (applyDisabled,
			// integrations.go) — dispatch must actually honor that, not just
			// the read surface, or the operator sees "off" while the token
			// keeps injecting on every matching run.
			return redirectToken{}, "the integration named by token_integration_ref has its credential capability disabled"
		}
		// HeaderSecret is the integration's proxy_header-delivered secret, its
		// empty stored format already materialized as "%s" (the raw secret IS
		// the header value; injectionRuleFromScope reads "" as "Bearer %s",
		// which would be wrong here).
		//
		// Role-agnostic, DELIBERATELY (base-component model, same rule as
		// applyIntegrationInjection): whatever role the row calls its secret,
		// its proxy_header delivery is what makes it a presentable credential —
		// so a row an operator points a redirect at with token_integration_ref
		// hands over that credential, full stop. The operator authored both
		// halves; the audit line below names the integration and the secret.
		secretName, header, format, ok := integ.HeaderSecret()
		if !ok {
			return redirectToken{}, "the integration named by token_integration_ref delivers no header credential"
		}
		if !present[secretName] {
			return redirectToken{}, "the integration's secret is not in the store"
		}
		return redirectToken{secretName: secretName, header: header, format: format}, ""
	}
	if !present[r.TokenSecretRef] {
		return redirectToken{}, "token_secret_ref not found"
	}
	return redirectToken{secretName: r.TokenSecretRef, header: "Authorization", format: "Bearer %s"}, ""
}

// encodeArtifactConfig serialises the per-tool config files into the
// WARDYN_ARTIFACT_CONFIG_B64 payload agent-run consumes: newline-delimited
// "<home-relative-path>\t<base64(content)>" records, sorted for determinism.
// base64 carries arbitrary file bytes (XML/TOML/newlines) through the env var and
// out of any shell parsing.
func encodeArtifactConfig(files map[string]string) string {
	paths := slices.Sorted(maps.Keys(files))
	var b strings.Builder
	for i, p := range paths {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(p)
		b.WriteByte('\t')
		b.WriteString(base64.StdEncoding.EncodeToString([]byte(files[p])))
	}
	return b.String()
}

// auditInertRedirects records, for each stored redirect that is inert (unsafeRedirectReason) and in scope for
// the run, one denied run.artifact.redirect row: the ecosystem, which endpoint and why, never the URL. The run
// goes on without the row's mirror, config or token, and its public hosts are denied (substituteArtifactEgress and appendNetworkRedirectDenials).
func (s *Server) auditInertRedirects(ctx context.Context, run types.AgentRun, sc types.SiteConfig, have map[string]bool) {
	for _, r := range sc.EgressRedirects {
		why := unsafeRedirectReason(r)
		if why == "" || !artifactRedirectApplies(r, have) {
			continue
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.artifact.redirect",
			run.ID.String(), "denied", mustJSON(map[string]any{
				"ecosystem": r.Ecosystem, "reason": "stored_redirect_url_refused", "endpoint": why,
				"detail": "the stored redirect is not used because its " + why + "; the public registry is denied until the redirect is saved again without userinfo, query string or fragment",
			})))
	}
}
