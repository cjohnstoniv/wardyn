// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A provider's model list (types.ModelProvider.Models) and a run's pick from it.
//
//   - The list is validated where every provider field is (validateModelProviders): types.ValidProviderModels.
//   - A run names its pick in the create body's model. It is checked here at every door (stepModelPick)
//     and stored on the run (AgentRun.Model), so a queued start checks it again and dispatch, revive and
//     restart read the same pick.
//   - Dispatch gives the run's own agent the pick as its model (providerLaneForRun), so the harness env
//     names it, and hands the run's proxy the provider's whole list for that provider's address
//     (ProxyConfig.ProviderModels). The proxy refuses a model call naming any other model there. A local
//     model's allowlist is narrowed to the list instead, and its own route gate holds it.
//   - The allowed set is the whole list, not the pick alone: an app in the sandbox may call several of the
//     provider's models, and the harness's small model (fast_model) is on the list by validation.

// modelPickMsg is the refusal of a pick its provider does not list; %[1]s is the model, %[2]s the provider.
const modelPickMsg = "Model %[1]q is not one of the models %[2]s lists. Pick one of its models, or leave the model unset for the default."

// modelPickNoListMsg is the refusal of a pick on a provider with no list; %[1]s is the model, %[2]s the provider.
const modelPickNoListMsg = "Model %[1]q can't be used: model provider %[2]s lists no models to pick from, so this run can't name a model. Leave the model unset."

// modelPickNoProviderMsg is the refusal of a pick on a run no provider serves.
const modelPickNoProviderMsg = "This run names a model but uses no model provider, so there is no list to pick it from. Leave the model unset."

// normalizeProviderModels trims each listed id and drops an empty list, so `[]` is stored as no list.
func normalizeProviderModels(mp *types.ModelProvider) {
	for j := range mp.Models {
		mp.Models[j].ID = strings.TrimSpace(mp.Models[j].ID)
	}
	if len(mp.Models) == 0 {
		mp.Models = nil
	}
}

// validateProviderModels is types.ValidProviderModels with the provider named, as every model_providers
// refusal is.
func validateProviderModels(mp types.ModelProvider) error {
	if err := types.ValidProviderModels(mp); err != nil {
		return fmt.Errorf("model_providers: %q: %w", mp.ID, err)
	}
	return nil
}

// modelPickRefusal is the sentence refusing pick on the run's chosen provider p, or "" when the pick
// stands: none made, or one p lists. chosen is false when no provider serves the run.
func modelPickRefusal(pick string, p types.ModelProvider, chosen bool) string {
	switch {
	case pick == "":
		return ""
	case !chosen:
		return modelPickNoProviderMsg
	case len(p.Models) == 0:
		return fmt.Sprintf(modelPickNoListMsg, shownModelPick(pick), cmp.Or(p.Name, p.ID))
	case !p.ListsModel(pick):
		return fmt.Sprintf(modelPickMsg, shownModelPick(pick), cmp.Or(p.Name, p.ID))
	}
	return ""
}

// shownModelPick cuts a client-chosen model string to what a refusal repeats.
func shownModelPick(m string) string {
	const limit = 100
	if len(m) > limit {
		return m[:limit] + "..."
	}
	return m
}

// stepModelPick refuses, at every door, a model pick the run's chosen provider does not list. The
// preview leaves an unpinned provider choice open, and so says nothing about a pick it cannot judge.
func (s *Server) stepModelPick(f *runFold, _ *foldRecorder) bool {
	if isAdoptedRun(*f.req) {
		return true // no model is picked for a pod Wardyn does not start
	}
	pick := strings.TrimSpace(f.req.Model)
	if pick == "" {
		return true
	}
	if f.mode == foldPreview {
		if !f.mpChoice.chosen {
			return true
		}
	}
	if msg := modelPickRefusal(pick, f.mpChoice.provider, f.mpChoice.chosen); msg != "" {
		writeErrorReason(f.w, http.StatusUnprocessableEntity, reasonModelNotListed, msg)
		return false
	}
	return true
}

// providerModelKey is the address the run's proxy keys a key lane's model list by: the lane's upstream,
// or the vendor's own host when the provider sends to it, cut to its scheme, host and port. The proxy
// holds one list per host and port, so two harnesses of one provider on two paths of its host write one
// entry, not two the proxy would refuse as naming one address; a host on two ports stays two.
// One origin is one provider per run, enforced by laneConflict (it compares the bare host, so a port or scheme
// never makes a second provider's lane a distinct one): the maps keyed by this address never hold two providers.
func providerModelKey(l providerKeyLane) string {
	raw := cmp.Or(l.upstream, "https://"+l.vendorHost)
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return raw // the proxy's loader refuses it, as it would the lane's upstream
	}
	port := u.Port()
	if port == "" {
		port = "443"
		if u.Scheme == "http" {
			port = "80"
		}
	}
	return u.Scheme + "://" + net.JoinHostPort(strings.ToLower(u.Hostname()), port)
}

// addProviderModels records a key lane's model list for the run's proxy: a local model's allowlist
// narrowed to the list, any other lane's list under its address. A lane whose provider lists none adds
// nothing, so the proxy holds it to nothing new.
func (d *providerDispatch) addProviderModels(l providerKeyLane) {
	ids := l.provider.ModelIDs()
	if len(ids) == 0 {
		return
	}
	if l.provider.Kind == types.ModelProviderLocalModel {
		if s, ok := d.localModels[l.upstream]; ok {
			s.Models = slices.DeleteFunc(slices.Clone(s.Models), func(m string) bool { return !slices.Contains(ids, m) })
			d.localModels[l.upstream] = s
			d.localAllowlists[l.provider.ID] = slices.Clone(s.Models)
		}
		return
	}
	if d.providerModels == nil {
		d.providerModels = map[string][]string{}
	}
	d.providerModels[providerModelKey(l)] = ids
}

// setupProviderModels is a setup row's models and each served harness's default model on it, both nil
// when the provider lists none.
func setupProviderModels(p types.ModelProvider, harnesses []string) ([]types.ProviderModel, map[string]string) {
	if len(p.Models) == 0 {
		return nil, nil
	}
	defaults := map[string]string{}
	for _, h := range harnesses {
		if m := p.HarnessModel(h); m != "" {
			defaults[h] = m
		}
	}
	return slices.Clone(p.Models), defaults
}
