// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mcpSubstrate is a fakeSubstrate that runs MCP sandboxes of kinds and records what reaches it.
type mcpSubstrate struct {
	*fakeSubstrate
	kinds           []types.MachineKind
	creates, starts []runner.MCPSandboxID
	kills, statuses []runner.MCPSandboxID
	runKills        []uuid.UUID
	mcpProxyStops   []string
}

func (m *mcpSubstrate) Classes(ctx context.Context) (substrate.ClassSupport, error) {
	cs, err := m.fakeSubstrate.Classes(ctx)
	cs.MCPSandboxKinds = m.kinds
	return cs, err
}

func (m *mcpSubstrate) CreateMCPSandbox(_ context.Context, spec runner.MCPSandboxSpec) (runner.MCPSandbox, error) {
	m.creates = append(m.creates, spec.ID)
	return runner.MCPSandbox{ID: spec.ID, RelayAddr: "10.89.255.254:9443"}, nil
}

func (m *mcpSubstrate) StartMCPSandbox(_ context.Context, id runner.MCPSandboxID) error {
	m.starts = append(m.starts, id)
	return nil
}

func (m *mcpSubstrate) KillRunMCPSandboxes(_ context.Context, runID uuid.UUID) error {
	m.runKills = append(m.runKills, runID)
	return nil
}

func (m *mcpSubstrate) KillMCPSandbox(_ context.Context, id runner.MCPSandboxID) error {
	m.kills = append(m.kills, id)
	return nil
}

func (m *mcpSubstrate) MCPSandboxStatus(_ context.Context, id runner.MCPSandboxID) (runner.MCPSandbox, error) {
	m.statuses = append(m.statuses, id)
	return runner.MCPSandbox{ID: id, Live: true}, nil
}

func (m *mcpSubstrate) StopMCPProxies(_ context.Context, ref string) error {
	m.mcpProxyStops = append(m.mcpProxyStops, ref)
	return nil
}

// TestCapabilitiesMCPSandboxKindsIsAnIntersection: the kinds are those every executor runs, so one executor
// without them takes them from the deployment, in either order, and none wired advertises none.
func TestCapabilitiesMCPSandboxKindsIsAnIntersection(t *testing.T) {
	ctx := context.Background()
	container := []types.MachineKind{types.MachineContainer}
	sub := func(name string, kinds []types.MachineKind) substrate.Substrate {
		return &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: name, classes: []types.ConfinementClass{types.CC1}}, kinds: kinds}
	}
	for _, tc := range []struct {
		name string
		subs []substrate.Substrate
		want []types.MachineKind
	}{
		{"one docker executor", []substrate.Substrate{sub("docker", container)}, container},
		{"two that both run them", []substrate.Substrate{sub("a", container), sub("b", container)}, container},
		{"one without them", []substrate.Substrate{sub("docker", container), sub("k8s", nil)}, nil},
		{"order does not matter", []substrate.Substrate{sub("k8s", nil), sub("docker", container)}, nil},
		{"a kind one lacks", []substrate.Substrate{sub("a", []types.MachineKind{types.MachineContainer, types.MachineLinuxVM}), sub("b", container)}, container},
		{"none wired", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps, err := New(tc.subs...).Capabilities(ctx)
			if err != nil {
				t.Fatalf("Capabilities: %v", err)
			}
			if !slices.Equal(caps.MCPSandboxKinds, tc.want) {
				t.Errorf("MCPSandboxKinds = %v, want %v", caps.MCPSandboxKinds, tc.want)
			}
		})
	}
}

