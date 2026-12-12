// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package orchestrator is the build-tag-free runner.Runner the control plane
// talks to. It multiplexes one or more confinement Substrates (the OCI/Docker
// substrate today; a non-OCI microVM VMM later) by Confinement Class: it routes
// each run to a substrate that can enforce its class, aggregates per-class
// capabilities, and presents a single runner.Runner surface. It carries ZERO
// target-specific code (the parity rule) — substrates are injected.
package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// capsCacheTTL bounds how long a substrate's ClassSupport is memoized. Host
// capabilities (installed runtimes) change only on daemon restart or a runtime
// install, but Capabilities()/substrateFor() were recomputing them on ~8 hot
// HTTP paths (incl. /healthz) — a full docker Info() round-trip each. A few
// seconds of staleness is harmless here and collapses the repeated round-trips
// to at most one per substrate per TTL. CreateSandbox keeps its own live
// provision-time Info() (driver-level), so nothing that needs fresh runtime
// data reads through this cache.
const capsCacheTTL = 5 * time.Second

// cachedClasses is a substrate's ClassSupport plus when it was fetched.
type cachedClasses struct {
	val substrate.ClassSupport
	at  time.Time
}

// RefStore is the durable ref->substrate mapping seam. Substrates are persisted
// by NAME (a substrate object is not serialisable); GetRef tolerates missing
// rows (found=false, nil error) so pre-migration/unknown refs are not errors.
// store.PG satisfies this interface.
type RefStore interface {
	PutRef(ctx context.Context, ref, substrateName string) error
	GetRef(ctx context.Context, ref string) (substrateName string, found bool, err error)
	DeleteRef(ctx context.Context, ref string) error
}

// Orchestrator implements runner.Runner over a set of Substrates.
type Orchestrator struct {
	// subsMu guards substrates, which Add and Remove change after boot (a runner
	// registers and revokes while the control plane serves). Readers take a
	// snapshot; a substrate is never mutated in place.
	subsMu     sync.RWMutex
	substrates []substrate.Substrate

	// refStore, when non-nil, durably mirrors byRef so lifecycle routing (and
	// therefore the kill switch) survives a control-plane restart in
	// multi-substrate deployments. Nil = in-memory only (single-substrate
	// deployments don't need it: subForRef falls back to the sole substrate).
	refStore RefStore

	// mu guards byRef. The orchestrator is safe for concurrent use.
	mu sync.Mutex
	// byRef maps a sandbox ref to the substrate that created it, so lifecycle
	// ops (Exec/Wait/Attach/Status/Stop/Kill) route to the right substrate.
	byRef map[string]substrate.Substrate

	// capsMu guards classCache. It is SEPARATE from mu so a slow/wedged daemon
	// probe (held outside the lock, see classesFor) never blocks byRef routing or
	// the kill switch.
	capsMu     sync.Mutex
	classCache map[string]cachedClasses // substrate name -> memoized ClassSupport
	// now is the clock (overridable in tests to exercise TTL expiry).
	now func() time.Time
}

var _ runner.Runner = (*Orchestrator)(nil)

// New constructs an Orchestrator over the given substrates (at least one). With
// a single substrate it is a thin pass-through; with several it routes by class.
func New(substrates ...substrate.Substrate) *Orchestrator {
	return &Orchestrator{
		substrates: slices.Clone(substrates),
		byRef:      make(map[string]substrate.Substrate),
		classCache: make(map[string]cachedClasses),
		now:        time.Now,
	}
}

// Close closes every substrate that is an io.Closer (the k8s driver's canary re-check loop, the
// docker driver's engine client). wardynd calls it once, after the server has drained.
func (o *Orchestrator) Close() error {
	var errs []error
	for _, s := range o.snapshot() {
		if c, ok := s.(io.Closer); ok {
			errs = append(errs, c.Close())
		}
	}
	return errors.Join(errs...)
}

// snapshot is the current substrate set, remote ones included, safe to range over.
func (o *Orchestrator) snapshot() []substrate.Substrate {
	o.subsMu.RLock()
	defer o.subsMu.RUnlock()
	return slices.Clone(o.substrates)
}

// locals is the snapshot without the remote (runner) substrates: the
// deployment's own executors. Class routing, capability aggregation, the
// single-substrate fallback and every non-ref fan-out use it, so a registered
// runner never changes what the deployment itself can do.
func (o *Orchestrator) locals() []substrate.Substrate {
	return slices.DeleteFunc(o.snapshot(), substrate.IsRemote)
}

// Add registers a substrate (a claimed runner's remote substrate) with the
// running orchestrator. One of the same name is replaced, and the refs and
// capabilities held for the old object are forgotten so they re-resolve to the
// new one: a ref must not keep routing to a substrate whose link is dead.
func (o *Orchestrator) Add(s substrate.Substrate) {
	name := s.Name()
	o.subsMu.Lock()
	replaced := false
	for i, have := range o.substrates {
		if have.Name() == name {
			o.substrates[i] = s
			replaced = true
			break
		}
	}
	if !replaced {
		o.substrates = append(o.substrates, s)
	}
	o.subsMu.Unlock()
	if replaced {
		o.purge(name)
	}
}

