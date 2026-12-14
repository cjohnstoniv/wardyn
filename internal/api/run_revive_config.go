// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// awsSigV4Lane is how the revive's re-assertion names the AWS re-signer in dropped_broker_lanes.
const awsSigV4Lane = "aws_sigv4"

// reasserted is what reassertProxyCeiling changed.
type reasserted struct {
	added, droppedInjection, droppedLane []string
}

// reassertProxyCeiling is reassertCeilingDenies over a rendered proxy config: it unions the ceiling's denies into the
// frozen policy and drops every injection, MCP server, brokered PAT host and MITM host withheld from the run: the ceiling
// denies it, or a layer the revive's seal read (layers: the Wardyn boundary) denies it or does not allow it (withholding),
// and every injection the policy leaves unbound (withholdUnboundInjections). It runs after that seal, never re-resolves the
// policy and never widens it.
//
// One lane cannot be dropped here. Dispatch withholds the git broker by emptying its grants AND unsetting
// WARDYN_GITHUB_GRANT_ID in the sandbox, and the proxy refuses the mint route for a brokered grant only while its grant map
// is non-empty (isBrokeredGitGrant). A running agent's env cannot change, so emptying the map would hand the sandbox a
// GitHub installation token on request. A revive that withholds a broker-managed host is refused, and so is one that
// withholds the host of the run's Azure CLI door.
func reassertProxyCeiling(run types.AgentRun, cfg *proxy.Config, c ownerCeiling, layers []sealLayer, edits ...liveEgressEdit) (reasserted, *reviveError) {
	if cfg.RunID != run.ID {
		return reasserted{}, reviveRefused(http.StatusConflict, reasonReviveConfigRunMismatch, "the run's proxy config names another run")
	}
	if rerr := applyEgressEdits(&c, cfg, edits); rerr != nil { // a live egress edit's hosts, withheld as the ceiling's are
		return reasserted{}, rerr
	}
	var re reasserted
	w := withholding{deny: c.deny, layers: layers}
	if !w.binds() {
		re.droppedInjection = withholdUnboundInjections(cfg)
		return re, secretHeadersReviveRefusal(cfg, w)
	}
	if len(cfg.GitGrants) > 0 && w.withheldAny(gitBrokerManagedHosts) {
		return re, reviveRefused(http.StatusConflict, reasonReviveCeilingDeniesGitBroker,
			"the owner's governance profile or the Wardyn boundary now denies GitHub, which this run's git broker needs; start a new run")
	}
	if rerr := azureCLIReviveRefusal(cfg, w); rerr != nil {
		return re, rerr
	}
	if rerr := kubectlCLIReviveRefusal(cfg, c.deny); rerr != nil {
		return re, rerr
	}
	re.added = unionCeilingDenies(&cfg.Policy, c.deny)
	if cfg.GitHubAPI != nil && githubDoorWithheld(w) { // the sandbox holds only the inert token, so the door can go
		cfg.GitHubAPI = nil
		closeGitHubDoor(&cfg.Policy)
		re.droppedLane = append(re.droppedLane, githubDoorLane)
	}
	// The sandbox holds only the placeholder pair, so the re-signer can go, with its gateways' routes.
	if sig := cfg.AWSSigV4; sig != nil && w.withheldAny(slices.Concat(sig.Hosts, awsSigV4GatewayHosts(sig.Gateways))) {
		cfg.GatewayIdentity = dropSignedGatewayRoutes(cfg.GatewayIdentity, sig.Gateways)
		cfg.AWSSigV4 = nil
		re.droppedLane = append(re.droppedLane, awsSigV4Lane)
	}
	// The person's Azure DevOps lane goes whole, by dispatch's rule (adoLaneWithheld). Its allowlist
	// entries lose one copy each: the frozen config cannot say whether the policy listed one as well,
	// and under the boundary's allowlist a duplicate the policy also listed is a single copy.
	rules := make([]egress.InjectionRule, 0, len(cfg.Injection))
	for _, in := range cfg.Injection {
		rules = append(rules, in.InjectionRule)
	}
	adoLane := adoLaneWithheld(w, cfg.ADOGrant, rules...)
	if adoLane && cfg.ADOGrant != nil {
		lane := adoLaneAllowEntries(cfg.ADOGrant)
		cfg.Policy.AllowedDomains = slices.DeleteFunc(cfg.Policy.AllowedDomains, func(d string) bool {
			i := slices.IndexFunc(lane, func(e string) bool { return strings.EqualFold(e, d) })
			if i < 0 {
				return false
			}
			lane = slices.Delete(lane, i, i+1) // each lane entry takes one copy
			return true
		})
		cfg.ADOGrant = nil
	}
	if adoLane {
		re.droppedLane = append(re.droppedLane, adoCeilingLane)
	}
	// The Azure CLI sign-in's door, by dispatch's rule (signInADOAzureCLI): a withheld endpoint takes the key, and
	// the lane stays. A live edit's hosts are in w (applyEgressEdits), so an edit that denies the host does too.
	if g := cfg.ADOGrant; g != nil && loginDoorWithheld(w) {
		g.CLITenantID = ""
	}
	cfg.Injection = slices.DeleteFunc(cfg.Injection, func(in proxy.InjectionConfig) bool {
		// Any name withheld withholds the whole credential: a model provider's alias hosts share its rule.
		if slices.ContainsFunc(in.Hosts(), w.withheld) || adoLane && isADOLaneRule(in.InjectionRule) {
			re.droppedInjection = append(re.droppedInjection, in.Host)
			return true
		}
		return false
	})
	re.droppedInjection = append(re.droppedInjection, withholdUnboundInjections(cfg)...)
	if rerr := secretHeadersReviveRefusal(cfg, w); rerr != nil {
		return re, rerr
	}
	// An MCP server keeps its header credential on its broker entry, not in Injection, so the drop
	// above never sees it. A server on a withheld host goes, as dispatch drops one (dispatchMCP), and so
	// do the harness bindings that name it.
	gone := map[string]bool{}
	cfg.MCPServers = slices.DeleteFunc(cfg.MCPServers, func(sv proxy.MCPServerConfig) bool {
		d, err := types.MCPURLDestination(sv.URL)
		if err == nil && !w.withheld(d.Host) {
			return false
		}
		gone[sv.Key] = true
		if sv.GrantID != nil {
			re.droppedInjection = append(re.droppedInjection, d.Host)
		}
		return true
	})
	cfg.GatewayIdentity = slices.DeleteFunc(cfg.GatewayIdentity, func(rt proxy.GatewayIdentityRoute) bool { return gone[rt.MCPKey] })
	for i := range cfg.MCPBindings {
		cfg.MCPBindings[i].Servers = slices.DeleteFunc(cfg.MCPBindings[i].Servers, func(k string) bool { return gone[k] })
	}
	for host := range cfg.PATGrants {
		if w.withheld(host) {
			re.droppedLane = append(re.droppedLane, host)
			delete(cfg.PATGrants, host)
		}
	}
	slices.Sort(re.droppedLane)
	cfg.MITMHosts = slices.DeleteFunc(cfg.MITMHosts, func(h string) bool {
		return ceilingDenies(c.deny, h) || w.layerWithheld(interceptionEntryHost(h))
	})
	return re, nil
}

