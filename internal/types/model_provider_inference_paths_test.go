// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/modelusage"
)

func pathsProvider(base string, paths ...ProviderInferencePath) ModelProvider {
	return ModelProvider{ID: "gw", Kind: ModelProviderCustomEndpoint, BaseURL: base, InferencePaths: paths}
}

func anthropicPath(path string) ProviderInferencePath {
	return ProviderInferencePath{Path: path, Shape: "anthropic_messages"}
}

func TestProviderInferencePathRefusal(t *testing.T) {
	sixteen := make([]ProviderInferencePath, MaxProviderInferencePaths)
	for i := range sixteen {
		sixteen[i] = anthropicPath(fmt.Sprintf("/p%d/infer", i))
	}
	seventeen := append(slicesClone(sixteen), anthropicPath("/p99/infer"))
	const gw = "https://gw.corp.example/inference"
	for _, c := range []struct {
		name string
		p    ModelProvider
		want string // "" = accepted; else a substring of the refusal
	}{
		{"none", pathsProvider(gw), ""},
		{"the example", pathsProvider(gw, anthropicPath("/inference/deployments/{deployment}/infer")), ""},
		{"a placeholder mid-path", pathsProvider(gw, anthropicPath("/a/{x}/b/{y_z}/infer")), ""},
		{"every shape", pathsProvider(gw, ProviderInferencePath{"/a/infer", "openai_chat"}, ProviderInferencePath{"/b/infer", "openai_responses"}, ProviderInferencePath{"/c/infer", "ollama"}), ""},
		{"sixteen", pathsProvider(gw, sixteen...), ""},
		{"another kind with a base_url", ModelProvider{Kind: ModelProviderAnthropicAPIKey, BaseURL: "https://gw.test/x", InferencePaths: []ProviderInferencePath{anthropicPath("/a/infer")}}, ""},
		{"no base_url", pathsProvider("", anthropicPath("/a/infer")), "inference_paths needs base_url: each path is on its host"},
		{"seventeen", pathsProvider(gw, seventeen...), "inference_paths: 17 paths, at most 16"},
		{"no leading slash", pathsProvider(gw, anthropicPath("inference/x")), `inference_paths[0] "inference/x" must be a path below "/", starting with "/"`},
		{"placeholder last", pathsProvider(gw, anthropicPath("/a/{x}")), `inference_paths[0] "/a/{x}": the last segment must be a literal, not {name}`},
		{"upper-case name", pathsProvider(gw, anthropicPath("/a/{X}/b")), `inference_paths[0] "/a/{X}/b": a {name} segment must be the whole segment, name of a-z and _ (1-32)`},
		{"placeholder inside a word", pathsProvider(gw, anthropicPath("/a/x{y}/b")), `inference_paths[0] "/a/x{y}/b": a {name} segment must be the whole segment, name of a-z and _ (1-32)`},
		{"empty name", pathsProvider(gw, anthropicPath("/a/{}/b")), "a {name} segment must be the whole segment"},
		{"name of 33", pathsProvider(gw, anthropicPath("/a/{"+strings.Repeat("a", 33)+"}/b")), "a {name} segment must be the whole segment"},
		{"name of 32", pathsProvider(gw, anthropicPath("/a/{"+strings.Repeat("a", 32)+"}/b")), ""},
		{"dot dot", pathsProvider(gw, anthropicPath("/a/../b")), `inference_paths[0] "/a/../b" must be a clean path`},
		{"query", pathsProvider(gw, anthropicPath("/a/b?x=1")), "must be a plain path"},
		{"escape", pathsProvider(gw, anthropicPath("/a/%2F/b")), "must be a plain path"},
		{"trailing slash", pathsProvider(gw, anthropicPath("/a/b/")), "must be a clean path"},
		{"shape outside the four", pathsProvider(gw, ProviderInferencePath{"/a/infer", "bedrock_invoke"}), `inference_paths[0] shape "bedrock_invoke" is not one of anthropic_messages, openai_chat, openai_responses, ollama`},
		{"no shape", pathsProvider(gw, ProviderInferencePath{Path: "/a/infer"}), `shape "" is not one of`},
		{"overlap", pathsProvider(gw, anthropicPath("/a/{x}/infer"), anthropicPath("/a/b/infer")), `inference_paths[1] "/a/b/infer" matches the same paths as inference_paths[0] "/a/{x}/infer"`},
		{"overlap of two placeholders", pathsProvider(gw, anthropicPath("/a/{x}/infer"), anthropicPath("/{y}/b/infer")), "matches the same paths as"},
		{"duplicate", pathsProvider(gw, anthropicPath("/a/infer"), anthropicPath("/a/infer")), "matches the same paths as"},
		{"different lengths", pathsProvider(gw, anthropicPath("/a/{x}/infer"), anthropicPath("/a/b/c/infer")), ""},
		{"disjoint literals", pathsProvider(gw, anthropicPath("/a/{x}/infer"), anthropicPath("/a/{x}/predict")), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := ProviderInferencePathRefusal(c.p)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want one containing %q", err, c.want)
			}
		})
	}
}

func slicesClone(in []ProviderInferencePath) []ProviderInferencePath {
	return append([]ProviderInferencePath(nil), in...)
}

// types must not import modelusage, so the declared shape names are written twice; this keeps them equal.
func TestInferencePathShapesMatchModelusage(t *testing.T) {
	want := []string{
		string(modelusage.ShapeAnthropicMessages), string(modelusage.ShapeOpenAIChat),
		string(modelusage.ShapeOpenAIResponses), string(modelusage.ShapeOllama),
	}
	if fmt.Sprint(InferencePathShapes) != fmt.Sprint(want) {
		t.Fatalf("InferencePathShapes = %v, want %v", InferencePathShapes, want)
	}
}
