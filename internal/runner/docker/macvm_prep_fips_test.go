// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker && unix

package docker

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

func wantMacPrepID(t *testing.T) {
	t.Helper()
	if got, want := macPrepID("entry-4134").String(), "3e63529b-0e7d-5bc6-868b-6bdfb8d5fd6c"; got != want {
		t.Errorf("macPrepID = %s, want %s", got, want)
	}
}

// TestMacPrepIDUnderFIPSOnly: under GODEBUG=fips140=only the prep job's name is still derived, and is the same.
func TestMacPrepIDUnderFIPSOnly(t *testing.T) {
	if !secretstoretest.UnderFIPSOnly(t) {
		return
	}
	wantMacPrepID(t)
}

// TestMacPrepIDIsTheReleasedOne pins the value in the ordinary mode, so it never changes.
func TestMacPrepIDIsTheReleasedOne(t *testing.T) {
	wantMacPrepID(t)
}