// TestMCPSandboxRoutesByClassAndRef: the sandbox calls reach the substrate the class routes to; a proxy stop
// reaches the ref's substrate; the run-wide kill reaches every substrate that can hold MCP sandboxes; a class no
// MCP-capable substrate enforces is refused, and a ref on a substrate without MCP proxies stops nothing.
func TestMCPSandboxRoutesByClassAndRef(t *testing.T) {
	ctx := context.Background()
	docker := &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: "docker", classes: []types.ConfinementClass{types.CC1}},
		kinds: []types.MachineKind{types.MachineContainer}}
	plain := &fakeSubstrate{name: "plain", classes: []types.ConfinementClass{types.CC2}}
	o := New(docker, plain)
	id := runner.MCPSandboxID{RunID: uuid.New(), Ordinal: 1, Class: types.CC1}
	if sb, err := o.CreateMCPSandbox(ctx, runner.MCPSandboxSpec{ID: id}); err != nil || sb.RelayAddr == "" {
		t.Fatalf("CreateMCPSandbox = %+v, %v", sb, err)
	}
	if err := o.StartMCPSandbox(ctx, id); err != nil {
		t.Fatalf("StartMCPSandbox: %v", err)
	}
	if st, err := o.MCPSandboxStatus(ctx, id); err != nil || !st.Live {
		t.Fatalf("MCPSandboxStatus = %+v, %v", st, err)
	}
	if err := o.KillMCPSandbox(ctx, id); err != nil {
		t.Fatalf("KillMCPSandbox: %v", err)
	}
	if err := o.KillRunMCPSandboxes(ctx, id.RunID); err != nil {
		t.Fatalf("KillRunMCPSandboxes: %v", err)
	}
	for name, got := range map[string][]runner.MCPSandboxID{"creates": docker.creates, "starts": docker.starts, "statuses": docker.statuses, "kills": docker.kills} {
		if !slices.Equal(got, []runner.MCPSandboxID{id}) {
			t.Errorf("%s = %v, want [%v]", name, got, id)
		}
	}
	if !slices.Equal(docker.runKills, []uuid.UUID{id.RunID}) {
		t.Errorf("run kills = %v", docker.runKills)
	}
	if _, err := o.CreateMCPSandbox(ctx, runner.MCPSandboxSpec{ID: runner.MCPSandboxID{RunID: id.RunID, Class: types.CC2}}); err == nil {
		t.Error("a class routed to a substrate without MCP sandboxes was accepted")
	}
	sb, err := o.CreateSandbox(ctx, runner.SandboxSpec{RunID: id.RunID, ConfinementClass: types.CC1})
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if err := o.StopMCPProxies(ctx, sb.Ref); err != nil || !slices.Equal(docker.mcpProxyStops, []string{sb.Ref}) {
		t.Errorf("StopMCPProxies = %v, stops %v; want the ref forwarded", err, docker.mcpProxyStops)
	}
	other, err := o.CreateSandbox(ctx, runner.SandboxSpec{RunID: uuid.New(), ConfinementClass: types.CC2})
	if err != nil {
		t.Fatalf("CreateSandbox on plain: %v", err)
	}
	if err := o.StopMCPProxies(ctx, other.Ref); err != nil {
		t.Errorf("StopMCPProxies on a substrate without MCP proxies = %v, want nil", err)
	}
}

// mcpPair is two executors that both run MCP sandboxes of class CC1, so only the id's executor tells them apart.
func mcpPair() (a, b *mcpSubstrate, o *Orchestrator) {
	container := []types.MachineKind{types.MachineContainer}
	a = &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: "a", classes: []types.ConfinementClass{types.CC1}}, kinds: container}
	b = &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: "b", classes: []types.ConfinementClass{types.CC1}}, kinds: container}
	return a, b, New(a, b)
}

// TestMCPRoutesToPoolExecutor: a pooled run's sandbox calls reach the executor the id names, also when the class
// would route to another one first.
func TestMCPRoutesToPoolExecutor(t *testing.T) {
	ctx := context.Background()
	a, b, o := mcpPair()
	id := runner.MCPSandboxID{RunID: uuid.New(), Ordinal: 2, Class: types.CC1, Executor: "b"}
	if _, err := o.CreateMCPSandbox(ctx, runner.MCPSandboxSpec{ID: id}); err != nil {
		t.Fatalf("CreateMCPSandbox: %v", err)
	}
	if err := o.StartMCPSandbox(ctx, id); err != nil {
		t.Fatalf("StartMCPSandbox: %v", err)
	}
	if _, err := o.MCPSandboxStatus(ctx, id); err != nil {
		t.Fatalf("MCPSandboxStatus: %v", err)
	}
	if err := o.KillMCPSandbox(ctx, id); err != nil {
		t.Fatalf("KillMCPSandbox: %v", err)
	}
	for name, got := range map[string][]runner.MCPSandboxID{"creates": b.creates, "starts": b.starts, "statuses": b.statuses, "kills": b.kills} {
		if !slices.Equal(got, []runner.MCPSandboxID{id}) {
			t.Errorf("b %s = %v, want [%v]", name, got, id)
		}
	}
	if n := len(a.creates) + len(a.starts) + len(a.statuses) + len(a.kills); n != 0 {
		t.Errorf("executor a got %d calls for a sandbox of executor b", n)
	}
}