// Remove unregisters the substrate of that name and forgets the refs routed to
// it, so nothing reaches a revoked runner through a stale route. Removing a
// name that is not registered does nothing.
func (o *Orchestrator) Remove(s substrate.Substrate) {
	name := s.Name()
	o.subsMu.Lock()
	o.substrates = slices.DeleteFunc(o.substrates, func(have substrate.Substrate) bool { return have.Name() == name })
	o.subsMu.Unlock()
	o.purge(name)
}

// purge drops the in-memory routes and cached capabilities of the named substrate.
func (o *Orchestrator) purge(name string) {
	o.mu.Lock()
	for ref, have := range o.byRef {
		if have.Name() == name {
			delete(o.byRef, ref)
		}
	}
	o.mu.Unlock()
	o.capsMu.Lock()
	delete(o.classCache, name)
	o.capsMu.Unlock()
}

// runnerSubstrate is the registered substrate named "runner:<id>", or false.
func (o *Orchestrator) runnerSubstrate(name string) (substrate.Substrate, bool) {
	for _, s := range o.snapshot() {
		if s.Name() == name {
			return s, true
		}
	}
	return nil, false
}

// classesFor returns a substrate's ClassSupport, served from a short-TTL cache
// when fresh so repeated Capabilities()/substrateFor() calls collapse to at most
// one daemon round-trip per substrate per TTL. The daemon probe runs OUTSIDE
// capsMu (a wedged daemon must not block other cache readers or byRef routing),
// and errors are NEVER cached — an unhealthy substrate re-probes next call and
// fail-closed selection semantics are unchanged.
func (o *Orchestrator) classesFor(ctx context.Context, s substrate.Substrate) (substrate.ClassSupport, error) {
	name := s.Name()
	o.capsMu.Lock()
	if e, ok := o.classCache[name]; ok && o.now().Sub(e.at) < capsCacheTTL {
		o.capsMu.Unlock()
		return e.val, nil
	}
	o.capsMu.Unlock()

	cs, err := s.Classes(ctx)
	if err != nil {
		return substrate.ClassSupport{}, err
	}
	o.capsMu.Lock()
	o.classCache[name] = cachedClasses{val: cs, at: o.now()}
	o.capsMu.Unlock()
	return cs, nil
}

// WithRefStore wires a durable RefStore (chainable, call before serving
// traffic). Without it the orchestrator behaves exactly as before: in-memory
// routing plus the sole-substrate fallback.
func (o *Orchestrator) WithRefStore(rs RefStore) *Orchestrator {
	o.refStore = rs
	return o
}

// Name reports the single substrate's name (so /healthz still shows "docker" for
// the OCI deployment), or "orchestrator" when several substrates are wired.
func (o *Orchestrator) Name() string {
	if locals := o.locals(); len(locals) == 1 {
		return locals[0].Name()
	}
	return "orchestrator"
}

// Executors lists the names of the deployment's own substrates, sorted: the configured executors a
// remote-provided runner pool may hold. A registered runner is never one.
func (o *Orchestrator) Executors() []string {
	var names []string
	for _, s := range o.locals() {
		names = append(names, s.Name())
	}
	slices.Sort(names)
	return names
}

// ImagePresent implements runner.ImageChecker by
// delegating to the first wired substrate that implements it — the docker
// substrate does; a substrate with no local image cache (k8s) does not, and
// is simply skipped. Callers treat the "none support it" error the same as
// any other check failure: unknown, trust the cache (fail-open).
func (o *Orchestrator) ImagePresent(ctx context.Context, ref string) (bool, error) {
	for _, s := range o.locals() {
		if ic, ok := s.(runner.ImageChecker); ok {
			return ic.ImagePresent(ctx, ref)
		}
	}
	return false, errors.New("orchestrator: no wired substrate supports image presence checks")
}

var _ runner.ImageDescriber = (*Orchestrator)(nil)

// DescribeImage implements runner.ImageDescriber by delegating to the first wired substrate that
// implements it, as ImagePresent does.
func (o *Orchestrator) DescribeImage(ctx context.Context, ref string) (string, error) {
	for _, s := range o.locals() {
		if id, ok := s.(runner.ImageDescriber); ok {
			return id.DescribeImage(ctx, ref)
		}
	}
	return "", errors.New("orchestrator: no wired substrate has a local image store")
}

