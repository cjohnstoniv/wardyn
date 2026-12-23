// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The organisation's via_org egress (design 0.9 §7.3). A local run's proxy forwards each request for
// a via_org destination here through its runner's relay; the request is served by an in-process
// wardyn-proxy engine built from the run's stored config and its via_org grants, which re-runs every
// proxy check as authoritative and injects the credential on a TLS leg the organisation dials. The
// destination comes from the grant, never the request.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// viaOrgMethods are the methods the via_org route serves: the sandbox request's own method is kept.
var viaOrgMethods = []string{http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions}

const viaOrgRoutePattern = "/internal/via-org/{grantID}/*"

func (s *Server) mountViaOrgRoute(r chi.Router) {
	for _, m := range viaOrgMethods {
		r.Method(m, viaOrgRoutePattern, http.HandlerFunc(s.handleViaOrg))
	}
}

// viaOrgDestination is where one via_org grant's requests go: a header-injected host, or the git
// broker's /wardyn/gh/ route.
type viaOrgDestination struct {
	host   string
	broker bool
	// ado marks a header grant that carries the run's Azure DevOps token: the only grant a /wardyn/git/ route is served for.
	ado bool
}

// handleViaOrg serves one forwarded sandbox request. internalAuth has already bound it to the run
// token, a live run and the run's own runner's relay.
func (s *Server) handleViaOrg(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunToken, "missing run claims")
		return
	}
	if s.refuseViaOrgEndedRun(w, r, claims) {
		return
	}
	runnerID, relayed := relayRunner(r.Context())
	grantID, perr := uuid.Parse(chi.URLParam(r, "grantID"))
	if perr != nil || !relayed {
		s.denyViaOrg(w, r, claims, placement.ReasonDeliveryNotViaOrg, "not a via_org grant of this run")
		return
	}
	grant, dest, ok := s.viaOrgGrant(w, r, claims, grantID)
	if !ok {
		return
	}
	rest, restEsc, ok := viaOrgRest(r.URL)
	if !ok || !viaOrgDestinationAdmits(dest, rest, r.Header.Get(proxy.ViaOrgAuthorityHeader)) {
		s.denyViaOrg(w, r, claims, placement.ReasonViaOrgDestinationRefused, "the request's destination is not this grant's")
		return
	}
	run, ok := s.viaOrgRunFor(claims.RunID, runnerID)
	if !ok {
		s.denyViaOrg(w, r, claims, placement.ReasonRelayRunnerMismatch, "the run's via_org egress belongs to another runner")
		return
	}
	s.holdViaOrgGrant(run, grant)
	token, _ := bearerToken(r)
	run.token.Store(&token)
	gen, st, refused, ok := s.admitViaOrg(w, r, run, claims, grant.ID)
	if !ok {
		return
	}
	if refused != "" {
		s.denyViaOrg(w, r, claims, placement.ReasonViaOrgCapExceeded, refused)
		return
	}
	defer run.release(st)
	// A cancelled stream (run end, release, idle) must return even while its Write is blocked on a
	// peer that stopped reading: the server sets no write timeout (streams are long), so the
	// deadline is set here. The stop does not wait for a callback already running, so the handler's
	// return is fenced under mu: a deadline is never set on a writer ServeHTTP has handed back.
	var mu sync.Mutex
	returned := false
	stopWriteDeadline := context.AfterFunc(st.ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if !returned {
			_ = http.NewResponseController(w).SetWriteDeadline(time.Now())
		}
	})
	defer func() {
		stopWriteDeadline()
		mu.Lock()
		returned = true
		mu.Unlock()
	}()
	// The runner marks a VM guest's flow that came in on its relay listener; the mark counts only for a
	// VM run, whose runner is the one internalAuth bound this call to.
	liveRun, live := liveRunFromContext(r.Context())
	guestRelayed := live && liveRun.MachineKind.IsVM() && r.Header.Get(proxy.ViaOrgRelayedHeader) == "1"
	out := viaOrgEngineRequest(r.WithContext(st.ctx), rest, restEsc, dest, st, guestRelayed)
	cw := &viaOrgCountingWriter{ResponseWriter: w, st: st}
	if viaOrgBrokered(dest, rest) {
		gen.engine.ServeBroker(cw, out)
		return
	}
	gen.engine.ServeInjected(cw, out, dest.host)
}

