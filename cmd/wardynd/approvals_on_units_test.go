// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// TestApprovalServiceCarriesTheListingPagers: the api handler of GET /approvals?decidable_by=me reaches its
// store reads by type assertion on Config.Approvals, which main.go sets to an *approvalService, a named
// field around the store and not the store itself. A pager the service did not repeat is never found, and the
// listing then reads every pending approval each time.
func TestApprovalServiceCarriesTheListingPagers(t *testing.T) {
	var svc api.ApprovalService = &approvalService{}
	if _, ok := svc.(store.ApprovalsDecidablePager); !ok {
		t.Error("the approval service does not page decidable approvals in the database")
	}
	if _, ok := svc.(store.ApprovalsOnUnitsPager); !ok {
		t.Error("the approval service does not read the pending approvals on units")
	}
	if _, ok := svc.(store.ApprovalsByRunCreatorPager); !ok {
		t.Error("the approval service does not read the pending approvals by run creator")
	}
}
