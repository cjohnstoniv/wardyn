// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "strings"

// PodHardening is what a substrate reports about the host-level hardening it runs sandboxes under, for the setup
// status. It is read, never set, by the control plane, and an older runner that says nothing leaves it zero.
type PodHardening struct {
	// PodSecurity is one read per Kubernetes runs namespace, empty when the substrate is not Kubernetes.
	PodSecurity []NamespacePodSecurity
	// K8sUserNS is "qualified" when the substrate asked for and probed user namespaces (hostUsers: false) on every
	// runs namespace, "off" when it did not ask, and "" when the substrate is not Kubernetes.
	K8sUserNS string
	// DockerUserNS is "remap" when the Docker daemon runs with userns-remap, "none" when it does not, and "" when the
	// substrate is not Docker.
	DockerUserNS string
}

// NamespacePodSecurity is a runs namespace's Pod Security admission labels.
type NamespacePodSecurity struct {
	Namespace string
	// Readable is false when wardynd could not read the namespace, so the other fields say nothing.
	Readable       bool
	Enforce        string // pod-security.kubernetes.io/enforce, "" when unlabelled
	EnforceVersion string // pod-security.kubernetes.io/enforce-version, "" when unlabelled (latest)
}

// Docker reports user namespace remapping as the security option name=userns.
const dockerUserNSOption = "name=userns"

// DockerUserNSState is "remap" when the daemon's security options (docker info) include userns remapping, else "none".
func DockerUserNSState(securityOptions []string) string {
	for _, o := range securityOptions {
		if strings.Contains(o, dockerUserNSOption) {
			return "remap"
		}
	}
	return "none"
}
