// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// gatedStartCheck is k8s_gated_start: while WARDYN_START_AFTER_READBACK=on, this server's own substrate cannot hold a
// run's agent pod until its proxy confirms the policy, so a run with extra containers placed here is refused at
// create. A warning, never Blocking. It reads only the in-process substrate; a remote runner's answer reaches the
// organisation in its caps.
func gatedStartCheck(startAfterReadback bool, refusal string) (SetupCheck, bool) {
	if !startAfterReadback || refusal == "" {
		return SetupCheck{}, false
	}
	return SetupCheck{ID: "k8s_gated_start", Label: "Held start for extra containers", Status: "warn",
		Detail: "This server's own sandboxes cannot hold a run's agent pod until its proxy confirms the policy: " + refusal + ". While WARDYN_START_AFTER_READBACK=on, a run with extra containers placed here is refused when it is created.",
		Fix: "Give wardynd's service account pods: patch in each runs namespace (with k8s.rbac.create=false, add it to the Role you manage), " +
			"run Kubernetes 1.30 or later, and use the standard pod backend rather than agent-sandbox. " +
			"If an admission policy refuses pod patches, allow Wardyn's. Wardyn checks again every 30 seconds, so no restart is needed. " +
			"For a remote runner, grant pods: patch to that runner's own service account; this row does not read runners."}, true
}
