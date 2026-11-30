// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
)

func init() {
	registerSiteFeature(featureOrgRunnerDrives, siteFeatureHook{available: func() bool { return orgRunnerDrivesReachable }})
}

// orgRunnerDrivesReachable turns on with the commit that holds a kept drive to its runner end to end; the
// Before-you-upgrade line lands with it.
const orgRunnerDrivesReachable = false

// orgRunnerDrivesOn reads features.org_runner_drives. A deployment with no store reads off; an unreadable site config is
// an error, which its callers refuse on.
func (s *Server) orgRunnerDrivesOn(ctx context.Context) (bool, error) {
	if s.cfg.Store == nil {
		return false, nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return false, fmt.Errorf("read the site config: %w", err)
	}
	return siteFeatureOn(sc, featureOrgRunnerDrives), nil
}
