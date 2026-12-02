// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider that lists models can map its gateway's deployment ids to listed models
// (deployments) and declare the gateway's own operations that name a deployment (deployment_routes); the run's
// proxy then holds a call to a deployment to the model its entry maps it to (types.ProviderDeploymentRefusal
// holds the rules). Neither is part of the address rule (providerAddressChanged, providerKeyScopeDigest): an
// edit removes no stored credential, and a running run keeps the map it was dispatched with, through revive.

// normalizeProviderDeployments trims every id, model and route; none is nil, as absent.
func normalizeProviderDeployments(mp *types.ModelProvider) {
	for i := range mp.Deployments {
		d := &mp.Deployments[i]
		d.ID, d.Model = strings.TrimSpace(d.ID), strings.TrimSpace(d.Model)
	}
	for i := range mp.DeploymentRoutes {
		r := &mp.DeploymentRoutes[i]
		r.Path, r.Shape = strings.TrimSpace(r.Path), strings.TrimSpace(r.Shape)
	}
	if len(mp.Deployments) == 0 {
		mp.Deployments = nil
	}
	if len(mp.DeploymentRoutes) == 0 {
		mp.DeploymentRoutes = nil
	}
}

// validateProviderDeployments refuses deployments or deployment_routes that break a rule, with
// model_provider_deployment_invalid and the field that breaks it: the types rules, then each route against the
// proxy's (a model or batch route the gate already reads), then the credential path.
func validateProviderDeployments(mp types.ModelProvider) error {
	refuse := func(field string, err error) error {
		return providerReasonError{reason: reasonModelProviderDeploymentInvalid,
			err: atField(field, fmt.Errorf("model_providers: %q: %w", mp.ID, err))}
	}
	if err := types.ProviderDeploymentRefusal(mp); err != nil {
		field := "deployments"
		if strings.HasPrefix(err.Error(), "deployment_routes") {
			field = "deployment_routes"
		}
		return refuse(field, err)
	}
	if len(mp.DeploymentRoutes) == 0 {
		return nil
	}
	for i, r := range mp.DeploymentRoutes {
		if err := proxy.DeploymentRouteRefusal(r.Path); err != nil {
			return refuse("deployment_routes", fmt.Errorf("deployment_routes[%d] %q %w", i, r.Path, err))
		}
	}
	prefixes := types.CredentialPathPrefixes(mp)
	if len(prefixes) == 0 {
		var base string
		if u, err := url.Parse(mp.BaseURL); err == nil {
			base = strings.TrimSuffix(u.Path, "/")
		}
		prefixes = []string{base}
	}
	for i, r := range mp.DeploymentRoutes {
		for _, d := range mp.Deployments { // the path each mapped id gives the route, not a stand-in id
			if !types.CredentialPathAllowed(strings.Replace(r.Path, "{id}", d.ID, 1), prefixes) {
				return refuse("deployment_routes", fmt.Errorf("deployment_routes[%d] %q is not on base_url's path or a path prefix, so the credential would not reach it", i, r.Path))
			}
		}
	}
	return nil
}

// addProviderDeployments records a custom_endpoint key lane's deployments and routes for the run's proxy, under
// the lane's address. A lane whose provider maps none adds nothing.
func (d *providerDispatch) addProviderDeployments(l providerKeyLane) {
	if l.provider.Kind != types.ModelProviderCustomEndpoint || len(l.provider.Deployments) == 0 {
		return
	}
	set := runner.ProviderDeployments{Map: make(map[string]string, len(l.provider.Deployments))}
	for _, dep := range l.provider.Deployments {
		set.Map[dep.ID] = dep.Model
	}
	for _, r := range l.provider.DeploymentRoutes {
		set.Routes = append(set.Routes, runner.DeploymentRoute{Path: r.Path, Shape: r.Shape})
	}
	if d.providerDeployments == nil {
		d.providerDeployments = map[string]runner.ProviderDeployments{}
	}
	d.providerDeployments[providerModelKey(l)] = set
}

// addProviderName records the provider's name, as people see it, under the address a key lane's requests go to,
// for a refusal's label and header. Only a lane that goes to an upstream is named: the vendor's own host is not.
func (d *providerDispatch) addProviderName(l providerKeyLane) {
	if l.upstream == "" {
		return
	}
	if d.providerNames == nil {
		d.providerNames = map[string]string{}
	}
	d.providerNames[providerModelKey(l)] = cmp.Or(l.provider.Name, l.provider.ID)
}

// deploymentsAuditData adds to a model_provider.write row, counts only and never an id or a route: how many
// deployments and routes each provider lists (absent when none does), and the providers whose map or routes this
// write changed (absent when none did).
func deploymentsAuditData(data map[string]any, before, after types.ModelProviders) {
	prior := map[string]types.ModelProvider{}
	for _, p := range before.Providers {
		prior[p.UID] = p
	}
	deployments, routes, changed := map[string]int{}, map[string]int{}, []string{}
	for _, p := range after.Providers {
		if len(p.Deployments) > 0 {
			deployments[p.ID] = len(p.Deployments)
		}
		if len(p.DeploymentRoutes) > 0 {
			routes[p.ID] = len(p.DeploymentRoutes)
		}
		if old := prior[p.UID]; !slices.Equal(old.Deployments, p.Deployments) || !slices.Equal(old.DeploymentRoutes, p.DeploymentRoutes) {
			changed = append(changed, p.ID)
		}
	}
	if len(deployments) > 0 {
		data["deployments"] = maps.Clone(deployments)
	}
	if len(routes) > 0 {
		data["deployment_routes"] = maps.Clone(routes)
	}
	if len(changed) > 0 {
		slices.Sort(changed)
		data["deployments_changed"] = changed
	}
}
