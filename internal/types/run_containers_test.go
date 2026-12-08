// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import "testing"

func TestRunExtraContainerProxied(t *testing.T) {
	for network, want := range map[string]bool{"": false, ExtraNetworkProxied: true, "Proxied": false, "tcp": false} {
		if got := (RunExtraContainer{Network: network}).Proxied(); got != want {
			t.Errorf("Network %q: Proxied() = %v, want %v", network, got, want)
		}
	}
}
