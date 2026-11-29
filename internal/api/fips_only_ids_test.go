// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

// wantDerivedNames checks the two names derived with SHA-1 here against the values earlier releases made: a
// kept drive id and the AWS CLI's SSO cache file name. Neither may change in any mode.
func wantDerivedNames(t *testing.T) {
	t.Helper()
	if got, want := keptWorkFolderDriveID(uuid.MustParse("00000000-0000-4000-8000-000000004134")).String(), "934f6d6a-2b8c-5a81-bfb6-ef5f3ef44461"; got != want {
		t.Errorf("keptWorkFolderDriveID = %s, want %s", got, want)
	}
	if got, want := awsSSOCacheFileName("wardyn"), "ed312478287f89a712b8130e60a9eadc09b4215f"; got != want {
		t.Errorf("awsSSOCacheFileName = %s, want %s", got, want)
	}
}

// TestDerivedNamesUnderFIPSOnly: under GODEBUG=fips140=only the two names are still derived, and are the same.
func TestDerivedNamesUnderFIPSOnly(t *testing.T) {
	if !secretstoretest.UnderFIPSOnly(t) {
		return
	}
	wantDerivedNames(t)
}

// TestDerivedNamesAreTheReleasedOnes pins the values in the ordinary mode, so they never change.
func TestDerivedNamesAreTheReleasedOnes(t *testing.T) {
	wantDerivedNames(t)
}
