// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"crypto/sha256"
	"crypto/subtle"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const (
	// adoptionGate is the scheduling gate a platform's controller puts on a pod it creates in a governed namespace.
	// It is distinct from agentSandboxGate and from the read-back gate.
	adoptionGate = "wardyn.dev/adopt"
	// adoptionTicketAnnotation carries the run's ticket on that pod.
	adoptionTicketAnnotation = "wardyn.dev/run-ticket"
	// componentAdopted is the wardyn.component label value of such a pod.
	componentAdopted = "adopted"
)

// Annotation prefixes that attach a pod to a secondary network, which no NetworkPolicy of the namespace governs.
var adoptionNetworkAnnotationPrefixes = []string{"k8s.v1.cni.cncf.io/", "v1.multus-cni.io/"}

// adoptionTerms is what an adopted run's pod must match: the run, the hash of its ticket, the RuntimeClass name the
// driver resolved for the run's class ("" when the class has none), the declared containers, and the run's disk
// limit in MiB (0 for none).
type adoptionTerms struct {
	RunID            uuid.UUID
	TicketSHA256     [32]byte
	RuntimeClassName string
	Containers       []runner.AdoptedContainer
	DiskMiB          int64
}

// verifyAdoptedPod returns "" when a pod a platform's controller created matches the terms of its run, and otherwise
// the first field that does not. It only reads the pod: the platform shapes it, and Wardyn never edits it.
//
// It does not check what the namespace's Pod Security Standard already enforces. The API server applies the
// restricted level (a namespace is ready only when it carries that label), so seccomp, runAsNonRoot, capability
// drops and the like are that policy's job and are not repeated here. This checks only what would let a pod escape the
// namespace's NetworkPolicy, read a Secret, or run an image other than the admitted one. Data on a
// PersistentVolumeClaim, a generic ephemeral volume or a ConfigMap is not audited: the platform's own storage is
// outside what this check covers.
func verifyAdoptedPod(pod *corev1.Pod, t adoptionTerms) string {
	if pod.DeletionTimestamp != nil {
		return "metadata.deletionTimestamp"
	}
	for _, l := range []struct{ key, want string }{
		{labelManaged, "true"},
		{labelComponent, componentAdopted},
		{labelRun, t.RunID.String()},
	} {
		if pod.Labels[l.key] != l.want {
			return "metadata.labels[" + l.key + "]"
		}
	}
	if !ticketMatches(pod, t) {
		return "metadata.annotations[" + adoptionTicketAnnotation + "]"
	}
	if key := networkAnnotation(pod); key != "" {
		return "metadata.annotations[" + key + "]"
	}
	if field := gateNotHeldBy(pod, adoptionGate); field != "" {
		return field
	}
	if field := verifyAdoptedPodSpec(pod, t); field != "" {
		return field
	}
	return verifyAdoptedContainers(pod, t)
}

// ticketMatches reports whether the pod's ticket annotation hashes to the run's: the sha256 of the annotation's
// ASCII bytes, compared in constant time. A missing annotation never matches.
func ticketMatches(pod *corev1.Pod, t adoptionTerms) bool {
	ticket, ok := pod.Annotations[adoptionTicketAnnotation]
	if !ok {
		return false
	}
	sum := sha256.Sum256([]byte(ticket))
	return subtle.ConstantTimeCompare(sum[:], t.TicketSHA256[:]) == 1
}

