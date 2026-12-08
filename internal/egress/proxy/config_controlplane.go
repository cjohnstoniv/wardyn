// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
)

// validateControlPlaneTLS checks the control-plane URL is one the proxy may call, that an https URL
// comes with the internal CA bundle, and that the bundle parses.
func (c *Config) validateControlPlaneTLS() error {
	if err := hoptls.CheckURL(c.ControlPlaneURL); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	if strings.HasPrefix(strings.ToLower(strings.TrimSpace(c.ControlPlaneURL)), "https://") && c.ControlPlaneCAPEM == "" {
		return fmt.Errorf("config: an https control_plane_url needs control_plane_ca_pem — control-plane calls trust wardynd's internal CA only, never the system roots")
	}
	if _, err := hoptls.ClientConfig(c.ControlPlaneCAPEM); err != nil {
		return fmt.Errorf("config: %w", err)
	}
	return nil
}
