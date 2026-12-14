// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The readers that fill upgradeEstate (defaults_changed.go) from the store, the runners and the site's settings.

// toolEnvNames are the variables the 0.11.2 change lets an organisation component's plain config set over dispatch's value.
var toolEnvNames = []string{"GOTMPDIR", "GOCACHE", "GOMODCACHE", "MAVEN_OPTS", "GRADLE_OPTS"}

// toolEnvComponent reports whether an organisation component's plain config names a variable of toolEnvNames.
func (s *Server) toolEnvComponent(ctx context.Context) (bool, error) {
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		return c.Owner == "" && slices.ContainsFunc(toolEnvNames, func(n string) bool { _, set := c.Definition.Config[n]; return set })
	}), nil
}

// ownPrefixedOrgMCP reports whether an organisation MCP component's server key starts with mcpOwnKeyPrefix, as orgMCPKeyFree
// refuses a save to.
func (s *Server) ownPrefixedOrgMCP(ctx context.Context) (bool, error) {
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		return c.Owner == "" && c.Definition.MCP != nil && strings.HasPrefix(mcpSlug(c.Name), mcpOwnKeyPrefix)
	}), nil
}

// siteUpstreamProxyFails reports whether the site names an upstream proxy that dispatch would refuse a run for: the
// same resolution as dispatch's, read as a status read.
func (s *Server) siteUpstreamProxyFails(ctx context.Context, site types.SiteConfig) bool {
	if site.UpstreamProxyURL == "" && site.UpstreamProxySecretRef == "" {
		return false
	}
	var getSecret func(context.Context, string) ([]byte, error)
	if s.cfg.Secrets != nil {
		sec := s.cfg.Secrets.For("")
		getSecret = func(ctx context.Context, name string) ([]byte, error) {
			return sec.Get(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), name)
		}
	}
	_, why := resolveUpstreamProxyURL(ctx, site.UpstreamProxyURL, site.UpstreamProxySecretRef, getSecret)
	return why != ""
}

// awsSignInDoor reports whether an enabled bedrock_sso provider or an organisation AWS CLI component exists:
// each has an AWS sign-in.
func (s *Server) awsSignInDoor(ctx context.Context, site types.SiteConfig) (bool, error) {
	if site.ModelProviders != nil && slices.ContainsFunc(site.ModelProviders.Providers, func(p types.ModelProvider) bool {
		return p.Kind == types.ModelProviderBedrockSSO && !p.Disabled
	}) {
		return true, nil
	}
	cs, ok := s.cfg.Store.(store.ComponentStore)
	if !ok {
		return false, nil
	}
	rows, err := cs.ListComponents(ctx, "")
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(c types.Component) bool {
		snap := types.RunComponent{ComponentID: &c.ID, Definition: c.Definition}
		return c.Owner == "" && runComponents{attached: []attachedComponent{{snapshot: snap}}}.awsCLI() != nil
	}), nil
}

// runnerEstate counts the claimed runners the estate fields ask about.
func (s *Server) runnerEstate(ctx context.Context, e *upgradeEstate) error {
	rs, ok := s.cfg.Store.(store.RunnerStore)
	if !ok {
		return nil
	}
	runners, err := rs.ListRunners(ctx)
	if err != nil {
		return err
	}
	for _, r := range runners {
		if r.State != types.RunnerClaimed {
			continue
		}
		e.ClaimedRunners++
		if caps, ok := s.runnerLastCaps(r.ID); !ok {
			e.UnreportedRunners++
		} else if caps.EndsUnkept {
			e.K8sRunners++
		} else if caps.LinuxVM != nil || caps.WindowsVM != nil || caps.MacOSVM != nil {
			e.VMRunners++
		}
		if runner.ReleaseAtLeast(r.Version, "0.11.0-rc.11") && !runner.ReleaseAtLeast(r.Version, "0.11.0-rc.12") {
			e.ClaimedRC11Runners++
		}
		if r.OwnerKind != types.RunnerOwnerOrg {
			e.ClaimedPersonal++
		}
	}
	return nil
}

// policyEstate sets the estate fields that policies, units, restrictions and organisation components decide. A failed read
// returns what it was reading and its error.
func (s *Server) policyEstate(ctx context.Context, e *upgradeEstate) (string, error) {
	policies, err := s.cfg.Store.ListPolicies(ctx)
	if err != nil {
		return "list policies", err
	}
	units, err := s.unitRowsForWrite(ctx)
	if err != nil {
		return "list governance units", err
	}
	var restrictions []types.Restriction
	if rs, ok := s.cfg.Store.(store.RestrictionStore); ok {
		if restrictions, err = rs.ListRestrictions(ctx); err != nil {
			return "list restrictions", err
		}
	}
	e.SecretPatternPolicies = secretPatternsOn(s.cfg.DefaultPolicy.LLMInspection) ||
		slices.ContainsFunc(policies, func(p types.RunPolicy) bool { return secretPatternsOn(p.Spec.LLMInspection) })
	for _, u := range units {
		e.SecretPatternPolicies = e.SecretPatternPolicies || secretPatternsOn(u.Ceiling.LLMInspection) ||
			(u.Overlay != nil && secretPatternsOn(u.Overlay.LLMInspection))
	}
	for _, r := range restrictions {
		e.UnheldReviewPaths = e.UnheldReviewPaths || overlayUnheldReviewPaths(r.Spec.PushRules)
	}
	if e.ToolEnvComponent, err = s.toolEnvComponent(ctx); err != nil {
		return "list organisation components", err
	}
	if e.OwnPrefixedOrgMCP, err = s.ownPrefixedOrgMCP(ctx); err != nil {
		return "list organisation components", err
	}
	return "", nil
}
