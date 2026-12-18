// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

// Extra containers (runner.SandboxSpec.Containers) run in the agent pod beside the agent: the pod's
// NetworkPolicy, DNS, hostAliases, RuntimeClass and token settings already hold every container in it.
// What is per container is set here, and nothing else: the agent's restricted security context, the
// proxy's variables, the work folder and the run's drives, and a share of the run's size.

import (
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const (
	agentFloorCPUMillis int64 = 250
	agentFloorMemoryMiB int64 = 256
)

var (
	errExtraContainersBudget = errors.New("the run's extra containers do not fit its size")
	errExtraContainerName    = errors.New("an extra container's name is reserved or repeated")
	errExtraContainerArch    = errors.New("an extra container's image shares no architecture with the run's other images")
)

// extraContainerEnvKeys are the only variables of the run's env an extra container gets. Never a
// secretKeyRef, and never the CA bundle paths: they name files only agent-run writes, in the agent's
// own filesystem.
var extraContainerEnvKeys = []string{
	"WARDYN_RUN_ID", "WARDYN_PROXY_URL", "HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy", "NO_PROXY", "no_proxy", mitmCAPEMEnv,
}

// extraContainerNames refuses an extra named like one of Wardyn's own containers (the agent, the
// wardyn-* containers, the stage-* init containers) or named twice: the API server refuses some of these
// at create, and an extra named like the exec container would start and fail the agent's first Exec.
func extraContainerNames(extras []runner.ExtraContainer) error {
	seen := map[string]bool{}
	for _, c := range extras {
		if c.Name == mainContainerName || strings.HasPrefix(c.Name, "wardyn-") || strings.HasPrefix(c.Name, "stage-") || seen[c.Name] {
			return fmt.Errorf("k8s: extra container %q: %w", c.Name, errExtraContainerName)
		}
		seen[c.Name] = true
	}
	return nil
}

// agentResources is the agent container's size: the run's effective size less every extra's. Without
// extras it is spec.Resources unchanged. Each extra is taken out of what is left, and one that sets no
// cpu or memory, or asks for more than is left, is refused; so no sum is formed and none can wrap. A
// remainder under the floor is refused last. An explicit request is carved the same way (carveRequest),
// so the agent keeps what the extras' shares leave of it.
func agentResources(spec runner.SandboxSpec) (runner.Resources, error) {
	if len(spec.Containers) == 0 {
		return spec.Resources, nil
	}
	size := runner.EffectiveResources(spec.Resources)
	cpu, mem := size.AgentCPULimitMillis, size.AgentMemoryLimitMiB // what is left for the agent
	for _, c := range spec.Containers {
		if c.CPUMillis <= 0 || c.MemoryMiB <= 0 {
			return runner.Resources{}, fmt.Errorf("k8s: extra container %q: %w: it sets no cpu or memory", c.Name, errExtraContainersBudget)
		}
		if c.CPUMillis > cpu || c.MemoryMiB > mem {
			return runner.Resources{}, fmt.Errorf("k8s: extra container %q: %w: it asks for %dm and %d MiB with %dm and %d MiB left",
				c.Name, errExtraContainersBudget, c.CPUMillis, c.MemoryMiB, cpu, mem)
		}
		cpu, mem = cpu-c.CPUMillis, mem-c.MemoryMiB
	}
	if cpu < agentFloorCPUMillis || mem < agentFloorMemoryMiB {
		return runner.Resources{}, fmt.Errorf("k8s: %w: the agent would keep %dm and %d MiB, under %dm and %d MiB",
			errExtraContainersBudget, cpu, mem, agentFloorCPUMillis, agentFloorMemoryMiB)
	}
	agent := spec.Resources
	agent.CPUMillis, agent.MemoryMiB = cpu, mem
	extraCPU, extraMem := make([]int64, len(spec.Containers)), make([]int64, len(spec.Containers))
	for i, c := range spec.Containers {
		extraCPU[i], extraMem[i] = c.CPUMillis, c.MemoryMiB
	}
	agent.CPURequestMillis, _ = carveRequest(spec.Resources.CPURequestMillis, size.AgentCPULimitMillis, extraCPU)
	agent.MemoryRequestMiB, _ = carveRequest(spec.Resources.MemoryRequestMiB, size.AgentMemoryLimitMiB, extraMem)
	return agent, nil
}

// carveRequest splits a run's explicit request across its agent and extras. explicit is the run's request and
// limit its limit; limits holds each extra's limit. An extra gets the share of the request its limit has of the
// run's limit, rounded down and at least 1 (a request of 0 reads as unset), and the agent keeps the rest, at
// least 1. When those minimums would push the sum above the request, the missing units come off the largest
// shares, one at a time, never taking a share below 1. So the summed requests do not exceed the run's request,
// and no request exceeds its container's limit. The one exception is a request smaller than the number of
// containers, where each still needs a 1. With no explicit request (explicit <= 0) every result is 0, and the
// deployment's ratio decides as it always did.
func carveRequest(explicit, limit int64, limits []int64) (agent int64, shares []int64) {
	shares = make([]int64, len(limits))
	if explicit <= 0 || limit <= 0 {
		return 0, shares
	}
	request := min(explicit, limit)
	rest := request
	for i, l := range limits {
		hi, lo := bits.Mul64(uint64(l), uint64(request)) //nolint:gosec // both are positive int64s
		q, _ := bits.Div64(hi, lo, uint64(limit))        //nolint:gosec // hi < limit as l <= limit, so no overflow
		shares[i] = max(1, int64(q))                     //nolint:gosec // q <= request
		rest -= shares[i]
	}
	for ; rest < 1; rest++ { // the agent needs at least 1; take it from the largest share
		largest := -1
		for i, s := range shares {
			if s > 1 && (largest < 0 || s > shares[largest]) {
				largest = i
			}
		}
		if largest < 0 {
			break // every share is already 1: the request is smaller than the container count
		}
		shares[largest]--
	}
	return max(1, rest), shares
}

// extraSizes is each extra container's size, in spec.Containers order: its own limits, its carved share of the run's
// explicit request (agentResources), and the run's disk size.
func extraSizes(spec runner.SandboxSpec) []runner.Resources {
	size := runner.EffectiveResources(spec.Resources)
	cpus, mems := make([]int64, len(spec.Containers)), make([]int64, len(spec.Containers))
	for i, c := range spec.Containers {
		cpus[i], mems[i] = c.CPUMillis, c.MemoryMiB
	}
	_, cpuShares := carveRequest(spec.Resources.CPURequestMillis, size.AgentCPULimitMillis, cpus)
	_, memShares := carveRequest(spec.Resources.MemoryRequestMiB, size.AgentMemoryLimitMiB, mems)
	out := make([]runner.Resources, len(spec.Containers))
	for i, c := range spec.Containers {
		out[i] = runner.Resources{CPUMillis: c.CPUMillis, MemoryMiB: c.MemoryMiB, CPURequestMillis: cpuShares[i],
			MemoryRequestMiB: memShares[i], DiskMiB: spec.Resources.DiskMiB}
	}
	return out
}

// podArches is the architectures the run's pods may be placed on: the agent's (enforceArches) narrowed to those
// every extra container's checked image also runs on. An extra with no checked architectures does not narrow it. When
// the intersection is empty no node can host both images, so the create is refused naming the extra's image.
func podArches(spec runner.SandboxSpec) ([]string, error) {
	arches := enforceArches(spec)
	for _, c := range spec.Containers {
		if len(c.ImageArches) == 0 {
			continue
		}
		if len(arches) == 0 {
			arches = slices.Clone(c.ImageArches)
			continue
		}
		arches = slices.DeleteFunc(slices.Clone(arches), func(a string) bool { return !slices.Contains(c.ImageArches, a) })
		if len(arches) == 0 {
			return nil, fmt.Errorf("k8s: extra container %q: %w: its image %s runs on %s, which no node of the run's other images' architectures has",
				c.Name, errExtraContainerArch, c.Image, strings.Join(c.ImageArches, ", "))
		}
	}
	return arches, nil
}

// hasSharedExtra reports whether any extra runs in the agent's pod: a proxied extra has a pod of its own (extra_pods.go).
func hasSharedExtra(extras []runner.ExtraContainer) bool {
	return slices.ContainsFunc(extras, func(c runner.ExtraContainer) bool { return !c.Proxied() })
}

// shareWorkFolder gives a pod with shared extras a work volume the extras can mount: every disk_mib run has one
// (ephemeralScratchVolumes); a run without one, and without a kept work folder, gets an unbounded emptyDir there.
func shareWorkFolder(pod *corev1.Pod, spec runner.SandboxSpec, keptWork bool) {
	if !hasSharedExtra(spec.Containers) || keptWork ||
		slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == scratchWorkVolumeName }) {
		return
	}
	addMainContainerVolumes(pod,
		[]corev1.Volume{{Name: scratchWorkVolumeName, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}}},
		[]corev1.VolumeMount{{Name: scratchWorkVolumeName, MountPath: scratchWorkPath}})
}

