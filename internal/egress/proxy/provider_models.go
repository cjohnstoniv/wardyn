// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The provider_models gate: with Config.ProviderModels naming a model provider's address, a model call
// to that address names one of the models the provider lists, exactly, or is refused. It is the
// allowed_models gate (allowed_models.go) with the provider's list in place of the run's, scoped to the
// provider's host and port, and it reads the request the same way and fails closed the same way: a body
// it cannot read whole, parse, or find a string "model" in is refused, as is a request on that address
// that is not a read and names no model (a batch, an upload). It runs after the run's allowed_models
// gate, so a call passes only a model both lists hold. Another port of a listed host is refused on the
// forwarding lanes (modelGatesRefused); a host the map does not name is not touched.

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// ruleSourceProviderModels marks every refusal this gate makes; the row's cause says which rule.
const ruleSourceProviderModels = "brokered:provider-models"

// providerModelNotListed is the sentence of a refused model the provider does not list, and providerModelsList
// the list's name in the gate's other sentences.
const (
	providerModelNotListed = "model %q is not one of the models this run's model provider lists"
	providerModelsList     = "this run's model provider's models"
	// providerOtherPortRefusal is the sentence of a request to a port of the provider's host its list is not for.
	providerOtherPortRefusal = "this port of the model provider's host has no model list, so the request cannot be checked against " + providerModelsList
)

// compileProviderModels keys each provider's list by its address's host and port, the pair the brokered
// route dials (llmUpstream), as compileLocalModels does. An entry that does not parse is dropped
// (Config.validateProviderModels refuses it at load).
func compileProviderModels(in map[string][]string) map[string]*modelLimit {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]*modelLimit, len(in))
	for raw, models := range in {
		key, _, ok := localModelURLKey(raw)
		if !ok {
			continue
		}
		l := &modelLimit{models: make(map[string]bool, len(models)), source: ruleSourceProviderModels, notListed: providerModelNotListed,
			list: providerModelsList, pathModels: true}
		for _, m := range models {
			l.models[m] = true
		}
		out[key] = l
	}
	return out
}

// validateProviderModels refuses an entry whose key is not an http(s) URL with a host, one whose list is
// empty (the control plane sends no entry for a provider with no list), or a list with an empty, padded
// or repeated entry (validModelList). A key is named by its host alone, as a local model's is.
func (c *Config) validateProviderModels() error {
	for raw, models := range c.ProviderModels {
		u, err := url.Parse(raw)
		ref := localModelRef(raw)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
			return fmt.Errorf("config: provider_models[%s]: want an http:// or https:// address", ref)
		case len(models) == 0:
			return fmt.Errorf("config: provider_models[%s]: must list at least one model", ref)
		}
		if err := validModelList("provider_models["+ref+"]", models); err != nil {
			return err
		}
	}
	return nil
}

// providerModelLimit is the list of the provider at host:port, or nil when the run has none there.
func (p *Proxy) providerModelLimit(host string, port int) *modelLimit {
	return p.providerModels[p.providerAddr(host, port)]
}

// providerHostListed is whether the provider at host lists its models on any port.
func (p *Proxy) providerHostListed(host string) bool {
	prefix := hostKey(p.originHost(host)) + "\x00"
	for key := range p.providerModels {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// modelGatesRefused runs the run's allowed_models gate and then this one, and returns the release of
// the body's retained-budget charge the first one took. True means a gate refused (and answered).
func (p *Proxy) modelGatesRefused(w http.ResponseWriter, r *http.Request, host string, port int, rest string) (func(), bool) {
	// A request that names a deployment is resolved once, before both gates, so each holds the mapped model.
	dep, depRelease, refused := p.resolveDeployment(w, r, host, port, rest)
	if refused {
		return noopRelease, true
	}
	release, refused := p.allowedModelRefused(w, r, host, port, rest, dep)
	if refused {
		return func() { release(); depRelease() }, true
	}
	l := p.providerModelLimit(host, port)
	if l == nil {
		// The provider's key is injected by host, whatever the port (unless the provider lists path_prefixes, which
		// binds it to base_url's port over TLS), so another port of a host with a list
		// would get the key with no list held: it is refused. An opaque tunnel there gets no key, and is left alone.
		if p.providerHostListed(host) {
			return func() { release(); depRelease() }, p.refuseModelLimit(w, r, host, port, http.StatusForbidden, ruleSourceProviderModels, reasonEgressDenied, providerOtherPortRefusal)
		}
		return func() { release(); depRelease() }, false
	}
	// A body the first gate read is held charged (holdChargedBody), so this one reads nothing again, and
	// a body it reads is charged to this request until the returned release.
	second, refused := p.modelLimitRefused(w, r, host, port, rest, l, dep)
	if !refused && dep.id != "" {
		holdDeploymentModel(r, dep.model)
	}
	return func() { second(); release(); depRelease() }, refused
}

// refuseOpaqueProviderTunnel refuses a CONNECT to a provider's address that the proxy would pass as an
// opaque tunnel, which this gate could not see into, as refuseOpaqueModelTunnel does for the run's list.
func (p *Proxy) refuseOpaqueProviderTunnel(w http.ResponseWriter, r *http.Request, host string, port int) bool {
	if p.providerModelLimit(host, port) == nil {
		return false
	}
	if p.sink != nil {
		log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourceProviderModels)
		log.Cause = opaqueModelTunnelRefusal
		p.sink.emit(log)
	}
	setEgressRefusalHeadersWithReason(w, egressRefusalDenied, p.sandboxHost(host), ruleSourceProviderModels)
	p.setProviderHeader(w, host, port)
	w.Header().Set(egressHeaderDetail, opaqueModelTunnelRefusal)
	w.Header().Set(egressHeaderWardynReason, reasonEgressDenied)
	writeJSONStatus(w, http.StatusForbidden, "application/json", map[string]any{"wardyn": map[string]string{
		"reason": reasonEgressDenied, "host": p.sandboxHost(host), "rule_source": ruleSourceProviderModels, "detail": opaqueModelTunnelRefusal}})
	return true
}
