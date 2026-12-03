// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"fmt"
	"maps"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	driverName = "docker"

	// agentNamePrefix is the deterministic prefix of every agent container
	// name; teardown recovers a run id from it when the run-id label is
	// unreadable.
	agentNamePrefix = "wardyn-agent-"

	// demoAgentImagePrefix is the repository prefix of demo agent images
	// `make agent-images` builds; they live in no registry, so a failed pull
	// points at that make target.
	demoAgentImagePrefix = "wardyn/agent-"

	// labelRun tags every Wardyn-owned object with its run UUID for audit and
	// teardown lookups.
	labelRun       = "wardyn.run-id"
	labelComponent = "wardyn.component" // "agent" | "proxy"
	labelManaged   = "wardyn.managed"   // "true"

	// labelDeployment names the deployment that created an object (labels), so the orphan sweeps of
	// two control planes sharing one Docker daemon each keep to their own sandboxes.
	labelDeployment = "wardyn.deployment"

	// labelConfinementClass is the class a run's sandbox runs under (CC1, CC2 or CC3) on every container a sandbox
	// create makes, so an operator's own cAdvisor series can be grouped by class. A VM run is CC3 whatever class it
	// named. It is informational: no teardown, placement or policy decision selects on it.
	labelConfinementClass = "wardyn.confinement-class"

	componentAgent = "agent"
	componentProxy = "proxy"
	// componentNetwork labels a run's internal network (createRunNetwork).
	componentNetwork = "network"
	// An MCP sandbox's container, its MCP proxy and its network, and the run's relay link: the one network the
	// agent's proxy and every MCP proxy of the run share (mcp_sandbox.go).
	componentMCP          = "mcp"
	componentMCPProxy     = "mcp-proxy"
	componentMCPNetwork   = "mcp-network"
	componentRelayNetwork = "relay-network"
)

// Object names are deterministic per run, so teardown is selector-free and
// idempotent — a crashed control plane can reconstruct every name from the
// run UUID alone.
func agentContainerName(runID uuid.UUID) string { return agentNamePrefix + runID.String() }

// SandboxRef identifies a run before provisioning, allowing containment of a
// partially created proxy after a failed create or daemon restart.
func SandboxRef(runID uuid.UUID) string { return agentContainerName(runID) }

// runIDFromAgentName recovers the run UUID from a deterministic agent
// container name (the daemon may report it with a leading slash; both forms
// accepted) — teardown's fallback when the wardyn.run-id label is unreadable.
func runIDFromAgentName(name string) (uuid.UUID, error) {
	name = strings.TrimPrefix(name, "/")
	if !strings.HasPrefix(name, agentNamePrefix) {
		return uuid.Nil, fmt.Errorf("%q is not a wardyn agent container name", name)
	}
	return uuid.Parse(strings.TrimPrefix(name, agentNamePrefix))
}
func proxyContainerName(runID uuid.UUID) string { return "wardyn-proxy-" + runID.String() }

// internalNetName is the per-run internal network joined by agent and proxy;
// internal=true means no gateway, preserving L0.
func internalNetName(runID uuid.UUID) string { return "wardyn-int-" + runID.String() }

// An MCP sandbox's objects are named from its run and its server's ordinal, so a row with no ref can still be
// killed; the relay link is one per run.
func mcpNetName(runID uuid.UUID, ord int) string {
	return fmt.Sprintf("wardyn-mcp-net-%s-%d", runID, ord)
}
func mcpProxyName(runID uuid.UUID, ord int) string {
	return fmt.Sprintf("wardyn-mcp-proxy-%s-%d", runID, ord)
}
func mcpContainerName(runID uuid.UUID, ord int) string {
	return fmt.Sprintf("wardyn-mcp-%s-%d", runID, ord)
}
func relayLinkName(runID uuid.UUID) string { return "wardyn-relay-" + runID.String() }

// wardynLabels stamps every Wardyn-owned object for audit/teardown lookup by
// run and component. extra applies first and the three reserved keys stamp
// last (matching the k8s driver), so a caller-supplied wardyn.run-id entry
// can't rename the run.
func wardynLabels(runID uuid.UUID, component string, extra map[string]string) map[string]string {
	l := make(map[string]string, len(extra)+3)
	for k, v := range extra {
		l[k] = v
	}
	l[labelManaged] = "true"
	l[labelRun] = runID.String()
	l[labelComponent] = component
	return l
}

// labels is wardynLabels plus this deployment's own label. The deployment is the control-plane
// network the proxies join (Config.InternalNetwork): compose derives it from WARDYN_NS, so stacks
// sharing a daemon each have their own. It stamps last, so no placement label can claim another's.
func (d *Driver) labels(runID uuid.UUID, component string, extra map[string]string) map[string]string {
	l := wardynLabels(runID, component, extra)
	l[labelDeployment] = d.cfg.InternalNetwork
	if types.ConfinementClass(l[labelConfinementClass]).Rank() == 0 {
		delete(l, labelConfinementClass) // only CC1 to CC3, never a caller's free text
	}
	return l
}

// labelClass is the class the sandbox's objects are labelled with: the one the sandbox is enforced under, which for
// a VM run is CC3 (every VM path answers EnforcedClass CC3) whatever class the run named. It feeds the label only.
func labelClass(spec runner.SandboxSpec) types.ConfinementClass {
	if spec.MachineKind.IsVM() {
		return types.CC3
	}
	return spec.ConfinementClass
}

// specLabels is labels for a sandbox create: the class label always comes from labelClass, whatever spec.Labels
// carries, and is left off for a spec with no class.
func (d *Driver) specLabels(spec runner.SandboxSpec, component string) map[string]string {
	extra := maps.Clone(spec.Labels)
	if extra == nil {
		extra = map[string]string{}
	}
	delete(extra, labelConfinementClass)
	if class := labelClass(spec); class.Rank() > 0 {
		extra[labelConfinementClass] = string(class)
	}
	return d.labels(spec.RunID, component, extra)
}

// mcpLabels is labels for one of an MCP server's containers: the class label comes from the server's own id, which
// carries the run's class, and is left off for an id with none.
func (d *Driver) mcpLabels(spec runner.MCPSandboxSpec, component string) map[string]string {
	extra := maps.Clone(spec.Labels)
	if extra == nil {
		extra = map[string]string{}
	}
	delete(extra, labelConfinementClass)
	if spec.ID.Class.Rank() > 0 {
		extra[labelConfinementClass] = string(spec.ID.Class)
	}
	return d.labels(spec.ID.RunID, component, extra)
}

// otherDeployment says an object's labels name a deployment other than this one: the orphan sweeps
// leave it to that deployment. An object with no deployment label (created before 0.9.4) is judged
// as before.
func (d *Driver) otherDeployment(l map[string]string) bool {
	dep, ok := l[labelDeployment]
	return ok && dep != d.cfg.InternalNetwork
}
