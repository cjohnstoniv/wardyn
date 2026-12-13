// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"
	dockerseccomp "github.com/moby/profiles/seccomp"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ociFeaturesJSON is the `docker info` runtime-status value a real daemon
// publishes for a runtime: the OCI features struct, as JSON, with the mount
// options that runtime recognises. Only the field this tree reads is filled in.
func ociFeaturesJSON(mountOptions ...string) map[string]string {
	b, err := json.Marshal(struct {
		MountOptions []string `json:"mountOptions"`
	}{MountOptions: mountOptions})
	if err != nil {
		panic(err)
	}
	return map[string]string{ociFeaturesStatusKey: string(b)}
}

// runcMountOptions and runscMountOptions are the two runtimes' REAL answers,
// trimmed to the options this tree reasons about. runc (1.4.x) declares `rro`;
// gVisor does not — `runsc features` lists `ro` and `rbind` and no `rro`, which
// is why a drive bind may not ask the daemon for a recursively read-only mount
// on the runtime the Wall tier (CC2) requires.
var (
	runcMountOptions  = []string{"bind", "rbind", "ro", "rprivate", "rro", "rrw", "rw"}
	runscMountOptions = []string{"bind", "rbind", "ro", "rprivate", "rw"}
)

func infoWithRuntimes(names ...string) system.Info {
	rt := map[string]system.RuntimeWithStatus{
		"runc": {Status: ociFeaturesJSON(runcMountOptions...)}, // always present
	}
	for _, n := range names {
		st := map[string]string(nil)
		if strings.HasPrefix(n, runtimeRunsc) {
			st = ociFeaturesJSON(runscMountOptions...)
		}
		rt[n] = system.RuntimeWithStatus{Status: st}
	}
	// DefaultRuntime is what "" resolves to on a real daemon, and the drive's
	// bind-option decision asks about it by name. ServerVersion is an engine
	// new enough for a run network with no address on the Docker host.
	return system.Info{Runtimes: rt, DefaultRuntime: "runc", ServerVersion: "29.4.2"}
}

// The daemon decides `rro` on the runtime's own OCI features struct, and so
// must this tree — moby's supportsRecursivelyReadOnly errors for a runtime that
// does not list the option, and container_routes then FAILS THE CREATE when a
// mount asked for it. Every row here is a shape a real daemon produces.
func TestRuntimeSupportsRecursiveReadOnly(t *testing.T) {
	info := infoWithRuntimes(runtimeRunsc)
	for _, tc := range []struct {
		name    string
		runtime string
		want    bool
	}{
		{"runc declares rro", "runc", true},
		{`"" is the daemon default, which is runc here`, "", true},
		{"gVisor does not declare rro", runtimeRunsc, false},
		{"a runtime the daemon does not have", "kata-runtime", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := runtimeSupportsRecursiveReadOnly(info, tc.runtime); got != tc.want {
				t.Errorf("runtimeSupportsRecursiveReadOnly(%q) = %v, want %v", tc.runtime, got, tc.want)
			}
		})
	}
	// A daemon that publishes NO features for the runtime (pre-API-v1.44, or a
	// Docker-compatible engine that does not) reads as unsupported — the same
	// answer the daemon itself gives, which is what stops the create being
	// refused for asking.
	noFeatures := system.Info{Runtimes: map[string]system.RuntimeWithStatus{"runc": {}}, DefaultRuntime: "runc"}
	if runtimeSupportsRecursiveReadOnly(noFeatures, "") {
		t.Error("a runtime publishing no OCI features read as rro-capable — the daemon refuses that create")
	}
	// And so does a status carrying something that is not the features struct.
	garbage := system.Info{
		Runtimes:       map[string]system.RuntimeWithStatus{"runc": {Status: map[string]string{ociFeaturesStatusKey: "not json"}}},
		DefaultRuntime: "runc",
	}
	if runtimeSupportsRecursiveReadOnly(garbage, "") {
		t.Error("an undecodable features status read as rro-capable")
	}
}

func TestCapabilitiesFor_ClassMapping(t *testing.T) {
	tests := []struct {
		name     string
		runtimes []string
		want     []types.ConfinementClass
	}{
		{"runc only -> CC1", nil, []types.ConfinementClass{types.CC1}},
		{"runsc -> CC1,CC2", []string{"runsc"}, []types.ConfinementClass{types.CC1, types.CC2}},
		{"kata -> CC1,CC3", []string{"kata-runtime"}, []types.ConfinementClass{types.CC1, types.CC3}},
		{"krun -> CC1,CC3", []string{"krun"}, []types.ConfinementClass{types.CC1, types.CC3}},
		{"both -> CC1,CC2,CC3", []string{"runsc", "kata-qemu"}, []types.ConfinementClass{types.CC1, types.CC2, types.CC3}},
		{"runsc+krun -> CC1,CC2,CC3", []string{"runsc", "krun"}, []types.ConfinementClass{types.CC1, types.CC2, types.CC3}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			caps := capabilitiesForWith(infoWithRuntimes(tt.runtimes...), nil, true)
			if caps.Driver != driverName {
				t.Errorf("Driver = %q, want %q", caps.Driver, driverName)
			}
			if !caps.StructuralEgress {
				t.Error("StructuralEgress must be true (L0 is structural here)")
			}
			if caps.NetworkPolicy {
				t.Error("NetworkPolicy must be false (L1 nftables is v0.5 — never overclaim)")
			}
			if !caps.SessionRecording {
				t.Error("SessionRecording must be true")
			}
			if !slices.Equal(caps.ConfinementClasses, tt.want) {
				t.Errorf("ConfinementClasses = %v, want %v", caps.ConfinementClasses, tt.want)
			}
			// strongest last invariant
			if len(caps.ConfinementClasses) > 0 {
				if caps.ConfinementClasses[0] != types.CC1 {
					t.Errorf("first class must be CC1, got %v", caps.ConfinementClasses[0])
				}
			}
		})
	}
}

