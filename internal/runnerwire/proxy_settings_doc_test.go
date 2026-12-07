// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"os"
	"strings"
	"testing"
)

// The operations page lists the settings an older runner refuses with
// runner_proxy_setting_unsupported. A setting added to ProxySettings without a
// word on that page fails here, so the list cannot drift again.
func TestDenialsDocNamesEveryProxySetting(t *testing.T) {
	b, err := os.ReadFile("../../docs/operations/denials.md")
	if err != nil {
		t.Fatal(err)
	}
	var line string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.Contains(l, "`runner_proxy_setting_unsupported` is that row's `reason`") {
			line = l
			break
		}
	}
	if line == "" {
		t.Fatal("denials.md has no runner_proxy_setting_unsupported settings line")
	}
	for _, name := range append([]string{ProxySettingLocalModelRelay}, ProxySettings...) {
		if !strings.Contains(line, "`"+name+"`") {
			t.Errorf("docs/operations/denials.md does not list the proxy setting %q", name)
		}
	}
}
