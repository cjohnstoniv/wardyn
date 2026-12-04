// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

func TestMergeHardening(t *testing.T) {
	k8s := runner.PodHardening{K8sUserNS: "qualified", PodSecurity: []runner.NamespacePodSecurity{{Namespace: "a", Readable: true, Enforce: "restricted"}}}
	docker := runner.PodHardening{DockerUserNS: "remap"}
	other := runner.PodHardening{K8sUserNS: "off", PodSecurity: []runner.NamespacePodSecurity{{Namespace: "b"}}}
	got := mergeHardening(mergeHardening(runner.PodHardening{}, k8s), docker)
	if got.K8sUserNS != "qualified" || got.DockerUserNS != "remap" || len(got.PodSecurity) != 1 {
		t.Fatalf("k8s then docker = %+v", got)
	}
	got = mergeHardening(k8s, other)
	if got.K8sUserNS != "qualified" || !slices.EqualFunc(got.PodSecurity, []runner.NamespacePodSecurity{k8s.PodSecurity[0], other.PodSecurity[0]}, func(a, b runner.NamespacePodSecurity) bool { return a == b }) {
		t.Fatalf("two k8s substrates = %+v, want the first's state and both namespaces", got)
	}
}
