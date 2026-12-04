// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"cmp"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// mergeHardening joins two substrates' hardening state: namespaces are appended, and each user namespace state takes
// the first substrate that reports one (a state belongs to one substrate kind).
func mergeHardening(a, b runner.PodHardening) runner.PodHardening {
	return runner.PodHardening{
		PodSecurity:  append(a.PodSecurity, b.PodSecurity...),
		K8sUserNS:    cmp.Or(a.K8sUserNS, b.K8sUserNS),
		DockerUserNS: cmp.Or(a.DockerUserNS, b.DockerUserNS),
	}
}
