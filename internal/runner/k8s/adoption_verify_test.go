// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const adoptTestTicket = "dGhpcy1pcy1hLTQzLWJ5dGUtdGlja2V0LXN0cmluZy1vay0x"

func adoptTestTerms() adoptionTerms {
	return adoptionTerms{
		RunID:            uuid.MustParse("11111111-2222-3333-4444-555555555555"),
		TicketSHA256:     sha256.Sum256([]byte(adoptTestTicket)),
		RuntimeClassName: "gvisor",
		Containers: []runner.AdoptedContainer{
			{Name: "app", Image: "registry.example/app@sha256:" + "a1b2c3d4e5f60718293a4b5c6d7e8f90a1b2c3d4e5f60718293a4b5c6d7e8f90", CPUMillis: 500, MemoryMiB: 256},
			{Name: "side", Image: "registry.example/side@sha256:" + "0f1e2d3c4b5a69788796a5b4c3d2e1f00f1e2d3c4b5a69788796a5b4c3d2e1f0", CPUMillis: 100, MemoryMiB: 64},
		},
	}
}

func adoptTestContainer(c runner.AdoptedContainer) corev1.Container {
	no := false
	return corev1.Container{
		Name:  c.Name,
		Image: c.Image,
		Resources: corev1.ResourceRequirements{
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    *resource.NewMilliQuantity(c.CPUMillis, resource.DecimalSI),
				corev1.ResourceMemory: *resource.NewQuantity(c.MemoryMiB<<20, resource.BinarySI),
			},
		},
		SecurityContext: &corev1.SecurityContext{AllowPrivilegeEscalation: &no},
	}
}

// adoptTestPod is a pod that meets adoptTestTerms: held by the gate, labelled, ticketed, and within its limits.
func adoptTestPod(t adoptionTerms) *corev1.Pod {
	no := false
	rc := t.RuntimeClassName
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "adopted-pod", Namespace: "gov",
			Labels: map[string]string{
				labelManaged: "true", labelComponent: componentAdopted, labelRun: t.RunID.String(),
			},
			Annotations: map[string]string{adoptionTicketAnnotation: adoptTestTicket},
		},
		Spec: corev1.PodSpec{
			SchedulingGates:              []corev1.PodSchedulingGate{{Name: adoptionGate}},
			RuntimeClassName:             &rc,
			AutomountServiceAccountToken: &no,
			Volumes: []corev1.Volume{
				{Name: "tmp", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: "ca", VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: []corev1.VolumeProjection{
					{ConfigMap: &corev1.ConfigMapProjection{}}, {DownwardAPI: &corev1.DownwardAPIProjection{}},
				}}}},
			},
		},
		Status: corev1.PodStatus{Phase: corev1.PodPending},
	}
	pod.Spec.InitContainers = []corev1.Container{adoptTestContainer(t.Containers[1])}
	pod.Spec.Containers = []corev1.Container{adoptTestContainer(t.Containers[0])}
	return pod
}

