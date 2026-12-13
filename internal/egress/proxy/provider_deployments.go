// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// A custom_endpoint provider that lists models may map its gateway's deployment ids to listed models and declare
// the gateway's own inference operations that name a deployment (types.ProviderDeployment,
// types.ProviderDeploymentRoute). A request that names a deployment is admitted in exactly two forms, and held to
// the model its entry maps it to: a POST whose whole path matches a declared route, and a known model route whose
// path names one mapped deployment. Nothing is exempt from the model check, and the run's allowed_models holds the
// mapped model too. resolveDeployment resolves the request once, before both gates.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The sentences a refusal about a deployment carries.
const (
	// deploymentNotMapped: %q the id, %s the list's name.
	deploymentNotMapped = "deployment %q is not one the model provider maps to a listed model, so this request cannot be checked against %s"
	// deploymentModelNotListed: %q the id, %q the mapped model, %s the list's name.
	deploymentModelNotListed = "deployment %q serves model %q, which is not on %s"
	// deploymentPathRefusalFor starts the sentence of a path that names a deployment the map cannot be read against.
	deploymentPathRefusalFor = "a deployment path must name one deployment, spelled without percent escapes, to be checked against "
	// deploymentBodyModelMalformed is the sentence of a body whose model field is present but not a non-empty string.
	deploymentBodyModelMalformed = "the request body's model must be a non-empty string"
	// deploymentRouteAmbiguousFor starts the sentence of a path more than one deployment route matches.
	deploymentRouteAmbiguousFor = "this path matches more than one of the model provider's deployment routes, so it cannot be checked against "
	// deploymentQuerySelectorFor starts the sentence of a deployment request whose query names a deployment or a model.
	deploymentQuerySelectorFor = "a deployment request's query must not name a deployment or a model, so it cannot be checked against "
	// deploymentRouteBuiltin is the sentence of a route the gate already reads as a model or batch route.
	deploymentRouteBuiltin = "is a model or batch route the gate already reads, for some deployment id; list only the gateway's own operations"
)

// ProviderDeploymentsConfig is one provider address's deployment map and routes.
type ProviderDeploymentsConfig struct {
	Map    map[string]string       `json:"map"`
	Routes []DeploymentRouteConfig `json:"routes,omitempty"`
}

// DeploymentRouteConfig is one declared deployment route: the template and its answer's usage shape.
type DeploymentRouteConfig struct {
	Path  string `json:"path"`
	Shape string `json:"shape"`
}

// compiledRoute is one declared route split on "/": the literal segments, the position of {id}, and its shape.
type compiledRoute struct {
	segs  []string // segs[idAt] is "{id}"
	idAt  int
	shape modelusage.Shape
}

// deploymentSet is one provider address's deployments compiled: the ids' models and its routes.
type deploymentSet struct {
	models map[string]string
	routes []compiledRoute
}

// compileProviderDeployments keys each provider's set by its address's host and port, as compileProviderModels
// does. An entry that does not parse is dropped (Config.validateProviderDeployments refuses it at load); so is a
// route whose template is not one {id} segment among literals.
func compileProviderDeployments(in map[string]ProviderDeploymentsConfig) map[string]deploymentSet {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]deploymentSet, len(in))
	for raw, cfg := range in {
		key, _, ok := localModelURLKey(raw)
		if !ok {
			continue
		}
		set := deploymentSet{models: cfg.Map}
		for _, rt := range cfg.Routes {
			segs := strings.Split(strings.TrimPrefix(rt.Path, "/"), "/")
			if at := slices.Index(segs, "{id}"); at >= 0 {
				set.routes = append(set.routes, compiledRoute{segs: segs, idAt: at, shape: modelusage.Shape(rt.Shape)})
			}
		}
		out[key] = set
	}
	return out
}

// deploymentModelKey holds the model a resolved deployment maps to on its request's context, for the usage row.
type deploymentModelKey struct{}

// holdDeploymentModel records the mapped model on r, as holdChargedBody records the body.
func holdDeploymentModel(r *http.Request, model string) {
	*r = *r.WithContext(context.WithValue(r.Context(), deploymentModelKey{}, model))
}

// deploymentModelOf is the model a resolved deployment maps r to, or "".
func deploymentModelOf(r *http.Request) string {
	m, _ := r.Context().Value(deploymentModelKey{}).(string)
	return m
}

// builtinPatterns are the whole-segment suffixes hostedCheck reads as a model or batch route with both vendors on,
// built from the route slices themselves so a route added there is covered. "*" is any one segment
// (openaiBatchRequest's upload id).
func builtinPatterns() [][]string {
	var out [][]string
	for _, routes := range [][]string{anthropicModelRoutes, openaiModelRoutes, anthropicBatchRoutes, openaiBatchRoutes} {
		for _, route := range routes {
			out = append(out, strings.Split(route, "/"))
		}
	}
	return append(out, []string{"uploads", "*", "parts"}, []string{"uploads", "*", "complete"})
}

