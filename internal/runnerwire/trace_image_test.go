// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"testing"
)

// A runner carries trace only when its caps name trace and the proxy image it proved trace on; an older runner's caps,
// which name trace alone, carry none. Other settings need only their name.
func TestCapsCarries(t *testing.T) {
	const image = "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.12"
	for _, c := range []struct {
		caps    Caps
		setting string
		want    bool
	}{
		{Caps{ProxySettings: []string{ProxySettingTrace}, TraceProxyImage: image}, ProxySettingTrace, true},
		{Caps{ProxySettings: []string{ProxySettingTrace}}, ProxySettingTrace, false},
		{Caps{TraceProxyImage: image}, ProxySettingTrace, false},
		{Caps{ProxySettings: []string{ProxySettingRunInputs}}, ProxySettingRunInputs, true},
		{Caps{}, ProxySettingRunInputs, false},
	} {
		if got := c.caps.Carries(c.setting); got != c.want {
			t.Errorf("%+v carries %s = %v, want %v", c.caps, c.setting, got, c.want)
		}
	}
	// An rc.11 runner's caps event, as it sends it, decodes as naming trace without an image.
	var old Caps
	if err := Unmarshal([]byte(`{"version":"0.11.0-rc.11","proxy_settings":["trace"]}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Carries(ProxySettingTrace) {
		t.Errorf("an rc.11 runner's caps %+v carry trace", old)
	}
	raw, err := json.Marshal(Caps{ProxySettings: []string{ProxySettingTrace}, TraceProxyImage: image})
	if err != nil {
		t.Fatal(err)
	}
	var back Caps
	if err := Unmarshal(raw, &back); err != nil || back.TraceProxyImage != image {
		t.Errorf("round trip = %+v (%v), want trace_proxy_image %s", back, err, image)
	}
}
