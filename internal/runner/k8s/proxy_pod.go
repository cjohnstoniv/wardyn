// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"cmp"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// proxyPodInputs is everything the proxy pod is built from. CreateSandbox fills it from the run's spec; a proxy
// replaced on a kept run fills it from the stored proxy config, since no SandboxSpec exists by then.
type proxyPodInputs struct {
	RunID           uuid.UUID
	Name            string // the pod's name; "" is the run's proxy pod (proxyPodName)
	Component       string // its labelComponent; "" is componentProxy
	Namespace       string
	SecretName      string // the Secret whose proxyConfigSecretKey the init container stages
	Deadline        *int64 // the pod's ActiveDeadlineSeconds
	ControlPlaneURL string
	Azure           bool              // the run has Azure gates, which size the proxy larger
	Labels          map[string]string // the run's extra labels (SandboxSpec.Labels)
	CPPin           *corev1.HostAlias // a No network run's one address on a server; nil otherwise
	UserNS          bool              // the run's agent pod has hostUsers: false (userns.go), so this pod does too
}

// buildProxyPod is the run's proxy pod, not yet created.
func (d *Driver) buildProxyPod(in proxyPodInputs) (*corev1.Pod, error) {
	name := cmp.Or(in.Name, proxyPodName(in.RunID))
	component := cmp.Or(in.Component, componentProxy)
	proxyPod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: in.Namespace},
		Spec: corev1.PodSpec{
			ActiveDeadlineSeconds:        in.Deadline,
			AutomountServiceAccountToken: boolPtr(false),
			// FSGroup makes proxyConfigSecretFileMode's group-read bit effective
			// for the init container; without it, "permission denied".
			SecurityContext: &corev1.PodSecurityContext{FSGroup: &proxyNonrootGID, Sysctls: proxyDNSSysctls()},
			// SECURITY: default true injects a <SVC>_SERVICE_HOST/PORT pair for
			// every namespace Service into every container — a free
			// service-topology enumeration nothing here needs.
			EnableServiceLinks: boolPtr(false),
			// InitContainers stages the proxy config from the Secret into an
			// in-memory emptyDir as owner-only 0400 (see proxyConfigSecretVolumeName's
			// doc in sandbox.go).
			InitContainers: []corev1.Container{{
				Name:  stageProxyConfigInitName,
				Image: d.cfg.ProxyImage,
				Args:  []string{"-stage-config-src", proxyConfigSecretPath(), "-stage-config-dst", proxyConfigStagedPath()},
				VolumeMounts: []corev1.VolumeMount{
					{Name: proxyConfigSecretVolumeName, MountPath: proxyConfigSecretMountDir, ReadOnly: true},
					{Name: proxyConfigStagedVolumeName, MountPath: proxyConfigStagedMountDir},
				},
				SecurityContext: restrictedSecurityContext(),
				Resources:       proxyResources(false),
				// The binary logs its refusal to stderr, not /dev/termination-log;
				// without this proxyStartFailure's error names no cause.
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
			}},
			Containers: []corev1.Container{{
				Name:  proxyContainerName,
				Image: d.cfg.ProxyImage,
				// -config, not an env var: reaches this container only via the
				// read-only staged-file mount (see the SECURITY note on proxyConfigSecretVolumeName in sandbox.go).
				Args: []string{"-config", proxyConfigStagedPath()},
				Env: []corev1.EnvVar{
					{Name: "WARDYN_RUN_ID", Value: in.RunID.String()},
					{Name: "WARDYN_CONTROL_PLANE_URL", Value: in.ControlPlaneURL},
					{Name: proxy.DNSListenEnv, Value: ":53"},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: proxyConfigStagedVolumeName, MountPath: proxyConfigStagedMountDir, ReadOnly: true},
				},
				SecurityContext:          restrictedSecurityContext(),
				Resources:                proxyResources(in.Azure),
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				// The proxy binds its listener only once it serves: after its startup resolve has
				// succeeded and, on a runner (self_lapse), after its first renew and its decision sink's
				// first grant. A connect to it is that proof: without a probe the container is Ready as
				// soon as it runs, and waitPodIP can return before a failing resolve exits it, or start an
				// agent whose requests the proxy still refuses, a short run's recording upload among them.
				ReadinessProbe: &corev1.Probe{
					ProbeHandler:  corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(runner.ProxyListenPort)}},
					PeriodSeconds: 1,
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: proxyConfigSecretVolumeName,
					VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
						SecretName: in.SecretName,
						Items: []corev1.KeyToPath{{
							Key:  proxyConfigSecretKey,
							Path: proxyConfigFileName,
							Mode: &proxyConfigSecretFileMode,
						}},
					}},
				},
				{
					Name:         proxyConfigStagedVolumeName,
					VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{Medium: corev1.StorageMediumMemory}},
				},
			},
		},
	}
	// Operator knobs the sidecar reads from its OWN environment: a pod
	// inherits nothing from wardynd, so without this an operator setting is
	// unreachable rather than "off". Same list as the docker driver's.
	for _, kv := range runner.ProxySidecarEnvKnobs() {
		proxyPod.Spec.Containers[0].Env = append(proxyPod.Spec.Containers[0].Env,
			corev1.EnvVar{Name: kv[0], Value: kv[1]})
	}
	withLiveDenyDir(proxyPod, d.runnerMode())
	withSPIFFEMount(proxyPod, d.cfg.SPIFFE)
	if in.UserNS {
		withHostUsersOff(proxyPod)
	}
	if d.cfg.ImagePullSecret != "" {
		proxyPod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: d.cfg.ImagePullSecret}}
	}
	d.placement.apply(proxyPod, in.RunID, component, in.Labels)
	if in.UserNS {
		nodes, err := d.proxyNodes(in.Namespace)
		if err != nil {
			return nil, err
		}
		requireNodes(proxyPod, nodes)
	}
	if err := d.runnerPodSpec(proxyPod, component, in.ControlPlaneURL); err != nil {
		return nil, err
	}
	if in.CPPin != nil { // a No network run on a server: Wardyn's one address, with no DNS rule to find it
		proxyPod.Spec.HostAliases = append(proxyPod.Spec.HostAliases, *in.CPPin)
	}
	return proxyPod, nil
}

// withSPIFFEMount runs the proxy pod as the SPIRE proxy account and mounts the Workload API socket read-only into the
// proxy container. The token automount stays off: the account exists to be attested, not to call the API server.
func withSPIFFEMount(pod *corev1.Pod, m SPIFFEMount) {
	if !m.enabled() {
		return
	}
	pod.Spec.ServiceAccountName = m.ProxyServiceAccount
	pod.Spec.Volumes = append(pod.Spec.Volumes, corev1.Volume{
		Name:         spiffeVolumeName,
		VolumeSource: corev1.VolumeSource{CSI: &corev1.CSIVolumeSource{Driver: m.CSIDriver, ReadOnly: boolPtr(true)}},
	})
	c := &pod.Spec.Containers[0]
	c.VolumeMounts = append(c.VolumeMounts, corev1.VolumeMount{Name: spiffeVolumeName, MountPath: spiffeWorkloadAPIDir, ReadOnly: true})
}