// TestCapabilitiesFor_FreezeVerifiedOnRuncOnly pins RL-6's fail-closed rule:
// ContainerPause is verified against runc only, so CC1 (the daemon-default
// runc runtime) reports Freeze=true while runsc (CC2) and Kata (CC3) — both
// UNVERIFIED per the design (the RL-0 spike) — report false, never absent-as-
// true-by-omission.
func TestCapabilitiesFor_FreezeVerifiedOnRuncOnly(t *testing.T) {
	caps := capabilitiesForWith(infoWithRuntimes("runsc", "kata-qemu"), nil, true)
	want := map[types.ConfinementClass]bool{types.CC1: true, types.CC2: false, types.CC3: false}
	for class, wantFreeze := range want {
		if got := caps.Freeze[class]; got != wantFreeze {
			t.Errorf("Freeze[%s] = %v, want %v (caps.Freeze=%v)", class, got, wantFreeze, caps.Freeze)
		}
	}

	// An operator CC1 pin AWAY from runc (e.g. sysbox) must not claim Freeze
	// either — the verification is against the RUNTIME, not the class number.
	pinned := capabilitiesForWith(infoWithRuntimes("sysbox"), map[types.ConfinementClass]string{types.CC1: "sysbox"}, true)
	if pinned.Freeze[types.CC1] {
		t.Errorf("Freeze[CC1] = true for a sysbox pin; ContainerPause is verified against runc only")
	}

	// Nor a daemon whose DEFAULT runtime is not runc: CC1 with no pin is
	// scheduled on that default, even though its label still reads "oci/runc".
	runscDefault := infoWithRuntimes("runsc")
	runscDefault.DefaultRuntime = "runsc"
	if got := capabilitiesForWith(runscDefault, nil, true); got.Freeze[types.CC1] {
		t.Errorf("Freeze[CC1] = true on a daemon whose default runtime is runsc; ContainerPause is verified against runc only")
	}
}

// A CC1 operator override that pins a runtime the host does not have must NOT
// leave CC1 advertised (nor a CC1 substrate in Resolved): a class whose pinned
// runtime cannot be honored is unenforceable, so /healthz must not claim it
// (invariant 5). This mirrors the CC2/CC3 handling — an unhonorable pin drops
// the class entirely rather than silently advertising the daemon default.
func TestCapabilitiesForWith_CC1UnhonorablePinNotAdvertised(t *testing.T) {
	info := infoWithRuntimes("runsc") // runc + runsc present; sysbox is NOT
	overrides := map[types.ConfinementClass]string{types.CC1: "sysbox"}

	caps := capabilitiesForWith(info, overrides, true)

	for _, c := range caps.ConfinementClasses {
		if c == types.CC1 {
			t.Errorf("CC1 pinned to absent runtime %q must not be advertised; classes=%v", "sysbox", caps.ConfinementClasses)
		}
	}
	if _, ok := caps.Resolved[types.CC1]; ok {
		t.Errorf("Resolved must not carry a CC1 substrate when its pin is unhonorable; got %v", caps.Resolved)
	}
	// A valid (unpinned) class is still advertised — the drop is surgical.
	if !slices.Contains(caps.ConfinementClasses, types.CC2) {
		t.Errorf("CC2 (runsc present, no pin) must still be advertised; classes=%v", caps.ConfinementClasses)
	}

	// Control: with a HONORABLE CC1 pin (sysbox present) CC1 is advertised again.
	caps2 := capabilitiesForWith(infoWithRuntimes("sysbox"), overrides, true)
	if !slices.Contains(caps2.ConfinementClasses, types.CC1) || caps2.Resolved[types.CC1] != "oci/sysbox" {
		t.Errorf("honorable CC1=sysbox pin must advertise CC1 as oci/sysbox; classes=%v resolved=%v", caps2.ConfinementClasses, caps2.Resolved)
	}
}

func TestClassToRuntime_FailsClosed(t *testing.T) {
	// CC2 without runsc must fail closed (never downgrade to runc).
	if _, _, err := classToRuntime(types.CC2, infoWithRuntimes()); err == nil {
		t.Fatal("CC2 without runsc must error, got nil")
	} else if !errors.Is(err, errRuntimeUnavailable) {
		t.Errorf("error must wrap errRuntimeUnavailable, got %v", err)
	}

	// CC3 without kata must fail closed.
	if _, _, err := classToRuntime(types.CC3, infoWithRuntimes("runsc")); err == nil {
		t.Fatal("CC3 without kata must error, got nil")
	} else if !errors.Is(err, errRuntimeUnavailable) {
		t.Errorf("error must wrap errRuntimeUnavailable, got %v", err)
	}

	// Unknown class fails closed too.
	if _, _, err := classToRuntime(types.ConfinementClass("CC9"), infoWithRuntimes()); err == nil {
		t.Fatal("unknown class must error, got nil")
	}
}

func TestVerifyCapsEnforced(t *testing.T) {
	// A daemon that applied the caps returns no discard warning — pass. This is
	// also the Podman case (its compat create response is empty for capped
	// containers, verified), which the old docker-info probe false-positived on.
	for _, warns := range [][]string{nil, {}, {"some unrelated informational warning"}} {
		if err := verifyCapsEnforced(warns); err != nil {
			t.Errorf("no discard warning must pass, got %v (warns=%v)", err, warns)
		}
	}

	// A "…Limitation discarded" warning (real Moby on a cgroup-v1-rootless host)
	// must fail closed, wrapping errCapsUnenforceable and echoing the warning.
	cases := []struct {
		name string
		warn string
	}{
		{"memory", "Your kernel does not support memory limit capabilities or the cgroup is not mounted. Limitation discarded."},
		{"cpu-quota", "Your kernel does not support CPU cfs quota. Quota discarded."},
		{"pids", "Your kernel does not support pids limit capabilities or the cgroup is not mounted. PIDs limit discarded."},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyCapsEnforced([]string{tt.warn})
			if err == nil {
				t.Fatalf("a discard warning must error, got nil")
			}
			if !errors.Is(err, errCapsUnenforceable) {
				t.Errorf("error must wrap errCapsUnenforceable, got %v", err)
			}
			if !strings.Contains(err.Error(), "discard") {
				t.Errorf("error must echo the discard warning, got %v", err)
			}
		})
	}
}