// ProbeDrive implements runner.DriveProber by delegating to the first wired
// substrate that implements it — the same single-fan-out ImagePresent uses. A
// drive's backend is already scoped to this deployment's dispatch target
// before this is ever called (driveBindFailureHere's own backend/target
// check), so with the one substrate production wires per deployment this is
// unambiguous.
func (o *Orchestrator) ProbeDrive(ctx context.Context, mount types.DriveMount) (runner.DriveProbe, error) {
	for _, s := range o.locals() {
		if dp, ok := s.(runner.DriveProber); ok {
			return dp.ProbeDrive(ctx, mount)
		}
	}
	return runner.DriveProbe{}, errors.New("orchestrator: no wired substrate supports drive probing")
}

// ProbeSubstrate implements runner.SubstrateProber by delegating to the first
// wired substrate that implements it, the same single fan-out ProbeDrive takes.
// With no probing substrate the answer is whether Capabilities can be read,
// which is the only live call such a substrate has.
func (o *Orchestrator) ProbeSubstrate(ctx context.Context) runner.SubstrateState {
	for _, s := range o.locals() {
		if sp, ok := s.(runner.SubstrateProber); ok {
			return sp.ProbeSubstrate(ctx)
		}
	}
	if _, err := o.Capabilities(ctx); err != nil {
		return runner.SubstrateUnreachable
	}
	return runner.SubstrateOK
}

// ReclaimDrive implements runner.DriveReclaimer by delegating to the first
// wired substrate that implements it — the same single fan-out ProbeDrive and
// ImagePresent take.
//
// It does NOT try the next substrate on a refusal, and that is deliberate on the one call here that destroys data: a
// second attempt would ask a DIFFERENT substrate to delete an object named by a drive the first one already refused,
// which is how a reclaim aimed at one deployment's storage lands on another's. A drive's backend is scoped to this
// deployment's dispatch target before the API ever calls this (driveMountFor's backend/target check), so with the one
// substrate production wires there is nothing to fall through to.
func (o *Orchestrator) ReclaimDrive(ctx context.Context, mount types.DriveMount) (runner.DriveReclaimOutcome, error) {
	for _, s := range o.locals() {
		if dr, ok := s.(runner.DriveReclaimer); ok {
			return dr.ReclaimDrive(ctx, mount)
		}
	}
	return "", errors.New("orchestrator: no wired substrate can reclaim drive storage")
}

// CanManageDrives implements runner.DriveLifecycleChecker. It asks the SAME
// substrate ReclaimDrive would use: the first local that is a DriveReclaimer.
// A reclaimer that cannot also check, or no reclaimer at all, is unavailable,
// so "can manage" never describes a substrate that cannot delete. Remote
// substrates are never asked: member drives never mount there.
func (o *Orchestrator) CanManageDrives(ctx context.Context) error {
	for _, s := range o.locals() {
		if _, ok := s.(runner.DriveReclaimer); ok {
			if c, ok := s.(runner.DriveLifecycleChecker); ok {
				return c.CanManageDrives(ctx)
			}
			return runner.ErrDriveLifecycleUnavailable
		}
	}
	return runner.ErrDriveLifecycleUnavailable
}

// DriveHolder implements runner.DriveHolderChecker by asking the same substrate ReclaimDrive would use: the first
// local that is a DriveReclaimer. One that cannot answer is ErrDriveHolderUnknown, never "no holder".
func (o *Orchestrator) DriveHolder(ctx context.Context, mount types.DriveMount) (string, error) {
	for _, s := range o.locals() {
		if _, ok := s.(runner.DriveReclaimer); ok {
			if h, ok := s.(runner.DriveHolderChecker); ok {
				return h.DriveHolder(ctx, mount)
			}
			return "", runner.ErrDriveHolderUnknown
		}
	}
	return "", runner.ErrDriveHolderUnknown
}

// CheckFit implements runner.FitChecker by delegating to the first wired substrate that
// implements it, the same single fan-out ProbeDrive takes. A substrate with no fit to check
// (docker) is skipped; none at all answers runner.ErrFitUnsupported.
func (o *Orchestrator) CheckFit(ctx context.Context, res runner.Resources) (runner.Fit, error) {
	for _, s := range o.locals() {
		if fc, ok := s.(runner.FitChecker); ok {
			return fc.CheckFit(ctx, res)
		}
	}
	return runner.Fit{}, runner.ErrFitUnsupported
}

