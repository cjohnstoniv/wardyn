// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

func init() {
	registerSiteFeature(featureGvisorMonitor, siteFeatureHook{available: func() bool { return true }})
}