func TestClassToRuntime_Resolves(t *testing.T) {
	// CC1 / empty => default runtime, no explicit runtime name.
	for _, c := range []types.ConfinementClass{types.CC1, ""} {
		name, needs, err := classToRuntime(c, infoWithRuntimes())
		if err != nil {
			t.Fatalf("class %q: unexpected error %v", c, err)
		}
		if needs || name != "" {
			t.Errorf("class %q: want default runtime (\"\", false), got (%q, %v)", c, name, needs)
		}
	}
	// CC2 with runsc resolves to "runsc".
	name, needs, err := classToRuntime(types.CC2, infoWithRuntimes("runsc"))
	if err != nil || !needs || name != "runsc" {
		t.Errorf("CC2: got (%q, %v, %v), want (runsc, true, nil)", name, needs, err)
	}
	// CC3 prefix match (kata-qemu) resolves.
	name, needs, err = classToRuntime(types.CC3, infoWithRuntimes("kata-qemu"))
	if err != nil || !needs || name != "kata-qemu" {
		t.Errorf("CC3: got (%q, %v, %v), want (kata-qemu, true, nil)", name, needs, err)
	}
	// CC3 is substrate-agnostic: krun (crun+libkrun) also delivers the Vault
	// VM boundary and resolves when kata is absent.
	name, needs, err = classToRuntime(types.CC3, infoWithRuntimes("krun"))
	if err != nil || !needs || name != "krun" {
		t.Errorf("CC3 (krun): got (%q, %v, %v), want (krun, true, nil)", name, needs, err)
	}
}

// A pinned runtime must not silently downgrade a class below its advertised
// isolation family (the isolation floor). CC2 must run gVisor (runsc*), CC3
// must run Kata (kata*); CC1 is the weakest tier and may pin anything stronger.
// A weaker/mismatched pin fails closed with errRuntimeUnavailable, and the
// existing "pinned runtime not installed" check is preserved.
func TestResolveRuntime_PinIsolationFloor(t *testing.T) {
	info := infoWithRuntimes("runsc", "kata-qemu", "sysbox", "krun", "firecracker")
	tests := []struct {
		name     string
		class    types.ConfinementClass
		pin      string
		wantName string // "" when an error is expected
		wantErr  bool
	}{
		{"CC2=runc rejected (shared-kernel downgrade)", types.CC2, "runc", "", true},
		{"CC2=runsc accepted", types.CC2, "runsc", "runsc", false},
		{"CC3=kata-qemu accepted", types.CC3, "kata-qemu", "kata-qemu", false},
		{"CC3=krun accepted (KVM microVM, OCI-runtime form)", types.CC3, "krun", "krun", false},
		{"CC3=runsc rejected (userspace kernel, not a VM)", types.CC3, "runsc", "", true},
		{"CC3=crun rejected (shared-kernel, no libkrun)", types.CC3, "crun", "", true},
		// Pluggability: an operator may pin ANY registered runtime they vouch is a
		// VM (bring-your-own microVM), even one outside the kata/krun allowlist...
		{"CC3=firecracker accepted (operator-vouched BYO microVM)", types.CC3, "firecracker", "firecracker", false},
		// ...but a KNOWN shared-kernel runtime is still refused even under a pin,
		// and an unregistered name still fails closed.
		{"CC3=sysbox rejected (known shared-kernel, vouch not allowed)", types.CC3, "sysbox", "", true},
		{"CC3=myvm rejected (vouched but not installed)", types.CC3, "myvm-absent", "", true},
		{"CC1=sysbox accepted (stronger pin allowed)", types.CC1, "sysbox", "sysbox", false},
		{"CC2=runsc-missing rejected (not installed)", types.CC2, "runsc-missing", "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			overrides := map[types.ConfinementClass]string{tt.class: tt.pin}
			name, needs, err := resolveRuntime(tt.class, info, overrides)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("resolveRuntime(%s=%s) = (%q, %v, nil), want error", tt.class, tt.pin, name, needs)
				}
				if !errors.Is(err, errRuntimeUnavailable) {
					t.Errorf("error must wrap errRuntimeUnavailable, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveRuntime(%s=%s) unexpected error %v", tt.class, tt.pin, err)
			}
			if name != tt.wantName || !needs {
				t.Errorf("resolveRuntime(%s=%s) = (%q, %v), want (%q, true)", tt.class, tt.pin, name, needs, tt.wantName)
			}
		})
	}
}

func TestHardenedHostConfig_Invariants(t *testing.T) {
	hc := hardenedHostConfig("none", "", runner.Resources{CPUMillis: 1500, MemoryMiB: 512}, system.Info{})

	if got := string(hc.NetworkMode); got != "none" {
		t.Errorf("NetworkMode = %q, want none (L0: no default route)", got)
	}
	if len(hc.CapDrop) != 1 || hc.CapDrop[0] != "ALL" {
		t.Errorf("CapDrop = %v, want [ALL]", hc.CapDrop)
	}
	if !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
		t.Errorf("SecurityOpt = %v, must contain no-new-privileges", hc.SecurityOpt)
	}
	if _, ok := hc.Tmpfs["/tmp"]; !ok {
		t.Errorf("Tmpfs must mount /tmp, got %v", hc.Tmpfs)
	}
	if hc.AutoRemove {
		t.Error("AutoRemove must be false so Status can observe exit")
	}
	if hc.Runtime != "" {
		t.Errorf("Runtime = %q, want empty (daemon default) for CC1", hc.Runtime)
	}
	// 1500 millis => 1.5 CPU => 1.5e9 nanos.
	if hc.NanoCPUs != 1_500_000_000 {
		t.Errorf("NanoCPUs = %d, want 1500000000", hc.NanoCPUs)
	}
	if hc.Memory != 512*1024*1024 {
		t.Errorf("Memory = %d, want %d", hc.Memory, 512*1024*1024)
	}
	// MemorySwap must be pinned to Memory so the cap is not silently doubled.
	if hc.MemorySwap != hc.Memory {
		t.Errorf("MemorySwap = %d, want == Memory %d (no silent 2x via swap)", hc.MemorySwap, hc.Memory)
	}
	// PidsLimit (fork-bomb guard) must always be set, even when the spec did
	// not request one.
	if hc.PidsLimit == nil {
		t.Fatal("PidsLimit must be non-nil (fork-bomb guard set unconditionally)")
	}
	if *hc.PidsLimit != runner.DefaultPidsLimit {
		t.Errorf("PidsLimit = %d, want default %d", *hc.PidsLimit, runner.DefaultPidsLimit)
	}
}