// Capabilities aggregates the substrates' ClassSupport into one Capabilities:
// the union of enforceable classes (strongest last) and the merged per-class
// substrate labels. A class is advertised only when SOME substrate enforces it.
//
// UserDrives AND ManagedFiles ARE THE CONJUNCTIONS, not unions: both are
// decided BEFORE a substrate is routed to (a drive request is refused before
// routing; the control plane decides the root-owned ceiling before a
// substrate is picked), so a union would let a deployment with one capable
// substrate promise something the orchestrator then routes to one that can't
// deliver it — the "previewed green, failed at dispatch" shape these flags
// exist to close. No substrates wired reads false, same reason.
//
// EphemeralDiskEnforcement follows the same rule in string form: the WEAKEST
// word any substrate reports wins, since one substrate that binds nothing
// makes the deployment unable to promise enforcement. Empty reads as `none`.
func (o *Orchestrator) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	caps := runner.Capabilities{
		Driver:   o.Name(),
		Resolved: map[types.ConfinementClass]string{},
		Freeze:   map[types.ConfinementClass]bool{},
	}
	locals := o.locals()
	drives := len(locals) > 0
	managed := len(locals) > 0
	extras, gated, recOnly, proxied := len(locals) > 0, len(locals) > 0, len(locals) > 0, len(locals) > 0
	var gatedRefusals []string // each substrate's reason it cannot hold, prefixed with its name
	var enforcement types.StorageEnforcement
	var mcpKinds []types.MachineKind // intersected: one executor without a kind takes it from all (mcp_sandbox.go)
	seen := map[types.ConfinementClass]bool{}
	var classes []types.ConfinementClass
	for i, s := range locals {
		cs, err := o.classesFor(ctx, s)
		if err != nil {
			return runner.Capabilities{}, fmt.Errorf("orchestrator: %s classes: %w", s.Name(), err)
		}
		for _, c := range cs.Classes {
			if !seen[c] {
				seen[c] = true
				classes = append(classes, c)
				// Freeze is decided by the substrate substrateFor ROUTES the
				// class to (the first to list it), so a later substrate's
				// claim can never vouch for runs it will not receive. An
				// absent entry reads false.
				caps.Freeze[c] = cs.Freeze[c]
			}
		}
		for k, v := range cs.Resolved {
			// First substrate to claim a class wins its label (deterministic).
			if _, ok := caps.Resolved[k]; !ok {
				caps.Resolved[k] = v
			}
		}
		caps.StructuralEgress = caps.StructuralEgress || cs.StructuralEgress
		caps.NetworkPolicy = caps.NetworkPolicy || cs.NetworkPolicy
		caps.NetworkPolicyAcknowledged = caps.NetworkPolicyAcknowledged || cs.NetworkPolicyAcknowledged
		caps.NetworkPolicyCheck = runner.WorseNetPolCheck(caps.NetworkPolicyCheck, cs.NetworkPolicyCheck)
		caps.SessionRecording = caps.SessionRecording || cs.SessionRecording
		caps.ExecOutputUncaptured = caps.ExecOutputUncaptured || cs.ExecOutputUncaptured
		caps.UntaintedPools = append(caps.UntaintedPools, cs.UntaintedPools...)
		caps.ClassNetworkPolicyChecks = append(caps.ClassNetworkPolicyChecks, cs.ClassNetworkPolicyChecks...)
		caps.AnyNodeClasses = append(caps.AnyNodeClasses, cs.AnyNodeClasses...)
		caps.Hardening = mergeHardening(caps.Hardening, cs.Hardening)
		drives = drives && cs.UserDrives
		managed = managed && cs.ManagedFiles
		extras, gated, recOnly, proxied = extras && cs.ExtraContainers, gated && cs.GatedStart, recOnly && cs.RecordingOnly && cs.SessionRecording, proxied && cs.ProxiedExtraContainers
		if cs.GatedStartRefusal != "" {
			gatedRefusals = append(gatedRefusals, s.Name()+": "+cs.GatedStartRefusal)
		}
		mcpKinds = intersectMCPKinds(i, mcpKinds, cs.MCPSandboxKinds)
		if i == 0 || ephemeralRank(cs.EphemeralDiskEnforcement) < ephemeralRank(enforcement) {
			enforcement = cs.EphemeralDiskEnforcement
		}
	}
	caps.UserDrives, caps.ManagedFiles = drives, managed
	caps.PodAdoption = o.podAdoption(ctx, locals) // the routing substrate's alone, never merged
	caps.ExtraContainers, caps.GatedStart, caps.RecordingOnly, caps.ProxiedExtraContainers = extras, gated, recOnly, proxied
	caps.GatedStartRefusal = strings.Join(gatedRefusals, "; ")
	caps.MCPSandboxKinds = mcpKinds
	caps.EphemeralDiskEnforcement = enforcement
	// Strongest last regardless of substrate order.
	sort.Slice(classes, func(i, j int) bool { return classes[i].Rank() < classes[j].Rank() })
	caps.ConfinementClasses = classes
	return caps, nil
}

// ephemeralRank orders the ephemeral-disk enforcement words STRONGEST-HIGHEST so
// Capabilities can pick the weakest across substrates. Only three words can reach
// this field; anything else — including the drive-only `request`/`external` and
// the empty value — ranks weakest, which is the safe half (never overclaim).
func ephemeralRank(e types.StorageEnforcement) int {
	switch e {
	case types.StorageEnforcementFilesystem:
		return 2
	case types.StorageEnforcementEviction:
		return 1
	default:
		return 0
	}
}

