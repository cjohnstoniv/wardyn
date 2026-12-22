// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package remote is the organisation's view of one registered runner: a
// substrate.Substrate that carries every call over a Transport to a
// wardyn-runnerd and maps the runner's typed errors back to the runner package's
// sentinels. It decides nothing; the org dispatches, the runner executes.
package remote

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// VMNoFolderShare refuses a Linux VM run that carries a folder on a runner whose caps do not say it
// shares one into the guest (virtiofs): the org's placement says it at create, and here at dispatch.
const VMNoFolderShare = "this runner cannot share a folder into a Linux VM sandbox: its version predates folder shares into VMs, or its QEMU image has no working virtiofsd"

// VMNoDriveShare refuses a Linux VM run that carries a drive on a runner whose caps do not say it can
// share one into the guest.
const VMNoDriveShare = "This runner's version can't attach drives to a Linux VM. Update the runner, or run without drives."

// SelftestUnsupportedMsg is the refusal of a selftest by a runner too old to run one. The server keeps this
// sentence in the selftest's audit row and the run's failure hint, since it says what to do.
const SelftestUnsupportedMsg = "this runner does not support the BYOI selftest; upgrade it to run BYOI images"

// MacOSVMNotOffered refuses a macOS VM run on a runner whose caps carry no MacOSVM; runner is how the
// sentence names it.
func MacOSVMNotOffered(runner string) string {
	return runner + " doesn't offer macOS VMs: it is older than 0.10, or macOS VMs aren't turned on for it."
}

var (
	errOffline = fmt.Errorf("%w: no session", runner.ErrRunnerOffline)

	// ErrResidentLeak refuses a CreateSandbox whose payload would carry a value
	// already delivered to the runner as runner_resident: the spec names such a
	// grant by placeholder, and the value travels only in DeliverResident.
	ErrResidentLeak = errors.New("remote: a runner_resident value is in the CreateSandbox payload")
	// ErrForeignRef refuses a ref that is not this runner's.
	ErrForeignRef = errors.New("remote: ref does not belong to this runner")
	// ErrUnsupportedStream refuses a runner-opened stream the substrate does not serve.
	ErrUnsupportedStream = errors.New("remote: unsupported stream")
)

// Options are the seams the runner hub fills.
type Options struct {
	// Queue durably records an action to apply when the runner reconnects. With
	// it set, a teardown issued while offline returns runner.ErrPendingOnRunner
	// (queued, not failed); without it, runner.ErrRunnerOffline.
	Queue func(ctx context.Context, kind types.RunnerActionKind, ref string) error
	// ExecutionGeneration verifies the immutable generation bound to this exact
	// dispatch context against its persisted operation. It must never select
	// the latest lease/row or allocate a new generation on an ambiguous retry.
	// Authenticated Hub admission requires this hook for Exec/Start dispatch.
	ExecutionGeneration func(ctx context.Context, method, ref string) (uuid.UUID, error)
	// Dispatch, when set, is read before every CreateSandbox CALL; an error
	// refuses the create before anything reaches the runner.
	Dispatch func(context.Context) error
	// OnEvent receives every runner event except `caps` (kept here) and
	// `waiting` (delivered to the create that owns it).
	OnEvent func(runnerwire.Event)
	// Relay takes a runner-opened relay stream as a net.Conn, tagged with the
	// session's authenticated runner id. It runs on the peer read loop, so it
	// must not block; an error refuses the stream. Nil refuses every relay.
	Relay func(runnerID string, conn net.Conn) error
	// OutputAccepted, when set, durably records that the org accepted run's
	// output up to accepted (an absolute end that only grows) before the
	// runner is told. It must be idempotent: a resent prefix repeats it.
	OutputAccepted func(ctx context.Context, run uuid.UUID, accepted int64) error
	// MacOSVMDisks, when set, takes the macOS VM disk reports a runner's stop, kill, end and sweep replies
	// carry. They are the runner's word; an older runner sends none.
	MacOSVMDisks func(ctx context.Context, reports []runner.MacOSVMDisk)
	// RunOutputLauncher, under high availability, reads where a run's output is kept: the replica whose process
	// holds the run's watcher lease. With it set, an output open with no sink here is forwarded there
	// (forwardOpen). Nil refuses such an open.
	RunOutputLauncher func(ctx context.Context, run uuid.UUID) (OutputLauncher, error)
	// OutputLease, under high availability, is the rule a sink is kept by: keep is whether this process may
	// keep serving run's sink, sole whether no other process holds the run's watcher lease fresh. The sink check
	// (checkSinks) and ServableOutput read it. Nil keeps every sink and runs no check.
	OutputLease func(ctx context.Context, run uuid.UUID) (keep, sole bool, err error)
	// OutputYielded runs once after a sink yields (OutputLease answered keep false) and before the sink is
	// finished, so the caller frees the run's tail first.
	OutputYielded func(run uuid.UUID)
	// OutputSinkCheck is the sink check's period; zero is outputSinkCheck.
	OutputSinkCheck time.Duration
	// SinkCheckReads is the sink checks' lease read slots, made by NewSinkCheckReads and shared by every Substrate
	// of the process, so N runners hold at most sinkCheckReads store connections, not N times that. Nil gives this
	// Substrate slots of its own.
	SinkCheckReads chan struct{}
}

// callTimeout bounds the calls an io-shaped method (Resize, ExecSession.Wait)
// makes without a caller context. A variable only so a test can scale it.
var callTimeout = 30 * time.Second