func TestHardenedHostConfig_RuntimePassthrough(t *testing.T) {
	hc := hardenedHostConfig("none", "runsc", runner.Resources{}, system.Info{})
	if hc.Runtime != "runsc" {
		t.Errorf("Runtime = %q, want runsc (CC2)", hc.Runtime)
	}
}

// A bring-your-own microVM runtime the operator vouches for (outside the kata/krun
// allowlist) must NOT auto-advertise CC3 with no pin (safe default: only known VMs
// auto-advertise), but MUST advertise CC3 once the operator explicitly pins it —
// the pluggable, non-opinionated seam, still honoring never-overclaim.
func TestCapabilitiesFor_ByoVaultRuntime(t *testing.T) {
	info := infoWithRuntimes("firecracker") // registered, but not on the auto allowlist

	// No pin: firecracker is unrecognized, so CC3 is NOT auto-advertised.
	caps := capabilitiesForWith(info, nil, true)
	if slices.Contains(caps.ConfinementClasses, types.CC3) {
		t.Fatalf("CC3 must NOT auto-advertise for an unrecognized runtime; got %v", caps.ConfinementClasses)
	}

	// Explicit operator pin: the operator vouches firecracker is a VM -> CC3 advertised.
	overrides := map[types.ConfinementClass]string{types.CC3: "firecracker"}
	caps2 := capabilitiesForWith(info, overrides, true)
	if !slices.Contains(caps2.ConfinementClasses, types.CC3) {
		t.Fatalf("CC3 must advertise for an operator-pinned BYO runtime; got %v", caps2.ConfinementClasses)
	}
	if got := caps2.Resolved[types.CC3]; got != "oci/firecracker" {
		t.Errorf("Resolved[CC3] = %q, want oci/firecracker", got)
	}
}

// A Vault pin outside the kata/krun families names one registered runtime exactly: a longer name that merely
// starts with it is a different runtime, so neither the resolution nor the advertised class may take it. A pin
// naming a built-in family still resolves to a registered member of that family.
func TestResolveRuntime_VaultPinNamesItsRuntimeExactly(t *testing.T) {
	pin := map[types.ConfinementClass]string{types.CC3: "firecracker"}
	lookalike := infoWithRuntimes("firecracker-jailer")
	name, needs, err := resolveRuntime(types.CC3, lookalike, pin)
	if err == nil || !errors.Is(err, errRuntimeUnavailable) {
		t.Fatalf("resolveRuntime(CC3=firecracker) with only firecracker-jailer = (%q, %v, %v), want errRuntimeUnavailable", name, needs, err)
	}
	if caps := capabilitiesForWith(lookalike, pin, true); slices.Contains(caps.ConfinementClasses, types.CC3) {
		t.Fatalf("CC3 advertised for a pin whose runtime is absent: %v", caps.ConfinementClasses)
	}

	exact := infoWithRuntimes("firecracker", "firecracker-jailer")
	if name, _, err = resolveRuntime(types.CC3, exact, pin); err != nil || name != "firecracker" {
		t.Fatalf("resolveRuntime(CC3=firecracker) with it registered = (%q, %v), want (firecracker, nil)", name, err)
	}
	if caps := capabilitiesForWith(exact, pin, true); !slices.Contains(caps.ConfinementClasses, types.CC3) || caps.Resolved[types.CC3] != "oci/firecracker" {
		t.Fatalf("CC3 = %v %v, want advertised on oci/firecracker", caps.ConfinementClasses, caps.Resolved[types.CC3])
	}

	family := map[types.ConfinementClass]string{types.CC3: "kata"}
	if name, _, err = resolveRuntime(types.CC3, infoWithRuntimes("kata-qemu"), family); err != nil || name != "kata-qemu" {
		t.Fatalf("resolveRuntime(CC3=kata) with kata-qemu = (%q, %v), want (kata-qemu, nil)", name, err)
	}
}

// Only krun/libkrun gets /dev/kvm mapped into the agent container (its VMM opens
// KVM from inside the container's namespaces). Kata must NOT — its containerd shim
// opens /dev/kvm host-side and boots the VM outside the container, so handing the
// device in would expose host KVM to the Kata guest. CC1 (runc)/CC2 (runsc) never
// get it either.
func TestHardenedHostConfig_KvmDeviceForVault(t *testing.T) {
	hasKvm := func(hc *container.HostConfig) bool {
		for _, d := range hc.Devices {
			if d.PathOnHost == "/dev/kvm" && d.PathInContainer == "/dev/kvm" {
				return true
			}
		}
		return false
	}
	tests := []struct {
		runtime string
		wantKvm bool
	}{
		{"krun", true},
		{"kata-qemu", false}, // Kata boots the VM host-side; no in-container /dev/kvm
		{"runsc", false},
		{"", false}, // CC1 (daemon default runc)
	}
	for _, tt := range tests {
		t.Run("runtime="+tt.runtime, func(t *testing.T) {
			hc := hardenedHostConfig("none", tt.runtime, runner.Resources{}, system.Info{})
			if got := hasKvm(hc); got != tt.wantKvm {
				t.Errorf("runtime %q: /dev/kvm present = %v, want %v (Devices=%v)", tt.runtime, got, tt.wantKvm, hc.Devices)
			}
			// A vault runtime must also join the kvm-owning group (so the non-root
			// agent can open the 0660 device once caps are dropped); a non-vault one
			// must not. GroupAdd content is host-dependent (needs /dev/kvm to resolve
			// the gid), so only assert presence/absence when the gid is resolvable.
			gid := kvmDeviceGID()
			if tt.wantKvm && gid != "" && !slices.Contains(hc.GroupAdd, gid) {
				t.Errorf("runtime %q: GroupAdd = %v, want it to contain kvm gid %q", tt.runtime, hc.GroupAdd, gid)
			}
			if !tt.wantKvm && len(hc.GroupAdd) != 0 {
				t.Errorf("runtime %q: GroupAdd = %v, want empty for non-vault", tt.runtime, hc.GroupAdd)
			}
		})
	}
}