// withholdUnboundInjections drops every injection the revived config's policy does not bind exactly
// and returns their hosts, as dispatch withholds one (reassertCeilingDenies): the proxy refuses to
// start with it (buildInjectorFor). It reads the policy the proxy starts with, after the seal and the
// ceiling's denies. A remote MCP server's credential rides its broker entry, never Injection.
func withholdUnboundInjections(cfg *proxy.Config) (hosts []string) {
	bound := proxy.CompilePolicy(cfg.Policy).AllowedExactHost
	cfg.Injection = slices.DeleteFunc(cfg.Injection, func(in proxy.InjectionConfig) bool {
		// Every name bound, as buildInjectorFor reads them: one unbound alias host withholds the whole credential.
		if !slices.ContainsFunc(in.Hosts(), func(h string) bool { return !bound(strings.TrimSpace(h)) }) {
			return false
		}
		hosts = append(hosts, in.Host)
		return true
	})
	return hosts
}

// pruneUnpairedInterception drops every interception entry of a revived config whose host no longer has an injection rule.
// Dispatch authors an entry only beside the rule it exists for, and the strip and the ceiling re-assertion above can take
// the rule away: left in place, the entry would have the proxy terminate that host's TLS and set nothing. A vendor's own
// model host is kept (the proxy decides those by the run's inspection intent). So is the gateway entry of a run held to a
// model list (modelGatewayMITMHosts), which dispatch keeps beside a withheld grant: dropped, a direct call to the gateway
// would be refused as an opaque model tunnel instead of checked against the list.
//
// That entry is also put back where the stored config lacks it, as for a run dispatched before dispatch kept it: rebuilt
// from the run's model list and routes, and only for a gateway the revived policy still lets a connection reach on the
// route's port, so a gateway the ceiling or the seal took out stays out. Only the gateway entry comes back, never a
// withheld grant's alias entry or its credential.
func (s *Server) pruneUnpairedInterception(cfg *proxy.Config) {
	var gateways, gatewayEntries []string
	if (cfg.AllowedModels != nil && len(*cfg.AllowedModels) > 0) || cfg.ModelBudget != nil {
		gatewayEntries = modelGatewayMITMHosts(cfg.LLMUpstreams, cfg.LocalModels, nil)
		for _, e := range gatewayEntries {
			gateways = append(gateways, interceptionEntryHost(e))
		}
	}
	cfg.MITMHosts = slices.DeleteFunc(cfg.MITMHosts, func(entry string) bool {
		host := interceptionEntryHost(entry)
		if slices.ContainsFunc(gateways, func(g string) bool { return hostEqual(g, host) }) {
			return false
		}
		return !s.isModelProviderHost(host) && !slices.ContainsFunc(cfg.Injection, func(in proxy.InjectionConfig) bool {
			return slices.ContainsFunc(in.Hosts(), func(h string) bool { return hostEqual(h, host) }) // any name of the rule
		})
	})
	if len(gatewayEntries) == 0 {
		return
	}
	pol := proxy.CompilePolicy(cfg.Policy)
	for _, e := range gatewayEntries {
		host, portStr, err := net.SplitHostPort(e)
		port, perr := strconv.Atoi(portStr)
		if err != nil || perr != nil {
			continue
		}
		// Judged as the proxy judges a CONNECT to the route's host and port (a wildcard covers it, a deny of that port
		// keeps it out), not by the exact-name rule a credential binds under: this adds no credential.
		if !slices.ContainsFunc(cfg.MITMHosts, func(have string) bool { return hostEqual(interceptionEntryHost(have), host) }) && pol.AllowsHostPort(host, port) {
			cfg.MITMHosts = append(cfg.MITMHosts, e)
		}
	}
}