// Substrate is one runner as a substrate.Substrate.
type Substrate struct {
	id   string
	t    Transport
	opts Options

	mu       sync.Mutex
	caps     *runnerwire.Caps
	peerCaps peerCapsRead // the holder's answer to caps, while another replica holds the session
	// capsPeer is the session whose caps events publish: set at each attach (attachCaps), so a replaced
	// session's late report is dropped under mu, the same lock that publishes and clears caps.
	capsPeer *runnerwire.Peer
	outputs  map[uuid.UUID]*outputSink
	forwards map[uuid.UUID]*outputForward // sink-less output opens on their way to the run's launcher
	checking bool                         // the sink check loop is running
	sinkNext uuid.UUID                    // the first sink the last check did not start: the next one starts there
	readSlot chan struct{}                // the sink checks' lease read slots, held until each read returns (checkSinks)
	resident map[uuid.UUID]leafHashes     // SHA-256 of what DeliverResident delivered; never the value
	// vmKinds is the machine kind of each VM sandbox this substrate created, so a desktop or a pause is
	// gated by that kind's caps; a ref missing from it (created before a restart) is gated by either.
	vmKinds                    map[string]types.MachineKind
	requireExecutionGeneration bool
}

// New builds the substrate of runnerID over t.
func New(runnerID string, t Transport, opts Options) *Substrate {
	s := &Substrate{id: runnerID, t: t, opts: opts, outputs: map[uuid.UUID]*outputSink{},
		forwards: map[uuid.UUID]*outputForward{}, resident: map[uuid.UUID]leafHashes{},
		vmKinds: map[string]types.MachineKind{}}
	t.SetHandler(s)
	return s
}

var (
	_ substrate.Substrate           = (*Substrate)(nil)
	_ runner.SandboxEnder           = (*Substrate)(nil)
	_ runner.ProxyStopper           = (*Substrate)(nil)
	_ runner.ProxyReviver           = (*Substrate)(nil)
	_ runner.ProxyReviverHashed     = (*Substrate)(nil)
	_ runner.ProxyReviverAt         = (*Substrate)(nil)
	_ runner.ProxyFencer            = (*Substrate)(nil)
	_ runner.ProxyGenerationStopper = (*Substrate)(nil)
	_ runner.SandboxStarter         = (*Substrate)(nil)
	_ runner.Selftester             = (*Substrate)(nil)
	_ runner.LocalAttacher          = (*Substrate)(nil)
	_ runner.SubstrateProber        = (*Substrate)(nil)
	_ runner.DriveProber            = (*Substrate)(nil)
	_ runner.OutputRecoverer        = (*Substrate)(nil)
)

// Name is "runner:<id>".
func (s *Substrate) Name() string { return placement.RunnerSubstrateName(s.id) }

// RunnerID is the runner's id.
func (s *Substrate) RunnerID() string { return s.id }

// Caps is the caps the attached session's runner process last advertised, if any: a fresh session clears them
// (attachCaps). While another replica holds the runner's session, by the holder view, it is that replica's answer
// (door method caps) for the session the view names, kept for peerCapsFor per session; a failed read, or a session
// the view still names after it was replaced, answers none, so capabilities are never guessed. The holder's read ends
// after peerLookupTimeout, the bound holderCaps already puts on it. A create, an import, a revive, or a stop or end
// at a policy generation does not read it: each is judged on the caps of the session it is sent on (pinCaps).
func (s *Substrate) Caps() (runnerwire.Caps, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), peerLookupTimeout)
	defer cancel()
	return s.CapsContext(ctx)
}

