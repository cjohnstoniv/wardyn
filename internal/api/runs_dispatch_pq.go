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

// egressPostureUnreadSentence is the failure hint of a run refused because its site configuration was unread.
const egressPostureUnreadSentence = "This run was not launched: the organisation's site configuration could not be read, " +
	"so its post-quantum egress setting is unknown. Launch it again."

// postQuantumProxyUnprovenSentence is the refusal of a require run whose proxy is not proven to enforce it.
const postQuantumProxyUnprovenSentence = "The organisation requires post-quantum egress (egress.tls.post_quantum: require), " +
	"and this server's proxy image is not provably a Wardyn release image of " + postQuantumProxyRelease +
	" or later, which enforces it. Set the server's proxy image to such a release image."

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
// stored config is require while this server's proxy image is not proven to enforce it (pqProxyProven).
func (s *Server) servedPQProxyRefusal(run types.AgentRun, cfg *proxy.Config) *reviveError {
	if cfg.TLSPostQuantum == "" || !serverProxyRun(run) || s.pqProxyProven(run) {
		return nil
	}
	return reviveRefused(http.StatusConflict, reasonPostQuantumProxyUnproven, postQuantumProxyUnprovenSentence)
}

// moveServerPQRefusal refuses a move onto this server's own substrate of a run whose stored config is require while
// this server's proxy image is not proven to enforce it (pqProxyProven), before anything is stopped. A runner
// destination is judged by its caps (moveProxySettingMissing).
func (s *Server) moveServerPQRefusal(ctx context.Context, run types.AgentRun) (*moveRefusal, error) {
	if runner.ProxyImageLoads(version.String(), s.cfg.ProxyImage, postQuantumProxyRelease) {
		return nil, nil
	}
	spec, err := s.moveStoredSpec(ctx, run)
	if err != nil || spec.ProxyConfig.TLSPostQuantum == "" {
		return nil, err
	}
	return refuseMove(http.StatusConflict, reasonPostQuantumProxyUnproven, postQuantumProxyUnprovenSentence), nil
}
