// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// The operations page lists the settings an older runner refuses with
// runner_proxy_setting_unsupported. The list must name every ProxySettings entry
// and local_model_relay (the one setting a runner names outside that list), and
// nothing else: a setting added or removed without the page changing fails here.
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
	// The names sit between "The settings are" and the link to payload.go.
	_, list, ok := strings.Cut(line, "The settings are ")
	if !ok {
		t.Fatal("denials.md settings line has no 'The settings are' list")
	}
	list, _, _ = strings.Cut(list, "([`payload.go`]")
	var got []string
	for _, m := range regexp.MustCompile("`([a-z0-9_]+)`").FindAllStringSubmatch(list, -1) {
		got = append(got, m[1])
	}
	want := append([]string{ProxySettingLocalModelRelay}, ProxySettings...)
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("docs/operations/denials.md names %v, the code has %v", got, want)
	}
}