// A zero-Resources spec MUST still produce a fully-capped HostConfig: the
// conservative platform defaults are applied so no sandbox ever runs uncapped.
func TestHardenedHostConfig_ResourceDefaults(t *testing.T) {
	hc := hardenedHostConfig("none", "", runner.Resources{}, system.Info{})

	if hc.PidsLimit == nil {
		t.Fatal("PidsLimit must be non-nil for a zero-Resources spec (fork-bomb guard)")
	}
	if *hc.PidsLimit != runner.DefaultPidsLimit {
		t.Errorf("PidsLimit = %d, want default %d", *hc.PidsLimit, runner.DefaultPidsLimit)
	}
	if hc.Memory <= 0 {
		t.Errorf("Memory = %d, want > 0 (default applied)", hc.Memory)
	}
	if hc.Memory != runner.DefaultMemoryMiB*1024*1024 {
		t.Errorf("Memory = %d, want default %d", hc.Memory, runner.DefaultMemoryMiB*1024*1024)
	}
	if hc.MemorySwap != hc.Memory {
		t.Errorf("MemorySwap = %d, want == Memory %d (no silent 2x via swap)", hc.MemorySwap, hc.Memory)
	}
	if hc.NanoCPUs <= 0 {
		t.Errorf("NanoCPUs = %d, want > 0 (default applied)", hc.NanoCPUs)
	}
	if hc.NanoCPUs != runner.DefaultCPUMillis*1_000_000 {
		t.Errorf("NanoCPUs = %d, want default %d", hc.NanoCPUs, runner.DefaultCPUMillis*1_000_000)
	}
	// No disk cap requested => no StorageOpt and no fatal behaviour.
	if hc.StorageOpt != nil {
		t.Errorf("StorageOpt = %v, want nil when DiskMiB == 0", hc.StorageOpt)
	}
}

// Explicit spec values must override every default.
func TestHardenedHostConfig_ResourceOverrides(t *testing.T) {
	hc := hardenedHostConfig("none", "", runner.Resources{
		CPUMillis: 3000,
		MemoryMiB: 1024,
		PidsLimit: 64,
	}, system.Info{})

	if hc.NanoCPUs != 3_000_000_000 {
		t.Errorf("NanoCPUs = %d, want 3000000000 (override)", hc.NanoCPUs)
	}
	if hc.Memory != 1024*1024*1024 {
		t.Errorf("Memory = %d, want %d (override)", hc.Memory, 1024*1024*1024)
	}
	if hc.MemorySwap != hc.Memory {
		t.Errorf("MemorySwap = %d, want == Memory %d", hc.MemorySwap, hc.Memory)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit != 64 {
		t.Errorf("PidsLimit = %v, want 64 (override)", hc.PidsLimit)
	}
}

// A disk cap is applied as StorageOpt["size"] when DiskMiB>0 and the daemon
// storage driver can enforce a per-container quota. On a driver that cannot take
// a size opt at all the run proceeds uncapped (no StorageOpt, never a hard
// failure); the third case — a driver that takes the opt on a host that cannot
// carry the quota — is TestApplyDiskQuota_NonXFSOverlay2FailsClosedNamingXFS.
func TestHardenedHostConfig_DiskQuota(t *testing.T) {
	// overlay2 on an xfs backing fs supports project quotas => StorageOpt set.
	supported := system.Info{
		Driver:       "overlay2",
		DriverStatus: [][2]string{{"Backing Filesystem", "xfs"}},
	}
	hc := hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048}, supported)
	if got := hc.StorageOpt["size"]; got != "2048m" {
		t.Errorf("StorageOpt[size] = %q, want 2048m", got)
	}

	// Unsupported driver (vfs) => no StorageOpt, but the run is NOT broken.
	unsupported := system.Info{Driver: "vfs"}
	hc = hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048}, unsupported)
	if _, ok := hc.StorageOpt["size"]; ok {
		t.Errorf("StorageOpt must be unset on a driver without quota support, got %v", hc.StorageOpt)
	}

	// DiskMiB == 0 => never a StorageOpt regardless of driver.
	hc = hardenedHostConfig("none", "", runner.Resources{}, supported)
	if hc.StorageOpt != nil {
		t.Errorf("StorageOpt = %v, want nil when DiskMiB == 0", hc.StorageOpt)
	}
}

// storageDriverSupportsQuota's best-effort detection across daemons: it answers
// "can this host ENFORCE a per-container size quota", nothing wider.
func TestStorageDriverSupportsQuota(t *testing.T) {
	tests := []struct {
		name    string
		driver  string
		backing string
		want    bool
	}{
		{"overlay2 + xfs", "overlay2", "xfs", true},
		// these two pinned the WRONG answer. overlay2's `size` storage-opt
		// is an xfs project quota — Docker's CLI reference says the option "is
		// only available if the backing filesystem is xfs and mounted with the
		// pquota mount option", and moby's overlay2 driver sets
		// projectQuotaSupported only for an xfs backing filesystem. ext4/extfs
		// cannot ENFORCE one, which is what this predicate answers; the daemon
		// refusing the create is the separate fail-closed branch, pinned by
		// TestApplyDiskQuota_NonXFSOverlay2FailsClosedNamingXFS below.
		{"overlay2 + extfs", "overlay2", "extfs", false},
		{"overlay2 + ext4", "overlay2", "ext4", false},
		{"overlay2 + zfs backing (unsupported)", "overlay2", "zfs", false},
		{"overlay2 + no backing", "overlay2", "", false},
		{"btrfs", "btrfs", "", true},
		{"zfs", "zfs", "", true},
		{"vfs", "vfs", "", false},
		{"fuse-overlayfs", "fuse-overlayfs", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			info := system.Info{Driver: tt.driver}
			if tt.backing != "" {
				info.DriverStatus = [][2]string{{"Backing Filesystem", tt.backing}}
			}
			if got := storageDriverSupportsQuota(info); got != tt.want {
				t.Errorf("storageDriverSupportsQuota(%q/%q) = %v, want %v", tt.driver, tt.backing, got, tt.want)
			}
		})
	}
}

