// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package substrate defines the confinement-substrate sub-interface: the seam
// beneath runner.Runner that lets a non-OCI microVM VMM back a Confinement
// Class alongside the OCI/Docker substrate.
//
// A Substrate brings up + tears down one governed sandbox. Every Substrate
// MUST: prove confined egress rather than merely assert it (L0 structural or
// L1 network-policy, see ClassSupport.NetworkPolicy); advertise NO
// Confinement Classes if it can prove neither, except behind an explicit,
// still-warning operator opt-out that MUST keep advertising
// StructuralEgress=false, NetworkPolicy=false so it never reads as confined
// on /healthz; error from CreateSandbox BEFORE creating anything, never
// silently downgrade, when the demanded class can't be enforced; never let
// the run token/secrets reach the agent's environment; make teardown
// idempotent and reconstructable from the run id.
package substrate

import (
	"context"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ClassSupport reports the Confinement Classes a substrate can enforce and
// the substrate label backing each.
type ClassSupport struct {
	Classes                   []types.ConfinementClass          // strongest last; never overclaim
	Resolved                  map[types.ConfinementClass]string // substrate label ("oci/<runtime>") per class
	StructuralEgress          bool                              // L0: no default route; sole egress = wardyn-proxy
	NetworkPolicy             bool                              // L1, true only once a boot-time canary confirms enforcement
	NetworkPolicyAcknowledged bool                              // an OPERATOR accepted a canary failure; never a substitute for NetworkPolicy=true
	SessionRecording          bool                              // wardyn-rec PTY recording support
	// NetworkPolicyCheck is the NetworkPolicy canary's live verdict (the worst across runs namespaces)
	// and the time of the check that produced it; zero on a substrate with no canary.
	NetworkPolicyCheck runner.NetPolCheck
	// ClassNetworkPolicyChecks are the canary verdicts on each pinned class's own nodes (k8s). A class whose
	// verdict refuses new sandboxes is also left out of Classes. Absent on an older runner, which checks no
	// class, and ignored by an older control plane.
	ClassNetworkPolicyChecks []runner.ClassNetPolCheck
	// RecordPerRun says the substrate records each run as its SandboxSpec.Record says, within
	// SessionRecording. A runner that predates it records by its own setting whatever the org asks,
	// so the org treats it as one that does not record on its word (TargetFacts.Records).
	RecordPerRun bool
	// RecordingOnly says the substrate keeps a recorded run's terminal output out of every container log when
	// SandboxSpec.RecordingOnly asks. A runner that predates it lacks the field, so it reads false and the org never
	// sends it such a run (runner.TargetFacts.RecordingOnly).
	RecordingOnly bool
	// UserDrives and ManagedFiles are CONJUNCTION-aggregated (read BEFORE
	// routing, unlike every OR-merged flag above): can this substrate BIND a
	// member's user drive / deliver a root-owned file; false fail-closed.
	UserDrives   bool
	ManagedFiles bool
	// ExtraContainers is CONJUNCTION-aggregated like UserDrives: can this substrate run
	// SandboxSpec.Containers. False fail-closed.
	ExtraContainers bool
	// ProxiedExtraContainers is CONJUNCTION-aggregated like ExtraContainers. Never on the wire: a registered runner
	// never hosts one, so a runner's caps read false.
	ProxiedExtraContainers bool `json:"-"`
	// GatedStart is CONJUNCTION-aggregated like ExtraContainers: can this substrate create an agent pod
	// held and start it only on ReleaseGate (SandboxSpec.GateAgent). False fail-closed.
	GatedStart bool
	// GatedStartRefusal is why GatedStart is false on this substrate, "" when it is true or the substrate never holds.
	// Never on the wire: a runner's caps carry ClassSupport whole (hostCaps), and the reason names namespaces and
	// API errors, so it stays with the substrate that wrote it.
	GatedStartRefusal string `json:"-"`
	// PodAdoption is the governed namespaces and RuntimeClass names this substrate offers for pods a platform
	// controller creates, nil where it offers none. Never on the wire, for the reason GatedStartRefusal is not.
	PodAdoption *runner.PodAdoptionSupport `json:"-"`
	// GvisorMonitor says the substrate runs a SandboxSpec.GvisorMonitor spec under the traced gVisor runtime: a
	// Docker host with runsc-trace registered. Absent elsewhere and on an older runner, which refuses such a spec.
	GvisorMonitor bool
	// EphemeralDiskEnforcement names what binds runner.Resources.DiskMiB —
	// `filesystem`, `eviction`, or `none`/empty. Aggregated as the WEAKEST.
	EphemeralDiskEnforcement types.StorageEnforcement
	Freeze                   map[types.ConfinementClass]bool            // per-class pause/resume support; absent/false = none
	GPU                      map[types.ConfinementClass][]types.GPUKind // per class, the GPU kinds this substrate hands in; absent = none
	ExecOutputUncaptured     bool                                       // an exec's output cannot be captured (runner.Capabilities.ExecOutputUncaptured)
	// UntaintedPools are the pinned classes whose RuntimeClass nodes the substrate's own placement may also
	// use: a pool labelled and not tainted (k8s, read at boot). OR-merged; absent on an older runner.
	UntaintedPools []types.ConfinementClass
	// AnyNodeClasses are the pinned classes whose RuntimeClass sets no scheduling, so their pods run on any
	// node with the runtime (k8s, read at boot). OR-merged; absent on an older runner.
	AnyNodeClasses []types.ConfinementClass
	// Hardening is the substrate's host-level hardening state for the setup status (runner.PodHardening): the Pod
	// Security labels of a Kubernetes runs namespace, and user namespace state. Merged across substrates.
	Hardening runner.PodHardening
	// MCPSandboxKinds are the machine kinds whose runs can have MCP sandboxes here (runner.MCPSandboxer).
	// INTERSECTED across substrates, like UserDrives: absent means none.
	MCPSandboxKinds []types.MachineKind
}

// Substrate is runner.Runner's lifecycle contract for ONE confinement substrate.
type Substrate interface {
	Name() string // reports the substrate kind, surfaced on /healthz
	// Classes reports the enforceable Confinement Classes + their substrate labels.
	Classes(ctx context.Context) (ClassSupport, error)
	// CreateSandbox provisions the run's sandbox, fail-closed with full rollback on any error.
	CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error)
	// Exec launches the agent process inside ref, returning the exec id for
	// restart-safe liveness. A substrate MAY support only ONE Exec per ref
	// (k8s ephemeral containers are ADD-ONLY) and MUST error rather than
	// no-op or return the PRIOR id when it can't honour a second.
	Exec(ctx context.Context, ref string, argv []string) (agentExecID string, err error)
	Wait(ctx context.Context, ref string) (int, error)                                         // blocks until the agent process for ref exits and returns its code
	Attach(ctx context.Context, ref string, opts runner.AttachOptions) (runner.Session, error) // opens an interactive PTY session inside ref
	// ExecStream launches a fresh, streamable exec, repeatable against the SAME ref (see runner.ExecStream's doc).
	ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error)
	Status(ctx context.Context, ref string) (runner.Status, error) // reports the sandbox lifecycle state
	// AgentStatus reports the AGENT's state restart-safely, falling back to Status when agentExecID is "".
	AgentStatus(ctx context.Context, ref, agentExecID string) (runner.Status, error)
	// StopSandbox is the graceful teardown (idempotent on a gone sandbox).
	StopSandbox(ctx context.Context, ref string) error
	// KillSandbox is the immediate kill-switch teardown (idempotent).
	KillSandbox(ctx context.Context, ref string) error
}

// RemotePrefix starts the Name of every substrate that reaches a registered
// runner ("runner:<id>"), and every ref such a substrate hands out is prefixed
// "runner:<id>/". The orchestrator never class-routes to, aggregates
// capabilities over, or falls back to one.
const RemotePrefix = "runner:"

// Advertiser is implemented by a remote (runner) substrate: what the runner last
// advertised, or false while it has advertised nothing.
type Advertiser interface {
	Advertised() (runner.TargetFacts, bool)
}

// IsRemote reports whether s reaches a registered runner rather than this
// deployment's own executor.
func IsRemote(s Substrate) bool { return strings.HasPrefix(s.Name(), RemotePrefix) }
