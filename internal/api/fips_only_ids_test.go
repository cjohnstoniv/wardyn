// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

// wantDerivedNames checks the names derived with SHA-1 here against the values earlier releases made: the kept and
// moved drive ids, the event ids and the AWS CLI's SSO cache file name. None may change in any mode.
func wantDerivedNames(t *testing.T) {
	t.Helper()
	if got, want := keptWorkFolderDriveID(uuid.MustParse("00000000-0000-4000-8000-000000004134")).String(), "934f6d6a-2b8c-5a81-bfb6-ef5f3ef44461"; got != want {
		t.Errorf("keptWorkFolderDriveID = %s, want %s", got, want)
	}
	run, move := uuid.MustParse("00000000-0000-4000-8000-000000004134"), uuid.MustParse("00000000-0000-4000-8000-000000004135")
	for name, c := range map[string][2]string{
		"moveWorkDriveID":            {moveWorkDriveID(run, move).String(), "48077a5d-16ef-5ad8-98b0-83da06eca8ee"},
		"llmScanEventID":             {llmScanEventID(run).String(), "cc261d4f-fdc8-5a7c-a76a-0abd485afa19"},
		"agentConfigLoadEventID":     {agentConfigLoadEventID(run).String(), "899cf2ea-4246-5fe8-a68e-a5f3dd4286aa"},
		"assistantSuggestionEventID": {assistantSuggestionEventID(run, 7).String(), "c0ca17e6-87ee-5330-8a90-d8e69549be8b"},
	} {
		if c[0] != c[1] {
			t.Errorf("%s = %s, want %s", name, c[0], c[1])
		}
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