// CapsContext is Caps with the holder's read bound by ctx as well as by its own limit, so a caller that goes away
// stops waiting on an unreachable holder.
func (s *Substrate) CapsContext(ctx context.Context) (runnerwire.Caps, bool) {
	if l, ok := s.t.(*Link); ok && !l.HeldHere() {
		if route, held := l.holder(); held && route.ReplicaID != l.peerTransport().Self() {
			return s.holderCaps(ctx, l.peerTransport(), l.runner, route)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.caps == nil {
		return runnerwire.Caps{}, false
	}
	return *s.caps, true
}

// Advertised is the runner's last advertised classes and per-run capacity, false while it is offline
// or has advertised nothing, so a caller never reads the unknown as zero.
func (s *Substrate) Advertised() (runner.TargetFacts, bool) {
	c, ok := s.Caps()
	if !ok || !s.t.Online() {
		return runner.TargetFacts{}, false
	}
	// A capacity the runner did not report (either size zero or absent) is unknown, never zero: placement
	// then holds no candidate to it.
	advertised := c.CPUMillisMax > 0 && c.MemoryMiBMax > 0
	return runner.TargetFacts{Classes: slices.Clone(c.Support.Classes), InputsWithheld: InputsWithheld(c), CapacityAdvertised: advertised, CPUMillisMax: c.CPUMillisMax, MemoryMiBMax: c.MemoryMiBMax,
		EphemeralDiskEnforcement: c.Support.EphemeralDiskEnforcement, KeepsEnded: !c.EndsUnkept, UserDrives: c.Support.UserDrives,
		Records: c.Support.SessionRecording && c.Support.RecordPerRun, RecordsUnasked: c.Support.SessionRecording && !c.Support.RecordPerRun,
		RecordingOnly:  recordsOnly(c),
		RunsNamespaces: slices.Clone(c.RunsNamespaces), StagesInputs: c.StageInputs && slices.Contains(c.ProxySettings, runnerwire.ProxySettingRunInputs), ExecLessClasses: runner.ExecLessOf(c.Support.Resolved)}, true
}

// HandleEvent keeps the `caps` event and passes the rest to Options.OnEvent.
func (s *Substrate) HandleEvent(ev runnerwire.Event) {
	if ev.Kind == runnerwire.EventCaps {
		var c runnerwire.Caps
		if json.Unmarshal(ev.Data, &c) == nil {
			s.mu.Lock()
			s.caps = &c
			s.mu.Unlock()
		}
		return
	}
	if s.opts.OnEvent != nil {
		s.opts.OnEvent(ev)
	}
}

// attachCaps makes peer the only session whose caps publish, under the lock that publishes them. A fresh session
// also drops the caps the previous one reported: until the runner reports its own, Classes refuses a create as
// "no capabilities reported yet", so an older build is never judged on a newer one's caps. A resumed session is
// the same runner process and keeps them.
func (s *Substrate) attachCaps(peer *runnerwire.Peer, resumed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.capsPeer = peer
	if !resumed {
		s.caps = nil
	}
}

// handleSessionCaps publishes a caps event of from only while from is still the attached session. The check and
// the write are under one lock with attachCaps, so a callback of a replaced session that stalled before this point
// never puts its caps back after the replacement attached.
func (s *Substrate) handleSessionCaps(from *runnerwire.Peer, ev runnerwire.Event) {
	var c runnerwire.Caps
	if json.Unmarshal(ev.Data, &c) != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if from == nil || from != s.capsPeer {
		return // a replaced session's late report
	}
	s.caps = &c
}

// Classes serves the last `caps` event: no call is made.
func (s *Substrate) Classes(context.Context) (substrate.ClassSupport, error) {
	if !s.t.Online() {
		return substrate.ClassSupport{}, errOffline
	}
	c, ok := s.Caps()
	if !ok {
		return substrate.ClassSupport{}, fmt.Errorf("%w: no capabilities reported yet", runner.ErrRunnerOffline)
	}
	return c.Support, nil
}

func (s *Substrate) call(ctx context.Context, method string, args, result any, opts ...runnerwire.CallOption) error {
	return s.t.Call(ctx, method, args, result, opts...)
}

func (s *Substrate) own(ref string) error {
	if !strings.HasPrefix(ref, placement.RunnerRefPrefix(s.id)) {
		return fmt.Errorf("%w: %q", ErrForeignRef, ref)
	}
	return nil
}

func (s *Substrate) refCall(ctx context.Context, method, ref string, result any) error {
	if err := s.own(ref); err != nil {
		return err
	}
	return s.call(ctx, method, runnerwire.RefArgs{Ref: ref}, result)
}

// checkVMCaps refuses a VM spec for a runner whose caps c do not offer that kind. A VM is asked of
// no runner that has not said it starts VMs of that kind: an older one would refuse create_vm anyway,
// but this refusal names the reason and makes no call.
func checkVMCaps(c runnerwire.Caps, spec runner.SandboxSpec) error {
	if spec.MachineKind.IsMacOSVM() {
		if c.MacOSVM == nil {
			return runnerwire.Refuse("%s", MacOSVMNotOffered("This runner"))
		}
		if len(spec.Mounts) > 0 && !c.MacOSVM.Folders {
			return runnerwire.Refuse(runner.MacVMNoFolderShare)
		}
		return nil
	}
	// A Windows VM has its own caps, and nothing to share into the guest (the runner refuses a mount).
	if spec.MachineKind == types.MachineWindowsVM {
		if c.WindowsVM == nil {
			return runnerwire.Refuse("this runner does not offer Windows VM sandboxes: it is older than 0.11, or its operator has not turned them on")
		}
		return nil
	}
	if c.LinuxVM == nil {
		return runnerwire.Refuse("this runner does not offer Linux VM sandboxes: it is older than 0.10, or its operator has not turned them on")
	}
	// Nor a VM that carries a folder of a runner that cannot share one into the guest.
	if len(spec.Mounts) > 0 && !c.LinuxVM.Virtiofs {
		return runnerwire.Refuse(VMNoFolderShare)
	}
	if len(spec.Drives) > 0 && !c.LinuxVM.Drives {
		return runnerwire.Refuse(VMNoDriveShare)
	}
	return nil
}

// CreateSandbox sends the spec minus OnWaiting and ExecOutput. `waiting` events
// call spec.NotifyWaiting on this goroutine, in order, before it returns.
func (s *Substrate) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	if spec.KernelEnforce { // only the server's own Kubernetes driver enforces it; a runner would start without it
		return runner.Sandbox{}, runnerwire.Refuse("kernel.enforce: on runs only on the server's own Kubernetes cluster, not on a runner")
	}
	if s.opts.Dispatch != nil {
		if err := s.opts.Dispatch(ctx); err != nil {
			return runner.Sandbox{}, err
		}
	}
	// Every check below reads the caps of the one session the create is sent on.
	sess, c, err := s.pinCaps(ctx)
	if err != nil {
		return runner.Sandbox{}, err
	}
	if err := s.offersClass(c.Support, spec.ConfinementClass); err != nil {
		return runner.Sandbox{}, err
	}
	if err := refuseRecordingOnly(c, spec); err != nil {
		return runner.Sandbox{}, err
	}
	if err := checkContainersAndGate(c, spec); err != nil {
		return runner.Sandbox{}, err
	}
	guestSensorDropped := false
	if spec.ProxyConfig.GuestSensorToken != "" {
		guestSensorDropped = dropUnofferedGuestSensor(c, &spec)
	}
	if err := holdTrace(ctx, c, &spec); err != nil { // then CheckProxySettings
		return runner.Sandbox{}, err
	}
	if err := checkInputBytes(c, spec); err != nil {
		return runner.Sandbox{}, err
	}
	args := runnerwire.CreateSandboxArgs{Spec: spec, ExecOutput: spec.ExecOutput != nil}
	if err := s.refuseResident(spec.RunID, spec); err != nil {
		return runner.Sandbox{}, err
	}
	method := runnerwire.MethodCreateSandbox
	if spec.GateAgent {
		method = runnerwire.MethodCreateGated
	}
	if spec.MachineKind.IsVM() {
		if err := checkVMCaps(c, spec); err != nil {
			return runner.Sandbox{}, err
		}
		if spec.GateAgent {
			return runner.Sandbox{}, runner.ErrGatedStartUnsupported
		}
		method = runnerwire.MethodCreateVM
	}
	registered := s.registerOutput(spec)
	if judgedSendHook != nil {
		judgedSendHook()
	}
	var res runnerwire.CreateSandboxResult
	err = sess.Call(ctx, method, args, &res, runnerwire.WithEvents(func(ev runnerwire.Event) {
		var w runnerwire.Waiting
		if ev.Kind == runnerwire.EventWaiting && json.Unmarshal(ev.Data, &w) == nil {
			spec.NotifyWaiting(w.Detail)
		}
	}))
	if err == nil {
		err = s.own(res.Sandbox.Ref)
	}
	if err != nil {
		// A lost reply cannot tell whether the runner created the sandbox. Keep
		// the output cursor for a retry or reconnect instead of dropping its tail.
		// A refusal the runner itself answered created nothing, so its sink goes.
		if registered != nil && refusedCreate(err) {
			s.mu.Lock()
			if s.outputs[spec.RunID] == registered {
				delete(s.outputs, spec.RunID)
			}
			s.mu.Unlock()
		}
		return runner.Sandbox{}, err
	}
	if spec.MachineKind.IsVM() {
		s.mu.Lock()
		s.vmKinds[res.Sandbox.Ref] = spec.MachineKind
		s.mu.Unlock()
	}
	if spec.ExecOutput != nil {
		s.mu.Lock()
		sink := s.outputs[spec.RunID] // registered here or by an earlier try of this create
		s.mu.Unlock()
		s.setSinkRef(sink, res.Sandbox.Ref)
	}
	if guestSensorDropped {
		res.Sandbox.GuestSensor, res.Sandbox.GuestSensorReason = runner.GuestSensorUnsupported, guestSensorRunnerUnsupported
	}
	return res.Sandbox, nil
}

// refusedCreate is whether err is the runner's own reply declining the create (refused, or an image of
// the wrong architecture), as opposed to a dropped link or an internal failure after which it may
// have created the sandbox.
func refusedCreate(err error) bool {
	var re *runnerwire.Error
	return errors.As(err, &re) && (re.Code == runnerwire.CodeRefused || re.Code == runnerwire.CodeImageArch)
}

// offersClass refuses a class cs does not advertise.
func (s *Substrate) offersClass(cs substrate.ClassSupport, class types.ConfinementClass) error {
	if class == "" {
		class = types.CC1
	}
	if slices.Contains(cs.Classes, class) {
		return nil
	}
	return fmt.Errorf("remote: %s does not advertise class %q", s.Name(), class)
}

// ProxySettingError refuses a CreateSandbox whose spec sets a run proxy setting
// the runner does not name in Caps.ProxySettings: an older runner would start
// the run's proxy without it.
type ProxySettingError struct {
	Setting string
	// ProxyImage: the runner's release names Setting, and this runner withholds it because its proxy image is not
	// provably a release image that loads the key (proxyImageGated), so upgrading wardyn-runnerd does not help.
	ProxyImage bool
	// DigestPin: the runner's wardyn-runnerd carries release digests (ProxyDigestRelease or later), so naming a mirror's copy by
	// the release digest is a remedy it accepts. Meaningful only with ProxyImage.
	DigestPin bool
}

// ProxyDigestRelease is the first release whose standalone and macOS wardyn-runnerd carries the release proxy digests, so
// accepts a mirror's copy named by digest. An earlier runner refuses any digest.
const ProxyDigestRelease = "0.11.0-rc.12"

// ProxyDigestPin reports whether a runner at version carries release digests (ProxyDigestRelease or later).
func ProxyDigestPin(version string) bool { return runner.ReleaseAtLeast(version, ProxyDigestRelease) }

func (e *ProxySettingError) Error() string {
	if e.ProxyImage {
		// Only a released standalone or macOS wardyn-runnerd at ProxyDigestRelease or later carries release digests, so the
		// digest pin is offered for those alone; an earlier runner is told to upgrade, or to name the release image by tag.
		if e.DigestPin {
			return "this runner's proxy image cannot carry " + e.Setting + ": its wardyn-runnerd is current, but Wardyn cannot prove the image " +
				"is the runner's release proxy image (name " + runner.ReleaseProxyRepo + " by tag, or, on a released standalone or macOS runner, " +
				"a mirror's copy by the release digest)"
		}
		return "this runner's proxy image cannot carry " + e.Setting + ": Wardyn cannot prove the image is the runner's release proxy image " +
			"(name " + runner.ReleaseProxyRepo + " by tag, or upgrade its wardyn-runnerd to " + ProxyDigestRelease +
			" or later to name a mirror's copy by digest)"
	}
	return "this runner's wardyn-runnerd is too old for " + e.Setting + "; upgrade it"
}

// proxyImageGated is each run proxy setting a runner names only while its proxy image provably loads the key
// (runner.ProxyImageLoads, runner.RunInputsProxyImage), with the first release whose runner names it.
var proxyImageGated = map[string]string{
	runnerwire.ProxySettingRunInputs:        "0.11.0-rc.11",
	runnerwire.ProxySettingTrace:            "0.11.0-rc.11",
	runnerwire.ProxySettingADOCLITenant:     "0.11.0-rc.12",
	runnerwire.ProxySettingTLSPostQuantum:   "0.11.0-rc.13",
	runnerwire.ProxySettingLLMSecretHeaders: "0.12.0-rc.1",
}

// NewProxySettingError is the refusal of setting on a runner whose caps c do not carry it (Caps.Carries). A runner at or
// after the release that introduced an image-gated setting, and that names other settings, withholds it for its proxy
// image; one that names it and still does not carry it (trace with no proven image, an rc.11 runner) is too old.
func NewProxySettingError(c runnerwire.Caps, setting string) *ProxySettingError {
	first, gated := proxyImageGated[setting]
	image := gated && len(c.ProxySettings) > 0 && runner.ReleaseAtLeast(c.Version, first) && !slices.Contains(c.ProxySettings, setting)
	return &ProxySettingError{Setting: setting, ProxyImage: image, DigestPin: image && ProxyDigestPin(c.Version)}
}

// CheckProxySettings refuses a proxy config that sets a run proxy setting caps c does not carry, or a laptop
// local model on a port c does not allow. An unset setting is never checked. A create (the spec) and a revive
// (runner.ProxySettingsOf of its stored config) both run it, and so does the org before a revive's claim.
func CheckProxySettings(c runnerwire.Caps, pc runner.ProxyConfig) error {
	for _, setting := range runnerwire.ProxySettingsSet(pc) {
		if !c.Carries(setting) {
			return NewProxySettingError(c, setting)
		}
	}
	if !runnerwire.LocalModelRelayNeeded(pc) {
		return nil
	}
	if !slices.Contains(c.ProxySettings, runnerwire.ProxySettingLocalModelRelay) {
		return &ProxySettingError{Setting: runnerwire.ProxySettingLocalModelRelay}
	}
	for _, raw := range slices.Sorted(maps.Keys(pc.LocalModels)) {
		if !pc.LocalModels[raw].AllowOnLaptopRunners {
			continue
		}
		if port, err := types.LaptopModelPort(raw); err != nil || !slices.Contains(c.LocalModelPorts, port) {
			return &LocalModelPortError{Port: port}
		}
	}
	return nil
}

// LocalModelPortError refuses a CreateSandbox whose laptop local model is on a port the person has not
// allowed on their runner (wardyn-runnerd --local-model-port); none is allowed until they set one.
type LocalModelPortError struct{ Port uint16 }

func (e *LocalModelPortError) Error() string {
	return fmt.Sprintf("this runner does not allow the local model server's port %d; its person allows it with wardyn-runnerd --local-model-port %d", e.Port, e.Port)
}

// refuseResident fails the create when any leaf of the spec (a string, a
// []byte or a map value, at any depth) is exactly a value already delivered for
// the run as runner_resident. Only SHA-256 of delivered values is kept.
func (s *Substrate) refuseResident(runID uuid.UUID, spec runner.SandboxSpec) error {
	s.mu.Lock()
	hashes := s.resident[runID]
	s.mu.Unlock()
	if len(hashes) == 0 {
		return nil
	}
	if walkLeaves(reflect.ValueOf(spec), func(leaf []byte) bool { return hashes.has(leaf) }) {
		return ErrResidentLeak
	}
	return nil
}

func (s *Substrate) Exec(ctx context.Context, ref string, argv []string) (string, error) {
	if err := s.own(ref); err != nil {
		return "", err
	}
	generation, err := s.executionGeneration(ctx, runnerwire.MethodExec, ref)
	if err != nil {
		return "", err
	}
	var res runnerwire.ExecResult
	if err := s.callFor(ctx, runnerwire.MethodExec, runnerwire.ExecArgs{Ref: ref, Argv: argv, ExecutionGeneration: generation}, &res); err != nil {
		return "", err
	}
	return res.ExecID, nil
}

// Selftest runs the BYOI selftest on the runner under the task's issued
// generation, which the runner checks and does not spend. A runner that does
// not advertise it is refused here, so the check is never skipped.
func (s *Substrate) Selftest(ctx context.Context, ref string) (int, error) {
	if err := s.own(ref); err != nil {
		return 0, err
	}
	if c, ok := s.Caps(); !ok || !c.BYOISelftest {
		return 0, runnerwire.Refuse(SelftestUnsupportedMsg)
	}
	generation, err := s.executionGeneration(ctx, runnerwire.MethodSelftest, ref)
	if err != nil {
		return 0, err
	}
	var res runnerwire.SelftestResult
	if err := s.callFor(ctx, runnerwire.MethodSelftest, runnerwire.SelftestArgs{Ref: ref, ExecutionGeneration: generation}, &res); err != nil {
		return 0, err
	}
	return res.ExitCode, nil
}

// Wait is a long call: a link drop answers runner.ErrRunnerOffline, which is
// transient (the runner also sends a durable agent_exit event).
func (s *Substrate) Wait(ctx context.Context, ref string) (int, error) {
	var res runnerwire.WaitResult
	if err := s.refCall(ctx, runnerwire.MethodWait, ref, &res); err != nil {
		return 0, err
	}
	return res.ExitCode, nil
}

func (s *Substrate) Status(ctx context.Context, ref string) (runner.Status, error) {
	var st runner.Status
	err := s.refCall(ctx, runnerwire.MethodStatus, ref, &st)
	return st, err
}

func (s *Substrate) AgentStatus(ctx context.Context, ref, agentExecID string) (runner.Status, error) {
	if err := s.own(ref); err != nil {
		return runner.Status{}, err
	}
	var st runner.Status
	err := s.call(ctx, runnerwire.MethodAgentStatus, runnerwire.AgentStatusArgs{Ref: ref, AgentExecID: agentExecID}, &st)
	return st, err
}

// teardown calls a verb that keeps working while the runner is away: offline,
// it is queued as a pending action and answers runner.ErrPendingOnRunner.
func (s *Substrate) teardown(ctx context.Context, method string, kind types.RunnerActionKind, ref string) error {
	return s.teardownAt(ctx, method, kind, ref, 0)
}

// teardownQueueBound bounds queueing a teardown for the runner's next session, on a context the caller's expiry does
// not cancel.
const teardownQueueBound = 5 * time.Second

// teardownAt is teardown naming the policy generation the call acts for, sent as refCallFenced sends it. A call
// queued for an offline runner carries none: the runner replays it as the plain verb.
func (s *Substrate) teardownAt(ctx context.Context, method string, kind types.RunnerActionKind, ref string, gen int) error {
	var res runnerwire.TeardownResult
	err := s.refCallFenced(ctx, method, ref, gen, &res)
	// A kill or an end is the last this substrate does for the sandbox, so its machine kind goes when the
	// runner answered it (even with a failure, and a local deadline counts as one), and when it was queued
	// for the runner to replay on its own side, which never comes back through here. The kind stays only for
	// an offline refusal that was not queued, which is asked again, and for a stop or stop_proxy, which
	// leaves a sandbox that can start again.
	ends := method == runnerwire.MethodKill || method == runnerwire.MethodEnd
	if ends && !errors.Is(err, runner.ErrRunnerOffline) {
		s.dropVMKind(ref)
	}
	if err == nil && res.MacOSVMDisk != nil {
		s.macOSVMDisks(ctx, []runner.MacOSVMDisk{*res.MacOSVMDisk})
	}
	// A kill, end or proxy stop whose call ran out of time on a link that stopped answering may never have reached
	// the runner: it is queued too, so the next fresh session carries it (the runner settles a repeat as one).
	unanswered := errors.Is(err, context.DeadlineExceeded) &&
		(kind == types.RunnerActionKill || kind == types.RunnerActionEnd || kind == types.RunnerActionStopProxy)
	if err == nil || !(errors.Is(err, runner.ErrRunnerOffline) || unanswered) || s.opts.Queue == nil {
		return err
	}
	// The caller's ctx may be the one that just expired; the queue write must still land.
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), teardownQueueBound)
	defer cancel()
	if qerr := s.opts.Queue(qctx, kind, ref); qerr != nil {
		return errors.Join(err, qerr)
	}
	if l, ok := s.t.(*Link); ok {
		l.requireFresh(qctx)
	}
	if ends {
		s.dropVMKind(ref)
	}
	return runner.ErrPendingOnRunner
}

