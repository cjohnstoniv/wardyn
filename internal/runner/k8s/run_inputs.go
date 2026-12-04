// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"errors"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// errRunInputsProxyImage refuses a run with inputs when the proxy image its sidecar would start on is not one known to
// serve them (Config.RunInputsProxyOK).
var errRunInputsProxyImage = errors.New("k8s: this runner's proxy image cannot serve run inputs")

// inputsVolumeName is the run's inputs volume in the agent pod.
const inputsVolumeName = "wardyn-inputs"

// checkRunInputsImage refuses a run with inputs unless Config.RunInputsProxyOK names the one proxy image this driver
// starts every sidecar on. That image is fixed for the driver's life (Config.ProxyImage), so it is the string the
// sidecar is started with. A run without inputs is never refused here.
func (d *Driver) checkRunInputsImage(spec runner.SandboxSpec) error {
	if !spec.ProxyConfig.RunInputs && spec.InputBytes == 0 {
		return nil
	}
	if d.cfg.RunnerID == "" && d.cfg.RunInputsProxyOK == nil {
		return nil // this server's own driver trusts the image it was configured with
	}
	if d.cfg.RunInputsProxyOK == nil || !d.cfg.RunInputsProxyOK(d.cfg.ProxyImage) {
		return errRunInputsProxyImage
	}
	return nil
}

// errADOCLIProxyImage refuses a run whose Azure CLI is signed in for Azure DevOps when the proxy image its sidecar
// would start on is not one known to load that key (Config.ADOCLIProxyOK).
var errADOCLIProxyImage = errors.New("k8s: this runner's proxy image cannot serve the Azure CLI sign-in")

// checkADOCLIImage is checkRunInputsImage's rule for the Azure CLI sign-in's key (signsIn: the config sets
// ado_grant.cli_tenant_id), under Config.ADOCLIProxyOK, on the one image every sidecar starts on.
func (d *Driver) checkADOCLIImage(signsIn bool) error {
	if !signsIn || d.cfg.RunnerID == "" && d.cfg.ADOCLIProxyOK == nil {
		return nil
	}
	if d.cfg.ADOCLIProxyOK == nil || !d.cfg.ADOCLIProxyOK(d.cfg.ProxyImage) {
		return errADOCLIProxyImage
	}
	return nil
}

// errPostQuantumProxyImage refuses a run under egress.tls.post_quantum: require when the proxy image its sidecar would
// start on is not one known to enforce it on every origin (Config.ADOCLIProxyOK proves every key of this release).
var errPostQuantumProxyImage = errors.New("k8s: this runner's proxy image cannot enforce egress.tls.post_quantum: require")

// checkPostQuantumImage is checkADOCLIImage's rule for tls_post_quantum (require: the config sets it).
func (d *Driver) checkPostQuantumImage(require bool) error {
	if !require || d.cfg.RunnerID == "" && d.cfg.ADOCLIProxyOK == nil {
		return nil
	}
	if d.cfg.ADOCLIProxyOK == nil || !d.cfg.ADOCLIProxyOK(d.cfg.ProxyImage) {
		return errPostQuantumProxyImage
	}
	return nil
}

// inputsVolume is the run's inputs volume: a memory-backed emptyDir sized to the inputs rounded up to a MiB plus one
// for the manifest, mounted at runner.InputsMount. Nothing for a run without inputs. The memory counts against the
// pod's memory limit, which is why it is sized to what the run was given and no more.
func inputsVolume(inputBytes int64) ([]corev1.Volume, []corev1.VolumeMount) {
	if inputBytes <= 0 {
		return nil, nil
	}
	const mib = 1 << 20
	size := ((inputBytes+mib-1)/mib + 1) * mib
	return []corev1.Volume{{
			Name: inputsVolumeName,
			VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
				Medium:    corev1.StorageMediumMemory,
				SizeLimit: resource.NewQuantity(size, resource.BinarySI),
			}},
		}},
		[]corev1.VolumeMount{{Name: inputsVolumeName, MountPath: runner.InputsMount}}
}

// addInputsVolume mounts the run's inputs volume on the main container, from which Exec copies it onto the agent's.
func addInputsVolume(pod *corev1.Pod, inputBytes int64) {
	vols, mounts := inputsVolume(inputBytes)
	addMainContainerVolumes(pod, vols, mounts)
}

// addMainContainerVolumes attaches vols to pod and mounts them on the MAIN
// container only (not an omission: exec.go copies the main container's
// mounts onto the ephemeral container the agent actually runs in).
func addMainContainerVolumes(pod *corev1.Pod, vols []corev1.Volume, mounts []corev1.VolumeMount) {
	if len(vols) == 0 {
		return
	}
	pod.Spec.Volumes = append(pod.Spec.Volumes, vols...)
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == mainContainerName {
			pod.Spec.Containers[i].VolumeMounts = append(pod.Spec.Containers[i].VolumeMounts, mounts...)
		}
	}
}
