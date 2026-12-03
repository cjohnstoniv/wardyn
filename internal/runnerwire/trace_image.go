// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import "slices"

// Carries reports whether a runner with caps c carries the run proxy setting setting through to its proxy: c names it,
// and for trace also names the proxy image the runner proved trace on (TraceProxyImage). A runner that names trace
// without one (0.11.0-rc.11) would start a traced sidecar on whatever image it holds by then, which no one checked, so
// it carries no trace.
func (c Caps) Carries(setting string) bool {
	return slices.Contains(c.ProxySettings, setting) && (setting != ProxySettingTrace || c.TraceProxyImage != "")
}
