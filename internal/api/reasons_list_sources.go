// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of the list source routes (/governance/list-sources, egress_list_sources.go), kept beside them.
// TestReasonDocsMatchReasonsGo and TestNoAdHocErrorBodyOrReasonLiteral read this file through reasonsGoFiles.
const (
	reasonListSourceInvalid     = "list_source_invalid"      // 400: a list source's body, location, interval or binding is refused
	reasonListSourceFetchFailed = "list_source_fetch_failed" // 422 or 409: the fetch or parse failed, or what it relied on changed before the commit
	reasonKnobSourceBound       = "knob_source_bound"        // 409: the write changes a knob a list source keeps, or binds a knob another source holds
)
