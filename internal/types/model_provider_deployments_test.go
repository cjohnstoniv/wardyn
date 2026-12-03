// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"
	"testing"
)

func deploymentsProvider(deps []ProviderDeployment, routes ...ProviderDeploymentRoute) ModelProvider {
	return ModelProvider{
		ID: "gw", Kind: ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example/inference",
		Models: []ProviderModel{{ID: "big-1"}, {ID: "small-1"}}, Deployments: deps, DeploymentRoutes: routes,
	}
}

func oneDeployment(id string) []ProviderDeployment {
	return []ProviderDeployment{{ID: id, Model: "big-1"}}
}

func inferRoute(path string) ProviderDeploymentRoute {
	return ProviderDeploymentRoute{Path: path, Shape: "openai_chat"}
}

func TestProviderDeploymentRefusal(t *testing.T) {
	sixtyFour := make([]ProviderDeployment, MaxProviderDeployments)
	for i := range sixtyFour {
		sixtyFour[i] = ProviderDeployment{ID: fmt.Sprintf("dep-%d", i), Model: "big-1"}
	}
	sixtyFive := append(append([]ProviderDeployment{}, sixtyFour...), ProviderDeployment{ID: "dep-x", Model: "big-1"})
	dep := oneDeployment("dep-1")
	other := deploymentsProvider(dep)
	other.Kind = ModelProviderOpenAIAPIKey
	noModels := deploymentsProvider(dep)
	noModels.Models = nil
	withInference := deploymentsProvider(dep, inferRoute("/deployments/{id}/infer"))
	withInference.InferencePaths = []ProviderInferencePath{{Path: "/deployments/{name}/infer", Shape: "openai_chat"}}
	withOtherInference := deploymentsProvider(dep, inferRoute("/deployments/{id}/infer"))
	withOtherInference.InferencePaths = []ProviderInferencePath{{Path: "/deployments/{name}/run", Shape: "openai_chat"}}
	tooManyRoutes := deploymentsProvider(dep, inferRoute("/a/{id}/x"), inferRoute("/b/{id}/x"), inferRoute("/c/{id}/x"), inferRoute("/d/{id}/x"), inferRoute("/e/{id}/x"))

	for _, c := range []struct {
		name string
		p    ModelProvider
		want string // "" = accepted; else a substring of the refusal
	}{
		{"none", deploymentsProvider(nil), ""},
		{"an id", deploymentsProvider(oneDeployment("dep-7f3a9c")), ""},
		{"an id with every byte", deploymentsProvider(oneDeployment("a.b_c~d")), ""},
		{"sixty-four", deploymentsProvider(sixtyFour), ""},
		{"the example routes", deploymentsProvider(dep, inferRoute("/deployments/{id}/infer"), inferRoute("/v2/deployments/{id}/run")), ""},
		{"the id word in a route's literal", deploymentsProvider(dep, inferRoute("/deployments/{id}/infer")), ""},
		{"another kind", other, "deployments applies only to a custom_endpoint provider"},
		{"no models", noModels, "deployments needs models: each deployment maps to a listed model"},
		{"routes without deployments", deploymentsProvider(nil, inferRoute("/deployments/{id}/infer")), "deployment_routes needs deployments: a route admits only a mapped deployment"},
		{"sixty-five", deploymentsProvider(sixtyFive), "deployments: 65 deployments, at most 64"},
		{"an empty id", deploymentsProvider(oneDeployment("")), `deployments[0] id "" is not a deployment id`},
		{"a dot id", deploymentsProvider(oneDeployment(".")), "is not a deployment id"},
		{"a dotdot id", deploymentsProvider(oneDeployment("..")), "is not a deployment id"},
		{"the keyword in any case", deploymentsProvider(oneDeployment("Deployments")), "is not a deployment id"},
		{"engines", deploymentsProvider(oneDeployment("ENGINES")), "is not a deployment id"},
		{"a slash", deploymentsProvider(oneDeployment("a/b")), "is not a deployment id"},
		{"an escape", deploymentsProvider(oneDeployment("a%2Fb")), "is not a deployment id"},
		{"a space", deploymentsProvider(oneDeployment("a b")), "is not a deployment id"},
		{"129 bytes", deploymentsProvider(oneDeployment(strings.Repeat("a", 129))), "is not a deployment id"},
		{"an id twice", deploymentsProvider(append(oneDeployment("dep-1"), ProviderDeployment{ID: "dep-1", Model: "small-1"})), `deployments[1] id "dep-1" is listed twice`},
		{"a model not listed", deploymentsProvider([]ProviderDeployment{{ID: "dep-1", Model: "huge"}}), `deployments[0] "dep-1": model "huge" is not one of models`},
		{"5 routes", tooManyRoutes, "deployment_routes: 5 routes, at most 4"},
		{"a relative route", deploymentsProvider(dep, inferRoute("deployments/{id}/infer")), `deployment_routes[0] "deployments/{id}/infer" the template must start with`},
		{"id last", deploymentsProvider(dep, inferRoute("/deployments/{id}")), "the template must not end with {id}"},
		{"two ids", deploymentsProvider(dep, inferRoute("/a/{id}/{id}/x")), "exactly one {id}"},
		{"no id", deploymentsProvider(dep, inferRoute("/a/b/x")), "exactly one {id}"},
		{"an empty segment", deploymentsProvider(dep, inferRoute("/a//{id}/x")), "empty segment"},
		{"a deployment segment after id", deploymentsProvider(dep, inferRoute("/a/{id}/deployments/x")), `no "deployments" or "engines" segment`},
		{"a spaced placeholder", deploymentsProvider(dep, inferRoute("/a/{ id }/x")), "only literal segments"},
		{"an escaped placeholder", deploymentsProvider(dep, inferRoute("/a/%7Bid%7D/x")), "only literal segments"},
		{"a dot segment", deploymentsProvider(dep, inferRoute("/a/../{id}/x")), "only literal segments"},
		{"a route twice", deploymentsProvider(dep, inferRoute("/a/{id}/x"), inferRoute("/a/{id}/x")), `deployment_routes[1] "/a/{id}/x" is listed twice`},
		{"no shape", deploymentsProvider(dep, ProviderDeploymentRoute{Path: "/a/{id}/x"}), `shape "" is not anthropic_messages`},
		{"an unknown shape", deploymentsProvider(dep, ProviderDeploymentRoute{Path: "/a/{id}/x", Shape: "otel"}), `shape "otel" is not anthropic_messages`},
		{"a route the inference paths hold", withInference, `matches the same paths as inference_paths[0] "/deployments/{name}/infer": declare the route once, in deployment_routes`},
		{"a route beside another inference path", withOtherInference, ""},
		{"overlapping routes", deploymentsProvider(dep, inferRoute("/v1/{id}/infer"), inferRoute("/{id}/dep-2/infer")), "can match the same path: a path must pick one deployment"},
		{"overlapping routes, the other order", deploymentsProvider(dep, inferRoute("/{id}/dep-2/infer"), inferRoute("/v1/{id}/infer")), "can match the same path: a path must pick one deployment"},
		{"routes that cannot overlap", deploymentsProvider(dep, inferRoute("/v1/{id}/infer"), inferRoute("/{id}/dep-2/run")), ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := ProviderDeploymentRefusal(c.p)
			switch {
			case c.want == "" && err != nil:
				t.Fatalf("refused: %v", err)
			case c.want != "" && (err == nil || !strings.Contains(err.Error(), c.want)):
				t.Fatalf("err = %v, want it to contain %q", err, c.want)
			}
		})
	}
}

func TestDeploymentRoutesOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/v1/{id}/infer", "/{id}/dep-2/infer", true},
		{"/a/{id}/b/x", "/a/b/{id}/x", true},
		{"/a/{id}/b", "/a/{id}/b/c", false},
		{"/a/{id}/b", "/c/{id}/b", false},
		{"/v1/{id}/infer", "/{id}/dep-2/run", false},
	} {
		if got := DeploymentRoutesOverlap(c.a, c.b); got != c.want {
			t.Errorf("DeploymentRoutesOverlap(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
		if got := DeploymentRoutesOverlap(c.b, c.a); got != c.want {
			t.Errorf("DeploymentRoutesOverlap(%q, %q) = %v, want %v", c.b, c.a, got, c.want)
		}
	}
}

// A template may name a deployment only by the placeholder: a deployments or engines segment, in any case, must be
// directly followed by {id}. A gateway template with an unprefixed placeholder is kept.
func TestDeploymentRouteShapeRefusal_SelectorsOnlyAtThePlaceholder(t *testing.T) {
	for _, tc := range []struct {
		route string
		bad   bool
	}{
		{"/v1/deployments/{id}/infer", false},
		{"/v1/Engines/{id}/infer", false},
		{"/v1/{id}/infer", false},
		{"/v1/deployments/other/{id}/infer", true},
		{"/v1/engines/other/{id}/infer", true},
		{"/v1/DEPLOYMENTS/other/{id}/infer", true},
		{"/deployments/{id}/engines/infer", true},
		{"/v1/{id}/deployments/other/infer", true},
		{"/v1/deployments/{id}/{id}/infer", true},
	} {
		if got := DeploymentRouteShapeRefusal(tc.route); (got != "") != tc.bad {
			t.Errorf("%q: refusal %q, want refused = %v", tc.route, got, tc.bad)
		}
	}
	if !DeploymentSelectorsOnly([]string{"v1", "deployments", "dep-1", "infer"}, 2) || DeploymentSelectorsOnly([]string{"v1", "deployments", "x", "dep-1", "infer"}, 3) {
		t.Error("DeploymentSelectorsOnly misjudged a path")
	}
}
