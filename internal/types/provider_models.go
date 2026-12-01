// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"regexp"
	"slices"
)

// ProviderModel is one model a provider lists (ModelProvider.Models): its id, exactly as the provider
// names it, and optionally its context window in tokens. The context window is shown to people; no
// harness setting carries it, so Wardyn does not pass it to the run.
type ProviderModel struct {
	ID            string `json:"id"`
	ContextWindow int    `json:"context_window,omitempty"`
}

// The bounds of ModelProvider.Models.
const (
	MaxProviderModels        = 64
	MaxProviderContextWindow = 10_000_000
)

// providerModelIDPattern is the form of a listed model id, the same as a harness entry's model.
var providerModelIDPattern = regexp.MustCompile(`^[A-Za-z0-9._:/@+\[\]-]{1,256}$`)

// ListsModels reports whether a provider of kind k may list its models: the kinds whose model calls go
// through the run's proxy on a key lane, where the proxy reads the model from the request body.
func (k ModelProviderKind) ListsModels() bool {
	switch k {
	case ModelProviderAnthropicAPIKey, ModelProviderOpenAIAPIKey, ModelProviderCustomEndpoint, ModelProviderLocalModel:
		return true
	}
	return false
}

// ModelIDs is the ids p lists, in order; nil when p lists none.
func (p ModelProvider) ModelIDs() []string {
	if len(p.Models) == 0 {
		return nil
	}
	out := make([]string, len(p.Models))
	for i, m := range p.Models {
		out[i] = m.ID
	}
	return out
}

// ListsModel reports whether id is on p's list.
func (p ModelProvider) ListsModel(id string) bool {
	return slices.ContainsFunc(p.Models, func(m ProviderModel) bool { return m.ID == id })
}

// HarnessModel is the model harness uses on p when a run picks none; "" when p does not serve harness or
// leaves the model to the harness.
func (p ModelProvider) HarnessModel(harness string) string {
	i := slices.IndexFunc(p.Harnesses, func(h ProviderHarness) bool { return h.Harness == harness })
	if i < 0 {
		return ""
	}
	return p.Harnesses[i].Model
}

// WithModelPick is p with harness's model set to pick, for one run. p is returned unchanged when pick is
// empty or p does not serve harness. The harness list is copied, so the stored record is never changed.
func (p ModelProvider) WithModelPick(harness, pick string) ModelProvider {
	i := slices.IndexFunc(p.Harnesses, func(h ProviderHarness) bool { return h.Harness == harness })
	if pick == "" || i < 0 {
		return p
	}
	p.Harnesses = slices.Clone(p.Harnesses)
	p.Harnesses[i].Model = pick
	return p
}

// ValidProviderModels refuses a model list p may not carry: one on a kind that cannot list models, past
// MaxProviderModels, with an id that is not a model id or is listed twice, a context window out of range,
// a local model's id that no run may name or that local.models does not list, or a harness whose model
// or fast model is not on the list. An empty list is valid and means no list. The message names the
// field but not the provider; the caller adds it.
func ValidProviderModels(p ModelProvider) error {
	if len(p.Models) == 0 {
		return nil
	}
	if !p.Kind.ListsModels() {
		return fmt.Errorf("models applies only to anthropic_api_key, openai_api_key, custom_endpoint and local_model providers, not %s", p.Kind)
	}
	if len(p.Models) > MaxProviderModels {
		return fmt.Errorf("models may list at most %d models", MaxProviderModels)
	}
	seen := make(map[string]bool, len(p.Models))
	for _, m := range p.Models {
		switch {
		case !providerModelIDPattern.MatchString(m.ID):
			return fmt.Errorf("models: %q is not a model id — letters, digits and ._:/@+[]- , 1 to 256 characters", m.ID)
		case seen[m.ID]:
			return fmt.Errorf("models lists %q twice", m.ID)
		case m.ContextWindow < 0 || m.ContextWindow > MaxProviderContextWindow:
			return fmt.Errorf("models: %q: context_window must be between 0 (not set) and %d", m.ID, MaxProviderContextWindow)
		case p.Kind == ModelProviderLocalModel && LocalModelNameRefused(m.ID):
			return fmt.Errorf("models: %q is not a model name a run may use — no \"/\" (a registry or namespace) and no cloud tag", m.ID)
		case p.Kind == ModelProviderLocalModel && (p.Local == nil || !slices.Contains(p.Local.Models, m.ID)):
			return fmt.Errorf("models: %q must also be on local.models", m.ID)
		}
		seen[m.ID] = true
	}
	for _, h := range p.Harnesses {
		switch {
		case h.Model == "":
			return fmt.Errorf("%s: model is required when models is set — the model a run uses when it picks none, one of models", h.Harness)
		case !seen[h.Model]:
			return fmt.Errorf("%s: model %q is not on models — the default must be one of the listed models", h.Harness, h.Model)
		case h.FastModel != "" && !seen[h.FastModel]:
			return fmt.Errorf("%s: fast_model %q is not on models — the small model must be one of the listed models", h.Harness, h.FastModel)
		}
	}
	return nil
}