// viaOrgAfterEngine is a test seam: it runs between taking the run's engine and admitting the stream.
var viaOrgAfterEngine func()

// admitViaOrg takes the run's current engine generation and admits one stream to it. A generation
// retired in between (an idle or offline release) is never served: the request takes the live
// replacement, once, and is told to retry if that one is retired too. ok is false once a refusal
// is written; refused names a bound the stream would cross.
func (s *Server) admitViaOrg(w http.ResponseWriter, r *http.Request, run *viaOrgRun, claims *identity.Claims, grantID uuid.UUID) (gen *viaOrgGen, st *viaOrgStream, refused string, ok bool) {
	for range 2 {
		g, routes, err := s.viaOrgEngine(r.Context(), run, claims.RunID)
		if err != nil {
			// A refusal the run remembers was logged as an error when its build failed: once per run for each setting.
			level := slog.LevelError
			if errors.As(err, new(viaOrgRefusalRemembered)) {
				level = slog.LevelDebug
			}
			slog.Log(r.Context(), level, "api: build the via_org engine", slog.String("run_id", claims.RunID.String()), slog.Any("err", err))
			// An upstream proxy that cannot be resolved is an operator's to fix, so it is not answered as a retry either.
			var unresolved *upstreamProxyUnresolved
			if errors.As(err, &unresolved) {
				writeErrorReason(w, http.StatusServiceUnavailable, reasonUpstreamProxyUnresolved, unresolved.egressSentence())
				return nil, nil, "", false
			}
			// The site's upstream proxy host in a refused spelling is permanent, so it is not answered as a retry. The
			// answer names no host: the organisation's network configuration is never sent to a person's runner.
			if errors.Is(err, proxy.ErrUpstreamProxyHostRefused) {
				writeErrorReason(w, http.StatusServiceUnavailable, reasonViaOrgUpstreamProxyRefused, "the organisation's egress for this run cannot be built: "+
					"the site's upstream proxy URL writes its host in a spelling the proxy refuses in every request, so it stays refused until an operator rewrites the URL")
				return nil, nil, "", false
			}
			writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "the organisation's egress for this run could not be built; retry")
			return nil, nil, "", false
		}
		if !slices.ContainsFunc(routes, func(rt proxy.ViaOrgRoute) bool { return rt.GrantID == grantID }) {
			s.denyViaOrg(w, r, claims, placement.ReasonDeliveryNotViaOrg, "the grant was not dispatched via_org for this run")
			return nil, nil, "", false
		}
		if viaOrgAfterEngine != nil {
			viaOrgAfterEngine()
		}
		st, refused, retired := run.open(r.Context(), g)
		if !retired {
			return g, st, refused, true
		}
	}
	writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "the organisation's egress for this run was replaced while the request waited; retry")
	return nil, nil, "", false
}

// refuseViaOrgEndedRun is this route's own liveness check, beside internalAuth's: the request path
// after the grant id is the sandbox's, so the route never relies on a gate that reads the path. A
// terminal or kept run is refused as refuseTerminalRun refuses it, with no grace. A paused run is refused for every
// via_org grant (409 run_paused) until it is resumed. It reads the run only when internalAuth's gate carried none.
func (s *Server) refuseViaOrgEndedRun(w http.ResponseWriter, r *http.Request, claims *identity.Claims) bool {
	// internalAuth's liveness gate read this request's run a moment ago and carried it (contextWithLiveRun): its
	// row is judged here, not a second read. On this route the gate never lets a terminal run through (no grace
	// route is this one), so this switch refuses what it refused when it read the run itself. A request that reached the
	// handler without the gate reads the run.
	run, live := liveRunFromContext(r.Context())
	var err error
	if !live || run.ID != claims.RunID {
		run, err = s.cfg.Store.GetRun(r.Context(), claims.RunID)
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		s.auditInternalDenied(r, claims, authz.ReasonRunNotFound, "", "")
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunNotFound), "run not found")
	case err != nil:
		slog.ErrorContext(r.Context(), "api: read run for via_org", slog.String("run_id", claims.RunID.String()), slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "read run failed; retry")
	case isTerminalRunState(run.State):
		s.auditInternalDenied(r, claims, authz.ReasonRunTerminal, "run_state", string(run.State))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run is terminal")
	case runIsKept(run):
		s.auditInternalDenied(r, claims, authz.ReasonRunKept, "lost_reason", string(run.LostReason))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunKept), "run is lost")
	case run.PausedAt != nil:
		s.auditInternalDenied(r, claims, authz.ReasonRunPaused, "run_state", "paused")
		writeErrorReason(w, http.StatusConflict, string(authz.ReasonRunPaused), "run is paused")
	default:
		return false
	}
	return true
}

