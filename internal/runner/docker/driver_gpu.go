// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/system"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// EnvDockerGPU names the GPU kinds the operator turns on for runs on this host (#2958): a comma list of
// nvidia and render. Unset is off.
const EnvDockerGPU = "WARDYN_DOCKER_GPU"

// envConfinementMap names the setting that pins a class to a runtime; the GPU refusal tells an operator to pin CC1 to runc with it.
const envConfinementMap = "WARDYN_CONFINEMENT_MAP"

// gpuNvidiaAll is the CDI device name the NVIDIA Container Toolkit's generated specs give every GPU.
const gpuNvidiaAll = "nvidia.com/gpu=all"

// renderNodesFn and deviceGIDFn are the host reads applyGPU and gpuOffered make, replaced by tests so no
// host /dev/dri is read. Like kvmDeviceGID, they assume wardynd shares the host with the Docker daemon.
var (
	renderNodesFn = renderNodes
	deviceGIDFn   = deviceGID
)

// GPUFromEnv parses WARDYN_DOCKER_GPU: empty or unset is nil (off); otherwise nvidia, render or both,
// comma-separated, trimmed, lower-cased and without duplicates. Any other word is an error, so a typo
// refuses boot instead of silently turning the GPU off.
func GPUFromEnv(getenv func(string) string) ([]types.GPUKind, error) {
	raw := strings.TrimSpace(getenv(EnvDockerGPU))
	if raw == "" {
		return nil, nil
	}
	var kinds []types.GPUKind
	for _, word := range strings.Split(raw, ",") {
		kind := types.GPUKind(strings.ToLower(strings.TrimSpace(word)))
		if kind == types.GPUNone || !kind.Valid() {
			return nil, fmt.Errorf("%s: %q is not a GPU kind: use nvidia, render or both, comma-separated", EnvDockerGPU, word)
		}
		if !slices.Contains(kinds, kind) {
			kinds = append(kinds, kind)
		}
	}
	return kinds, nil
}

// renderNodes lists the host's render nodes, sorted; never a /dev/dri/card* node.
func renderNodes() []string {
	nodes, _ := filepath.Glob("/dev/dri/renderD*")
	slices.Sort(nodes)
	return nodes
}

// deviceGID returns the numeric gid owning the device node at path, or "" when it cannot be read.
func deviceGID(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return strconv.FormatUint(uint64(st.Gid), 10)
	}
	return ""
}

// hostRenderNodes is one read of the host's render nodes, taken only when the operator turned render on.
func (d *Driver) hostRenderNodes() []string {
	if !slices.Contains(d.cfg.GPU, types.GPURender) {
		return nil
	}
	return renderNodesFn()
}

// gpuOffered returns the configured GPU kinds this host really has: nvidia only when the daemon reports the CDI
// device the run is handed (gpuNvidiaAll, the exact name, never any other nvidia.com/gpu entry), render only when a
// render node exists.
func (d *Driver) gpuOffered(info system.Info) []types.GPUKind {
	return d.gpuOfferedAt(info, d.hostRenderNodes())
}

// gpuOfferedAt is gpuOffered for one read of the render nodes.
func (d *Driver) gpuOfferedAt(info system.Info, nodes []string) []types.GPUKind {
	var offered []types.GPUKind
	for _, kind := range d.cfg.GPU {
		switch kind {
		case types.GPUNvidia:
			if slices.ContainsFunc(info.DiscoveredDevices, func(dev system.DeviceInfo) bool {
				return dev.Source == "cdi" && dev.ID == gpuNvidiaAll
			}) {
				offered = append(offered, kind)
			}
		case types.GPURender:
			if len(nodes) > 0 {
				offered = append(offered, kind)
			}
		}
	}
	return offered
}

// gpuByClass is the per-class GPU capability: only CC1 on the runc runtime, and only the kinds the host has. A
// daemon whose default runtime is nvidia (the toolkit's legacy setup) offers none unless CC1 is pinned to runc,
// since GPU runs use CDI with runc: the runtime CC1 resolves to decides, the daemon's default only when none is pinned.
func (d *Driver) gpuByClass(info system.Info) map[types.ConfinementClass][]types.GPUKind {
	return d.gpuByClassAt(info, d.hostRenderNodes())
}