// templateCompatible reports whether template segs can match a path that ends in pattern: aligned on the last
// segments, every pair is equal, or the template's is {id} (which takes any literal), or the pattern's is "*".
func templateCompatible(segs, pattern []string) bool {
	if len(segs) < len(pattern) {
		return false
	}
	tail := segs[len(segs)-len(pattern):]
	for i, want := range pattern {
		if tail[i] != want && tail[i] != "{id}" && want != "*" {
			return false
		}
	}
	return true
}

// DeploymentRouteRefusal is why route cannot be a deployment route, or nil: a template that breaks the rules of
// types.DeploymentRouteShapeRefusal, or one compatible with a route the gate already reads as a model or batch
// route, for some deployment id. The message starts at the verb, so a caller prefixes what names the route.
func DeploymentRouteRefusal(route string) error {
	if why := types.DeploymentRouteShapeRefusal(route); why != "" {
		return errors.New(why)
	}
	segs := strings.Split(strings.TrimPrefix(route, "/"), "/")
	for _, pattern := range builtinPatterns() {
		if templateCompatible(segs, pattern) {
			return errors.New(deploymentRouteBuiltin)
		}
	}
	return nil
}

// builtinModelRoute reports whether the cleaned path is one hostedCheck reads as a model or batch route with both
// vendors on: the same set as builtinPatterns, as a predicate over a concrete path.
func builtinModelRoute(cleaned string) bool {
	path := strings.TrimPrefix(cleaned, "/")
	return routeCarriesModel(path, anthropicModelRoutes) || routeCarriesModel(path, openaiModelRoutes) ||
		routeCarriesModel(path, anthropicBatchRoutes) || openaiBatchRequest(path)
}

// matchDeploymentRoute is the one matcher of a declared route: the routes whose template the cleaned path matches
// segment for segment (literals byte-exact, {id} one segment, no deployments or engines segment naming anything but
// the {id} slot), and the id in the first one's {id} slot. A path
// builtinModelRoute reads as built-in matches nothing, so a built-in path is never a declared route even when
// validation was skipped.
func matchDeploymentRoute(set deploymentSet, cleaned string) (routes []compiledRoute, id string) {
	if len(set.routes) == 0 || builtinModelRoute(cleaned) {
		return nil, ""
	}
	segs := strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
	for _, rt := range set.routes {
		if len(rt.segs) != len(segs) {
			continue
		}
		hit := types.DeploymentSelectorsOnly(segs, rt.idAt)
		for i, want := range rt.segs {
			if i != rt.idAt && want != segs[i] {
				hit = false
				break
			}
		}
		if hit {
			if len(routes) == 0 {
				id = segs[rt.idAt]
			}
			routes = append(routes, rt)
		}
	}
	return routes, id
}

// deploymentRouteUsage is the shape and mapped model of the declared route a POST to host:port at upstreamPath
// matches, with a mapped id, or false. It reads only the path and the config, never the body, so it is a pure
// function of the meter's admission inputs.
func (p *Proxy) deploymentRouteUsage(r *http.Request, host string, port int, upstreamPath string) (modelusage.Shape, string, bool) {
	set, ok := p.providerDeployments[p.providerAddr(host, port)]
	if !ok || len(set.routes) == 0 || r.URL == nil || r.URL.RawPath != "" {
		return "", "", false
	}
	cleaned, ok := cleanModelPath(upstreamPath, false)
	if !ok {
		return "", "", false
	}
	routes, id := matchDeploymentRoute(set, cleaned)
	if len(routes) != 1 || queryNamesSelector(r.URL.RawQuery) {
		return "", "", false
	}
	model, ok := set.models[id]
	return routes[0].shape, model, ok
}

// queryNamesSelector reports whether a query string carries a parameter that selects a deployment or a model, by
// name in any case: deployment, deployments, engine, model or model_id. A query that cannot be parsed is refused too.
// Other parameters, such as api-version, are left alone.
func queryNamesSelector(rawQuery string) bool {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return true
	}
	for name := range q {
		switch strings.ToLower(name) {
		case "deployment", "deployments", "engine", "model", "model_id":
			return true
		}
	}
	return false
}

// deployment is a request's resolved deployment: id and the model its entry maps it to, and the string model
// its body names, if any. Zero when the request names no deployment the map governs.
type deployment struct{ id, model, bodyModel string }

