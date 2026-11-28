// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func gpuDriver(f *fakeDocker, kinds ...types.GPUKind) *Driver {
	return newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", GPU: kinds})
}

// withCDINvidia adds the CDI devices the NVIDIA Container Toolkit's spec gives the daemon: each GPU and the all alias.
func withCDINvidia(f *fakeDocker) {
	f.info.DiscoveredDevices = []system.DeviceInfo{{Source: "cdi", ID: "nvidia.com/gpu=0"}, {Source: "cdi", ID: gpuNvidiaAll}}
}

func TestGPUFromEnv(t *testing.T) {
	env := func(v string, set bool) func(string) string {
		return func(k string) string {
			if k != EnvDockerGPU || !set {
				return ""
			}
			return v
		}
	}
	for _, tc := range []struct {
		name string
		get  func(string) string
		want []types.GPUKind
	}{
		{"unset", env("", false), nil},
		{"nvidia", env("nvidia", true), []types.GPUKind{types.GPUNvidia}},
		{"both", env("render,nvidia", true), []types.GPUKind{types.GPURender, types.GPUNvidia}},
		{"trimmed and lower-cased", env(" NVIDIA ", true), []types.GPUKind{types.GPUNvidia}},
		{"deduplicated", env("nvidia,nvidia", true), []types.GPUKind{types.GPUNvidia}},
	} {
		got, err := GPUFromEnv(tc.get)
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: GPUFromEnv = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	_, err := GPUFromEnv(env("cuda", true))
	if err == nil || !strings.Contains(err.Error(), EnvDockerGPU) {
		t.Errorf("a word that is no GPU kind must refuse and name %s, got %v", EnvDockerGPU, err)
	}
}

func TestGPUOffered_NeedsTheDevice(t *testing.T) {
	f := newFakeDocker()
	d := gpuDriver(f, types.GPUNvidia)
	if got := d.gpuOffered(f.info); len(got) != 0 {
		t.Errorf("nvidia without a CDI device offered %v, want none", got)
	}
	f.info.DiscoveredDevices = []system.DeviceInfo{{Source: "cdi", ID: "vendor.com/other=0"}, {Source: "other", ID: "nvidia.com/gpu=0"}}
	if got := d.gpuOffered(f.info); len(got) != 0 {
		t.Errorf("a CDI device of another vendor, or a non-CDI source, offered %v, want none", got)
	}
	withCDINvidia(f)
	if got := d.gpuOffered(f.info); !slices.Equal(got, []types.GPUKind{types.GPUNvidia}) {
		t.Errorf("nvidia with its CDI device offered %v, want [nvidia]", got)
	}
	// The kind must also be turned on: a host with the device and no env offers nothing.
	if got := gpuDriver(f).gpuOffered(f.info); len(got) != 0 {
		t.Errorf("an unconfigured driver offered %v, want none", got)
	}
}

func TestGPUByClass_CC1RuncOnly(t *testing.T) {
	f := newFakeDocker()
	withCDINvidia(f)
	d := gpuDriver(f, types.GPUNvidia)
	got := d.gpuByClass(f.info)
	if !slices.Equal(got[types.CC1], []types.GPUKind{types.GPUNvidia}) || len(got) != 1 {
		t.Fatalf("runc host gpuByClass = %v, want {CC1: [nvidia]}", got)
	}

	// CC1 overridden to another runtime: no GPU.
	f2 := newFakeDocker()
	f2.info = infoWithRuntimes("sysbox-runc")
	withCDINvidia(f2)
	d2 := newWithClient(f2, Config{ProxyImage: "wardyn-proxy:dev", GPU: []types.GPUKind{types.GPUNvidia}, ConfinementRuntimes: map[types.ConfinementClass]string{types.CC1: "sysbox-runc"}})
	if got := d2.gpuByClass(f2.info); got != nil {
		t.Errorf("CC1 on sysbox offered %v, want none", got)
	}

	// A daemon whose default runtime is nvidia offers none, and the refusal names runc and the nvidia default.
	f.info.DefaultRuntime = "nvidia"
	if got := d.gpuByClass(f.info); got != nil {
		t.Errorf("a daemon defaulting to the nvidia runtime offered %v, want none", got)
	}
	err := d.gpuAdmits(types.GPUNvidia, "", f.info)
	if err == nil || !strings.Contains(err.Error(), "runc") || !strings.Contains(err.Error(), "nvidia") {
		t.Errorf("gpuAdmits on an nvidia-default daemon = %v, want an error naming runc and the nvidia default runtime", err)
	}
	if err := d.gpuAdmits(types.GPUNone, "", f.info); err != nil {
		t.Errorf("no GPU asked must always be admitted, got %v", err)
	}
}

func TestCreateSandbox_GPUNvidiaHandsInCDI(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	withCDINvidia(f)
	d := gpuDriver(f, types.GPUNvidia)
	spec := testSpec()
	spec.Resources.GPU = types.GPUNvidia
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	host := f.containers[sb.Ref].host
	want := []container.DeviceRequest{{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=all"}}}
	if len(host.DeviceRequests) != 1 || host.DeviceRequests[0].Driver != want[0].Driver || !slices.Equal(host.DeviceRequests[0].DeviceIDs, want[0].DeviceIDs) {
		t.Errorf("DeviceRequests = %+v, want exactly %+v", host.DeviceRequests, want)
	}
	if !slices.Equal(host.CapDrop, []string{"ALL"}) || !slices.Contains(host.SecurityOpt, "no-new-privileges") {
		t.Errorf("hardening lost: CapDrop %v SecurityOpt %v", host.CapDrop, host.SecurityOpt)
	}
}

func TestCreateSandbox_GPURenderHandsInRenderNodesOnly(t *testing.T) {
	nodes, gids := renderNodesFn, deviceGIDFn
	t.Cleanup(func() { renderNodesFn, deviceGIDFn = nodes, gids })
	renderNodesFn = func() []string {
		return []string{"/dev/dri/renderD128", "/dev/dri/renderD129", "/dev/dri/renderD130"}
	}
	gidOf := map[string]string{"/dev/dri/renderD128": "44", "/dev/dri/renderD129": "109", "/dev/dri/renderD130": "44"}
	deviceGIDFn = func(p string) string { return gidOf[p] }

	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := gpuDriver(f, types.GPURender)
	spec := testSpec()
	spec.Resources.GPU = types.GPURender
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	host := f.containers[sb.Ref].host
	if len(host.Devices) != 3 {
		t.Fatalf("Devices = %+v, want the three render nodes", host.Devices)
	}
	for _, dev := range host.Devices {
		if !strings.HasPrefix(dev.PathOnHost, "/dev/dri/renderD") || dev.PathInContainer != dev.PathOnHost || dev.CgroupPermissions != "rw" {
			t.Errorf("device %+v is not a rw render node mapped to itself", dev)
		}
	}
	if !slices.Equal(host.GroupAdd, []string{"44", "109"}) {
		t.Errorf("GroupAdd = %v, want [44 109] (each distinct gid once, in node order)", host.GroupAdd)
	}
	if len(host.DeviceRequests) != 0 {
		t.Errorf("a render run carried device requests %+v", host.DeviceRequests)
	}
}

func TestCreateSandbox_GPUNotOfferedFailsBeforeCreate(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	withCDINvidia(f)
	d := gpuDriver(f) // the operator turned no GPU on
	spec := testSpec()
	spec.Resources.GPU = types.GPUNvidia
	if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
		t.Fatal("a GPU run on a host with the GPU off must be refused")
	}
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Errorf("nothing may be created before the refusal: containers=%d networks=%d", len(f.containers), len(f.networks))
	}
}

func TestCreateSandbox_NoGPUIsUnchanged(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	withCDINvidia(f)
	d := gpuDriver(f, types.GPUNvidia, types.GPURender)
	sb, err := d.CreateSandbox(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	host := f.containers[sb.Ref].host
	if len(host.DeviceRequests) != 0 || len(host.Devices) != 0 || len(host.GroupAdd) != 0 {
		t.Errorf("a run with no GPU got device requests %+v, devices %+v, groups %v", host.DeviceRequests, host.Devices, host.GroupAdd)
	}
}

// TestCreateSandbox_GPUOnCC2FailsBeforeCreate: a CC2 run resolves to runsc, never runc, so a host that offers nvidia
// to CC1 gives a CC2 run none and nothing is created; the same spec at CC1 then creates with the GPU.
func TestCreateSandbox_GPUOnCC2FailsBeforeCreate(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.info = infoWithRuntimes("runsc")
	withCDINvidia(f)
	d := gpuDriver(f, types.GPUNvidia)
	spec := testSpec()
	spec.ConfinementClass = types.CC2
	spec.Resources.GPU = types.GPUNvidia
	if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "runsc") {
		t.Fatalf("CreateSandbox(CC2, nvidia) = %v, want a refusal naming runsc", err)
	}
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Fatalf("nothing may be created before the refusal: containers=%d networks=%d", len(f.containers), len(f.networks))
	}
	spec.ConfinementClass = types.CC1
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("the same spec at CC1: %v", err)
	}
}

