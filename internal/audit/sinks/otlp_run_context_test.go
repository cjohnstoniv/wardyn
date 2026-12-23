// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A row the fan-out stamped exports wardyn.client and wardyn.environment on its log record and its span; a stamped
// value outside the label form is left out.
func TestOTLPRunContextAttrs(t *testing.T) {
	t.Parallel()
	runID := uuid.New()
	for _, tc := range []struct {
		name, data, client, environment string
	}{
		{"both", `{"run_client":"acme","run_environment":"prod"}`, "acme", "prod"},
		{"client only", `{"run_client":"acme"}`, "acme", ""},
		{"not a label value", `{"run_client":"<secret-hidden>","run_environment":"prod"}`, "", "prod"},
		{"none", `{"k":1}`, "", ""},
		{"case variants the fan-out does not strip", `{"run_Client":"forged","RUN_ENVIRONMENT":"forged"}`, "", ""},
		{"exact key beside a case variant", `{"run_Client":"forged","run_client":"acme"}`, "acme", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ev := types.AuditEvent{RunID: &runID, Action: "run.create", Outcome: "success", Time: time.Unix(1, 0), Data: json.RawMessage(tc.data)}
			logs := map[string]string{}
			for _, a := range logRecord(ev, false).Attributes {
				logs[a.Key] = a.Value.StringValue
			}
			spans := map[string]string{}
			for _, a := range baseAttrs(ev) {
				spans[a.Key] = *a.Value.StringValue
			}
			for name, attrs := range map[string]map[string]string{"log record": logs, "span": spans} {
				if attrs["wardyn.client"] != tc.client || attrs["wardyn.environment"] != tc.environment {
					t.Errorf("%s: client %q, environment %q; want %q, %q", name, attrs["wardyn.client"], attrs["wardyn.environment"], tc.client, tc.environment)
				}
				if _, has := attrs["wardyn.client"]; has != (tc.client != "") {
					t.Errorf("%s: wardyn.client present = %v for %q", name, has, tc.client)
				}
			}
		})
	}
}

// A row with no run id is never stripped by the fan-out, so neither key on it reaches a log record.
func TestOTLPRunContextAttrs_NoRunID(t *testing.T) {
	t.Parallel()
	ev := types.AuditEvent{Action: "gateway.deny", Outcome: "denied", Time: time.Unix(1, 0),
		Data: json.RawMessage(`{"run_client":"forged","run_environment":"forged"}`)}
	for _, a := range logRecord(ev, false).Attributes {
		if a.Key == "wardyn.client" || a.Key == "wardyn.environment" {
			t.Errorf("a row with no run id exported %s = %q", a.Key, a.Value.StringValue)
		}
	}
}