func TestVerifyAdoptedPod(t *testing.T) {
	yes := true
	procMount := corev1.UnmaskedProcMount
	now := metav1.NewTime(time.Now())
	disk := func(pod *corev1.Pod, mi ...int64) {
		cs := []*corev1.Container{&pod.Spec.InitContainers[0], &pod.Spec.Containers[0]}
		for i, c := range cs {
			c.Resources.Limits[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(mi[i]<<20, resource.BinarySI)
		}
	}
	for _, tc := range []struct {
		name   string
		mutate func(pod *corev1.Pod, terms *adoptionTerms)
		want   string
	}{
		{"good pod", func(*corev1.Pod, *adoptionTerms) {}, ""},
		{"deleting", func(p *corev1.Pod, _ *adoptionTerms) { p.DeletionTimestamp = &now }, "metadata.deletionTimestamp"},
		{"not managed", func(p *corev1.Pod, _ *adoptionTerms) { p.Labels[labelManaged] = "false" }, "metadata.labels[wardyn.managed]"},
		{"wrong component", func(p *corev1.Pod, _ *adoptionTerms) { p.Labels[labelComponent] = componentAgent }, "metadata.labels[wardyn.component]"},
		{"other run", func(p *corev1.Pod, _ *adoptionTerms) { p.Labels[labelRun] = uuid.NewString() }, "metadata.labels[wardyn.run-id]"},
		{"wrong ticket", func(p *corev1.Pod, _ *adoptionTerms) { p.Annotations[adoptionTicketAnnotation] = adoptTestTicket + "x" }, "metadata.annotations[wardyn.dev/run-ticket]"},
		{"no ticket", func(p *corev1.Pod, _ *adoptionTerms) { delete(p.Annotations, adoptionTicketAnnotation) }, "metadata.annotations[wardyn.dev/run-ticket]"},
		{"multus network", func(p *corev1.Pod, _ *adoptionTerms) { p.Annotations["k8s.v1.cni.cncf.io/networks"] = "sriov" }, "metadata.annotations[k8s.v1.cni.cncf.io/networks]"},
		{"multus default network", func(p *corev1.Pod, _ *adoptionTerms) { p.Annotations["v1.multus-cni.io/default-network"] = "x" }, "metadata.annotations[v1.multus-cni.io/default-network]"},
		{"gate gone", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.SchedulingGates = nil }, "spec.schedulingGates"},
		{"node bound", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.NodeName = "n1" }, "spec.nodeName"},
		{"running", func(p *corev1.Pod, _ *adoptionTerms) { p.Status.Phase = corev1.PodRunning }, "status.phase"},
		{"wrong runtime class", func(p *corev1.Pod, _ *adoptionTerms) { rc := "runc"; p.Spec.RuntimeClassName = &rc }, "spec.runtimeClassName"},
		{"no runtime class where one is due", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.RuntimeClassName = nil }, "spec.runtimeClassName"},
		{"runtime class where none is due", func(_ *corev1.Pod, tt *adoptionTerms) { tt.RuntimeClassName = "" }, "spec.runtimeClassName"},
		{"no runtime class and none due", func(p *corev1.Pod, tt *adoptionTerms) { tt.RuntimeClassName = ""; p.Spec.RuntimeClassName = nil }, ""},
		{"host network", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.HostNetwork = true }, "spec.hostNetwork"},
		{"host pid", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.HostPID = true }, "spec.hostPID"},
		{"host ipc", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.HostIPC = true }, "spec.hostIPC"},
		{"token unset", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.AutomountServiceAccountToken = nil }, "spec.automountServiceAccountToken"},
		{"token mounted", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.AutomountServiceAccountToken = &yes }, "spec.automountServiceAccountToken"},
		{"sysctls", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.SecurityContext = &corev1.PodSecurityContext{Sysctls: []corev1.Sysctl{{Name: "net.core.somaxconn", Value: "1"}}}
		}, "spec.securityContext.sysctls"},
		{"windows host process", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.SecurityContext = &corev1.PodSecurityContext{WindowsOptions: &corev1.WindowsSecurityContextOptions{HostProcess: &yes}}
		}, "spec.securityContext.windowsOptions.hostProcess"},
		{"resource claims", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.ResourceClaims = []corev1.PodResourceClaim{{Name: "gpu"}}
		}, "spec.resourceClaims"},
		{"ephemeral containers", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.EphemeralContainers = []corev1.EphemeralContainer{{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: "dbg"}}}
		}, "spec.ephemeralContainers"},
		{"host path volume", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "h", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/"}}})
		}, "spec.volumes[2]"},
		{"secret volume", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes[0] = corev1.Volume{Name: "s", VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{SecretName: "x"}}}
		}, "spec.volumes[0]"},
		{"projected service account token", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes[1].Projected.Sources = append(p.Spec.Volumes[1].Projected.Sources,
				corev1.VolumeProjection{ServiceAccountToken: &corev1.ServiceAccountTokenProjection{Path: "t"}})
		}, "spec.volumes[1]"},
		{"projected secret", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes[1].Projected.Sources = append(p.Spec.Volumes[1].Projected.Sources,
				corev1.VolumeProjection{Secret: &corev1.SecretProjection{}})
		}, "spec.volumes[1]"},
		{"inline CSI volume", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "c", VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: "d"}}})
		}, "spec.volumes[2]"},
		{"persistent volume claim", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: "v", VolumeSource: corev1.VolumeSource{PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "c"}}})
		}, ""},
		{"init container undeclared", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.InitContainers[0].Name = "extra" }, "spec.initContainers[0].name"},
		{"container undeclared", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.Containers[0].Name = "extra" }, "spec.containers[0].name"},
		{"name used twice", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers = append(p.Spec.Containers, adoptTestContainer(runner.AdoptedContainer{Name: "app", Image: p.Spec.Containers[0].Image, CPUMillis: 1, MemoryMiB: 1}))
		}, "spec.containers[1].name"},
		{"declared container missing", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.InitContainers = nil }, "spec.containers[name=side]"},
		{"other image", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.Containers[0].Image = "registry.example/app:latest" }, "spec.containers[0].image"},
		{"cpu limit over", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = *resource.NewMilliQuantity(501, resource.DecimalSI)
		}, "spec.containers[0].resources.limits[cpu]"},
		{"cpu limit at the declared value", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Resources.Limits[corev1.ResourceCPU] = *resource.NewMilliQuantity(500, resource.DecimalSI)
		}, ""},
		{"memory limit over", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.InitContainers[0].Resources.Limits[corev1.ResourceMemory] = *resource.NewQuantity(65<<20, resource.BinarySI)
		}, "spec.initContainers[0].resources.limits[memory]"},
		{"memory limit missing", func(p *corev1.Pod, _ *adoptionTerms) {
			delete(p.Spec.Containers[0].Resources.Limits, corev1.ResourceMemory)
		}, "spec.containers[0].resources.limits[memory]"},
		{"device plugin limit", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Resources.Limits["intel.com/sriov_netdevice"] = resource.MustParse("1")
		}, "spec.containers[0].resources"},
		{"device plugin request", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.InitContainers[0].Resources.Requests = corev1.ResourceList{"nvidia.com/gpu": resource.MustParse("1")}
		}, "spec.initContainers[0].resources"},
		{"resource claim on a container", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Resources.Claims = []corev1.ResourceClaim{{Name: "gpu"}}
		}, "spec.containers[0].resources"},
		{"host port", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Ports = []corev1.ContainerPort{{ContainerPort: 80, HostPort: 8080}}
		}, "spec.containers[0].ports[0].hostPort"},
		{"secret key env", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].Env = []corev1.EnvVar{{Name: "A", Value: "1"}, {Name: "B", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{}}}}
		}, "spec.containers[0].env[1].valueFrom.secretKeyRef"},
		{"envFrom secret", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{}}, {SecretRef: &corev1.SecretEnvSource{}}}
		}, "spec.containers[0].envFrom[1].secretRef"},
		{"envFrom config map", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{ConfigMapRef: &corev1.ConfigMapEnvSource{}}}
		}, ""},
		{"privileged", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.Containers[0].SecurityContext.Privileged = &yes }, "spec.containers[0].securityContext.privileged"},
		{"privilege escalation unset", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation = nil
		}, "spec.containers[0].securityContext.allowPrivilegeEscalation"},
		{"privilege escalation allowed", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.InitContainers[0].SecurityContext.AllowPrivilegeEscalation = &yes
		}, "spec.initContainers[0].securityContext.allowPrivilegeEscalation"},
		{"no security context", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.Containers[0].SecurityContext = nil }, "spec.containers[0].securityContext.allowPrivilegeEscalation"},
		{"added capability", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].SecurityContext.Capabilities = &corev1.Capabilities{Add: []corev1.Capability{"NET_ADMIN"}}
		}, "spec.containers[0].securityContext.capabilities.add"},
		{"dropped capability only", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].SecurityContext.Capabilities = &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}}
		}, ""},
		{"unmasked proc", func(p *corev1.Pod, _ *adoptionTerms) { p.Spec.Containers[0].SecurityContext.ProcMount = &procMount }, "spec.containers[0].securityContext.procMount"},
		{"container windows host process", func(p *corev1.Pod, _ *adoptionTerms) {
			p.Spec.Containers[0].SecurityContext.WindowsOptions = &corev1.WindowsSecurityContextOptions{HostProcess: &yes}
		}, "spec.containers[0].securityContext.windowsOptions.hostProcess"},
		{"disk limit within", func(p *corev1.Pod, tt *adoptionTerms) { tt.DiskMiB = 100; disk(p, 40, 60) }, ""},
		{"disk limit missing", func(p *corev1.Pod, tt *adoptionTerms) {
			tt.DiskMiB = 100
			disk(p, 40, 60)
			delete(p.Spec.Containers[0].Resources.Limits, corev1.ResourceEphemeralStorage)
		}, "spec.containers[0].resources.limits[ephemeral-storage]"},
		{"disk limits sum over", func(p *corev1.Pod, tt *adoptionTerms) { tt.DiskMiB = 100; disk(p, 40, 61) }, "spec.containers[].resources.limits[ephemeral-storage]"},
		{"no disk limit asked", func(*corev1.Pod, *adoptionTerms) {}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			terms := adoptTestTerms()
			pod := adoptTestPod(terms)
			tc.mutate(pod, &terms)
			if got := verifyAdoptedPod(pod, terms); got != tc.want {
				t.Errorf("verifyAdoptedPod = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestContestedTicket(t *testing.T) {
	terms := adoptTestTerms()
	good := func(name string) corev1.Pod {
		p := adoptTestPod(terms)
		p.Name = name
		return *p
	}
	wrongTicket := good("wrong")
	wrongTicket.Annotations = map[string]string{adoptionTicketAnnotation: "other"}
	otherRun := good("other-run")
	otherRun.Labels = map[string]string{labelRun: uuid.NewString()}
	deleting := good("deleting")
	now := metav1.NewTime(time.Now())
	deleting.DeletionTimestamp = &now

	for _, tc := range []struct {
		name          string
		pods          []corev1.Pod
		want          string
		wantContested bool
	}{
		{"none", nil, "", false},
		{"only strangers", []corev1.Pod{wrongTicket, otherRun}, "", false},
		{"one", []corev1.Pod{wrongTicket, good("a")}, "a", false},
		{"two", []corev1.Pod{good("a"), good("b")}, "", true},
		{"two and one deleting", []corev1.Pod{good("a"), deleting}, "a", false},
		{"only a deleting one", []corev1.Pod{deleting}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match, contested := contestedTicket(tc.pods, terms)
			got := ""
			if match != nil {
				got = match.Name
			}
			if got != tc.want || contested != tc.wantContested {
				t.Errorf("contestedTicket = (%q, %v), want (%q, %v)", got, contested, tc.want, tc.wantContested)
			}
		})
	}
}