// networkAnnotation is the first (in key order) annotation that attaches the pod to a secondary network, or "".
func networkAnnotation(pod *corev1.Pod) string {
	var keys []string
	for k := range pod.Annotations {
		if slices.ContainsFunc(adoptionNetworkAnnotationPrefixes, func(p string) bool { return strings.HasPrefix(k, p) }) {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 {
		return ""
	}
	sort.Strings(keys)
	return keys[0]
}

// verifyAdoptedPodSpec checks the pod-level fields: RuntimeClass, host namespaces, the service account token,
// sysctls, device claims, ephemeral containers and volumes.
func verifyAdoptedPodSpec(pod *corev1.Pod, t adoptionTerms) string {
	spec := &pod.Spec
	switch {
	case t.RuntimeClassName == "" && spec.RuntimeClassName != nil && *spec.RuntimeClassName != "":
		return "spec.runtimeClassName"
	case t.RuntimeClassName != "" && (spec.RuntimeClassName == nil || *spec.RuntimeClassName != t.RuntimeClassName):
		return "spec.runtimeClassName"
	case spec.HostNetwork:
		return "spec.hostNetwork"
	case spec.HostPID:
		return "spec.hostPID"
	case spec.HostIPC:
		return "spec.hostIPC"
	case spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken:
		return "spec.automountServiceAccountToken"
	}
	if sc := spec.SecurityContext; sc != nil {
		if len(sc.Sysctls) > 0 {
			return "spec.securityContext.sysctls"
		}
		if sc.WindowsOptions != nil && sc.WindowsOptions.HostProcess != nil && *sc.WindowsOptions.HostProcess {
			return "spec.securityContext.windowsOptions.hostProcess"
		}
	}
	if len(spec.ResourceClaims) > 0 {
		return "spec.resourceClaims"
	}
	if len(spec.EphemeralContainers) > 0 {
		return "spec.ephemeralContainers"
	}
	for i, v := range spec.Volumes {
		if !adoptedVolumeOK(v) {
			return fmt.Sprintf("spec.volumes[%d]", i)
		}
	}
	return ""
}

// adoptedVolumeOK reports whether a volume is one of the kinds an adopted pod may use: emptyDir, configMap,
// downwardAPI, persistentVolumeClaim, ephemeral, or projected from configMap and downwardAPI sources only.
func adoptedVolumeOK(v corev1.Volume) bool {
	src := v.VolumeSource
	switch {
	case src.EmptyDir != nil, src.ConfigMap != nil, src.DownwardAPI != nil, src.PersistentVolumeClaim != nil, src.Ephemeral != nil:
		return true
	case src.Projected != nil:
		for _, p := range src.Projected.Sources {
			if p.Secret != nil || p.ServiceAccountToken != nil || p.ClusterTrustBundle != nil || (p.ConfigMap == nil && p.DownwardAPI == nil) {
				return false
			}
		}
		return true
	}
	return false
}

// adoptedResourceKeys are the only resource names an adopted container may name in its requests or limits, so a
// device-plugin resource (an SR-IOV one, say) is refused.
var adoptedResourceKeys = map[corev1.ResourceName]bool{
	corev1.ResourceCPU:              true,
	corev1.ResourceMemory:           true,
	corev1.ResourceEphemeralStorage: true,
}

// verifyAdoptedContainers checks every init container and then every container against the declared ones, then
// that every declared container is present and the disk limit holds.
func verifyAdoptedContainers(pod *corev1.Pod, t adoptionTerms) string {
	declared := make(map[string]runner.AdoptedContainer, len(t.Containers))
	for _, c := range t.Containers {
		declared[c.Name] = c
	}
	seen := make(map[string]bool, len(declared))
	for _, list := range []struct {
		field string
		cs    []corev1.Container
	}{{"spec.initContainers", pod.Spec.InitContainers}, {"spec.containers", pod.Spec.Containers}} {
		for i := range list.cs {
			c := &list.cs[i]
			path := fmt.Sprintf("%s[%d]", list.field, i)
			want, ok := declared[c.Name]
			if !ok || seen[c.Name] {
				return path + ".name"
			}
			seen[c.Name] = true
			if field := verifyAdoptedContainer(c, want, path); field != "" {
				return field
			}
		}
	}
	for _, c := range t.Containers {
		if !seen[c.Name] {
			return "spec.containers[name=" + c.Name + "]"
		}
	}
	if t.DiskMiB <= 0 {
		return ""
	}
	var storage int64
	for _, list := range []struct {
		field string
		cs    []corev1.Container
	}{{"spec.initContainers", pod.Spec.InitContainers}, {"spec.containers", pod.Spec.Containers}} {
		for i := range list.cs {
			q, ok := list.cs[i].Resources.Limits[corev1.ResourceEphemeralStorage]
			if !ok {
				return fmt.Sprintf("%s[%d].resources.limits[ephemeral-storage]", list.field, i)
			}
			storage += q.Value()
		}
	}
	if storage > t.DiskMiB<<20 {
		return "spec.containers[].resources.limits[ephemeral-storage]"
	}
	return ""
}

// verifyAdoptedContainer checks one container against the container the run declared for its name. path is the
// container's field path, such as spec.containers[0].
func verifyAdoptedContainer(c *corev1.Container, want runner.AdoptedContainer, path string) string {
	if c.Image != want.Image {
		return path + ".image"
	}
	res := &c.Resources
	cpu, ok := res.Limits[corev1.ResourceCPU]
	if !ok || cpu.MilliValue() > want.CPUMillis {
		return path + ".resources.limits[cpu]"
	}
	mem, ok := res.Limits[corev1.ResourceMemory]
	if !ok || mem.Value() > want.MemoryMiB<<20 {
		return path + ".resources.limits[memory]"
	}
	if len(res.Claims) > 0 {
		return path + ".resources"
	}
	for _, m := range []corev1.ResourceList{res.Limits, res.Requests} {
		for name := range m {
			if !adoptedResourceKeys[name] {
				return path + ".resources"
			}
		}
	}
	for j, p := range c.Ports {
		if p.HostPort != 0 {
			return fmt.Sprintf("%s.ports[%d].hostPort", path, j)
		}
	}
	for j, e := range c.Env {
		if e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
			return fmt.Sprintf("%s.env[%d].valueFrom.secretKeyRef", path, j)
		}
	}
	for j, e := range c.EnvFrom {
		if e.SecretRef != nil {
			return fmt.Sprintf("%s.envFrom[%d].secretRef", path, j)
		}
	}
	sc := c.SecurityContext
	switch {
	case sc == nil:
		return path + ".securityContext.allowPrivilegeEscalation"
	case sc.Privileged != nil && *sc.Privileged:
		return path + ".securityContext.privileged"
	case sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation:
		return path + ".securityContext.allowPrivilegeEscalation"
	case sc.Capabilities != nil && len(sc.Capabilities.Add) > 0:
		return path + ".securityContext.capabilities.add"
	case sc.ProcMount != nil && *sc.ProcMount != corev1.DefaultProcMount:
		return path + ".securityContext.procMount"
	case sc.WindowsOptions != nil && sc.WindowsOptions.HostProcess != nil && *sc.WindowsOptions.HostProcess:
		return path + ".securityContext.windowsOptions.hostProcess"
	}
	return ""
}

// contestedTicket looks among pods for the one that carries the run's id label and a ticket matching its hash,
// skipping a pod being deleted. None gives nil, false; one gives it, false; more than one gives nil, true, because
// a ticket holds one pod. A pod with the run's label and a wrong ticket is ignored: it stays gated, and teardown
// deletes it.
func contestedTicket(pods []corev1.Pod, t adoptionTerms) (match *corev1.Pod, contested bool) {
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil || p.Labels[labelRun] != t.RunID.String() || !ticketMatches(p, t) {
			continue
		}
		if match != nil {
			return nil, true
		}
		match = p
	}
	return match, false
}
