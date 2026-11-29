// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/discovery"
)

// agentSandboxRelease is the one agent-sandbox release Wardyn is tested with.
const agentSandboxRelease = "v1.0.9"

// agentSandboxAPIUse is one served API the backend needs: the setting that turns it on, and where it lives.
type agentSandboxAPIUse struct {
	setting, group, resource string
}

// checkAgentSandboxAPI refuses a cluster that does not serve every API the backend needs at v1beta1: the
// Sandbox always, and the SandboxTemplate when template is set. A cluster that serves another version too, or
// prefers one, only gets a warning: Wardyn uses v1beta1 and supports agent-sandbox agentSandboxRelease only.
func checkAgentSandboxAPI(ctx context.Context, disc discovery.DiscoveryInterface, template bool) error {
	uses := []agentSandboxAPIUse{{"WARDYN_K8S_AGENT_SANDBOX", sandboxesGVR.Group, sandboxesGVR.Resource}}
	if template {
		uses = append(uses, agentSandboxAPIUse{"WARDYN_K8S_AGENT_SANDBOX_TEMPLATE", sandboxTemplatesGVR.Group, sandboxTemplatesGVR.Resource})
	}
	groups, err := disc.ServerGroups()
	if err != nil {
		return fmt.Errorf("k8s: refusing to boot: WARDYN_K8S_AGENT_SANDBOX is on, but the cluster's API groups could not be read: %w", err)
	}
	served := make([]*metav1.APIGroup, len(uses))
	for i, u := range uses {
		g := slices.IndexFunc(groups.Groups, func(g metav1.APIGroup) bool { return g.Name == u.group })
		var versions []string
		if g >= 0 {
			served[i] = &groups.Groups[g]
			for _, v := range served[i].Versions {
				versions = append(versions, v.Version)
			}
		}
		if !slices.Contains(versions, "v1beta1") {
			shown := "no version"
			if len(versions) > 0 {
				shown = strings.Join(versions, ", ")
			}
			return fmt.Errorf("k8s: refusing to boot: %s is on, but the cluster does not serve %s/v1beta1 (it serves %s); install agent-sandbox %s, or unset it",
				u.setting, u.group, shown, agentSandboxRelease)
		}
	}
	for _, u := range uses {
		list, err := disc.ServerResourcesForGroupVersion(u.group + "/v1beta1")
		if err != nil {
			return fmt.Errorf("k8s: refusing to boot: %s is on, but %s/v1beta1 serves no %s resource: %w", u.setting, u.group, u.resource, err)
		}
		if !slices.ContainsFunc(list.APIResources, func(r metav1.APIResource) bool { return r.Name == u.resource }) {
			return fmt.Errorf("k8s: refusing to boot: %s is on, but %s/v1beta1 serves no %s resource", u.setting, u.group, u.resource)
		}
	}
	for _, g := range served {
		var versions []string
		for _, v := range g.Versions {
			versions = append(versions, v.Version)
		}
		if len(versions) > 1 || g.PreferredVersion.Version != "v1beta1" {
			slog.WarnContext(ctx, "k8s: agent sandbox: the cluster serves another version of an agent-sandbox API; Wardyn uses v1beta1 and supports agent-sandbox "+agentSandboxRelease+" only, which serves v1beta1 alone",
				slog.String("group", g.Name), slog.String("served", strings.Join(versions, ",")), slog.String("preferred", g.PreferredVersion.Version))
		}
	}
	return nil
}
