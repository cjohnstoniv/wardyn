// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// The previous Key Vault pair (WARDYN_AZURE_KEK_*_PREVIOUS) is read-only and
// names the pair WARDYN_AZURE_KEK_KEY replaced: both keys or neither, beside a
// current pair, another pair than it, and each key a public-cloud Key Vault or
// Managed HSM key. Each refusal fires before any call to Azure.
func TestBuildPreviousKEKs_FailsClosed(t *testing.T) {
	const (
		prevKey = "https://old.vault.azure.net/keys/wardyn-old"
		prevSig = "https://old.vault.azure.net/keys/wardyn-old-sig"
	)
	for _, tc := range []struct {
		name, cur, curSig, key, sig, want string
	}{
		{"previous key without the signing key", testAzureKEK, testAzureSig, prevKey, "", "are set together or not at all"},
		{"previous signing key without the key", testAzureKEK, testAzureSig, "", prevSig, "are set together or not at all"},
		{"no current pair", "", "", prevKey, prevSig, "needs WARDYN_AZURE_KEK_KEY and WARDYN_AZURE_KEK_SIGNING_KEY"},
		{"the current pair named as previous", testAzureKEK, testAzureSig, testAzureKEK, testAzureSig, "name the current pair"},
		{"the current pair, differing by case", testAzureKEK, testAzureSig, "https://KV.vault.azure.net/keys/Wardyn-KEK", "https://kv.vault.azure.net/keys/WARDYN-KEK-SIG", "name the current pair"},
		{"a sovereign-cloud previous key", testAzureKEK, testAzureSig, "https://old.vault.azure.cn/keys/x", prevSig, "WARDYN_AZURE_KEK_KEY_PREVIOUS"},
		{"a previous key beside a signing key in another vault", testAzureKEK, testAzureSig, prevKey, "https://other.vault.azure.net/keys/sig", "same vault"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, az := testExternalFlags("", "")
			*az.kekKey, *az.kekSigningKey, *az.clientID = tc.cur, tc.curSig, "client-1"
			*az.kekKeyPrevious, *az.kekSigningKeyPrevious = tc.key, tc.sig
			ks, err := buildPreviousKEKs(t.Context(), v, az, "")
			if err == nil || ks != nil || !strings.Contains(err.Error(), "refusing to start: ") || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("buildPreviousKEKs = (%v, %v); want a refusal %q", ks, err, tc.want)
			}
		})
	}
	v, az := testExternalFlags("", "")
	if ks, err := buildPreviousKEKs(t.Context(), v, az, ""); ks != nil || err != nil {
		t.Fatalf("buildPreviousKEKs with no previous setting = (%v, %v); want nil", ks, err)
	}
}
