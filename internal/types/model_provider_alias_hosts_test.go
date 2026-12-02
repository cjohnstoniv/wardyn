// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"strings"
	"testing"
)

func aliasProvider(hosts ...string) ModelProvider {
	return ModelProvider{ID: "gw", Kind: ModelProviderCustomEndpoint, BaseURL: "https://GW.corp.example./inference", AliasHosts: hosts}
}

func TestProviderAliasHostRefusal(t *testing.T) {
	eight := make([]string, MaxProviderAliasHosts)
	for i := range eight {
		eight[i] = fmt.Sprintf("gw-%d.corp.example", i)
	}
	for _, hosts := range [][]string{
		{"gw-apps.corp.example"},
		eight,
		{"gw-lb-1.elb.us-east-1.amazonaws.com"},
		{"gw.eastus.cloudapp.azure.com"},
	} {
		if err := ProviderAliasHostRefusal(aliasProvider(hosts...)); err != nil {
			t.Errorf("%v: %v", hosts, err)
		}
	}
	if err := ProviderAliasHostRefusal(ModelProvider{Kind: ModelProviderAnthropicAPIKey}); err != nil {
		t.Errorf("no alias hosts: %v", err)
	}

	notAHost := func(i int, h string) string {
		return fmt.Sprintf(`alias_hosts[%d] %q is not a host name: lower-case letters, digits, "-" and "." in two or more labels; no wildcard, IP address, port, scheme or path, since it takes base_url's scheme and port`, i, h)
	}
	long := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 59) + ".ex" // 254 bytes
	label64 := strings.Repeat("a", 64) + ".corp.example"
	nine := append(append([]string{}, eight...), "gw-8.corp.example")
	withID := aliasProvider("gw-apps.corp.example")
	withID.GatewayIdentity = &ModelProviderGatewayIdentity{}
	otherKind := aliasProvider("gw-apps.corp.example")
	otherKind.Kind = ModelProviderOpenAIAPIKey
	cases := []struct {
		p    ModelProvider
		want string
	}{
		{aliasProvider("*.corp.example"), notAHost(0, "*.corp.example")},
		{aliasProvider("gw"), notAHost(0, "gw")},
		{aliasProvider("10.0.0.1"), notAHost(0, "10.0.0.1")},
		{aliasProvider("[::1]"), notAHost(0, "[::1]")},
		{aliasProvider("::1"), notAHost(0, "::1")},
		{aliasProvider("gw.corp.example:8443"), notAHost(0, "gw.corp.example:8443")},
		{aliasProvider("https://gw.corp.example"), notAHost(0, "https://gw.corp.example")},
		{aliasProvider("gw.corp.example/x"), notAHost(0, "gw.corp.example/x")},
		{aliasProvider("gw_apps.corp.example"), notAHost(0, "gw_apps.corp.example")},
		{aliasProvider(long), notAHost(0, long)},
		{aliasProvider(label64), notAHost(0, label64)},
		{aliasProvider("api.anthropic.com"), `alias_hosts[0] "api.anthropic.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("x.anthropic.com"), `alias_hosts[0] "x.anthropic.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("api.openai.com"), `alias_hosts[0] "api.openai.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("bedrock-runtime.us-east-1.amazonaws.com"), `alias_hosts[0] "bedrock-runtime.us-east-1.amazonaws.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("bedrock.us-east-1.amazonaws.com"), `alias_hosts[0] "bedrock.us-east-1.amazonaws.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("x.openai.azure.com"), `alias_hosts[0] "x.openai.azure.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("x.cognitiveservices.azure.com"), `alias_hosts[0] "x.cognitiveservices.azure.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("x.services.ai.azure.com"), `alias_hosts[0] "x.services.ai.azure.com" is a model vendor's host, not another name of this gateway`},
		{aliasProvider("gw-apps.corp.example", "gw.corp.example"), `alias_hosts[1] "gw.corp.example" is base_url's own host`},
		{aliasProvider("GW.Corp.Example."), `alias_hosts[0] "GW.Corp.Example." is base_url's own host`},
		{aliasProvider("gw-apps.corp.example", " GW-Apps.corp.example. "), `alias_hosts[1] " GW-Apps.corp.example. " is listed twice`},
		{aliasProvider(nine...), "alias_hosts: 9 host names, at most 8"},
		{otherKind, "alias_hosts applies only to a custom_endpoint provider"},
		{withID, "alias_hosts cannot be combined with gateway_identity: the run identity token goes only to base_url's host"},
	}
	for _, c := range cases {
		err := ProviderAliasHostRefusal(c.p)
		if err == nil || err.Error() != c.want {
			t.Errorf("%v:\n got %v\nwant %s", c.p.AliasHosts, err, c.want)
		}
	}
}

func TestNormalizeProviderAliasHost(t *testing.T) {
	for in, want := range map[string]string{
		"gw-apps.corp.example":     "gw-apps.corp.example",
		" GW-Apps.Corp.Example. ":  "gw-apps.corp.example",
		"gw-apps.corp.example..":   "gw-apps.corp.example.",
		"\tgw-apps.corp.example\n": "gw-apps.corp.example",
		"":                         "",
	} {
		if got := NormalizeProviderAliasHost(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}
