// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// guestSensorRunnerUnsupported is the reason a start row names when the runner could not take the sensor.
const guestSensorRunnerUnsupported = runner.GuestSensorReasonRunnerUnsupported

// dropUnofferedGuestSensor clears the guest-sensor token and proxy key from spec when the runner's linux_vm caps do
// not name guest_sensor: an older runner would send both into a proxy config its proxy image may refuse. It
// reports whether it cleared them, and the run then records the sensor as unsupported.
func dropUnofferedGuestSensor(c runnerwire.Caps, spec *runner.SandboxSpec) bool {
	if spec.ProxyConfig.GuestSensorToken == "" || (c.LinuxVM != nil && c.LinuxVM.GuestSensor) {
		return false
	}
	spec.ProxyConfig.GuestSensorToken, spec.ProxyConfig.GuestSensorProxyKey = "", ""
	return true
}