// viaOrgGrant reads the run's grant and its destination: the grant must be this run's and recorded
// via_org, else delivery_not_via_org. A grant this run's via_org state already checked is not read again (viaOrgHeldGrant).
func (s *Server) viaOrgGrant(w http.ResponseWriter, r *http.Request, claims *identity.Claims, grantID uuid.UUID) (types.CredentialGrant, viaOrgDestination, bool) {
	g, held := s.viaOrgHeldGrant(claims.RunID, grantID)
	if !held {
		grants, err := s.cfg.Store.ListGrantsByRun(r.Context(), claims.RunID)
		if err != nil {
			writeServerError(w, r, "list grants for via_org", err)
			return types.CredentialGrant{}, viaOrgDestination{}, false
		}
		i := slices.IndexFunc(grants, func(g types.CredentialGrant) bool { return g.ID == grantID })
		if i < 0 || grants[i].RunID != claims.RunID || grants[i].Delivery != types.GrantDeliveryViaOrg {
			s.denyViaOrg(w, r, claims, placement.ReasonDeliveryNotViaOrg, "not a via_org grant of this run")
			return types.CredentialGrant{}, viaOrgDestination{}, false
		}
		g = grants[i]
	}
	switch g.Spec.Kind {
	case types.GrantAPIKey:
		rule, err := injectionRuleFromScope(g.Spec.Scope)
		if err == nil && rule.Host != "" {
			return g, viaOrgDestination{host: rule.Host, ado: isADOLaneRule(rule)}, true
		}
	case types.GrantGitHubToken:
		return g, viaOrgDestination{host: githubHost, broker: true}, true
	}
	s.denyViaOrg(w, r, claims, placement.ReasonDeliveryNotViaOrg, "the grant has no via_org destination")
	return types.CredentialGrant{}, viaOrgDestination{}, false
}

// githubHost is the destination of the git broker's /wardyn/gh/ route.
const githubHost = "github.com"

// viaOrgGitHubRoute is the sandbox-facing prefix of the git broker's route.
const viaOrgGitHubRoute = "/wardyn/gh/"

// viaOrgDestinationAdmits reports whether a forwarded request belongs to the grant it names. The broker routes are
// reserved to the grant kind they serve, because the engine's ServeBroker cannot see which grant this route
// authorised: /wardyn/gh/ goes only with a GitHub grant, and /wardyn/git/<host>/ only with an Azure DevOps grant
// whose own host is the path's. That host is read from the PATH, never from the forwarded authority: for an
// origin-form request the runner reports the sandbox's own Host header as the authority. Any other request must name
// the grant's destination as its authority.
func viaOrgDestinationAdmits(dest viaOrgDestination, rest, authority string) bool {
	switch {
	case strings.HasPrefix(rest, proxy.ViaOrgADOGitPrefix):
		host, _, ok := strings.Cut(strings.TrimPrefix(rest, proxy.ViaOrgADOGitPrefix), "/")
		return dest.ado && ok && host != "" && viaOrgAuthorityIs(host, dest.host)
	case strings.HasPrefix(rest, viaOrgGitHubRoute):
		return dest.broker
	case dest.broker:
		return false
	}
	return viaOrgAuthorityIs(authority, dest.host)
}

