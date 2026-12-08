// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// postQuantumProxyRelease is the first release whose proxy image enforces egress.tls.post_quantum: require; it is
// the floor for this server's own proxy image (runner.ProxyImageLoads), as adoAzureCLIRelease is for its key.
const postQuantumProxyRelease = "0.11.0-rc.13"

// reserveMustRecordRelease is the first release whose proxy image loads reserve_must_record: the floor for this
// server's own proxy image (runner.ProxyImageLoads). A proxy that decodes strictly refuses a key it does not know, so
// the key is sent only to an image proven to be this release or later.
const reserveMustRecordRelease = "0.12.0-rc.1"

// egressPostureUnreadSentence is the failure hint of a run refused because its site configuration was unread.
const egressPostureUnreadSentence = "This run was not launched: the organisation's site configuration could not be read, " +
	"so its post-quantum egress setting is unknown. Launch it again."

// egressPostureUnknownSentence refuses a revive, a move or an MCP restart whose site configuration was unread.
const egressPostureUnknownSentence = "The organisation's site configuration could not be read, so its post-quantum " +
	"egress setting is unknown. Try again."

// postQuantumProxyUnprovenSentence is the refusal of a require run whose proxy is not proven to enforce it. It names
// the forms runner.ProxyImageLoads and runner.ProxyImageProven accept on this server.
const postQuantumProxyUnprovenSentence = "The organisation requires post-quantum egress (egress.tls.post_quantum: require), " +
	"and this server cannot prove its proxy image enforces it. Name the image by a release tag, " + runner.ReleaseProxyRepo +
	":" + postQuantumProxyRelease + " or later, or by a proxy image digest this server's release build was stamped with; " +
	"a mirror's copy is proven by such a digest, or when it is pinned by a digest whose content is the release's proxy image."

// errEgressPostureUnread is an MCP sandbox build whose site configuration was unread (roster_unreadable).
var errEgressPostureUnread = errors.New("the site configuration could not be read")

// errPQProxyUnproven is an MCP sandbox build refused, before its token is minted, under require on a proxy not
// proven to enforce it (pqProxyProven).
var errPQProxyUnproven = errors.New("egress.tls.post_quantum is require and the proxy image is not proven to enforce it")

// serverProxyRun reports whether run's sidecar is started by this server's own substrate, from its configured proxy
// image: every run not bound to a runner. That includes a pooled run placed on a named executor of this deployment
// (RunnerPoolExecutor), which the orchestrator creates on one of its own substrates (CreateSandboxOn), so the
// routed target decides, never the pool.
func serverProxyRun(run types.AgentRun) bool { return run.RunnerID == nil }

// pqProxyProven reports whether the proxy run starts next is positively known to enforce require, as adoCLIDoorLoads
// judges its key: on a runner, its connected caps carry tls_post_quantum (the runner judged its own image, and its
// driver re-checks the one it starts); here, this server's configured image is a release image no older than
// postQuantumProxyRelease (runner.ProxyImageLoads), for a run on a pool's executor as for any other. An image by
// any other name, a mirror's tag, a development build's image or an operator's own, proves nothing.
func (s *Server) pqProxyProven(run types.AgentRun) bool {
	if run.RunnerID != nil {
		caps, connected := s.runnerLastCaps(*run.RunnerID)
		return connected && caps.Carries(runnerwire.ProxySettingTLSPostQuantum)
	}
	return runner.ProxyImageLoads(version.String(), s.cfg.ProxyImage, postQuantumProxyRelease)
}

// reserveProxyProven reports whether this server's configured proxy image is proven to load reserve_must_record
// (runner.ProxyImageLoads). A mirror's tag, a development build's image, an operator's own and an older release prove
// nothing, so the key is left out and the run's proxy reserves nothing.
func (s *Server) reserveProxyProven() bool {
	return runner.ProxyImageLoads(version.String(), s.cfg.ProxyImage, reserveMustRecordRelease)
}

// reserveMustRecordFor is whether run's proxy reserves its must-record sends at this server: it is started by this
// server's own substrate (serverProxyRun) from an image proven to load the key.
func (s *Server) reserveMustRecordFor(run types.AgentRun) bool {
	return serverProxyRun(run) && s.reserveProxyProven()
}

