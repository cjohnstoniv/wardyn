// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// WARDYN_REGISTRY_ACR_IDENTITY_HOSTS is checked at boot: a listed host with no workload identity settings, or one
// that is not an Azure Container Registry, refuses to start; unset (or only blanks) leaves image admission's client
// as it was.
func TestImageRegistryACRIdentityHosts(t *testing.T) {
	full := map[string]string{"WARDYN_AZURE_TENANT_ID": "tenant-1", "WARDYN_AZURE_CLIENT_ID": "client-1",
		"AZURE_FEDERATED_TOKEN_FILE": "/var/run/secrets/azure/tokens/azure-identity-token"}
	with := func(hosts string, drop ...string) map[string]string {
		env := map[string]string{acrIdentityHostsEnv: hosts}
		for k, v := range full {
			env[k] = v
		}
		for _, k := range drop {
			delete(env, k)
		}
		return env
	}
	needs := "WARDYN_REGISTRY_ACR_IDENTITY_HOSTS needs WARDYN_AZURE_TENANT_ID, WARDYN_AZURE_CLIENT_ID and a federated token file"
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string // "" builds a client; else the error's text
	}{
		{"unset", map[string]string{}, ""},
		{"only blanks", with(" , ,"), ""},
		{"unset with no identity settings", map[string]string{acrIdentityHostsEnv: ""}, ""},
		{"everything set", with("a.azurecr.io, b.azurecr.io"), ""},
		{"the token file from WARDYN_AZURE_FEDERATED_TOKEN_FILE", map[string]string{acrIdentityHostsEnv: "a.azurecr.io",
			"WARDYN_AZURE_TENANT_ID": "t", "WARDYN_AZURE_CLIENT_ID": "c", "WARDYN_AZURE_FEDERATED_TOKEN_FILE": "/tmp/token"}, ""},
		{"no tenant", with("a.azurecr.io", "WARDYN_AZURE_TENANT_ID"), needs},
		{"no client id", with("a.azurecr.io", "WARDYN_AZURE_CLIENT_ID"), needs},
		{"no token file", with("a.azurecr.io", "AZURE_FEDERATED_TOKEN_FILE"), needs},
		{"not an ACR host", with("a.azurecr.io,registry.example.com"), `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS: "registry.example.com" is not an Azure Container Registry host`},
		{"a port", with("a.azurecr.io:5000"), `"a.azurecr.io:5000" is not an Azure Container Registry host`},
		{"a duplicate", with("a.azurecr.io,a.azurecr.io"), `WARDYN_REGISTRY_ACR_IDENTITY_HOSTS: "a.azurecr.io" is listed twice`},
	} {
		reg, err := newImageRegistry(func(k string) string { return tc.env[k] })
		switch {
		case tc.want == "" && (err != nil || reg == nil):
			t.Errorf("%s: err = %v, want a client", tc.name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want one containing %q", tc.name, err, tc.want)
		}
	}
}

func TestACRIdentityHostsParsing(t *testing.T) {
	got := acrIdentityHosts(" a.azurecr.io ,, b.azurecr.io,")
	if len(got) != 2 || got[0] != "a.azurecr.io" || got[1] != "b.azurecr.io" {
		t.Errorf("acrIdentityHosts = %q, want the two trimmed hosts", got)
	}
	if got := acrIdentityHosts(""); len(got) != 0 {
		t.Errorf("acrIdentityHosts of nothing = %q", got)
	}
}