// dropVMKind forgets the machine kind held for ref.
func (s *Substrate) dropVMKind(ref string) {
	s.mu.Lock()
	delete(s.vmKinds, ref)
	s.mu.Unlock()
}

// macOSVMDisks hands reports to the MacOSVMDisks hook, when there is one and they are any.
func (s *Substrate) macOSVMDisks(ctx context.Context, reports []runner.MacOSVMDisk) {
	if s.opts.MacOSVMDisks != nil && len(reports) > 0 {
		s.opts.MacOSVMDisks(ctx, reports)
	}
}

// StopSandbox queued for an offline runner is an end, which keeps the stopped sandbox, or a kill on a
// runner that said it cannot keep one: such a runner refuses an end, and on it a stop deletes anyway.
func (s *Substrate) StopSandbox(ctx context.Context, ref string) error {
	kind := types.RunnerActionEnd
	if s.endsUnkept() {
		kind = types.RunnerActionKill
	}
	return s.teardown(ctx, runnerwire.MethodStop, kind, ref)
}

func (s *Substrate) KillSandbox(ctx context.Context, ref string) error {
	return s.teardown(ctx, runnerwire.MethodKill, types.RunnerActionKill, ref)
}

// EndSandbox answers runner.ErrEndUnsupported for a runner that said it cannot keep an ended sandbox,
// online or not, so no end is queued that the runner can only refuse.
func (s *Substrate) EndSandbox(ctx context.Context, ref string) error {
	return s.endAt(ctx, ref, 0)
}