// RunnerFacts is the registered runner's own advertised facts; false when it is not registered, is
// offline or has advertised nothing.
func (o *Orchestrator) RunnerFacts(runnerID string) (runner.TargetFacts, bool) {
	sub, ok := o.runnerSubstrate(substrate.RemotePrefix + runnerID)
	if !ok {
		return runner.TargetFacts{}, false
	}
	adv, ok := sub.(substrate.Advertiser)
	if !ok {
		return runner.TargetFacts{}, false
	}
	return adv.Advertised()
}

// local is the deployment's own executor of that name.
func (o *Orchestrator) local(executor string) (substrate.Substrate, bool) {
	i := slices.IndexFunc(o.locals(), func(s substrate.Substrate) bool { return s.Name() == executor })
	if i < 0 {
		return nil, false
	}
	return o.locals()[i], true
}

// ExecutorFacts is the classes one configured executor can enforce now; false when it is not one of
// this deployment's executors, or cannot report (with ProbeErr set).
func (o *Orchestrator) ExecutorFacts(ctx context.Context, executor string) (runner.TargetFacts, bool) {
	sub, ok := o.local(executor)
	if !ok {
		return runner.TargetFacts{}, false
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return runner.TargetFacts{ProbeErr: err}, false
	}
	_, keeps := sub.(runner.SandboxEnder)
	var freeze map[types.ConfinementClass]bool
	if _, ok := sub.(runner.Freezer); ok {
		freeze = maps.Clone(cs.Freeze)
	}
	return runner.TargetFacts{Classes: slices.Clone(cs.Classes), EphemeralDiskEnforcement: cs.EphemeralDiskEnforcement, Freeze: freeze,
		KeepsEnded: keeps, UserDrives: cs.UserDrives, Records: cs.SessionRecording, RecordingOnly: cs.SessionRecording && cs.RecordingOnly, ExecOutputUncaptured: cs.ExecOutputUncaptured, GPU: maps.Clone(cs.GPU), StagesInputs: runner.SubstrateStagesInputs(sub.Name()), ExecLessClasses: runner.ExecLessOf(cs.Resolved)}, true
}

// MeasureExecutor implements runner.ExecutorMeasurer: what one configured executor has, when its
// substrate can say (runner.Measurer); all zero otherwise.
func (o *Orchestrator) MeasureExecutor(ctx context.Context, executor string) (types.RunnerAmounts, error) {
	sub, ok := o.local(executor)
	if !ok {
		return types.RunnerAmounts{}, fmt.Errorf("%w: %q is not an executor of this deployment", runner.ErrExecutorUnavailable, executor)
	}
	if m, ok := sub.(runner.Measurer); ok {
		return m.Measure(ctx)
	}
	return types.RunnerAmounts{}, nil
}

// CreateSandboxOn creates the sandbox on the named configured executor only. An executor this
// deployment does not run, or one that cannot enforce the run's class, fails
// runner.ErrExecutorUnavailable: the run was admitted against that executor, so no other serves it.
func (o *Orchestrator) CreateSandboxOn(ctx context.Context, executor string, spec runner.SandboxSpec) (runner.Sandbox, error) {
	sub, ok := o.local(executor)
	if !ok {
		return runner.Sandbox{}, fmt.Errorf("%w: %q is not an executor of this deployment", runner.ErrExecutorUnavailable, executor)
	}
	class := spec.ConfinementClass
	if class == "" {
		class = types.CC1
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return runner.Sandbox{}, fmt.Errorf("%w: %s: %v", runner.ErrExecutorUnavailable, executor, err)
	}
	if !slices.Contains(cs.Classes, class) {
		return runner.Sandbox{}, fmt.Errorf("%w: %s cannot enforce class %s", runner.ErrExecutorUnavailable, executor, class)
	}
	return o.createOn(ctx, sub, spec)
}

// CreateSandbox routes to a substrate that can enforce the requested class, then
// delegates and records ref->substrate for subsequent lifecycle ops. A spec
// naming a RunnerID goes to that runner's substrate instead, or fails
// runner.ErrRunnerOffline when it is not registered: a placement is honoured
// or refused, never substituted.
func (o *Orchestrator) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	var sub substrate.Substrate
	var err error
	if spec.RunnerID != "" {
		sub, err = o.substrateForRunner(spec.RunnerID)
	} else {
		sub, err = o.substrateFor(ctx, spec.ConfinementClass)
	}
	if err != nil {
		return runner.Sandbox{}, err
	}
	return o.createOn(ctx, sub, spec)
}

