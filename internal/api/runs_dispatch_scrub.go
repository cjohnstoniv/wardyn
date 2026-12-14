// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// scrubResponsesFor is whether a new run's stored proxy config carries scrub_responses. It is decided here, where the
// whole config, the run's grant rows and its runner are known, and stored, so a revive replays it and every runner
// check (create, revive, the pre-revive check and a move) reads the same bit. With the switch on, a run scrubs unless
// its runner is one that cannot (runnerLacksScrub) and the run holds no credential the organisation knows of: any grant
// row counts, since a grant can reach the proxy after this point (placeholders, resident mints, an ssh_key the proxy's
// agent mints on demand), and so does every credential field (proxyMayHoldCredential). Such a run starts on that
// runner unscrubbed; one with a credential is refused there, as for any setting a runner lacks. Organisation
// infrastructure and a runner that advertises the setting always scrub, which covers a runner's own upstream proxy
// login and an upstream a revive re-resolves. A revive applies the same rule (raiseRevivedScrub).
func (s *Server) scrubResponsesFor(run types.AgentRun, pc runner.ProxyConfig, grants []types.CredentialGrant) bool {
	return s.cfg.ScrubProxyResponses && (len(grants) != 0 || proxyMayHoldCredential(pc) || !s.runnerLacksScrub(run))
}

// runnerLacksScrub is whether run is on a registered runner whose caps, as this replica holds them, do not name
// scrub_responses (a wardyn-runnerd older than 0.10). A runner whose caps are unknown here is not counted: the run
// keeps the scrub, and a runner that cannot carry it refuses the run at create.
func (s *Server) runnerLacksScrub(run types.AgentRun) bool {
	if run.RunnerID == nil {
		return false
	}
	c, ok := s.runnerLastCaps(*run.RunnerID)
	return ok && !slices.Contains(c.ProxySettings, runnerwire.ProxySettingScrubResponses)
}

// raiseRevivedScrub applies dispatch's rule (scrubResponsesFor) to a revive, a move's included, on today's switch,
// the run's grant rows, its whole stored config and its runner now. A stored scrub is never cleared, and with the
// switch off none is turned on. A stored off is also what a run with a credential has when it was dispatched with the
// switch off, or before 0.11.0, so such a run gets the scrub here, and on a runner older than 0.10 the runner check
// that follows refuses the revive (reviveProxySettingRunnerRefusal) until the runner is upgraded. A restart is a
// revive; an egress edit's fallback revive is not raised (keepsStoredScrub).
func (s *Server) raiseRevivedScrub(run types.AgentRun, cfg *proxy.Config, grants []types.CredentialGrant) {
	cfg.ScrubResponses = cfg.ScrubResponses || s.scrubResponsesFor(run, localStoredSpec(*cfg).ProxyConfig, grants)
}

// keepsStoredScrub is whether a revive is an egress edit's fallback, which keeps the run's stored scrub setting
// (liveEgressEdit.keepStoredScrub). A move's edits never set it, so a move applies raiseRevivedScrub.
func keepsStoredScrub(edits []liveEgressEdit) bool {
	return slices.ContainsFunc(edits, func(e liveEgressEdit) bool { return e.keepStoredScrub })
}

// proxyMayHoldCredential is whether pc gives the proxy a credential the organisation knows of, one the scrub
// replaces. Every field of runner.ProxyConfig is classified in TestProxyMayHoldCredentialClassifiesEveryField, so a
// new field must be named there before it can be left out here.
func proxyMayHoldCredential(pc runner.ProxyConfig) bool {
	return len(pc.Injection) != 0 || len(pc.GitGrants) != 0 || len(pc.PATGrants) != 0 || len(pc.BrokeredPATGrantIDs) != 0 ||
		len(pc.ResidentMints) != 0 || pc.ADOGrant != nil || len(pc.AzureGates) != 0 || pc.GitHubAPI != nil ||
		pc.AzureARM != nil || pc.AWSSigV4 != nil || pc.KubeAPI != nil || len(pc.MCPServers) != 0 ||
		len(pc.LLMHeaders) != 0 || len(pc.LLMSecretHeaders) != 0 || len(pc.GatewayIdentity) != 0 || len(pc.HarnessCredentials) != 0 ||
		len(pc.ViaOrgRoutes) != 0 || pc.DesktopSignins || pc.UpstreamProxyURL != "" || pc.Policy.LLMInspection != nil
}