func (s *Substrate) endAt(ctx context.Context, ref string, gen int) error {
	if s.endsUnkept() {
		if err := s.own(ref); err != nil {
			return err
		}
		return runner.ErrEndUnsupported
	}
	return s.teardownAt(ctx, runnerwire.MethodEnd, types.RunnerActionEnd, ref, gen)
}

// FenceProxy cuts the run's agent off every network it is attached to (runner.ProxyFencer). It is an
// observation of the runner's state, not an action to replay, so an offline runner answers
// runner.ErrRunnerOffline and nothing is queued.
func (s *Substrate) FenceProxy(ctx context.Context, ref string) error {
	return s.refCall(ctx, runnerwire.MethodFenceProxy, ref, nil)
}

// StopProxyAt is StopProxy acting for policy generation gen (runner.ProxyGenerationStopper). The generation
// goes only on a session whose own caps carry ProxyFence (refCallFenced); any other gets the plain StopProxy,
// queue included.
func (s *Substrate) StopProxyAt(ctx context.Context, ref string, gen int) error {
	return s.teardownAt(ctx, runnerwire.MethodStopProxy, types.RunnerActionStopProxy, ref, gen)
}

// EndSandboxAt is EndSandbox acting for policy generation gen, sent as StopProxyAt sends it.
func (s *Substrate) EndSandboxAt(ctx context.Context, ref string, gen int) error {
	return s.endAt(ctx, ref, gen)
}

