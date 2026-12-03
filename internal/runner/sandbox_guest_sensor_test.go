// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"strings"
	"testing"

	"github.com/google/uuid"
)

// A run with no guest-sensor token builds the bytes it always has, so an older proxy gets today's config; with
// one, both secrets are in it.
func TestBuildProxyConfig_NoGuestKeyWhenTokenEmpty(t *testing.T) {
	id := uuid.New()
	plain, err := BuildProxyConfig(id, ProxyConfig{RunToken: "t", VM: true}, 3128)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), "guest_sensor") {
		t.Errorf("a config with no token names the sensor: %s", plain)
	}
	with, err := BuildProxyConfig(id, ProxyConfig{RunToken: "t", VM: true, GuestSensorToken: "tok", GuestSensorProxyKey: "key"}, 3128)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(with), `"guest_sensor_token":"tok"`) || !strings.Contains(string(with), `"guest_sensor_proxy_key":"key"`) {
		t.Errorf("a config with a token lacks the pair: %s", with)
	}
}