// bedrockShaped reports whether host is read as a Bedrock host by the gates.
func (p *Proxy) bedrockShaped(host string) bool {
	_, routed := p.bedrockRoute(hostKey(host))
	return routed || isBedrockHost(hostKey(host))
}

// bodyModelField reads the model a JSON object body names, with its presence tracked: present is true when a
// top-level key folds to "model", whatever its value; model is set only when the key is spelled "model" and its
// value is a JSON string. A body that is not one JSON object, or that names a key twice (case-folded), is err.
func bodyModelField(body []byte) (model string, present bool, err error) {
	fields, err := objectFields(body, 0)
	if err != nil {
		return "", false, err
	}
	for _, f := range fields {
		if !strings.EqualFold(f.key, "model") {
			continue
		}
		if f.key != "model" { // a decoder that matches case-insensitively would read it as the model
			return "", true, nil
		}
		raw := body[f.start:f.end]
		if len(raw) > 0 && raw[0] == '"' && json.Unmarshal(raw, &model) == nil {
			return model, true, nil
		}
		return "", true, nil
	}
	return "", false, nil
}

// resolveDeployment resolves, once and before both model gates, the deployment r names on a provider address with
// a map: refused is true when it answered. The release is the charge of the body it held. A request that names
// no deployment the map governs resolves to the zero deployment, and the gates judge it as before.
func (p *Proxy) resolveDeployment(w http.ResponseWriter, r *http.Request, host string, port int, rest string) (dep deployment, release func(), refused bool) {
	set, ok := p.providerDeployments[p.providerAddr(host, port)]
	if !ok || bodiless(r.Method) || p.bedrockShaped(host) {
		return deployment{}, noopRelease, false
	}
	cleaned, ok := cleanModelPath(rest, false)
	if !ok {
		return deployment{}, noopRelease, false
	}
	refuse := func(status int, reason, cause string) (deployment, func(), bool) {
		p.refuseModelLimit(w, r, host, port, status, ruleSourceProviderModels, reason, cause)
		return deployment{}, noopRelease, true
	}
	var id string
	switch p.hostedCheck(r, host, cleaned) {
	case checkBodyModel: // a known model route: it may name a deployment in its path
		segs := pathModelSegments(cleaned)
		if len(segs) == 0 {
			return deployment{}, noopRelease, false
		}
		if len(segs) != 1 {
			return refuse(http.StatusForbidden, reasonEgressDenied, deploymentPathRefusalFor+providerModelsList)
		}
		id = segs[0]
	case checkUnchecked: // an operation the gate cannot read: admitted only as a declared route
		if r.Method != http.MethodPost {
			return deployment{}, noopRelease, false
		}
		routes, rid := matchDeploymentRoute(set, cleaned)
		switch {
		case len(routes) == 0:
			return deployment{}, noopRelease, false
		case len(routes) > 1:
			return refuse(http.StatusForbidden, reasonEgressDenied, deploymentRouteAmbiguousFor+providerModelsList)
		}
		id = rid
	default:
		return deployment{}, noopRelease, false
	}
	// Either form: a gateway that takes the selector from the query could serve another deployment than the path's.
	if queryNamesSelector(r.URL.RawQuery) {
		return refuse(http.StatusForbidden, reasonEgressDenied, deploymentQuerySelectorFor+providerModelsList)
	}
	if r.URL.RawPath != "" {
		return refuse(http.StatusForbidden, reasonEgressDenied, deploymentPathRefusalFor+providerModelsList)
	}
	model, ok := set.models[id]
	if !ok {
		return refuse(http.StatusForbidden, reasonEgressDenied, fmt.Sprintf(deploymentNotMapped, shownModel(id), providerModelsList))
	}
	body, release, ok, err := p.heldBody(r)
	if err != nil { // the retained budget had no room: the same 502 the gates answer
		p.emitLLMDecision(r, host, port, egress.Deny, ruleSourceLLM, nil)
		p.scanFault(w, p.shapeOf(r, host), "read llm body", err, http.StatusBadGateway)
		return deployment{}, noopRelease, true
	}
	if !ok {
		return refuse(http.StatusBadRequest, reasonNotInspected, modelUnreadable)
	}
	bodyModel, present, ferr := bodyModelField(body)
	switch {
	case ferr != nil:
		release()
		cause := modelUnreadable
		if !errors.Is(ferr, errLocalBody) { // a key named twice
			cause = ferr.Error()
		}
		return refuse(http.StatusBadRequest, reasonNotInspected, cause)
	case present && bodyModel == "":
		release()
		return refuse(http.StatusBadRequest, reasonNotInspected, deploymentBodyModelMalformed)
	}
	return deployment{id: id, model: model, bodyModel: bodyModel}, release, false
}

