// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// podHardeningRows are setup status's rows for the host-level hardening a substrate reports (runner.PodHardening),
// none of them Blocking:
//   - k8s_pod_security: the Pod Security level on each Kubernetes runs namespace, which the chart never creates or
//     labels. Wardyn's pods meet `restricted`; the proxy pod's one sysctl needs an enforced version of v1.27 or later;
//   - k8s_user_namespaces: user namespaces are on and every runs namespace's probe passed;
//   - docker_userns_remap: whether the Docker daemon remaps user ids, a daemon setting Wardyn only reads.
//
// It reads the substrates this server runs; a substrate that reports nothing adds no row.
func podHardeningRows(h runner.PodHardening) []SetupCheck {
	var rows []SetupCheck
	if h.K8sUserNS != "" {
		rows = append(rows, podSecurityRow(h.PodSecurity))
	}
	if h.K8sUserNS == "qualified" {
		rows = append(rows, SetupCheck{ID: "k8s_user_namespaces", Label: "Kubernetes user namespaces", Status: "ok",
			Detail: "WARDYN_K8S_USER_NAMESPACES is on and a probe pod on each runs namespace showed that the node runtime, its filesystem and the volume types a run uses support user namespaces. CC1 agent and proxy pods run with hostUsers: false; a drive on a storage class that fails its own probe is refused."})
	}
	switch h.DockerUserNS {
	case "remap":
		rows = append(rows, SetupCheck{ID: "docker_userns_remap", Label: "Docker user namespace remapping", Status: "info",
			Detail: "The Docker daemon runs with userns-remap: a container's ids map to an unprivileged range on the host. A drive or host folder bind-mounted into a run must be writable by that mapped range, not by the agent's uid 1000."})
	case "none":
		rows = append(rows, SetupCheck{ID: "docker_userns_remap", Label: "Docker user namespace remapping", Status: "info",
			Detail: "The Docker daemon does not remap user ids (userns-remap is off), so the agent's uid 1000 is the host's uid 1000 inside its dropped-capability, non-root container. Wardyn does not set this: it is the daemon's own setting (daemon.json userns-remap)."})
	}
	return rows
}

// podSecurityRow words the Pod Security row for the runs namespaces read. No read at all is "info": it never fails a
// setup, and says how to turn the read on.
func podSecurityRow(nss []runner.NamespacePodSecurity) SetupCheck {
	row := SetupCheck{ID: "k8s_pod_security", Label: "Pod Security level on the runs namespace", Status: "ok"}
	if len(nss) == 0 {
		row.Status = "info"
		row.Detail = "wardynd did not read the runs namespace's Pod Security labels. Wardyn's pods meet the restricted level, and the proxy pod's sysctl needs enforce-version v1.27 or later (or unpinned)."
		row.Fix = "Set k8s.readNamespaceLabels=true (WARDYN_K8S_READ_NAMESPACE_LABELS) so the chart grants get on the runs namespace and this row reads its labels, or check them with kubectl get namespace <runs namespace> --show-labels."
		return row
	}
	var notes []string
	for _, ns := range nss {
		note, status := podSecurityNote(ns)
		notes = append(notes, note)
		row.Status = worseCheckStatus(row.Status, status)
	}
	row.Detail = strings.Join(notes, " ")
	if row.Status != "ok" {
		row.Fix = "Label each runs namespace pod-security.kubernetes.io/enforce=restricted (and, if you pin pod-security.kubernetes.io/enforce-version, v1.27 or later): the chart never creates or labels it. Wardyn's agent, proxy and canary pods meet restricted."
	}
	return row
}

// podSecurityNote is one namespace's sentence and status.
func podSecurityNote(ns runner.NamespacePodSecurity) (string, string) {
	switch {
	case !ns.Readable:
		return fmt.Sprintf("Namespace %s: its labels could not be read (wardynd needs get on the namespace).", ns.Namespace), "info"
	case ns.Enforce == "":
		return fmt.Sprintf("Namespace %s: no pod-security.kubernetes.io/enforce label, so Pod Security admission enforces nothing there.", ns.Namespace), "warn"
	case ns.Enforce == "privileged":
		return fmt.Sprintf("Namespace %s: enforce=privileged admits any pod, including ones Wardyn never makes.", ns.Namespace), "warn"
	case podSecurityVersionBefore(ns.EnforceVersion, 27):
		return fmt.Sprintf("Namespace %s: enforce=%s is pinned to %s, before v1.27, which refuses the proxy pod's net.ipv4.ip_unprivileged_port_start sysctl.", ns.Namespace, ns.Enforce, ns.EnforceVersion), "warn"
	}
	return fmt.Sprintf("Namespace %s: enforce=%s%s.", ns.Namespace, ns.Enforce, versionSuffix(ns.EnforceVersion)), "ok"
}

func versionSuffix(v string) string {
	if v == "" {
		return " (latest)"
	}
	return " at " + v
}

// podSecurityVersionBefore reports whether v ("v1.26") is a pinned version whose minor is below minor. "", "latest" and
// anything that does not parse are not before: the label is then unpinned or the cluster's own.
func podSecurityVersionBefore(v string, minor int) bool {
	rest, ok := strings.CutPrefix(v, "v1.")
	if !ok {
		return false
	}
	n, err := strconv.Atoi(rest)
	return err == nil && n < minor
}

// worseCheckStatus is the worse of two row statuses, in the order ok < info < warn.
func worseCheckStatus(a, b string) string {
	rank := map[string]int{"ok": 0, "info": 1, "warn": 2}
	if rank[b] > rank[a] {
		return b
	}
	return a
}