// endsUnkept is whether the runner's last caps, kept across a link drop, said its substrate cannot keep
// an ended sandbox. Before any caps it is false, as for a runner older than 0.9.4.
func (s *Substrate) endsUnkept() bool {
	c, ok := s.Caps()
	return ok && c.EndsUnkept
}

// vmKind is the machine kind ref was created with here, "" when this substrate did not create it.
func (s *Substrate) vmKind(ref string) types.MachineKind {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.vmKinds[ref]
}

func (s *Substrate) StopProxy(ctx context.Context, ref string) error {
	return s.teardown(ctx, runnerwire.MethodStopProxy, types.RunnerActionStopProxy, ref)
}

func (s *Substrate) StartSandbox(ctx context.Context, ref string) error {
	if err := s.own(ref); err != nil {
		return err
	}
	generation, err := s.executionGeneration(ctx, runnerwire.MethodStart, ref)
	if err != nil {
		return err
	}
	return s.callFor(ctx, runnerwire.MethodStart, runnerwire.RefArgs{Ref: ref, ExecutionGeneration: generation}, nil)
}

func (s *Substrate) CanReplaceProxy(ctx context.Context, ref string) error {
	return s.refCall(ctx, runnerwire.MethodCanReplace, ref, nil)
}

// ReplaceProxy hands the org's stored, already-stripped proxy config to the
// runner, which re-applies its resident values from its keystore.
func (s *Substrate) ReplaceProxy(ctx context.Context, ref string, cfgJSON []byte) error {
	_, err := s.ReplaceProxyHashed(ctx, ref, cfgJSON)
	return err
}