// validateProviderDeployments refuses an entry whose key is not an http(s) URL with a host, one with no
// deployment, an address with no provider_models entry, a deployment id or model that breaks the control plane's
// rules or that provider_models does not list there, and routes that break the rules the control plane holds them
// to, including overlap with the same address's inference_paths. A key is named by its host alone.
func (c *Config) validateProviderDeployments() error {
	listed := map[string][]string{}
	for raw, models := range c.ProviderModels {
		if key, _, ok := localModelURLKey(raw); ok {
			listed[key] = models
		}
	}
	inference := map[string][]types.ProviderInferencePath{}
	for raw, paths := range c.InferencePaths {
		if key, _, ok := localModelURLKey(raw); ok {
			inference[key] = paths
		}
	}
	for _, raw := range slices.Sorted(maps.Keys(c.ProviderDeployments)) {
		cfg := c.ProviderDeployments[raw]
		u, err := url.Parse(raw)
		ref := localModelRef(raw)
		key, _, keyOK := localModelURLKey(raw)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || !keyOK:
			return fmt.Errorf("config: provider_deployments[%s]: want an http:// or https:// address", ref)
		case len(cfg.Map) == 0:
			return fmt.Errorf("config: provider_deployments[%s]: must map at least one deployment", ref)
		case len(cfg.Map) > types.MaxProviderDeployments:
			return fmt.Errorf("config: provider_deployments[%s]: %d deployments, at most %d", ref, len(cfg.Map), types.MaxProviderDeployments)
		}
		models, ok := listed[key]
		if !ok {
			return fmt.Errorf("config: provider_deployments[%s]: no provider_models entry has this address", ref)
		}
		for _, id := range slices.Sorted(maps.Keys(cfg.Map)) {
			switch {
			case !types.ValidProviderDeploymentID(id):
				return fmt.Errorf("config: provider_deployments[%s]: deployment %q is not a deployment id", ref, id)
			case !slices.Contains(models, cfg.Map[id]):
				return fmt.Errorf("config: provider_deployments[%s]: deployment %q maps to %q, which provider_models does not list there", ref, id, cfg.Map[id])
			}
		}
		if len(cfg.Routes) > types.MaxProviderDeploymentRoutes {
			return fmt.Errorf("config: provider_deployments[%s]: %d routes, at most %d", ref, len(cfg.Routes), types.MaxProviderDeploymentRoutes)
		}
		for _, rt := range cfg.Routes {
			if err := DeploymentRouteRefusal(rt.Path); err != nil {
				return fmt.Errorf("config: provider_deployments[%s]: route %q: %w", ref, rt.Path, err)
			}
		}
		for i, rt := range cfg.Routes {
			for _, o := range cfg.Routes[:i] {
				if types.DeploymentRoutesOverlap(rt.Path, o.Path) {
					return fmt.Errorf("config: provider_deployments[%s]: routes %q and %q can match the same path", ref, o.Path, rt.Path)
				}
			}
		}
		for _, rt := range cfg.Routes {
			if !slices.Contains(types.InferencePathShapes, rt.Shape) {
				return fmt.Errorf("config: provider_deployments[%s]: route %q: shape %q is not a usage shape", ref, rt.Path, rt.Shape)
			}
		}
		for _, rt := range cfg.Routes {
			for _, ip := range inference[key] {
				if types.DeploymentRouteOverlapsInference(rt.Path, ip.Path) {
					return fmt.Errorf("config: provider_deployments[%s]: route %q matches the same paths as inference_paths %q", ref, rt.Path, ip.Path)
				}
			}
		}
	}
	return nil
}

// compileProviderNames keys each provider's name by its address's host and port, as compileProviderModels does.
// An entry that does not parse is dropped (Config.validateProviderNames refuses it at load).
func compileProviderNames(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for raw, name := range in {
		if key, _, ok := localModelURLKey(raw); ok {
			out[key] = name
		}
	}
	return out
}

// validateProviderNames refuses an entry whose key is not an http(s) URL with a host, and a name that is not 1 to
// 100 characters with no control character: the control plane's write rule for a provider's name.
func (c *Config) validateProviderNames() error {
	for _, raw := range slices.Sorted(maps.Keys(c.ProviderNames)) {
		name := c.ProviderNames[raw]
		u, err := url.Parse(raw)
		ref := localModelRef(raw)
		switch {
		case err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "":
			return fmt.Errorf("config: provider_names[%s]: want an http:// or https:// address", ref)
		case utf8.RuneCountInString(name) < 1 || utf8.RuneCountInString(name) > 100 || strings.ContainsFunc(name, unicode.IsControl):
			return fmt.Errorf("config: provider_names[%s]: a name of 1 to 100 characters with no control character", ref)
		}
	}
	return nil
}
