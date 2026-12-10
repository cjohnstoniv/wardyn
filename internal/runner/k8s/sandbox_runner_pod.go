// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"errors"
	"fmt"
	"net/url"

	corev1 "k8s.io/api/core/v1"
)

// runnerPodSpec applies runner mode to a pod before its create: the runner-id label, the stop-proof
// finalizer (set in the create request, so it needs no extra verb), and for the proxy
// RestartPolicy Never (a proxy exit is terminal, §6.2) and a hostAlias mapping the control plane's
// internal hostname to the relay Service. Server mode is untouched.
func (d *Driver) runnerPodSpec(pod *corev1.Pod, component, controlPlaneURL string) error {
	if !d.runnerMode() {
		return nil
	}
	pod.Labels = d.stampRunner(pod.Labels)
	pod.Finalizers = append(pod.Finalizers, stopProofFinalizer)
	if component != componentProxy {
		return nil
	}
	pod.Spec.RestartPolicy = corev1.RestartPolicyNever
	if d.cfg.ControlPlaneRelay == nil {
		return errors.New("k8s: runner mode has no control-plane relay")
	}
	u, err := url.Parse(controlPlaneURL)
	if err != nil || u.Hostname() == "" {
		return fmt.Errorf("k8s: control-plane URL %q: %v", controlPlaneURL, err)
	}
	ip, err := d.cfg.ControlPlaneRelay(u)
	if err != nil {
		return err
	}
	pod.Spec.HostAliases = append(pod.Spec.HostAliases, corev1.HostAlias{IP: ip, Hostnames: []string{u.Hostname()}})
	return nil
}