// ExecOutputUncapturedFor implements runner.ExecOutputReporter. Once the
// sandbox exists the substrate that holds ref answers; before the create, the
// substrate CreateSandbox routes class to (substrateFor, the same first match).
// A local ref that no longer resolves (its row goes at teardown) falls back to
// the class's substrate, where the run was routed; a runner's ref never does.
// known is false when that substrate cannot be named or its capabilities read.
func (o *Orchestrator) ExecOutputUncapturedFor(ctx context.Context, ref string, class types.ConfinementClass) (uncaptured, known bool) {
	var sub substrate.Substrate
	var err error
	if ref != "" {
		sub, err = o.subForRef(ctx, ref)
	}
	if remote := strings.HasPrefix(ref, substrate.RemotePrefix); ref == "" || (err != nil && !remote) {
		sub, err = o.substrateFor(ctx, class)
	}
	if err != nil {
		return false, false
	}
	cs, err := o.classesFor(ctx, sub)
	if err != nil {
		return false, false
	}
	return cs.ExecOutputUncaptured, true
}

// createOn creates the sandbox on sub and records ref->substrate.
func (o *Orchestrator) createOn(ctx context.Context, sub substrate.Substrate, spec runner.SandboxSpec) (runner.Sandbox, error) {
	if err := o.refuseUnfit(ctx, sub, spec); err != nil {
		return runner.Sandbox{}, err
	}
	sb, err := sub.CreateSandbox(ctx, spec)
	if err != nil {
		return runner.Sandbox{}, err
	}
	o.mu.Lock()
	o.byRef[sb.Ref] = sub
	o.mu.Unlock()
	// Write-through BEFORE the sandbox is handed out: fail closed rather than
	// return a live sandbox the kill switch could not find after a restart.
	if o.refStore != nil {
		if perr := o.refStore.PutRef(ctx, sb.Ref, sub.Name()); perr != nil {
			o.forget(ctx, sb.Ref, false)
			_ = sub.KillSandbox(ctx, sb.Ref) // best-effort teardown of the untracked sandbox
			return runner.Sandbox{}, fmt.Errorf("orchestrator: persist ref %q -> %s: %w", sb.Ref, sub.Name(), perr)
		}
	}
	return sb, nil
}

// substrateForRunner is the registered substrate of runnerID.
func (o *Orchestrator) substrateForRunner(runnerID string) (substrate.Substrate, error) {
	if s, ok := o.runnerSubstrate(substrate.RemotePrefix + runnerID); ok {
		return s, nil
	}
	return nil, fmt.Errorf("%w: runner %s is not registered", runner.ErrRunnerOffline, runnerID)
}

// substrateFor returns the first substrate that advertises the class (CC1 when
// none is named). Fails closed when none can enforce it (never silently
// downgrade).
func (o *Orchestrator) substrateFor(ctx context.Context, class types.ConfinementClass) (substrate.Substrate, error) {
	if class == "" {
		class = types.CC1
	}
	var probeErrs []error
	for _, s := range o.locals() {
		cs, err := o.classesFor(ctx, s)
		if err != nil {
			// A substrate that can't report capabilities can't be selected, but
			// RETAIN the cause so a real probe failure (e.g. "docker: info:
			// <daemon down>") is not masked by the generic message below. This is
			// diagnostic only — fail-closed selection semantics are unchanged.
			probeErrs = append(probeErrs, fmt.Errorf("%s: %w", s.Name(), err))
			continue
		}
		for _, c := range cs.Classes {
			if c == class {
				return s, nil
			}
		}
	}
	if len(probeErrs) > 0 {
		return nil, fmt.Errorf("orchestrator: no confinement substrate can enforce class %q on this host (substrate probe failed: %w)", class, errors.Join(probeErrs...))
	}
	return nil, fmt.Errorf("orchestrator: no confinement substrate can enforce class %q on this host", class)
}

func (o *Orchestrator) Exec(ctx context.Context, ref string, argv []string) (string, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return "", err
	}
	return s.Exec(ctx, ref, argv)
}

func (o *Orchestrator) Wait(ctx context.Context, ref string) (int, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return 0, err
	}
	return s.Wait(ctx, ref)
}

func (o *Orchestrator) Attach(ctx context.Context, ref string, opts runner.AttachOptions) (runner.Session, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.Attach(ctx, ref, opts)
}

// ExecStream is a pure pass-through by ref resolution, mirroring Attach: route
// to the substrate that owns ref and delegate.
func (o *Orchestrator) ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	return s.ExecStream(ctx, ref, spec)
}

// DialDesktop forwards to ref's substrate when it implements runner.DesktopDialer.
func (o *Orchestrator) DialDesktop(ctx context.Context, ref string) (io.ReadWriteCloser, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	d, ok := s.(runner.DesktopDialer)
	if !ok {
		return nil, runner.ErrDesktopUnsupported
	}
	return d.DialDesktop(ctx, ref)
}

// RecoverOutput forwards a run's output recovery to ref's substrate when it
// implements runner.OutputRecoverer; one that does not has nothing to read.
func (o *Orchestrator) RecoverOutput(ctx context.Context, ref string, w io.Writer) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	rc, ok := s.(runner.OutputRecoverer)
	if !ok {
		return runner.ErrOutputUnrecoverable
	}
	return rc.RecoverOutput(ctx, ref, w)
}