// interceptionEntryHost is the bare host of one interception entry, read as
// the proxy reads it: an optional scheme, then host and optional port.
func interceptionEntryHost(entry string) string {
	entry = strings.TrimSpace(entry)
	for _, scheme := range []string{"http://", "https://"} {
		if len(entry) >= len(scheme) && strings.EqualFold(entry[:len(scheme)], scheme) {
			entry = entry[len(scheme):]
			break
		}
	}
	return componentMITMHost(entry)
}

// loadRenderedProxyConfig loads a run's rendered proxy config with its
// control-plane hop (URL and CA) set to this deployment's current pair BEFORE
// the strict loader validates it. A config rendered before the TLS hop names
// an http control plane the loader now refuses, and every reader here (revive,
// extend) hands the proxy the current pair anyway. The run certificate's peer ID
// follows the current switch too (proxyPeerID): set for this daemon's own
// Kubernetes proxy with WARDYN_INTERNAL_MTLS on, removed otherwise. Only those
// three fields change, on the raw JSON object: every other field, an unknown one
// included, still meets the loader as written, and the run id and the per-run
// MITM CA are read back exactly as rendered.
func (s *Server) loadRenderedProxyConfig(raw []byte, run types.AgentRun) (*proxy.Config, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if fields == nil {
		return nil, errors.New("parse config: not a JSON object")
	}
	for k, v := range map[string]string{"control_plane_url": s.cfg.ControlPlaneURL, "control_plane_ca_pem": s.cfg.ControlPlaneCAPEM} {
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		fields[k] = b
	}
	if id := s.proxyPeerID(run); id != "" {
		fields["control_plane_peer_id"] = mustJSON(id)
	} else {
		delete(fields, "control_plane_peer_id")
	}
	b, err := json.Marshal(fields)
	if err != nil {
		return nil, err
	}
	return proxy.LoadConfigBytes(b)
}

// auditReviveCeilingRefusal writes the denied run.revive row for a ceiling refusal of the git broker or the
// Azure CLI lane, before reviveRunProxy returns it; any other refusal writes none here.
func (s *Server) auditReviveCeilingRefusal(ctx context.Context, run types.AgentRun, rerr *reviveError, actorType types.ActorType, actor string) {
	if rerr.reason == reasonReviveCeilingDeniesGitBroker || rerr.reason == reasonReviveCeilingDeniesAzureCLI {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			mustJSON(map[string]any{"subject": run.CreatedBy, "reason": rerr.reason})))
	}
}

// revivedStoredConfig is the revived config as the run row stores it. The stored row stays the
// organisation's: a run on a runner keeps the inspection corpus and the via_org Azure DevOps gate its laptop copy
// drops, as dispatch stores it (classifyLocalDispatch). A remote run's stored config is cfgJSON itself.
func revivedStoredConfig(ctx context.Context, run types.AgentRun, cfg *proxy.Config, corpus inspectionCorpus, adoGate *proxy.ADOGrantConfig, cfgJSON []byte) ([]byte, *reviveError) {
	if remotePlacement(run.Placement) {
		return cfgJSON, nil
	}
	org := *cfg
	org.Policy = corpus.restoredOn(cfg.Policy)
	if org.ADOGrant == nil {
		org.ADOGrant = adoGate // a via_org run's gate, dropped from the laptop copy
	}
	return encodeRevivedConfig(ctx, &org)
}