// viaOrgBrokered reports whether a request admitted for dest is served by the engine's broker rather than as a
// header-injected forward: the GitHub grant's, and an Azure DevOps grant's /wardyn/git/ route.
func viaOrgBrokered(dest viaOrgDestination, rest string) bool {
	return dest.broker || dest.ado && strings.HasPrefix(rest, proxy.ViaOrgADOGitPrefix)
}

// viaOrgAuthorityIs reports whether a forwarded authority names exactly host on the TLS port: the
// organisation dials host:443 and nothing else.
func viaOrgAuthorityIs(authority, host string) bool {
	h, port := authority, ""
	if i := strings.LastIndexByte(authority, ':'); i >= 0 && !strings.Contains(authority[i:], "]") {
		h, port = authority[:i], authority[i+1:]
	}
	norm := func(v string) string { return strings.TrimRight(strings.ToLower(v), ".") }
	return h != "" && norm(h) == norm(host) && (port == "" || port == "443")
}

// viaOrgRest is the sandbox request's own path: what follows the grant segment, decoded and as sent.
func viaOrgRest(u *url.URL) (rest, escaped string, ok bool) {
	after, ok := strings.CutPrefix(u.EscapedPath(), proxy.ViaOrgPathPrefix)
	if !ok {
		return "", "", false
	}
	if _, escaped, ok = strings.Cut(after, "/"); !ok {
		return "", "", false
	}
	escaped = "/" + escaped
	rest, err := url.PathUnescape(escaped)
	return rest, escaped, err == nil
}

// viaOrgEngineRequest is the request the engine sees: the sandbox's own path, method, headers (its
// Authorization restored) and body, with the run token and the forwarding headers gone. A relayed
// guest flow rides the engine's relay lane, so its decision rows are not the run's activity.
func viaOrgEngineRequest(r *http.Request, rest, restEsc string, dest viaOrgDestination, st *viaOrgStream, relayed bool) *http.Request {
	ctx := r.Context()
	if relayed {
		ctx = proxy.WithRelayLane(ctx)
	}
	out := r.Clone(ctx)
	out.URL.Path, out.URL.RawPath, out.URL.Host, out.URL.Scheme = rest, restEsc, "", ""
	out.RequestURI = ""
	out.Host = dest.host
	out.Header.Del("Authorization")
	for _, v := range r.Header.Values(proxy.ViaOrgAuthorizationHeader) {
		out.Header.Add("Authorization", v)
	}
	out.Header.Del(proxy.ViaOrgAuthorizationHeader)
	out.Header.Del(proxy.ViaOrgAuthorityHeader)
	out.Header.Del(proxy.ViaOrgRelayedHeader)
	out.Header.Del(proxy.DecisionRelayedHeader)
	if r.Body != nil && r.Body != http.NoBody {
		out.Body = &viaOrgCountingBody{ReadCloser: r.Body, st: st}
	}
	return out
}

// denyViaOrg writes a via_org refusal: authz.denied with the relaying runner, then the reason's status.
func (s *Server) denyViaOrg(w http.ResponseWriter, r *http.Request, claims *identity.Claims, reason placement.Reason, detail string) {
	runnerID, _ := relayRunner(r.Context())
	s.auditInternalDenied(r, claims, authz.Reason(reason), "runner_id", runnerID.String())
	writeErrorReason(w, reason.Status(), string(reason), "via_org: "+detail)
}

