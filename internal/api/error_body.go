// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// errorBody is the uniform JSON error envelope.
type errorBody struct {
	Error  string `json:"error"`
	Reason string `json:"reason,omitempty"` // machine-readable refusal class; the SDK exposes it as APIError.Reason; coverage phased in under #204
	// Provider and Kind (#532) name the model provider a run.create/Review 422
	// is ABOUT, so the console can open the door of that provider instead of
	// guessing from the roster. Present only on a model-provider refusal whose
	// provider is known — never on an unrelated 4xx.
	Provider string `json:"provider,omitempty"`
	Kind     string `json:"kind,omitempty"`
	// Tool is the included tool (tools[].id) a run refusal is ABOUT, so the
	// console can attach the blocker to that harness. Present only on a refusal
	// of one included harness.
	Tool string `json:"tool,omitempty"`
	// Field names the request field a refusal is ABOUT (a dotted path into the body, e.g. azure.endpoint),
	// so the console can put the sentence under that field. Present only on a refusal that names one.
	Field string `json:"field,omitempty"`
	// Feature names the capability feature a 403/422 capability_feature refusal is ABOUT (capabilities.go
	// feature* ids, e.g. inbound, custom_component), so the console branches on it instead of the message.
	// Present only on a capability_feature refusal.
	Feature string `json:"feature,omitempty"`
	// Detail narrows a reason that covers several causes (attach_local_unavailable: flag_off,
	// not_your_runner, runner_too_old, runner_offline, issuer_portal), or carries AWS's error code on an
	// aws_refused AWS sign-in start. Present only on such a reason.
	Detail string `json:"detail,omitempty"`
	// Host is the host a refusal for an unreachable service names, so the
	// console can say which one to let wardynd reach. Present only there.
	Host string `json:"host,omitempty"`
	// Policy (deny-f2) names the policy whose ceiling refused the request and how
	// to ask for a change. Present only on a ceiling refusal that carries one.
	Policy *policyref.Ref `json:"policy,omitempty"`
	// PendingChange names the held governance change a 409 governance_change_pending is ABOUT.
	// Absent when the change was decided between the refusal and the read.
	PendingChange *types.GovernanceChange `json:"pending_change,omitempty"`
	// PendingChangeMatches is present with PendingChange: true when the held change is this very
	// proposal (same op, same payload), so a repeat apply can report it as still pending; false when
	// it is another change, which the repeat must fail on rather than report as its own.
	PendingChangeMatches *bool `json:"pending_change_matches,omitempty"`
	// LiveSessionID names the person's own live assistant session a 409 assistant_session_start_stale found in place
	// of the one the start expected. Absent when no live session was verified.
	LiveSessionID string `json:"live_session_id,omitempty"`
	// DriveUpdatedAt is the updated_at of the drive a 409 user_drive_rehome_invalid was judged on: a confirmation
	// sends it back as expected_updated_at. Absent on every other refusal.
	DriveUpdatedAt time.Time `json:"drive_updated_at,omitzero"`
}

// writeErrorReasonField is writeErrorReason for a refusal about one request field (empty field: the
// body writeErrorReason would write).
func writeErrorReasonField(w http.ResponseWriter, status int, reason, msg, field string) {
	writeJSON(w, status, errorBody{Error: msg, Reason: reason, Field: field})
}

// writeErrorReasonLive is writeErrorReason for a stale assistant start that names the person's live session (empty
// live: the body writeErrorReason would write).
func writeErrorReasonLive(w http.ResponseWriter, status int, reason, msg, live string) {
	writeJSON(w, status, errorBody{Error: msg, Reason: reason, LiveSessionID: live})
}

// writeErrorReasonPolicy is writeErrorReason for a ceiling refusal that names the
// policy bound the person, attributed to the knob whose provenance record is knob
// (so one a lock fixes says locked) and stamped with its layer (nil ref: the body
// writeErrorReason would write).
func writeErrorReasonPolicy(w http.ResponseWriter, status int, reason, msg string, ref *policyref.Ref, knob policyref.Provenance) {
	writeJSON(w, status, errorBody{Error: msg, Reason: reason, Policy: policyref.Layered(policyref.AttributedTo(ref, knob))})
}