// proxyResources must always carry a PID cap and a swap-pinned memory cap.
func TestProxyResources(t *testing.T) {
	r := proxyResources(false)
	if r.PidsLimit == nil || *r.PidsLimit != proxyPidsLimit {
		t.Errorf("proxy PidsLimit = %v, want %d", r.PidsLimit, proxyPidsLimit)
	}
	if r.Memory != runner.DefaultProxyMemoryMiB*1024*1024 {
		t.Errorf("proxy Memory = %d, want %d", r.Memory, runner.DefaultProxyMemoryMiB*1024*1024)
	}
	if r.MemorySwap != r.Memory {
		t.Errorf("proxy MemorySwap = %d, want == Memory %d", r.MemorySwap, r.Memory)
	}
}

func infoWithSecurity(secOpts ...string) system.Info {
	return system.Info{
		Runtimes:        map[string]system.RuntimeWithStatus{"runc": {}, "runsc": {}},
		SecurityOptions: secOpts,
	}
}

func TestHostSupportsAppArmor(t *testing.T) {
	tests := []struct {
		name string
		opts []string
		want bool
	}{
		{"apparmor present", []string{"name=apparmor", "name=seccomp,profile=builtin"}, true},
		{"apparmor in csv entry", []string{"name=seccomp,profile=builtin", "name=apparmor"}, true},
		{"no apparmor", []string{"name=seccomp,profile=builtin", "name=rootless"}, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hostSupportsAppArmor(infoWithSecurity(tt.opts...)); got != tt.want {
				t.Errorf("hostSupportsAppArmor = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestHostSupportsSELinux(t *testing.T) {
	tests := []struct {
		name string
		opts []string
		want bool
	}{
		{"selinux present", []string{"name=selinux", "name=seccomp,profile=builtin"}, true},
		{"selinux after seccomp", []string{"name=seccomp,profile=builtin", "name=selinux"}, true},
		{"no selinux (apparmor host)", []string{"name=apparmor", "name=seccomp,profile=builtin"}, false},
		{"empty", nil, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := hostSupportsSELinux(infoWithSecurity(tt.opts...)); got != tt.want {
				t.Errorf("hostSupportsSELinux = %v, want %v", got, tt.want)
			}
		})
	}
}

// gVisor has no SELinux integration, so on an SELinux-enabled daemon runsc
// containers need label=disable to start. This must apply to the runsc path
// ONLY — never runc (CC1), where SELinux labeling is a real defense we keep.
func TestHardenedHostConfig_SELinuxLabelDisable(t *testing.T) {
	selinux := infoWithSecurity("name=selinux", "name=seccomp,profile=builtin")
	noSelinux := infoWithSecurity("name=apparmor", "name=seccomp,profile=builtin")

	tests := []struct {
		name        string
		runtimeName string // "" => CC1/runc
		info        system.Info
		wantDisable bool
	}{
		{"CC1 runc + selinux host -> NOT disabled (keep labeling)", "", selinux, false},
		{"CC2 runsc + selinux host -> disabled", "runsc", selinux, true},
		{"CC2 runsc-prefixed + selinux host -> disabled", "runsc-custom", selinux, true},
		{"CC2 runsc + no-selinux host -> not set", "runsc", noSelinux, false},
		{"CC3 kata + selinux host -> not set", "kata-qemu", selinux, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := hardenedHostConfig("none", tt.runtimeName, runner.Resources{}, tt.info)
			if !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
				t.Error("no-new-privileges must always be set")
			}
			gotDisable := slices.Contains(hc.SecurityOpt, "label=disable")
			if gotDisable != tt.wantDisable {
				t.Errorf("label=disable present = %v, want %v (SecurityOpt=%v)", gotDisable, tt.wantDisable, hc.SecurityOpt)
			}
		})
	}
}

func TestHardenedHostConfig_SeccompApparmor(t *testing.T) {
	apparmorInfo := infoWithSecurity("name=apparmor", "name=seccomp,profile=builtin")
	noApparmorInfo := infoWithSecurity("name=seccomp,profile=builtin")

	tests := []struct {
		name         string
		runtimeName  string // "" => CC1/runc
		info         system.Info
		wantApparmor bool
	}{
		{"CC1 + apparmor host -> pinned", "", apparmorInfo, true},
		{"CC1 + no-apparmor host -> omitted", "", noApparmorInfo, false},
		{"CC2 runsc + apparmor host -> omitted (runtime mediates)", "runsc", apparmorInfo, false},
		{"CC3 kata + apparmor host -> omitted", "kata-qemu", apparmorInfo, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			hc := hardenedHostConfig("none", tt.runtimeName, runner.Resources{}, tt.info)
			// Baseline invariants on every class.
			if !slices.Contains(hc.SecurityOpt, "no-new-privileges") {
				t.Error("no-new-privileges must always be set")
			}
			if !slices.Contains(hc.CapDrop, "ALL") {
				t.Error("CapDrop ALL must always be set")
			}
			// We must NEVER weaken seccomp to unconfined (RuntimeDefault stays).
			if slices.Contains(hc.SecurityOpt, "seccomp=unconfined") {
				t.Error("seccomp=unconfined must never be set")
			}
			gotApparmor := slices.Contains(hc.SecurityOpt, "apparmor=docker-default")
			if gotApparmor != tt.wantApparmor {
				t.Errorf("apparmor=docker-default present = %v, want %v (SecurityOpt=%v)", gotApparmor, tt.wantApparmor, hc.SecurityOpt)
			}
		})
	}
}