func (o *Orchestrator) Status(ctx context.Context, ref string) (runner.Status, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return runner.Status{}, err
	}
	return s.Status(ctx, ref)
}

func (o *Orchestrator) AgentStatus(ctx context.Context, ref, agentExecID string) (runner.Status, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return runner.Status{}, err
	}
	return s.AgentStatus(ctx, ref, agentExecID)
}

func (o *Orchestrator) StopSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	err = s.StopSandbox(ctx, ref)
	o.forget(ctx, ref, err == nil)
	return err
}

// EndSandbox forwards the lease end to ref's substrate when it can keep a
// stopped sandbox. The route is kept: the sandbox still exists, and a later
// Stop/Kill must still find its substrate.
func (o *Orchestrator) EndSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	ender, ok := s.(runner.SandboxEnder)
	if !ok {
		return runner.ErrEndUnsupported
	}
	return ender.EndSandbox(ctx, ref)
}

// StopProxy forwards a lost run's proxy removal to ref's substrate when it can
// keep the rest of the sandbox. The route is kept, as for EndSandbox.
func (o *Orchestrator) StopProxy(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	stopper, ok := s.(runner.ProxyStopper)
	if !ok {
		return runner.ErrEndUnsupported
	}
	return stopper.StopProxy(ctx, ref)
}

// CanReplaceProxy asks ref's substrate whether it can replace a proxy in
// place (runner.ProxyReviver).
func (o *Orchestrator) CanReplaceProxy(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	rv, ok := s.(runner.ProxyReviver)
	if !ok {
		return runner.ErrReviveUnsupported
	}
	return rv.CanReplaceProxy(ctx, ref)
}

// ReplaceProxy forwards a proxy replacement to ref's substrate; see
// CanReplaceProxy. The route is kept: the agent is the same sandbox.
func (o *Orchestrator) ReplaceProxy(ctx context.Context, ref string, cfgJSON []byte) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	rv, ok := s.(runner.ProxyReviver)
	if !ok {
		return runner.ErrReviveUnsupported
	}
	return rv.ReplaceProxy(ctx, ref, cfgJSON)
}

// EnsureProxyImage ensures every substrate's proxy sidecar image ahead of a
// revive claim (runner.ProxyReviver), not just the one ref's own substrate:
// this runs BEFORE the claim identifies which run it is for, and pulling an
// already-present image is a cheap local check. There is exactly one
// revivable substrate today; this loops in case a future one joins it.
func (o *Orchestrator) EnsureProxyImage(ctx context.Context) error {
	for _, s := range o.locals() {
		if rv, ok := s.(runner.ProxyReviver); ok {
			if err := rv.EnsureProxyImage(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// Selftest forwards a BYOI selftest to ref's substrate when it runs one of its
// own (runner.Selftester).
func (o *Orchestrator) Selftest(ctx context.Context, ref string) (int, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return 0, err
	}
	st, ok := s.(runner.Selftester)
	if !ok {
		return 0, runner.ErrSelftestUnsupported
	}
	return st.Selftest(ctx, ref)
}

// LocalAttach forwards a local attach to ref's substrate when it runs one of its own
// (runner.LocalAttacher).
func (o *Orchestrator) LocalAttach(ctx context.Context, ref string, req runner.LocalAttachRequest) (runner.LocalSession, error) {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return nil, err
	}
	la, ok := s.(runner.LocalAttacher)
	if !ok {
		return nil, runner.ErrLocalAttachUnsupported
	}
	return la.LocalAttach(ctx, ref, req)
}

// StartSandbox forwards a kept agent's restart to ref's substrate when it can
// start one again (runner.SandboxStarter). The route is kept.
func (o *Orchestrator) StartSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	st, ok := s.(runner.SandboxStarter)
	if !ok {
		return runner.ErrReviveUnsupported
	}
	return st.StartSandbox(ctx, ref)
}

// FreezeSandbox forwards a pause to ref's substrate when it implements
// runner.Freezer (Docker/runc today). The route is kept: the sandbox still
// exists, paused, and Thaw/Stop/Kill must still find its substrate.
func (o *Orchestrator) FreezeSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	f, ok := s.(runner.Freezer)
	if !ok {
		return runner.ErrFreezeUnsupported
	}
	return f.FreezeSandbox(ctx, ref)
}

// ThawSandbox forwards a resume to ref's substrate; see FreezeSandbox.
func (o *Orchestrator) ThawSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	f, ok := s.(runner.Freezer)
	if !ok {
		return runner.ErrFreezeUnsupported
	}
	return f.ThawSandbox(ctx, ref)
}