// addExtraContainers appends each shared extra after the agent container. Call it after the drives are applied:
// it copies the agent container's work-folder and drive mounts, and no other.
func addExtraContainers(pod *corev1.Pod, spec runner.SandboxSpec, env map[string]string) {
	if !hasSharedExtra(spec.Containers) {
		return
	}
	shared := map[string]bool{scratchWorkVolumeName: true}
	for i := range spec.Drives {
		shared[driveVolumeNameAt(i)] = true
	}
	var mounts []corev1.VolumeMount
	for _, m := range pod.Spec.Containers[0].VolumeMounts {
		if shared[m.Name] {
			mounts = append(mounts, m)
		}
	}
	keep := map[string]string{}
	for _, k := range extraContainerEnvKeys {
		if v, ok := env[k]; ok {
			keep[k] = v
		}
	}
	sizes := extraSizes(spec)
	for i, c := range spec.Containers {
		if c.Proxied() {
			continue
		}
		pod.Spec.Containers = append(pod.Spec.Containers, corev1.Container{
			Name:            c.Name,
			Image:           c.Image,
			Command:         slices.Clone(c.Command),
			Env:             envVars(keep),
			SecurityContext: agentSecurityContext(),
			Resources:       resourceRequirements(sizes[i]),
			VolumeMounts:    slices.Clone(mounts),
		})
	}
}