// ReplaceProxyHashed is ReplaceProxy, answering the runner's hash of the bytes its new proxy was
// handed (runner.ProxyReviverHashed); empty from a runner that predates it.
func (s *Substrate) ReplaceProxyHashed(ctx context.Context, ref string, cfgJSON []byte) (string, error) {
	return s.replaceProxyAt(ctx, ref, cfgJSON, 0)
}

// ReplaceProxyHashedAt is ReplaceProxyHashed acting for policy generation gen (runner.ProxyReviverAt), the
// generation sent only on a session whose own caps carry ProxyFence.
func (s *Substrate) ReplaceProxyHashedAt(ctx context.Context, ref string, cfgJSON []byte, gen int) (string, error) {
	return s.replaceProxyAt(ctx, ref, cfgJSON, gen)
}

func (s *Substrate) replaceProxyAt(ctx context.Context, ref string, cfgJSON []byte, gen int) (string, error) {
	if err := s.own(ref); err != nil {
		return "", err
	}
	var cfg proxy.Config
	if err := json.Unmarshal(cfgJSON, &cfg); err != nil {
		return "", fmt.Errorf("remote: read the revived proxy config: %w", err)
	}
	// Judged on the caps of the session it is sent on, as a create is (pinCaps): whether gen goes, and the settings
	// its runner reads. None known answers the runner offline, which a retry retries.
	sess, c, err := s.pinCaps(ctx)
	if err != nil {
		return "", err
	}
	if !c.ProxyFence {
		gen = 0
	}
	if err := CheckProxySettings(c, runner.ProxySettingsOf(cfg)); err != nil {
		return "", err
	}
	// llm_laptop_gateways is the organisation's placement input, kept in the stored config for a revive's placement:
	// no runner or proxy reads it, and a runner or proxy before 0.12 refuses the key, so it never rides a replace.
	if cfgJSON, err = withoutLaptopGateways(cfgJSON); err != nil {
		return "", err
	}
	if judgedSendHook != nil {
		judgedSendHook()
	}
	var res runnerwire.ReplaceProxyResult
	err = sess.Call(ctx, runnerwire.MethodReplaceProxy, runnerwire.ReplaceProxyArgs{Ref: ref, CfgJSON: cfgJSON, PolicyGeneration: gen}, &res)
	return res.ConfigSHA256, err
}

// withoutLaptopGateways is cfgJSON without its llm_laptop_gateways key, or cfgJSON itself when it has none.
func withoutLaptopGateways(cfgJSON []byte) ([]byte, error) {
	var data map[string]json.RawMessage
	if err := json.Unmarshal(cfgJSON, &data); err != nil {
		return nil, fmt.Errorf("remote: read the revived proxy config: %w", err)
	}
	if _, ok := data["llm_laptop_gateways"]; !ok {
		return cfgJSON, nil
	}
	delete(data, "llm_laptop_gateways")
	return json.Marshal(data)
}

func (s *Substrate) EnsureProxyImage(ctx context.Context) error {
	return s.call(ctx, runnerwire.MethodEnsureProxyImg, nil, nil)
}

// ProbeSubstrate answers link state; it makes no call.
func (s *Substrate) ProbeSubstrate(context.Context) runner.SubstrateState {
	if s.t.Online() {
		return runner.SubstrateOK
	}
	return runner.SubstrateUnreachable
}

func (s *Substrate) ProbeDrive(ctx context.Context, mount types.DriveMount) (runner.DriveProbe, error) {
	var res runner.DriveProbe
	err := s.call(ctx, runnerwire.MethodProbeDrive, mount, &res)
	return res, err
}

// ReclaimMacDisk deletes a person's disk drive from this runner's Mac (reclaim_drive): runner.ErrDriveInUse
// while a run there has it attached. A runner whose caps do not say it keeps disk drives is never asked.
// It is not runner.DriveReclaimer's method, so no reclaim of the deployment's own storage reaches a runner.
func (s *Substrate) ReclaimMacDisk(ctx context.Context, mount types.DriveMount) (runner.DriveReclaimOutcome, error) {
	if c, ok := s.Caps(); !ok || c.MacOSVM == nil || !c.MacOSVM.DiskDrives {
		return "", runnerwire.Refuse("this runner keeps no disk drives")
	}
	var res runnerwire.ReclaimDriveResult
	if err := s.call(ctx, runnerwire.MethodReclaimDrive, mount, &res); err != nil {
		return "", err
	}
	if res.InUse {
		return "", runner.ErrDriveInUse
	}
	return res.Outcome, nil
}

// KeptMachine asks this runner's Mac to act on a kept machine's folder (kept_machine). A runner whose
// caps do not say it keeps machines is never asked.
func (s *Substrate) KeptMachine(ctx context.Context, args runnerwire.KeptMachineArgs) (runnerwire.KeptMachineResult, error) {
	var res runnerwire.KeptMachineResult
	if c, ok := s.Caps(); !ok || c.MacOSVM == nil || !c.MacOSVM.KeptMachines {
		return res, runnerwire.Refuse("this runner keeps no machines")
	}
	err := s.call(ctx, runnerwire.MethodKeptMachine, args, &res)
	return res, err
}