// TestCreateSandbox_GPUNvidiaNeedsTheExactDeviceItIsHandedIn: a CDI catalogue that lists only individual GPUs does
// not offer nvidia, because the request names nvidia.com/gpu=all; the check and the request use the same name.
func TestCreateSandbox_GPUNvidiaNeedsTheExactDeviceItIsHandedIn(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.info.DiscoveredDevices = []system.DeviceInfo{{Source: "cdi", ID: "nvidia.com/gpu=0"}, {Source: "cdi", ID: "nvidia.com/gpu=1"}}
	d := gpuDriver(f, types.GPUNvidia)
	if got := d.gpuOffered(f.info); len(got) != 0 {
		t.Errorf("a catalogue of individual GPUs offered %v, want none", got)
	}
	spec := testSpec()
	spec.Resources.GPU = types.GPUNvidia
	if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
		t.Fatal("a GPU run on a catalogue with no all alias must be refused")
	}
	if len(f.containers) != 0 || len(f.networks) != 0 {
		t.Errorf("nothing may be created before the refusal: containers=%d networks=%d", len(f.containers), len(f.networks))
	}
	withCDINvidia(f)
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("with the alias listed: %v", err)
	}
	if ids := f.containers[sb.Ref].host.DeviceRequests[0].DeviceIDs; !slices.Equal(ids, []string{gpuNvidiaAll}) {
		t.Errorf("requested %v, want the one name the check required", ids)
	}
}

