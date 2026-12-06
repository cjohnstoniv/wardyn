// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// proxySettingConst is one ProxySetting* constant in internal/runnerwire/payload.go: a name a runner may be asked
// for that its older release cannot carry. A create that sets one the runner does not name is refused with
// runner_proxy_setting_unsupported, and the refusal's sentence names the setting, so the operations page must list it.
var proxySettingConst = regexp.MustCompile(`(ProxySetting\w+)\s*=\s*"([a-z0-9_]+)"`)

// denialsExemptSettings are the payload.go setting names the page need not list: a name is exempt only if it is never
// written to a stored or a served denial payload. There are none. Every ProxySetting* constant is tested for the run's
// proxy config by runnerwire.ProxySettingsSet (internal/runnerwire/proxy_settings.go), and a runner that does not name
// it is refused by remote.CheckProxySettings with the setting in the sentence; local_model_relay is refused by the same
// check. TestDenialsEverySettingIsRaisable proves the first half of that claim from the source.
var denialsExemptSettings = map[string]string{}

// settingsBullet is the page's own list: the sentence that begins "The settings are" in the
// runner_proxy_setting_unsupported bullet, up to its link to payload.go.
func settingsBullet(t *testing.T, page string) string {
	t.Helper()
	i := strings.Index(page, "`runner_proxy_setting_unsupported` is that row's")
	if i < 0 {
		t.Fatal("docs/operations/denials.md has no runner_proxy_setting_unsupported bullet")
	}
	rest := page[i:]
	j := strings.Index(rest, "The settings are")
	k := strings.Index(rest, "([`payload.go`]")
	if j < 0 || k < j {
		t.Fatal("the runner_proxy_setting_unsupported bullet has no \"The settings are ... ([`payload.go`]\" list")
	}
	return rest[j:k]
}

func payloadSettings(t *testing.T) map[string]string {
	t.Helper()
	found := map[string]string{} // value -> constant name
	for _, m := range proxySettingConst.FindAllStringSubmatch(readRepo(t, "internal/runnerwire/payload.go"), -1) {
		found[m[2]] = m[1]
	}
	if len(found) == 0 {
		t.Fatal("internal/runnerwire/payload.go names no ProxySetting constants: the pattern is stale")
	}
	return found
}

// TestDenialsPayloadSettingsListed: every setting name in payload.go is on the denials page, and every name the page
// lists is a constant, so neither side can drift from the other (a stale `aws_sigv4`-style row fails the second half).
func TestDenialsPayloadSettingsListed(t *testing.T) {
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("`([a-z0-9_]+)`").FindAllStringSubmatch(settingsBullet(t, readRepo(t, "docs/operations/denials.md")), -1) {
		listed[m[1]] = true
	}
	consts := payloadSettings(t)
	var names []string
	for v := range consts {
		names = append(names, v)
	}
	sort.Strings(names)
	for _, v := range names {
		if _, exempt := denialsExemptSettings[v]; !exempt && !listed[v] {
			t.Errorf("docs/operations/denials.md does not list the proxy setting %q (%s in internal/runnerwire/payload.go)", v, consts[v])
		}
	}
	for v := range listed {
		if _, ok := consts[v]; !ok {
			t.Errorf("docs/operations/denials.md lists %q, which is no ProxySetting constant in internal/runnerwire/payload.go", v)
		}
	}
}

// TestDenialsEverySettingIsRaisable: every constant but local_model_relay is in runnerwire.ProxySettings, the list
// remote.CheckProxySettings walks, so none may be exempted as never raised.
func TestDenialsEverySettingIsRaisable(t *testing.T) {
	proxySettings := readRepo(t, "internal/runnerwire/proxy_settings.go")
	for v, name := range payloadSettings(t) {
		if v == "local_model_relay" {
			continue // refused by CheckProxySettings's own local-model-relay branch
		}
		if !strings.Contains(proxySettings, name+",") {
			t.Errorf("%s (%q) is not in runnerwire.ProxySettings, so CheckProxySettings never refuses it: exempt it in denialsExemptSettings with a reason, or add it", name, v)
		}
	}
}
