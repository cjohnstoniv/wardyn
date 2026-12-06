// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// localWindowServed says this release can turn features.local_window on: the browser desktop yields its keyboard to
// an open local window, so a window and a browser desktop never both hold the run's keyboard.
const localWindowServed = true

func init() {
	registerSiteFeature(featureLocalWindow, siteFeatureHook{available: func() bool { return localWindowServed }})
}

// localWindowOn is whether sc turns on a window, on the person's own computer, onto a Linux VM run.
func localWindowOn(sc types.SiteConfig) bool { return siteFeatureOn(sc, featureLocalWindow) }

const localWindowManagedMsg = "A window on your computer opens only onto a run on a runner a security admin marked as a managed device, and this runner is not marked. Ask a security admin to mark it as a managed device, or watch the run's desktop from the run page instead."

// localWindowManagedRefusal is the managed-device rule of a window on the person's own computer: it opens only onto
// a run on a runner whose trust class is managed_device, which only a security operator sets (nothing the runner
// reports feeds it), as a macOS VM runs only on one. A personal runner watches the run's desktop in the browser.
// It is asked when a window opens and by the run page's read (localWindowOpenCheck), never at a re-check, so a
// window already open stays open.
func localWindowManagedRefusal(rn types.Runner) *runRefusal {
	if rn.TrustClass == types.RunnerTrustManagedDevice {
		return nil
	}
	return runError(placement.ReasonRunnerTrustRequired.Status(), string(placement.ReasonRunnerTrustRequired), localWindowManagedMsg)
}

// localWindowOpenCheck is localWindowCheck, then the managed-device rule on the runner it returned.
func (s *Server) localWindowOpenCheck(ctx context.Context, run types.AgentRun, a macWindowAuthority) (types.Runner, *runRefusal) {
	rn, rf := s.localWindowCheck(ctx, run, a)
	if rf == nil {
		rf = localWindowManagedRefusal(rn)
	}
	return rn, rf
}