// refuseEgressPosture fails a run, before any network-capable spec is built, whose post-quantum posture cannot be
// held: its site configuration was unread, on every placement (egress.tls.post_quantum lives there, and read as
// absent it would launch the run's proxy, and its MCP sandboxes' proxies, under report whatever the organisation
// set), or it is require and this server's own proxy image is not proven to enforce it (pqProxyProven). A runner's
// run is left to its caps at create (remote.CheckProxySettings). A run.dispatch failure row names the reason.
// True when it refused.
func (s *Server) refuseEgressPosture(ctx context.Context, run types.AgentRun, site types.SiteConfig, siteCfgErr error) bool {
	reason, hint := reasonRosterUnreadable, egressPostureUnreadSentence
	switch {
	case siteCfgErr != nil:
	case site.EgressPostQuantum() == proxy.PostQuantumRequire && serverProxyRun(run) && !s.pqProxyProven(run):
		reason, hint = reasonPostQuantumProxyUnproven, "This run was not launched. "+postQuantumProxyUnprovenSentence
	default:
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.dispatch", run.ID.String(), "failure",
		mustJSON(map[string]any{"reason": reason})))
	s.failAndRevoke(context.WithoutCancel(ctx), run.ID, types.RunStarting, hint)
	return true
}

// servedPQProxyRefusal refuses, before the revive's claim, a revive of a run on this server's own substrate whose
// config (raised by reviveEgressPosture) is require while this server's proxy image is not proven to enforce it.
func (s *Server) servedPQProxyRefusal(run types.AgentRun, cfg *proxy.Config) *reviveError {
	if cfg.TLSPostQuantum == "" || !serverProxyRun(run) || s.pqProxyProven(run) {
		return nil
	}
	return reviveRefused(http.StatusConflict, reasonPostQuantumProxyUnproven, postQuantumProxyUnprovenSentence)
}

// pqColdFloor is the post-quantum setting a proxy started on a cold path (a revive, a move, an MCP sandbox made
// again) carries: the one it was stored with, raised to require when the site now requires it, never lowered.
func pqColdFloor(stored string, site types.SiteConfig) string {
	if stored != "" || site.EgressPostQuantum() == proxy.PostQuantumRequire {
		return proxy.PostQuantumRequire
	}
	return ""
}

// reviveEgressPosture raises a revive's config to the site's post-quantum floor (pqColdFloor), as
// raiseRevivedPushHoldRemovals raises its setting, then runs the runner's setting checks on what it carries
// (reviveProxySettingRunnerRefusal, which holds a server run to its proxy image), before the claim. An unread site
// refuses the revive with roster_unreadable, as dispatch does.
func (s *Server) reviveEgressPosture(ctx context.Context, run types.AgentRun, cfg *proxy.Config) *reviveError {
	// Recomputed, never trusted from the stored config: a revive onto a changed image must not send a key it refuses.
	cfg.ReserveMustRecord = s.reserveMustRecordFor(run)
	site, err := s.siteConfigForDispatch(ctx)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonRosterUnreadable, egressPostureUnknownSentence)
	}
	cfg.TLSPostQuantum = pqColdFloor(cfg.TLSPostQuantum, site)
	return s.reviveProxySettingRunnerRefusal(run, cfg)
}

// movePQFloor is the post-quantum setting the moved run's proxy will carry (pqColdFloor of its stored config and the
// site; the sealed revive that starts it raises it the same way), read before anything stops. An unread site
// refuses the move with roster_unreadable.
func (s *Server) movePQFloor(ctx context.Context, run types.AgentRun) (string, *moveRefusal, error) {
	site, err := s.siteConfigForDispatch(ctx)
	if err != nil {
		return "", refuseMove(http.StatusServiceUnavailable, reasonRosterUnreadable, egressPostureUnknownSentence), nil
	}
	spec, err := s.moveStoredSpec(ctx, run)
	if err != nil {
		return "", nil, err
	}
	return pqColdFloor(spec.ProxyConfig.TLSPostQuantum, site), nil, nil
}

// moveServerPQRefusal refuses a move onto this server's own substrate (a default or a named executor) of a run whose
// floor (movePQFloor) is require while this server's proxy image is not proven to enforce it, before anything is
// stopped. A runner destination is judged by its caps (moveProxySettingMissing, on the same floor).
func (s *Server) moveServerPQRefusal(floor string) *moveRefusal {
	if floor == "" || runner.ProxyImageLoads(version.String(), s.cfg.ProxyImage, postQuantumProxyRelease) {
		return nil
	}
	return refuseMove(http.StatusConflict, reasonPostQuantumProxyUnproven, postQuantumProxyUnprovenSentence)
}