// TestCreateSandbox_GPURenderKeepsTheNodesItWasAdmittedWith: the render nodes are read once, at admission, and the
// container is created with that set; a node set that is empty at admission is refused before anything is created.
// It fails if creation reads the nodes again, which here would hand the run no GPU.
func TestCreateSandbox_GPURenderKeepsTheNodesItWasAdmittedWith(t *testing.T) {
	nodes, gids := renderNodesFn, deviceGIDFn
	t.Cleanup(func() { renderNodesFn, deviceGIDFn = nodes, gids })
	deviceGIDFn = func(string) string { return "44" }
	reads := 0
	renderNodesFn = func() []string {
		reads++
		if reads > 1 {
			return nil // the device is removed after the admitting read
		}
		return []string{"/dev/dri/renderD128"}
	}
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	d := gpuDriver(f, types.GPURender)
	spec := testSpec()
	spec.Resources.GPU = types.GPURender
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	host := f.containers[sb.Ref].host
	if len(host.Devices) != 1 || host.Devices[0].PathOnHost != "/dev/dri/renderD128" || !slices.Equal(host.GroupAdd, []string{"44"}) {
		t.Errorf("Devices %+v GroupAdd %v, want the admitted node and its group, never none", host.Devices, host.GroupAdd)
	}
	if reads != 1 {
		t.Errorf("the render nodes were read %d times, want once", reads)
	}

	renderNodesFn = func() []string { return nil }
	f2 := newFakeDocker()
	f2.images["busybox:latest"] = true
	if _, err := gpuDriver(f2, types.GPURender).CreateSandbox(context.Background(), spec); err == nil {
		t.Fatal("a render run with no node at admission must be refused")
	}
	if len(f2.containers) != 0 || len(f2.networks) != 0 {
		t.Errorf("nothing may be created before the refusal: containers=%d networks=%d", len(f2.containers), len(f2.networks))
	}
}

// TestGPUByClass_PinnedRuncOnNvidiaDefaultDaemon: the daemon's default runtime is nvidia, but CC1 is pinned to
// runc, so the run is created on runc and CDI hands in the GPU; the same daemon with no pin offers none.
func TestGPUByClass_PinnedRuncOnNvidiaDefaultDaemon(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	f.info.DefaultRuntime = "nvidia"
	withCDINvidia(f)
	unpinned := gpuDriver(f, types.GPUNvidia)
	if got := unpinned.gpuByClass(f.info); got != nil {
		t.Fatalf("an nvidia-default daemon with no pin offered %v, want none", got)
	}
	err := unpinned.gpuAdmits(types.GPUNvidia, "", f.info)
	if err == nil || !strings.Contains(err.Error(), envConfinementMap) {
		t.Errorf("the refusal = %v, want it to name %s", err, envConfinementMap)
	}
	pinned := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", GPU: []types.GPUKind{types.GPUNvidia},
		ConfinementRuntimes: map[types.ConfinementClass]string{types.CC1: "runc"}})
	if got := pinned.gpuByClass(f.info); !slices.Equal(got[types.CC1], []types.GPUKind{types.GPUNvidia}) {
		t.Fatalf("CC1 pinned to runc offered %v, want [nvidia]", got)
	}
	spec := testSpec()
	spec.Resources.GPU = types.GPUNvidia
	sb, err := pinned.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox on pinned runc: %v", err)
	}
	host := f.containers[sb.Ref].host
	if host.Runtime != "runc" || len(host.DeviceRequests) != 1 {
		t.Errorf("runtime %q, device requests %+v; want runc and the CDI request", host.Runtime, host.DeviceRequests)
	}
}
