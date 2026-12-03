// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"strings"
	"testing"
)

func TestValidProviderModels(t *testing.T) {
	endpoint := func(models []ProviderModel, hs ...ProviderHarness) ModelProvider {
		return ModelProvider{ID: "gw", Kind: ModelProviderCustomEndpoint, Models: models, Harnesses: hs}
	}
	listed := []ProviderModel{{ID: "big-1"}, {ID: "small-1", ContextWindow: 200000}}
	h := ProviderHarness{Harness: "claude-code", Model: "big-1", FastModel: "small-1"}
	local := ModelProvider{ID: "lm", Kind: ModelProviderLocalModel, Local: &LocalModelSettings{Models: []string{"qwen3:8b"}},
		Harnesses: []ProviderHarness{{Harness: "claude-code", Model: "qwen3:8b"}}}
	cases := []struct {
		name string
		p    ModelProvider
		want string // "" is valid; else a substring of the error
	}{
		{"no list", endpoint(nil, ProviderHarness{Harness: "claude-code"}), ""},
		{"listed default and fast model", endpoint(listed, h), ""},
		{"api key kind", ModelProvider{Kind: ModelProviderAnthropicAPIKey, Models: listed, Harnesses: []ProviderHarness{h}}, ""},
		{"bedrock cannot list", ModelProvider{Kind: ModelProviderBedrockBearer, Models: listed, Harnesses: []ProviderHarness{h}}, "applies only to"},
		{"azure cannot list", ModelProvider{Kind: ModelProviderAzureFoundry, Models: listed}, "applies only to"},
		{"empty id", endpoint([]ProviderModel{{ID: ""}}, h), "is not a model id"},
		{"space in id", endpoint([]ProviderModel{{ID: "big 1"}}, h), "is not a model id"},
		{"too long id", endpoint([]ProviderModel{{ID: strings.Repeat("m", 257)}}, h), "is not a model id"},
		{"listed twice", endpoint([]ProviderModel{{ID: "big-1"}, {ID: "big-1"}}, h), `lists "big-1" twice`},
		{"negative context window", endpoint([]ProviderModel{{ID: "big-1", ContextWindow: -1}, {ID: "small-1"}}, h), "context_window"},
		{"huge context window", endpoint([]ProviderModel{{ID: "big-1", ContextWindow: MaxProviderContextWindow + 1}, {ID: "small-1"}}, h), "context_window"},
		{"default not listed", endpoint([]ProviderModel{{ID: "small-1"}}, h), `model "big-1" is not on models`},
		{"no default", endpoint(listed, ProviderHarness{Harness: "claude-code"}), "model is required when models is set"},
		{"fast model not listed", endpoint([]ProviderModel{{ID: "big-1"}}, h), `fast_model "small-1" is not on models`},
		{"local listed", func() ModelProvider { p := local; p.Models = []ProviderModel{{ID: "qwen3:8b"}}; return p }(), ""},
		{"local cloud tag", func() ModelProvider { p := local; p.Models = []ProviderModel{{ID: "qwen3:cloud"}}; return p }(), "no cloud tag"},
		{"local not on local.models", func() ModelProvider {
			p := local
			p.Models = []ProviderModel{{ID: "qwen3:8b"}, {ID: "llama3"}}
			return p
		}(), "must also be on local.models"},
	}
	for _, c := range cases {
		err := ValidProviderModels(c.p)
		switch {
		case c.want == "" && err != nil:
			t.Errorf("%s: %v", c.name, err)
		case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
			t.Errorf("%s: got %v, want an error with %q", c.name, err, c.want)
		}
	}
	many := make([]ProviderModel, MaxProviderModels+1)
	for i := range many {
		many[i] = ProviderModel{ID: "m" + strings.Repeat("x", i)}
	}
	if err := ValidProviderModels(endpoint(many)); err == nil || !strings.Contains(err.Error(), "at most") {
		t.Errorf("a list past the bound: %v", err)
	}
}

func TestWithModelPickCopiesTheHarnesses(t *testing.T) {
	p := ModelProvider{Harnesses: []ProviderHarness{{Harness: "claude-code", Model: "big-1"}, {Harness: "codex-cli", Model: "o-1"}}}
	got := p.WithModelPick("claude-code", "small-1")
	if got.HarnessModel("claude-code") != "small-1" || got.HarnessModel("codex-cli") != "o-1" {
		t.Errorf("picked provider harnesses = %+v", got.Harnesses)
	}
	if p.HarnessModel("claude-code") != "big-1" {
		t.Errorf("the stored record changed: %+v", p.Harnesses)
	}
	if same := p.WithModelPick("claude-code", ""); same.HarnessModel("claude-code") != "big-1" {
		t.Errorf("an empty pick changed the model: %+v", same.Harnesses)
	}
	if same := p.WithModelPick("other", "x"); len(same.Harnesses) != 2 || same.HarnessModel("other") != "" {
		t.Errorf("a pick for a harness not served changed the record: %+v", same.Harnesses)
	}
}

func TestModelIDsAndListsModel(t *testing.T) {
	p := ModelProvider{Models: []ProviderModel{{ID: "a"}, {ID: "b", ContextWindow: 10}}}
	if ids := p.ModelIDs(); len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Errorf("ModelIDs = %v", ids)
	}
	if !p.ListsModel("b") || p.ListsModel("c") {
		t.Error("ListsModel")
	}
	if (ModelProvider{}).ModelIDs() != nil {
		t.Error("no list should give nil ids")
	}
}