// TestDockerDefaultSeccompProfile_BlocksIoUring locks in the CC1 (runc)
// io_uring dependency: hardenedHostConfig NEVER ships a custom seccomp profile
// (asserted above — no "seccomp=" SecurityOpt entry is ever set, so
// RuntimeDefault always applies), so CC1's actual io_uring exposure is
// whatever the shipped Docker version's DEFAULT profile allows. io_uring
// syscalls let a sandboxed process perform file/network I/O through a path
// that bypasses much of the traditional syscall-level seccomp mediation
// (CVE-class widely discussed for io_uring), so io_uring_setup/_enter/
// _register must fall through to the profile's defaultAction (ERRNO/deny),
// not an explicit or accidental ALLOW.
//
// This calls moby's OWN profiles/seccomp.DefaultProfile() (github.com/moby/
// profiles/seccomp — the exact code the daemon serves as "runtime/default")
// rather than re-deriving the syscall list, so a future bump of that module
// that changes the default profile re-runs this check for free.
func TestDockerDefaultSeccompProfile_BlocksIoUring(t *testing.T) {
	profile := dockerseccomp.DefaultProfile()
	if profile.DefaultAction != "SCMP_ACT_ERRNO" {
		t.Fatalf("Docker default seccomp profile defaultAction = %v, want ERRNO (default-deny) — the io_uring omission below only blocks it under default-deny", profile.DefaultAction)
	}
	blocked := map[string]bool{"io_uring_setup": true, "io_uring_enter": true, "io_uring_register": true}
	for _, sc := range profile.Syscalls {
		if sc.Action != "SCMP_ACT_ALLOW" {
			continue
		}
		for _, name := range sc.Names {
			if blocked[name] {
				t.Errorf("Docker default seccomp profile explicitly ALLOWs %q; CC1 (runc, no custom profile) would no longer block io_uring", name)
			}
		}
	}
}

// TestStripDangerousKataAnnotations locks in the denylist behavior: the two
// CVE-2026-44210/-47243 hypervisor-override keys are always removed, an
// unrelated annotation survives, and a nil map is returned unchanged (the
// nil-safety hardenedHostConfig's unconditional call relies on).
func TestStripDangerousKataAnnotations(t *testing.T) {
	ann := map[string]string{
		"io.katacontainers.config.hypervisor.virtio_fs_extra_args": "cache=none,no_open,no_readdirplus",
		"io.katacontainers.config.hypervisor.kernel_params":        "init=/bin/sh",
		"safe.annotation": "keep-me",
	}
	got := stripDangerousKataAnnotations(ann)
	for _, k := range dangerousKataAnnotations {
		if _, ok := got[k]; ok {
			t.Errorf("dangerous annotation %q must be stripped, got %v", k, got)
		}
	}
	if got["safe.annotation"] != "keep-me" {
		t.Errorf("an unrelated annotation must survive the strip, got %v", got)
	}
	if out := stripDangerousKataAnnotations(nil); out != nil {
		t.Errorf("stripDangerousKataAnnotations(nil) = %v, want nil", out)
	}
}

// TestHardenedHostConfig_NeverCarriesKataAnnotations proves the audited claim
// in dangerousKataAnnotations' doc: NOTHING in Wardyn populates
// HostConfig.Annotations today, on ANY runtime/class path (including CC3/Kata
// itself), so a run can never carry a virtio_fs_extra_args/kernel_params
// override through Wardyn regardless of what a policy, grant, or composer
// proposal contains. If a future change threads an Annotations source
// through, this test (and the strip call in hardenedHostConfig) are what stop
// it from silently reaching a launched Kata guest.
func TestHardenedHostConfig_NeverCarriesKataAnnotations(t *testing.T) {
	for _, rt := range []string{"", "runsc", "kata-qemu", "kata-clh", "krun"} {
		hc := hardenedHostConfig("test-net", rt, runner.Resources{}, system.Info{})
		if len(hc.Annotations) != 0 {
			t.Errorf("runtime %q: HostConfig.Annotations = %v, want empty (Wardyn has no annotation pass-through)", rt, hc.Annotations)
		}
	}
}

// TestCC3_KataFloorIsInstallTimeOnly_DocumentedResidual pins two things
// together: (1) pickRuntime grants CC3 to ANY registered kata*-prefixed
// runtime on name alone, with no version probe — so a sub-v3.31.0 kata runtime
// that reached the host by a path other than `wardyn setup vault` (a
// pre-existing install, a manual downgrade, a golden image cut before the
// floor shipped) still passes classToRuntime/pickRuntime and is advertised as
// CC3 — and (2) THREAT-MODEL.md honestly discloses that gap under CC3's "What
// it does not stop" instead of presenting the install floor as a property of
// the tier itself. If a future version probe closes the code gap,
// update both halves together rather than letting the doc go stale again.
func TestCC3_KataFloorIsInstallTimeOnly_DocumentedResidual(t *testing.T) {
	// (1) Code behavior: a kata runtime is accepted purely by name prefix.
	info := infoWithRuntimes("kata-qemu")
	rt, needs, err := classToRuntime(types.CC3, info)
	if err != nil || !needs || rt != "kata-qemu" {
		t.Fatalf("classToRuntime(CC3) with a bare kata-qemu runtime = (%q, %v, %v), want (\"kata-qemu\", true, nil) — no version is consulted", rt, needs, err)
	}

	// (2) Doc behavior: the residual must be disclosed, not silently assumed.
	doc, err := os.ReadFile(filepath.Join("..", "..", "..", "threatmodel", "THREAT-MODEL.md"))
	if err != nil {
		t.Fatalf("reading THREAT-MODEL.md: %v", err)
	}
	normalized := strings.Join(strings.Fields(string(doc)), " ")
	const wantSubstr = "there is no running-daemon version probe"
	if !strings.Contains(normalized, wantSubstr) {
		t.Errorf("THREAT-MODEL.md CC3 section must disclose that the Kata version floor is install-time only (no running-daemon version probe); the doc still presents the floor as if it were a property of the tier")
	}
}

// TestCapabilities_SessionRecordingFollowsRecordConfig: a Record=false
// substrate never wraps Exec with wardyn-rec, so it must not advertise
// SessionRecording -- the site-config probe's lost-recording warning keys on
// that flag and would otherwise fire for a cast that was never going to exist.
func TestCapabilities_SessionRecordingFollowsRecordConfig(t *testing.T) {
	info := infoWithRuntimes()
	if !capabilitiesForWith(info, nil, true).SessionRecording {
		t.Fatal("Record=true must advertise SessionRecording")
	}
	if capabilitiesForWith(info, nil, false).SessionRecording {
		t.Fatal("Record=false must NOT advertise SessionRecording")
	}
}

