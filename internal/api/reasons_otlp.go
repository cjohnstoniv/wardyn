// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of a traced run's own span export (POST /api/v1/internal/otlp/v1/traces). TestReasonDocsMatchReasonsGo
// and TestNoAdHocErrorBodyOrReasonLiteral read this file through reasonsGoFiles; docs/sdk.md's reason table documents
// each value.
const (
	reasonOTLPRelayOff             = "otlp_relay_off"             // 404: the otlp sink does not relay run spans (no sandbox_traces)
	reasonOTLPRunUntraced          = "otlp_run_untraced"          // 409: the token's run has no trace
	reasonOTLPExportType           = "otlp_export_type"           // 415: not application/x-protobuf
	reasonOTLPExportEncoded        = "otlp_export_encoded"        // 415: a Content-Encoding other than identity
	reasonOTLPExportTooLarge       = "otlp_export_too_large"      // 413: over 4 MiB
	reasonOTLPExportInvalid        = "otlp_export_invalid"        // 422: not an OTLP trace export within the relay's limits
	reasonOTLPExportOtherTrace     = "otlp_export_other_trace"    // 422: a span is not in the run's trace
	reasonOTLPExportHoldsSecret    = "otlp_export_holds_secret"   // 422: a value registered as one of the run's secrets
	reasonOTLPExportUnchecked      = "otlp_export_unchecked"      // 503: the run's secrets could not all be checked now
	reasonOTLPCollectorUnavailable = "otlp_collector_unavailable" // 503: the collector did not take it; send again later
	reasonOTLPCollectorRefused     = "otlp_collector_refused"     // 422: the collector refused it
)