// reviveCarryRecordedRules gives policy, read from the stored proxy config by a revive or an in-place edit,
// the rules that config leaves off, data_out and recording (sidecarPolicy blanks both: the proxy enforces
// neither), from the policy the run is recorded under now, so the re-seal and the new generation start
// from the run's own rules. Without it a revive would keep only what an outer layer imposes, and an edit
// would record none. data_out is the stricter of the recorded policy's and the run row's (runDataOutRule),
// which retention cannot prune. A store that keeps no generations has no new row to carry them into. A run
// with no recorded policy (a pruned run) keeps the recording the stored config holds, and data_out from its
// row, or, on a store that keeps the column but holds no rule there either, dataOutUnrecorded. A recorded
// policy or a row that cannot be read, or a run whose current policy generation's row cannot be read, refuses
// the revive or the edit: the rules to carry are unknown, and carrying none would record them as allowed. A
// rule on the row does not lift that last refusal, since recording is carried from the recorded policy alone.
func (s *Server) reviveCarryRecordedRules(ctx context.Context, runID uuid.UUID, policy *types.RunPolicySpec) *reviveError {
	if _, ok := s.cfg.Store.(store.RunPolicyGenerations); !ok {
		return nil
	}
	envelope, _, ok, unread, err := s.runEffectivePolicyGen(ctx, runID)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveConfigUnreadable, loggedMsg(ctx, "read the run's recorded policy", err))
	}
	if unread > 0 {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveConfigUnreadable,
			loggedMsg(ctx, fmt.Sprintf("the run's current policy generation %d could not be read; try again shortly, or kill or end the run if it persists", unread), errors.New("no readable run.policy.generation row")))
	}
	if ok {
		policy.DataOut, policy.Recording = envelope.DataOut, envelope.Recording
	}
	stored, keeps, err := s.storedRunDataOut(ctx, runID)
	switch {
	case err != nil:
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveConfigUnreadable, loggedMsg(ctx, "read the run's data_out rule", err))
	case stored != nil:
		if v := types.StricterTransfer(*stored, policy.DataOut.DataOut()); v != policy.DataOut.DataOut() {
			policy.DataOut = v
		}
	case !ok && keeps:
		policy.DataOut = dataOutUnrecorded
	}
	return nil
}

// secretHeadersReviveRefusal is keepProviderSecretHeaders at a revive, after the drops above: a secret-backed gateway
// header whose grant is withheld by kind, whose host is withheld, or whose gateway's credential injection was
// dropped refuses the revive, so a call never goes with part of a gateway's headers. The boundary's
// provider_secret_headers is judged after it (secretHeadersKnobRefusal), and live at each resolve.
func secretHeadersReviveRefusal(cfg *proxy.Config, w withholding) *reviveError {
	for _, sh := range cfg.LLMSecretHeaders {
		spec := types.GrantSpec{Kind: types.GrantAPIKey, Scope: mustJSON(sh.InjectionRule)}
		credential := slices.ContainsFunc(cfg.Injection, func(in proxy.InjectionConfig) bool { return hostEqual(in.Host, sh.Host) })
		if w.credentialWithheld(spec) || slices.ContainsFunc(sh.Hosts(), w.withheld) || !credential {
			return reviveRefused(http.StatusConflict, reasonProviderHeaderWithheld,
				"the run's model gateway header "+sh.Header+" from the secret store, or its gateway's credential, is now withheld; a run never goes with part of a gateway's headers, so start a new run")
		}
	}
	return nil
}

// secretHeadersKnobRefusal refuses a revive whose run sends a secret-backed gateway header the Wardyn boundary's
// provider_secret_headers no longer allows on every host of its rule (base_url's and each alias host), or when the
// boundary cannot be read: the revive answers provider_header_withheld rather than a proxy that cannot start. This
// release serves only the shared source, so the rule is judged as one.
func (s *Server) secretHeadersKnobRefusal(ctx context.Context, cfg *proxy.Config) *reviveError {
	if len(cfg.LLMSecretHeaders) == 0 {
		return nil
	}
	b, err := s.governanceBoundary(ctx)
	for _, sh := range cfg.LLMSecretHeaders {
		if err != nil || !secretHeaderCoversAll(b.Spec.ProviderSecretHeaders, sh.Hosts(), sh.Header, types.ProviderHeaderSecretShared) {
			return reviveRefused(http.StatusConflict, reasonProviderHeaderWithheld,
				"the Wardyn boundary does not allow the run's model gateway header "+sh.Header+" from the secret store on every host it goes to, or could not be read; start a new run")
		}
	}
	return nil
}