// viaOrgEngine is the run's engine, built from its stored config and grants, and the routes
// the run was dispatched with. The engine is kept while the run's policy generation slot stays the one it was
// built at: every revive, on any replica, moves the slot in the write that stores its config, so a newer slot
// retires the engine (viaOrgRun.retireStale) and the next one is built from the config as it stands now. A
// build refused for the site's upstream proxy host, or for an upstream proxy that cannot be resolved, is remembered for the setting that build used, when that
// setting can be proved, so the run's later requests at that setting neither build it again nor audit its resolve
// again; a request at any other setting builds. Any other build failure is tried again each time.
func (s *Server) viaOrgEngine(ctx context.Context, run *viaOrgRun, runID uuid.UUID) (*viaOrgGen, []proxy.ViaOrgRoute, error) {
	// Read outside run.mu, so the run's requests do not queue on it, and before the config: an advance stores its
	// config in the same write as its slot, so a config read after this slot is at least as new as it.
	slot, err := s.viaOrgPolicySlot(ctx, runID)
	if err != nil {
		return nil, nil, err
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if run.engine != nil && !viaOrgSlotNewer(slot, run.slot) {
		return run.engine, run.routes, nil
	}
	if gen := run.retireStale(); gen != nil {
		s.goBackground(func() { closeViaOrgGen(run.id, gen) })
	}
	setting, named := s.viaOrgUpstreamSetting(ctx)
	if refused, ok := run.upstreamRefused[setting]; named && ok {
		return nil, nil, viaOrgRefusalRemembered{refused}
	}
	cfg, used, usedNamed, err := s.viaOrgEngineConfigUsing(ctx, runID)
	if err != nil {
		// An upstream proxy that cannot be resolved stays refused for the setting that was refused, like a refused
		// host, so the run's later requests neither read the secret nor audit the resolve again. A secret that could
		// not be read may be back at the next request, so that one is tried again.
		var unresolved *upstreamProxyUnresolved
		if usedNamed && errors.As(err, &unresolved) && unresolved.reason != "secret-read-failed" {
			if run.upstreamRefused == nil {
				run.upstreamRefused = map[viaOrgUpstreamSetting]error{}
			}
			run.upstreamRefused[used] = err
		}
		return nil, nil, err
	}
	routes := cfg.ViaOrgRoutes
	cfg.ViaOrgRoutes = nil
	engine, err := proxy.NewViaOrgEngine(s.cfg.BaseCtx, cfg, s.viaOrgEngineOptions(run))
	if err != nil {
		if usedNamed && errors.Is(err, proxy.ErrUpstreamProxyHostRefused) {
			// Kept under the setting the build used, not the one read before it: the setting may have been
			// rewritten, even back, between the two reads.
			if run.upstreamRefused == nil {
				run.upstreamRefused = map[viaOrgUpstreamSetting]error{}
			}
			run.upstreamRefused[used] = err
		}
		return nil, nil, err
	}
	if run.isClosed() { // ended while it was built: releaseViaOrgRun will not see it
		_ = engine.Close(ctx)
		return nil, nil, errors.New("via_org: the run's egress closed")
	}
	run.engine, run.routes, run.slot = &viaOrgGen{engine: engine}, routes, slot
	run.smu.Lock()
	run.idleSince = time.Now() // a fresh engine is not idle: it has the whole timeout to admit its stream
	run.smu.Unlock()
	return run.engine, routes, nil
}

// viaOrgPolicySlot reads the run's newest policy generation slot (store.NewestPolicySlot). A store without
// generations answers the zero slot, which never moves.
// ponytail: one primary-key read of agent_runs per admit; carry the slot on GetRun's row if via_org load shows it.
func (s *Server) viaOrgPolicySlot(ctx context.Context, runID uuid.UUID) (store.PolicySlot, error) {
	gs, ok := s.cfg.Store.(store.RunPolicyGenerations)
	if !ok {
		return store.PolicySlot{}, nil
	}
	st, _, err := gs.RunPolicyState(ctx, runID)
	if err != nil {
		return store.PolicySlot{}, fmt.Errorf("read the run's policy generation: %w", err)
	}
	return store.NewestPolicySlot(st), nil
}

// viaOrgSlotNewer reports whether slot a is later than b. A slot only moves forward: an advance takes the next
// number, and an abandon marks the newest number abandoned. So a slot read before a newer engine was built is
// not newer than that engine's, and keeps it.
func viaOrgSlotNewer(a, b store.PolicySlot) bool {
	return a.Generation > b.Generation || (a.Generation == b.Generation && a.Abandoned && !b.Abandoned)
}

// viaOrgEngineOptions are an engine's dependencies: the in-process client, the dial and lookup that guard the
// destination, and the per-request hold ceiling (an engine with none budgets nothing).
func (s *Server) viaOrgEngineOptions(run *viaOrgRun) proxy.ViaOrgEngineOptions {
	return proxy.ViaOrgEngineOptions{
		Client: &http.Client{Transport: viaOrgTransport{s: s, run: run}},
		Dial:   s.viaOrgDial, LookupIP: s.viaOrgLookupIP, DialBudget: viaOrgDialTimeout,
		HoldCeiling: viaOrgHoldCeiling,
	}
}

// viaOrgHoldCeiling is the longest one request waits on the engine in all (first-use, push, capability, re-auth and mint
// holds together): one minute under the idle cut (viaOrgIdleTimeout), so a held request ends with the hold's own
// sentence rather than a reset stream.
const viaOrgHoldCeiling = viaOrgIdleTimeout - time.Minute

// viaOrgRefusalRemembered is a build's refusal answered again from the run's state, with no build.
type viaOrgRefusalRemembered struct{ error }

func (e viaOrgRefusalRemembered) Unwrap() error { return e.error }

// viaOrgUpstreamSetting is the site's upstream proxy setting as an engine build reads it, named without a
// secret's value: the URL as written, or the secret ref and its row's revision.
type viaOrgUpstreamSetting struct{ url, secretRef, revision string }

// viaOrgUpstreamSetting reads the site's upstream proxy setting. named is false when it cannot be named
// without reading a secret (the site config does not read, or the secret's store keeps no revision), and a
// refusal is then not remembered.
func (s *Server) viaOrgUpstreamSetting(ctx context.Context) (setting viaOrgUpstreamSetting, named bool) {
	sc, err := s.siteConfigForDispatch(ctx)
	if err != nil {
		return setting, false
	}
	return s.viaOrgUpstreamSettingOf(ctx, sc)
}

// viaOrgUpstreamSettingOf names the upstream proxy setting of a site config already read, reading only the
// secret's revision.
func (s *Server) viaOrgUpstreamSettingOf(ctx context.Context, sc types.SiteConfig) (setting viaOrgUpstreamSetting, named bool) {
	setting.url, setting.secretRef = sc.UpstreamProxyURL, sc.UpstreamProxySecretRef
	if setting.secretRef != "" && s.cfg.Secrets != nil {
		rev, ok, err := secretstore.RevisionOf(ctx, s.cfg.Secrets.For(""), setting.secretRef)
		if err != nil || !ok {
			return setting, false
		}
		setting.revision = rev
	}
	return setting, true
}

// viaOrgEngineConfig reduces the run's stored config to its via_org grants (design §7.3): each
// header grant's rule is the grant's own, and the dispatched route must name the same host; the git
// broker keeps only via_org grants' repositories. Nothing else that holds a credential is kept. The
// org network applies, but its internal hosts lift only for a via_org destination.
func (s *Server) viaOrgEngineConfig(ctx context.Context, runID uuid.UUID) (*proxy.Config, error) {
	cfg, _, _, err := s.viaOrgEngineConfigUsing(ctx, runID)
	return cfg, err
}

// viaOrgEngineConfigUsing is viaOrgEngineConfig and the upstream proxy setting its build used (named as
// viaOrgUpstreamSettingOf does). named is false when that setting cannot be proved.
func (s *Server) viaOrgEngineConfigUsing(ctx context.Context, runID uuid.UUID) (*proxy.Config, viaOrgUpstreamSetting, bool, error) {
	raw, err := s.loadRunProxyConfig(ctx, runID)
	if err != nil {
		return nil, viaOrgUpstreamSetting{}, false, fmt.Errorf("read the run's stored proxy config: %w", err)
	}
	cfg, err := proxy.LoadConfigBytes(raw)
	if err != nil {
		return nil, viaOrgUpstreamSetting{}, false, err
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, runID)
	if err != nil {
		return nil, viaOrgUpstreamSetting{}, false, err
	}
	viaOrg := map[uuid.UUID]types.CredentialGrant{}
	for _, g := range grants {
		if g.RunID == runID && g.Delivery == types.GrantDeliveryViaOrg {
			viaOrg[g.ID] = g
		}
	}
	var routes []proxy.ViaOrgRoute
	var hosts, adoHosts []string
	gate := cfg.ADOGrant // the sealed row's Azure DevOps gate (withADOGate), narrowed below to the hosts the engine serves
	cfg.Injection = nil
	for _, rt := range cfg.ViaOrgRoutes {
		g, ok := viaOrg[rt.GrantID]
		switch {
		case !ok:
			continue
		case g.Spec.Kind == types.GrantAPIKey:
			rule, rerr := injectionRuleFromScope(g.Spec.Scope)
			if rerr != nil || rule.Host != rt.Host {
				continue
			}
			if isADOLaneRule(rule) {
				// The token bounds nothing on its own: it is served only where the stored gate covers its host.
				if !viaOrgADOGateCovers(gate, rule.Host) {
					continue
				}
				adoHosts = append(adoHosts, rule.Host)
			}
			cfg.Injection = append(cfg.Injection, proxy.InjectionConfig{InjectionRule: rule, GrantID: g.ID})
			hosts = append(hosts, rule.Host)
		case g.Spec.Kind == types.GrantGitHubToken && rt.Host == githubHost:
			hosts = append(hosts, githubHost)
		default:
			continue
		}
		routes = append(routes, rt)
	}
	git := map[string]uuid.UUID{}
	for repo, id := range cfg.GitGrants {
		if g, ok := viaOrg[id]; ok && g.Spec.Kind == types.GrantGitHubToken {
			git[repo] = id
		}
	}
	sc, scErr := s.siteConfigForDispatch(ctx)
	if scErr != nil {
		return nil, viaOrgUpstreamSetting{}, false, scErr
	}
	cfg.GitGrants, cfg.ViaOrgRoutes = git, routes
	cfg.PATGrants, cfg.BrokeredPATGrantIDs, cfg.AzureGates, cfg.GitHubAPI, cfg.AzureARM, cfg.AWSSigV4 = nil, nil, nil, nil, nil, nil
	cfg.ADOGrant = viaOrgADOGate(gate, adoHosts)
	cfg.KubeAPI = nil
	cfg.ResidentMints = nil // the runner answers these; the organisation holds none of their values
	cfg.MITMHosts, cfg.MITMLLM, cfg.MITMCACertPEM, cfg.MITMCAKeyPEM = slices.Compact(slices.Sorted(slices.Values(hosts))), false, "", ""
	cfg.DecisionSpoolDir, cfg.LLMUpstreams, cfg.LLMHeaders, cfg.LLMSecretHeaders, cfg.LLMLaptopGateways, cfg.LocalModels, cfg.ModelBudget = "", nil, nil, nil, nil, nil, nil
	cfg.GatewayIdentity = nil // a person's runner never carries one; the org side never sends one
	// The k8s runner's own sidecar settings: the org engine never lapses with a runner's renew,
	// streams no decision to runnerd, and is not inside the runner's cluster. No writer stores them on
	// a via_org run today; cleared so one never reaches the org side.
	cfg.SelfLapse, cfg.DecisionSink, cfg.HardDeny = false, nil, nil
	cfg.InternalHosts = viaOrgInternalHosts(proxyInternalHosts(sc.InternalHosts), hosts)
	cfg.TrustedCAPEM = s.cfg.TrustedCAPEM
	// The org-side engine does chain through the organisation's upstream, so only No network has no hop here.
	noHop := ""
	if cfg.NoNetwork {
		noHop = upstreamNoHopNoNetwork
	}
	// The setting this build used is the site config read just above (sc), never a read of its own: a refusal is
	// remembered for the setting that was refused. A secret's revision stands for the value the resolve read only
	// when it is the same before and after it; otherwise the build's setting cannot be named.
	setting, named := s.viaOrgUpstreamSettingOf(ctx, sc)
	upstream, refused := s.resolveRunUpstreamProxy(ctx, runID, sc, nil, noHop)
	if after, ok := s.viaOrgUpstreamSettingOf(ctx, sc); !ok || after != setting {
		named = false
	}
	if refused != nil {
		return nil, setting, named, refused
	}
	cfg.UpstreamProxyURL = upstream
	cfg.UpstreamProxyNoProxy = sc.UpstreamProxyNoProxy
	return cfg, setting, named, nil
}

// viaOrgADOGateCovers reports whether the sealed row's Azure DevOps gate names host.
func viaOrgADOGateCovers(gate *proxy.ADOGrantConfig, host string) bool {
	return gate != nil && slices.ContainsFunc(gate.Hosts, func(h string) bool { return hostEqual(h, host) })
}

// viaOrgADOGate is the gate the engine is built with: nil when it serves no Azure DevOps token, otherwise a copy of the
// stored gate whose hosts are the stored ones the engine's Azure DevOps injections name.
func viaOrgADOGate(gate *proxy.ADOGrantConfig, adoHosts []string) *proxy.ADOGrantConfig {
	if gate == nil || len(adoHosts) == 0 {
		return nil
	}
	out := *gate
	out.CLITenantID = "" // the run's Entra door is the laptop proxy's, never the organisation engine's
	out.Capabilities = slices.Clone(gate.Capabilities)
	out.Hosts = slices.DeleteFunc(slices.Clone(gate.Hosts), func(h string) bool {
		return !slices.ContainsFunc(adoHosts, func(a string) bool { return hostEqual(a, h) })
	})
	return &out
}

// viaOrgInternalHosts narrows the org's internal-host declarations to the via_org destinations
// themselves: an entry lifts only for a host a grant names (design §7.3), as an exact host.
func viaOrgInternalHosts(declared []types.InternalHost, hosts []string) []types.InternalHost {
	var out []types.InternalHost
	for _, h := range declared {
		suffix := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h.HostSuffix)), ".")
		for _, host := range hosts {
			if suffix != "" && (host == suffix || strings.HasSuffix(host, "."+suffix)) {
				out = append(out, types.InternalHost{HostSuffix: host, CIDRs: h.CIDRs})
			}
		}
	}
	return out
}

