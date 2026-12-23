// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "github.com/cjohnstoniv/wardyn/internal/types"

// onOwnExecutor reports whether the run goes to one of this control plane's own executors, the only
// substrates the quota fit reads (Orchestrator.CheckFit). The placement is the unpooled request's, or the
// kind its pool decided (poolTarget.placement). A run that waits is bound at its start, where the pool's
// registered runners are candidates again unless the local-eligibility step ruled them out (noLocal).
func onOwnExecutor(req createRunRequest, place runPlacement, queued bool) bool {
	p := requestPlacement(req)
	if place.pooled {
		p = place.placement
		if queued && place.runnersOffered && !place.noLocal {
			return false
		}
	}
	return remotePlacement(p)
}

// poolIdleStop is a run's auto_stop_after_sec under its pool's idle stop (an Interactive run's only;
// Idle is nil for a Background run): the pool's default when the policy sets none (0, or the -1 an
// interactive session uses for never), never above the pool's cap. The idle reaper stops the run on that
// value as on any other.
func poolIdleStop(sec int, idle types.EffectiveLimit) int {
	if sec <= 0 && !idle.Default.Unlimited {
		sec = idle.Default.Value
	}
	if !idle.Cap.Unlimited && (sec <= 0 || sec > idle.Cap.Value) {
		sec = idle.Cap.Value
	}
	return sec
}
