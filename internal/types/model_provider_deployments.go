// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// The bounds of ModelProvider.Deployments and ModelProvider.DeploymentRoutes.
const (
	MaxProviderDeployments      = 64
	MaxProviderDeploymentRoutes = 4
)

// ProviderDeployment maps one gateway deployment id to the listed model that deployment serves.
type ProviderDeployment struct {
	ID    string `json:"id"`
	Model string `json:"model"`
}

// ProviderDeploymentRoute is one of a gateway's own inference operations that names a deployment: Path, an
// absolute template with one {id} segment (always a POST), and Shape, the usage dialect its answer is metered in
// (one of InferencePathShapes).
type ProviderDeploymentRoute struct {
	Path  string `json:"path"`
	Shape string `json:"shape"`
}

// deploymentIDPattern is the form of a deployment id: bytes a path carries without escaping.
var deploymentIDPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{1,128}$`)

// deploymentRouteLiteral is the form of a literal segment of a deployment route.
var deploymentRouteLiteral = regexp.MustCompile(`^[A-Za-z0-9._~-]+$`)

// deploymentRouteID is the placeholder segment of a deployment route.
const deploymentRouteID = "{id}"

// namesDeployment reports whether seg is the keyword a path uses to name a deployment, in any case.
func namesDeployment(seg string) bool {
	return strings.EqualFold(seg, "deployments") || strings.EqualFold(seg, "engines")
}

// ValidProviderDeploymentID reports whether id may be a deployment id: letters, digits and ._~- only, 1 to 128
// bytes, not "." or "..", and not the word deployments or engines in any case (the keywords a path names a
// deployment by).
func ValidProviderDeploymentID(id string) bool {
	return deploymentIDPattern.MatchString(id) && id != "." && id != ".." && !namesDeployment(id)
}

// DeploymentRouteShapeRefusal is why route cannot be a deployment route's template, or "": an absolute path of
// at most 256 bytes with no empty segment, exactly one {id} segment that is not the last, every other segment a
// literal of letters, digits and ._~- (not "." or ".."), and no deployments or engines segment after {id}.
func DeploymentRouteShapeRefusal(route string) string {
	switch {
	case !strings.HasPrefix(route, "/"):
		return "the template must start with `/`"
	case len(route) > 256:
		return "the template must be at most 256 bytes"
	}
	segs := strings.Split(route[1:], "/")
	if slices.Contains(segs, "") {
		return "the template must not have an empty segment"
	}
	idAt := -1
	for i, s := range segs {
		switch {
		case s == deploymentRouteID:
			if idAt >= 0 {
				return "the template must have exactly one {id} segment"
			}
			idAt = i
		case !deploymentRouteLiteral.MatchString(s) || s == "." || s == "..":
			return "the template must have only literal segments of letters, digits and ._~- besides one whole {id} segment"
		case idAt >= 0 && namesDeployment(s):
			return `the template must not name another deployment after {id}: no "deployments" or "engines" segment`
		case namesDeployment(s) && (i+1 == len(segs) || segs[i+1] != deploymentRouteID):
			return `the template must not name a deployment other than {id}: a "deployments" or "engines" segment must be directly followed by {id}`
		}
	}
	switch {
	case idAt < 0:
		return "the template must have exactly one {id} segment"
	case idAt == len(segs)-1:
		return "the template must not end with {id}: the segment after it names the operation"
	}
	return ""
}

// DeploymentSelectorsOnly reports whether every deployments or engines segment of segs, in any case, is directly
// followed by the segment at idAt, the one a deployment route binds to its deployment id. A path that names a
// second deployment is not a call to the mapped one. segs is a path or a template split on "/".
func DeploymentSelectorsOnly(segs []string, idAt int) bool {
	for i := 0; i+1 < len(segs); i++ {
		if namesDeployment(segs[i]) && i+1 != idAt {
			return false
		}
	}
	return true
}

// DeploymentRoutesOverlap reports whether two deployment route templates can match one request path: the same
// segment count, and equal bytes at every position where neither segment is {id}. Templates with {id} in the same
// position that are otherwise equal are duplicates; any other overlap puts {id} in different positions over equal
// literals.
func DeploymentRoutesOverlap(a, b string) bool {
	as, bs := strings.Split(a, "/"), strings.Split(b, "/")
	if len(as) != len(bs) {
		return false
	}
	for k := range as {
		if as[k] != deploymentRouteID && bs[k] != deploymentRouteID && as[k] != bs[k] {
			return false
		}
	}
	return true
}

// ProviderDeploymentRefusal is why a provider's deployments and deployment_routes cannot be stored, or nil.
// Only a custom_endpoint that lists models maps deployments (each to one of them), and a route needs
// deployments to admit anything. The proxy's own rules for a route (DeploymentRouteRefusal) and the credential
// path are the control plane's to check.
func ProviderDeploymentRefusal(p ModelProvider) error {
	if len(p.Deployments) == 0 && len(p.DeploymentRoutes) == 0 {
		return nil
	}
	switch {
	case p.Kind != ModelProviderCustomEndpoint:
		return fmt.Errorf("deployments applies only to a custom_endpoint provider")
	case len(p.Models) == 0:
		return fmt.Errorf("deployments needs models: each deployment maps to a listed model")
	case len(p.Deployments) == 0:
		return fmt.Errorf("deployment_routes needs deployments: a route admits only a mapped deployment")
	case len(p.Deployments) > MaxProviderDeployments:
		return fmt.Errorf("deployments: %d deployments, at most %d", len(p.Deployments), MaxProviderDeployments)
	}
	seen := map[string]bool{}
	for i, d := range p.Deployments {
		switch {
		case !ValidProviderDeploymentID(d.ID):
			return fmt.Errorf("deployments[%d] id %q is not a deployment id: letters, digits and ._~- only, 1 to 128 characters, not \".\", \"..\", \"deployments\" or \"engines\"", i, d.ID)
		case seen[d.ID]:
			return fmt.Errorf("deployments[%d] id %q is listed twice", i, d.ID)
		case !p.ListsModel(d.Model):
			return fmt.Errorf("deployments[%d] %q: model %q is not one of models", i, d.ID, d.Model)
		}
		seen[d.ID] = true
	}
	if len(p.DeploymentRoutes) > MaxProviderDeploymentRoutes {
		return fmt.Errorf("deployment_routes: %d routes, at most %d", len(p.DeploymentRoutes), MaxProviderDeploymentRoutes)
	}
	for i, r := range p.DeploymentRoutes {
		switch {
		case DeploymentRouteShapeRefusal(r.Path) != "":
			return fmt.Errorf("deployment_routes[%d] %q %s", i, r.Path, DeploymentRouteShapeRefusal(r.Path))
		case slices.ContainsFunc(p.DeploymentRoutes[:i], func(o ProviderDeploymentRoute) bool { return o.Path == r.Path }):
			return fmt.Errorf("deployment_routes[%d] %q is listed twice", i, r.Path)
		case !slices.Contains(InferencePathShapes, r.Shape):
			return fmt.Errorf("deployment_routes[%d] %q: shape %q is not anthropic_messages, openai_chat, openai_responses or ollama", i, r.Path, r.Shape)
		}
		for j, ip := range p.InferencePaths {
			if inferencePathsOverlap(r.Path, ip.Path) {
				return fmt.Errorf("deployment_routes[%d] %q matches the same paths as inference_paths[%d] %q: declare the route once, in deployment_routes", i, r.Path, j, ip.Path)
			}
		}
	}
	for i, r := range p.DeploymentRoutes {
		for j, o := range p.DeploymentRoutes[:i] {
			if DeploymentRoutesOverlap(r.Path, o.Path) {
				return fmt.Errorf("deployment_routes[%d] %q and deployment_routes[%d] %q can match the same path: a path must pick one deployment", i, r.Path, j, o.Path)
			}
		}
	}
	return nil
}

// DeploymentRouteOverlapsInference reports whether a deployment route and an inference_paths entry can match one
// request path: {id} counts as a {name}, as inference_paths' own overlap rule reads any placeholder.
func DeploymentRouteOverlapsInference(route, inferencePath string) bool {
	return inferencePathsOverlap(route, inferencePath)
}