// viaOrgCall marks the engine's own in-process control-plane calls: refuseRelayedDelivery serves a
// via_org grant's injection and mint to them, and to nothing else.
type viaOrgCallKey struct{}

func viaOrgCall(ctx context.Context) bool { v, _ := ctx.Value(viaOrgCallKey{}).(bool); return v }

// viaOrgTransport carries the engine's control-plane calls (decisions, approvals, injection, mint)
// into this server's own router, in process: never onto a network, under the run's live token, and
// tagged with the relaying runner so every row they write carries data.relay.
type viaOrgTransport struct {
	s   *Server
	run *viaOrgRun
}

func (t viaOrgTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	tok := t.run.token.Load()
	if tok == nil {
		return nil, errors.New("via_org: no run token")
	}
	// A fresh context that only follows the caller's cancellation: the engine's
	// own request context carries the outer request's routing and claims.
	base, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer context.AfterFunc(req.Context(), cancel)()
	ctx := context.WithValue(audit.WithRelay(base, t.run.runner), relayRunnerKey{}, t.run.runner)
	in := req.Clone(context.WithValue(ctx, viaOrgCallKey{}, true))
	in.Header.Set("Authorization", "Bearer "+*tok)
	in.RequestURI = in.URL.RequestURI()
	if in.Body == nil {
		in.Body = http.NoBody
	}
	rec := &viaOrgRecorder{header: http.Header{}, code: http.StatusOK}
	t.s.router.ServeHTTP(rec, in)
	return &http.Response{
		Status: http.StatusText(rec.code), StatusCode: rec.code, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: rec.header, Body: io.NopCloser(bytes.NewReader(rec.body.Bytes())), ContentLength: int64(rec.body.Len()), Request: req,
	}, nil
}

// viaOrgRecorder is the in-process response of one engine call: control-plane answers are small.
type viaOrgRecorder struct {
	header http.Header
	code   int
	body   bytes.Buffer
	wrote  bool
}

func (r *viaOrgRecorder) Header() http.Header { return r.header }
func (r *viaOrgRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.code, r.wrote = code, true
	}
}

func (r *viaOrgRecorder) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	return r.body.Write(b)
}