// overlay2 over ext4 is the DEFAULT on Docker Desktop / WSL2 and on stock
// Ubuntu/Debian, and a policy carrying disk_mib > 0 there has always failed the
// run: the size opt went on the create and the daemon refused it. That refusal
// is deliberate — a promised cap must not silently evaporate — but nothing in
// Wardyn said so. storageDriverSupportsQuota claimed ext4 was supported (its
// comment invented "ext4 with the project feature", which the overlay2 driver
// has no such thing), the unit test pinned that wrong answer, and the operator's
// only evidence was the daemon's bare create error, which never names xfs.
//
// So this pins BOTH halves of the intended posture at once: the run still fails
// closed (the size opt IS handed over), and wardynd says what the host needs
// before the daemon says no.
func TestApplyDiskQuota_NonXFSOverlay2FailsClosedNamingXFS(t *testing.T) {
	for _, backing := range []string{"ext4", "extfs", "btrfs"} {
		t.Run(backing, func(t *testing.T) {
			info := system.Info{
				Driver:       "overlay2",
				DriverStatus: [][2]string{{"Backing Filesystem", backing}},
			}
			logged := captureSlog(t, func() {
				hc := hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048}, info)
				// FAIL CLOSED: the opt goes on the create, the daemon refuses it,
				// and the run never starts with a cap the policy promised and the
				// host cannot apply.
				if got := hc.StorageOpt["size"]; got != "2048m" {
					t.Errorf("StorageOpt[size] = %q, want 2048m — overlay2 takes the size opt, so the daemon must be the one to refuse it", got)
				}
			})
			if !strings.Contains(logged, "xfs") {
				t.Errorf("the warning never names xfs, the one thing that makes this host work: %q", logged)
			}
			if !strings.Contains(logged, "pquota") {
				t.Errorf("the warning never names the pquota mount option: %q", logged)
			}
		})
	}
}

// The degrade branch keeps its own warning, and it must stay legible: a driver
// that cannot take a size opt AT ALL runs UNCAPPED rather than failing the run
// for an operator's storage-driver choice. docs/POLICIES.md's disk_mib row and
// cmd/wardynd's TestDocsOpsDiskCapDocSaysWhatBothSubstratesDo are anchored on
// this outcome.
func TestApplyDiskQuota_DriverWithoutSizeOptRunsUncapped(t *testing.T) {
	for _, driver := range []string{"vfs", "fuse-overlayfs"} {
		t.Run(driver, func(t *testing.T) {
			var hc *container.HostConfig
			logged := captureSlog(t, func() {
				hc = hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048}, system.Info{Driver: driver})
			})
			if _, ok := hc.StorageOpt["size"]; ok {
				t.Errorf("StorageOpt = %v, want no size opt on a driver that cannot take one", hc.StorageOpt)
			}
			if !strings.Contains(logged, "WITHOUT a disk cap") {
				t.Errorf("the uncapped warning is gone: %q", logged)
			}
		})
	}
}

// TestApplyDiskQuota_SoftSizeOnUnenforceableHostRunsUncapped is S0's half of
// the fail-closed asymmetry, and the reason runner.Resources carries a
// provenance bit at all.
//
// SAME HOST, SAME NUMBER, two outcomes. A policy's own disk_mib on overlay2 over
// ext4 must still fail the create closed (the sibling test above). The org's
// storage.ephemeral.default_disk_mib must NOT: it reaches laptops by MDM and the
// desktop tier IS overlay2 over ext4, so failing closed there would brick every
// request-less desktop run the day an admin typed a number for the Kubernetes
// half of the estate. Nobody asked this run for a cap.
func TestApplyDiskQuota_SoftSizeOnUnenforceableHostRunsUncapped(t *testing.T) {
	info := system.Info{
		Driver:       "overlay2",
		DriverStatus: [][2]string{{"Backing Filesystem", "ext4"}},
	}

	var hc *container.HostConfig
	logged := captureSlog(t, func() {
		hc = hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048, DiskMiBSoft: true}, info)
	})
	// UNCAPPED: the size opt never reaches the daemon, so the daemon never
	// refuses the create.
	if _, ok := hc.StorageOpt["size"]; ok {
		t.Errorf("StorageOpt = %v, want no size opt — a FILLED org default must degrade, not fail the run closed", hc.StorageOpt)
	}
	if !strings.Contains(logged, "disk size not enforceable on this host") {
		t.Errorf("the degrade is silent; want the soft-size warning: %q", logged)
	}
	// The word the admin surface reads, in the line itself.
	if !strings.Contains(logged, string(types.StorageEnforcementNone)) {
		t.Errorf("the warning never names enforcement %q: %q", types.StorageEnforcementNone, logged)
	}

	// THE COUNTERFACTUAL, on the same host: without the bit this is a
	// policy-authored cap and the fail-closed arm is unchanged.
	hc = hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048}, info)
	if got := hc.StorageOpt["size"]; got != "2048m" {
		t.Errorf("StorageOpt[size] = %q, want 2048m — a POLICY-AUTHORED disk_mib still fails closed here", got)
	}

	// A host that CAN enforce ignores the bit entirely: a filled default is a
	// real cap there, which is the whole point of setting one.
	enforcing := system.Info{Driver: "overlay2", DriverStatus: [][2]string{{"Backing Filesystem", "xfs"}}}
	hc = hardenedHostConfig("none", "", runner.Resources{DiskMiB: 2048, DiskMiBSoft: true}, enforcing)
	if got := hc.StorageOpt["size"]; got != "2048m" {
		t.Errorf("StorageOpt[size] = %q, want 2048m — a filled default is enforced where the host can enforce it", got)
	}
}

// captureSlog runs fn with the default slog logger pointed at a buffer and
// returns everything it wrote. The default logger is restored on cleanup.
func captureSlog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	fn()
	return buf.String()
}