// RecoverOutput reads the runner-side output buffer into w. For a live run adopted after a restart the
// sink is registered before the runner is asked, so the OPEN the runner sends at connect finds it and
// retries until the reply has set the sink's offset and gap.
func (s *Substrate) RecoverOutput(ctx context.Context, ref string, w io.Writer) error {
	if err := s.own(ref); err != nil {
		return err
	}
	// The stream is claimed on the session that answered the call, as Attach does.
	sess, err := s.pin(ctx)
	if err != nil {
		return err
	}
	var adopted *outputSink
	id, adopting := runner.OutputRun(ctx)
	if adopting {
		s.mu.Lock()
		if s.outputs[id] == nil {
			adopted = &outputSink{writer: w, pending: true}
			s.outputs[id] = adopted
		}
		s.mu.Unlock()
	}
	drop := func() {
		if adopted == nil {
			return
		}
		s.mu.Lock()
		if s.outputs[id] == adopted {
			delete(s.outputs, id)
		}
		s.mu.Unlock()
	}
	gapper, canGap := w.(runner.OutputGapMarker)
	var res runnerwire.RecoverResult
	if err := sess.Call(ctx, runnerwire.MethodRecoverOutput, runnerwire.RecoverOutputArgs{Ref: ref, Gap: canGap}, &res); err != nil {
		drop()
		return err
	}
	if res.Unrecoverable {
		drop()
		return runner.ErrOutputUnrecoverable
	}
	st, err := sess.TakeStream(res.Stream)
	if err != nil {
		drop()
		return err
	}
	if res.Gap < 0 || (res.Gap > 0 && !canGap) {
		_ = st.Close()
		drop()
		return runner.ErrOutputUnrecoverable
	}
	if res.Gap > 0 {
		gapper.OutputGap(res.Gap)
	}
	s.setSinkRef(adopted, ref)
	if adopted != nil {
		// ACK what w accepts, as receiveOutput does, and let the runner's next OPEN resume into w.
		adopted.mu.Lock()
		adopted.offset = res.Gap
		adopted.pending, adopted.recovering = false, true
		adopted.mu.Unlock()
		err = s.receiveOutput(id, adopted, st, res.Gap)
		adopted.mu.Lock()
		adopted.recovering = false // a dead recovery must not leave the runner retrying
		adopted.mu.Unlock()
		return err
	}
	defer st.Close()
	// The copy ends with the caller's ctx: a runner that never ends its side must not keep this
	// goroutine and the stream slot past the finaliser's deadline.
	defer context.AfterFunc(ctx, func() { _ = st.Close() })()
	_ = st.CloseWrite()
	_, err = io.Copy(w, st)
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	return err
}

// SweepOrphanedSandboxes runs the crash-orphan sweep on the runner in two
// calls (a func cannot cross the wire): the runner lists what it holds older
// than minAge, the org keeps the run ids isOrphan says are orphans, and the
// runner removes exactly those. It is skipped, with the runner offline, by the
// ErrRunnerOffline of the first call.
func (s *Substrate) SweepOrphanedSandboxes(ctx context.Context, minAge time.Duration, isOrphan func(uuid.UUID) bool) (int, error) {
	var list runnerwire.SweepResult
	if err := s.call(ctx, runnerwire.MethodSweep, runnerwire.SweepArgs{MinAge: minAge}, &list); err != nil {
		return 0, err
	}
	s.macOSVMDisks(ctx, list.MacOSVMDisks)
	var orphans []uuid.UUID
	for _, id := range list.Candidates {
		if isOrphan(id) {
			orphans = append(orphans, id)
		}
	}
	if len(orphans) == 0 {
		return 0, nil
	}
	var done runnerwire.SweepResult
	if err := s.call(ctx, runnerwire.MethodSweep, runnerwire.SweepArgs{MinAge: minAge, Remove: orphans}, &done); err != nil {
		return 0, err
	}
	s.macOSVMDisks(ctx, done.MacOSVMDisks)
	return done.Removed, nil
}

// DeliverResident hands one runner_resident value to the runner's keystore,
// after claim and before CreateSandbox. It is the only way the value travels:
// never /internal/*, never inside CreateSandbox. The Dispatch gate is read
// first, as for CreateSandbox: with runners turned off nothing is sent.
func (s *Substrate) DeliverResident(ctx context.Context, a runnerwire.DeliverResidentArgs) error {
	if s.opts.Dispatch != nil {
		if err := s.opts.Dispatch(ctx); err != nil {
			return err
		}
	}
	if err := s.call(ctx, runnerwire.MethodDeliverResident, a, nil); err != nil {
		return err
	}
	if a.Value != "" {
		s.mu.Lock()
		if s.resident[a.RunID] == nil {
			s.resident[a.RunID] = leafHashes{}
		}
		s.resident[a.RunID].add([]byte(a.Value))
		s.mu.Unlock()
	}
	return nil
}

// EraseResident asks the runner to erase the run's resident values, best effort.
func (s *Substrate) EraseResident(ctx context.Context, runID uuid.UUID) error {
	s.mu.Lock()
	delete(s.resident, runID)
	s.mu.Unlock()
	return s.call(ctx, runnerwire.MethodEraseResident, runnerwire.EraseResidentArgs{RunID: runID}, nil)
}

// WorkloadStatus has the runner write one WardynWorkload custom resource's status, which it patches
// into the resource's status subresource and nowhere else. A status outside the wire's bounds is
// refused here and never sent.
func (s *Substrate) WorkloadStatus(ctx context.Context, a runnerwire.WorkloadStatusArgs) error {
	if err := a.Validate(); err != nil {
		return err
	}
	return s.call(ctx, runnerwire.MethodWorkloadStatus, a, nil)
}