// TestMCPRoutesUnpooledByClass: an id with no executor routes by its class, to the first substrate that enforces it.
func TestMCPRoutesUnpooledByClass(t *testing.T) {
	ctx := context.Background()
	a, b, o := mcpPair()
	id := runner.MCPSandboxID{RunID: uuid.New(), Ordinal: 0, Class: types.CC1}
	if _, err := o.CreateMCPSandbox(ctx, runner.MCPSandboxSpec{ID: id}); err != nil {
		t.Fatalf("CreateMCPSandbox: %v", err)
	}
	if err := o.KillMCPSandbox(ctx, id); err != nil {
		t.Fatalf("KillMCPSandbox: %v", err)
	}
	if !slices.Equal(a.creates, []runner.MCPSandboxID{id}) || !slices.Equal(a.kills, []runner.MCPSandboxID{id}) {
		t.Errorf("a creates %v kills %v, want the id on both", a.creates, a.kills)
	}
	if len(b.creates)+len(b.kills) != 0 {
		t.Errorf("b got creates %v kills %v, want none", b.creates, b.kills)
	}
}

// TestMCPUnknownExecutorRefused: an executor that is not one of this deployment's answers ErrExecutorUnavailable
// naming it, and no substrate is called.
func TestMCPUnknownExecutorRefused(t *testing.T) {
	ctx := context.Background()
	a, b, o := mcpPair()
	id := runner.MCPSandboxID{RunID: uuid.New(), Class: types.CC1, Executor: "gone"}
	calls := map[string]error{}
	_, calls["create"] = o.CreateMCPSandbox(ctx, runner.MCPSandboxSpec{ID: id})
	calls["start"] = o.StartMCPSandbox(ctx, id)
	calls["kill"] = o.KillMCPSandbox(ctx, id)
	_, calls["status"] = o.MCPSandboxStatus(ctx, id)
	for name, err := range calls {
		if !errors.Is(err, runner.ErrExecutorUnavailable) || !strings.Contains(err.Error(), `"gone"`) {
			t.Errorf("%s = %v, want ErrExecutorUnavailable naming \"gone\"", name, err)
		}
	}
	if n := len(a.creates) + len(a.starts) + len(a.kills) + len(a.statuses) + len(b.creates) + len(b.starts) + len(b.kills) + len(b.statuses); n != 0 {
		t.Errorf("%d substrate calls for an unknown executor, want 0", n)
	}
}

// TestKillRunMCPFansOutWithoutAdvertising: the run-wide kill reaches an executor that advertises no MCP sandbox
// kind now, since one whose advertising follows a live check may still hold the run's sandboxes.
func TestKillRunMCPFansOutWithoutAdvertising(t *testing.T) {
	ctx := context.Background()
	on := &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: "docker", classes: []types.ConfinementClass{types.CC1}},
		kinds: []types.MachineKind{types.MachineContainer}}
	off := &mcpSubstrate{fakeSubstrate: &fakeSubstrate{name: "k8s", classes: []types.ConfinementClass{types.CC1}}}
	runID := uuid.New()
	if err := New(on, off).KillRunMCPSandboxes(ctx, runID); err != nil {
		t.Fatalf("KillRunMCPSandboxes: %v", err)
	}
	for _, m := range []*mcpSubstrate{on, off} {
		if !slices.Equal(m.runKills, []uuid.UUID{runID}) {
			t.Errorf("%s run kills = %v, want [%s]", m.name, m.runKills, runID)
		}
	}
}