func (d *Driver) gpuByClassAt(info system.Info, nodes []string) map[types.ConfinementClass][]types.GPUKind {
	rt, _, err := resolveRuntime(types.CC1, info, d.cfg.ConfinementRuntimes)
	if err != nil || cmp.Or(rt, info.DefaultRuntime) != "runc" {
		return nil
	}
	offered := d.gpuOfferedAt(info, nodes)
	if len(offered) == 0 {
		return nil
	}
	return map[types.ConfinementClass][]types.GPUKind{types.CC1: offered}
}

// gpuHandIn is what a GPU run is handed: the CDI device names, or the render nodes with their groups, fixed from
// the one read that admitted the run and used unchanged when its container is created, so a device that goes away
// between the two can never leave a GPU run created with no GPU.
type gpuHandIn struct {
	cdi     []string
	devices []container.DeviceMapping
	groups  []string
}

// newGPUHandIn is the hand-in for kind, from the render nodes the admitting read saw.
func newGPUHandIn(kind types.GPUKind, nodes []string) gpuHandIn {
	var h gpuHandIn
	switch kind {
	case types.GPUNvidia:
		h.cdi = []string{gpuNvidiaAll}
	case types.GPURender:
		for _, n := range nodes {
			h.devices = append(h.devices, container.DeviceMapping{PathOnHost: n, PathInContainer: n, CgroupPermissions: "rw"})
			// The agent is non-root with no capabilities, so the node's group joins as a supplementary
			// group; nodes can carry different groups, each is added once.
			if gid := deviceGIDFn(n); gid != "" && !slices.Contains(h.groups, gid) {
				h.groups = append(h.groups, gid)
			}
		}
	}
	return h
}

// resolveAgentRuntime is the runtime the run's class resolves to and the GPU it is handed, refused (before
// anything is created) when the run asks for a GPU the host does not offer on it.
func (d *Driver) resolveAgentRuntime(spec runner.SandboxSpec, info system.Info) (string, gpuHandIn, error) {
	runtimeName, _, err := resolveRuntime(spec.ConfinementClass, info, d.cfg.ConfinementRuntimes)
	if err != nil {
		return "", gpuHandIn{}, err
	}
	kind := spec.Resources.GPU
	var nodes []string
	if kind == types.GPURender {
		nodes = renderNodesFn()
	}
	if err := d.gpuAdmitsAt(kind, runtimeName, info, nodes); err != nil {
		return "", gpuHandIn{}, err
	}
	return runtimeName, newGPUHandIn(kind, nodes), nil
}

// gpuAdmits refuses, before anything is created, a GPU the host does not offer to a run on runtimeName.
func (d *Driver) gpuAdmits(kind types.GPUKind, runtimeName string, info system.Info) error {
	return d.gpuAdmitsAt(kind, runtimeName, info, d.hostRenderNodes())
}

func (d *Driver) gpuAdmitsAt(kind types.GPUKind, runtimeName string, info system.Info, nodes []string) error {
	if kind == types.GPUNone {
		return nil
	}
	if slices.Contains(d.gpuByClassAt(info, nodes)[types.CC1], kind) && cmp.Or(runtimeName, info.DefaultRuntime) == "runc" {
		return nil
	}
	return fmt.Errorf("docker: this host gives no %s GPU to a run on runtime %s: GPU runs need the runc runtime "+
		"(a daemon whose default runtime is nvidia, the toolkit's legacy setup, offers none unless %s pins CC1 to runc; "+
		"use CDI with runc); set %s and install the device, or start the run without a GPU", kind, cmp.Or(runtimeName, info.DefaultRuntime), envConfinementMap, EnvDockerGPU)
}

// apply hands the GPU into hc. Nothing else about the host config changes: capabilities stay dropped,
// no-new-privileges and the default seccomp profile stay on.
func (h gpuHandIn) apply(hc *container.HostConfig) {
	if len(h.cdi) > 0 {
		hc.Resources.DeviceRequests = append(hc.Resources.DeviceRequests, container.DeviceRequest{Driver: "cdi", DeviceIDs: h.cdi})
	}
	hc.Devices = append(hc.Devices, h.devices...)
	hc.GroupAdd = append(hc.GroupAdd, h.groups...)
}
