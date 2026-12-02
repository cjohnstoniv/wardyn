// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"strings"
	"testing"
)

func TestVetGuestSensorReply(t *testing.T) {
	for name, tc := range map[string]struct {
		requested     bool
		state, reason string
		wantS, wantR  string
	}{
		"no sensor asked, none answered":     {false, "", "", "", ""},
		"no sensor asked, ready answered":    {false, GuestSensorReady, "", "", ""},
		"no sensor asked, failure answered":  {false, GuestSensorFailed, "start_failed", "", ""},
		"ready":                              {true, GuestSensorReady, "", GuestSensorReady, ""},
		"guest failure":                      {true, GuestSensorFailed, "probe_not_seen", GuestSensorFailed, "probe_not_seen"},
		"runner reason":                      {true, GuestSensorUnsupported, GuestSensorReasonRunnerUnsupported, GuestSensorUnsupported, GuestSensorReasonRunnerUnsupported},
		"asked, no state back":               {true, "", "", GuestSensorFailed, GuestSensorReasonInvalidRunner},
		"unknown reason":                     {true, GuestSensorFailed, "free text from a guest", GuestSensorFailed, GuestSensorReasonInvalidRunner},
		"oversized reason":                   {true, GuestSensorFailed, strings.Repeat("B", 1<<20), GuestSensorFailed, GuestSensorReasonInvalidRunner},
		"known reason under the wrong state": {true, GuestSensorReady, "start_failed", GuestSensorFailed, GuestSensorReasonInvalidRunner},
		"unknown state":                      {true, "fine", "", GuestSensorFailed, GuestSensorReasonInvalidRunner},
	} {
		s, r := VetGuestSensorReply(tc.requested, tc.state, tc.reason)
		if s != tc.wantS || r != tc.wantR {
			t.Errorf("%s: got %q/%q, want %q/%q", name, s, r, tc.wantS, tc.wantR)
		}
	}
}

func TestSensorPairs_OwnersDoNotOverlap(t *testing.T) {
	for p := range guestOwnedSensorPairs {
		if runnerOwnedSensorPairs[p] {
			t.Errorf("%v is owned by both the guest and the runner", p)
		}
	}
}