// SampleCPU implements runner.ActivitySampler by handing each substrate its own
// refs, one SampleCPU call per substrate. A substrate with no sampler gives no
// readings; a ref that cannot be routed has none. ErrActivityUnavailable in the
// answer means a substrate that was asked has no CPU signal, and the readings
// of the others are still returned. With no sampler wired at all it is
// unavailable. A nil refs probes every sampling substrate once.
func (o *Orchestrator) SampleCPU(ctx context.Context, refs []string) (map[string]float64, error) {
	byName := map[string][]string{}
	for _, ref := range refs {
		if s, err := o.subForRef(ctx, ref); err == nil {
			byName[s.Name()] = append(byName[s.Name()], ref)
		}
	}
	out := map[string]float64{}
	var errs []error
	asked := false
	for _, s := range o.locals() {
		subRefs, routed := byName[s.Name()]
		smp, ok := s.(runner.ActivitySampler)
		if !ok || (refs != nil && !routed) {
			continue
		}
		asked = true
		got, err := smp.SampleCPU(ctx, subRefs)
		maps.Copy(out, got)
		if err != nil {
			errs = append(errs, err)
		}
	}
	if !asked && refs == nil {
		errs = append(errs, runner.ErrActivityUnavailable)
	}
	return out, errors.Join(errs...)
}

// BatchSample is true only when every substrate that can sample reads all its
// sandboxes in one call; one that charges per ref sets the budget for all.
func (o *Orchestrator) BatchSample() bool {
	sampling := false
	for _, s := range o.locals() {
		if smp, ok := s.(runner.ActivitySampler); ok {
			if !smp.BatchSample() {
				return false
			}
			sampling = true
		}
	}
	return sampling
}

func (o *Orchestrator) KillSandbox(ctx context.Context, ref string) error {
	s, err := o.subForRef(ctx, ref)
	if err != nil {
		return err
	}
	err = s.KillSandbox(ctx, ref)
	o.forget(ctx, ref, err == nil)
	return err
}

// SweepOrphanedSandboxes forwards the control plane's crash-orphan sandbox
// sweep (api.SandboxOrphanSweeper) to every substrate that implements it,
// summing the counts. A substrate without the optional capability (a future
// non-OCI VMM, a test fake) is skipped — docker is the one that owns per-run
// containers keyed by the wardyn.run-id label. This makes the Orchestrator
// satisfy the sweeper interface even though the concrete implementation is
// build-tagged behind a substrate.
//
// Runners are swept too, under the same rule and age: a run whose create died
// with runnerd leaves its proxy pod on the runner, and nothing else reaches it.
// The runner lists only what it created and removes only the ids the org names;
// an offline runner is skipped.
func (o *Orchestrator) SweepOrphanedSandboxes(ctx context.Context, minAge time.Duration, isOrphan func(runID uuid.UUID) bool) (int, error) {
	var total int
	var errs []error
	for _, s := range o.snapshot() {
		sw, ok := s.(interface {
			SweepOrphanedSandboxes(context.Context, time.Duration, func(uuid.UUID) bool) (int, error)
		})
		if !ok {
			continue
		}
		n, err := sw.SweepOrphanedSandboxes(ctx, minAge, isOrphan)
		total += n
		if err != nil && !errors.Is(err, runner.ErrRunnerOffline) {
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

// SweepOrphanedSandboxesHolding is SweepOrphanedSandboxes with a hold (api.SandboxOrphanHolder): a substrate that
// implements the holding sweep gets held and its held count is summed; any other substrate gets the plain sweep, so
// server Kubernetes and every runner keep today's behaviour.
func (o *Orchestrator) SweepOrphanedSandboxesHolding(ctx context.Context, minAge time.Duration, isOrphan, held func(uuid.UUID) bool) (int, int, error) {
	type holder interface {
		SweepOrphanedSandboxesHolding(context.Context, time.Duration, func(uuid.UUID) bool, func(uuid.UUID) bool) (int, int, error)
	}
	type plain interface {
		SweepOrphanedSandboxes(context.Context, time.Duration, func(uuid.UUID) bool) (int, error)
	}
	var total, heldN int
	var errs []error
	for _, s := range o.snapshot() {
		var n, h int
		var err error
		switch sw := s.(type) {
		case holder:
			n, h, err = sw.SweepOrphanedSandboxesHolding(ctx, minAge, isOrphan, held)
		case plain:
			n, err = sw.SweepOrphanedSandboxes(ctx, minAge, isOrphan)
		default:
			continue
		}
		total, heldN = total+n, heldN+h
		if err != nil && !errors.Is(err, runner.ErrRunnerOffline) {
			errs = append(errs, err)
		}
	}
	return total, heldN, errors.Join(errs...)
}

// forget drops the in-memory route and, when the sandbox was actually torn
// down, best-effort deletes the durable row so the table doesn't grow without
// bound. A delete error never fails a stop/kill: a stale row is garbage, not a
// routing hazard, and rehydrating it later is harmless.
func (o *Orchestrator) forget(ctx context.Context, ref string, tornDown bool) {
	o.mu.Lock()
	delete(o.byRef, ref)
	o.mu.Unlock()
	if tornDown && o.refStore != nil {
		_ = o.refStore.DeleteRef(ctx, ref)
	}
}
