// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

func TestLoadConfigRefusesBadTraceID(t *testing.T) {
	zeros := strings.Repeat("0", 32)
	for name, tc := range map[string]struct {
		trace   map[string]any
		wantErr bool
	}{
		"upper case":    {map[string]any{"trace_id": "ABC"}, true},
		"all zero":      {map[string]any{"trace_id": zeros}, true},
		"missing":       {map[string]any{}, true},
		"valid":         {map[string]any{"trace_id": "0af7651916cd43dd8448eb211c80319c"}, false},
		"valid, export": {map[string]any{"trace_id": "0af7651916cd43dd8448eb211c80319c", "export_spans": true}, false},
	} {
		c, err := LoadConfigBytes(baseConfigJSON(t, map[string]any{"trace": tc.trace}))
		if tc.wantErr {
			if err == nil || !strings.Contains(err.Error(), "trace.trace_id") {
				t.Errorf("%s: err = %v, want one naming trace.trace_id", name, err)
			}
			continue
		}
		if err != nil || c.Trace == nil || c.Trace.TraceID != tc.trace["trace_id"] {
			t.Errorf("%s: config %+v, err %v", name, c, err)
		}
	}
	if c, err := LoadConfigBytes(baseConfigJSON(t, nil)); err != nil || c.Trace != nil {
		t.Errorf("a config with no trace key: %+v, %v", c, err)
	}
}

func TestTakesTrace(t *testing.T) {
	var nilSink *decisionSink
	for name, tc := range map[string]struct {
		s    *decisionSink
		want bool
	}{
		"direct sink": {&decisionSink{}, true},
		"remote sink": {&decisionSink{remote: &remoteSink{}}, false},
		"local spool": {&decisionSink{local: &runnerspool.Spool{}}, false},
		"nil":         {nilSink, false},
	} {
		if got := tc.s.takesTrace(); got != tc.want {
			t.Errorf("%s: takesTrace = %v, want %v", name, got, tc.want)
		}
	}
}

// A record with none of the new fields must marshal as it did before them, so a spool record's hash does not move.
func TestDecisionLogNewFieldsOmitted(t *testing.T) {
	d := egress.DecisionLog{
		Request: egress.Request{RunID: uuid.MustParse("11111111-2222-4333-8444-555555555555"), Host: "example.com", Port: 443,
			Method: "GET", Path: "/p", Time: time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), Call: egress.NewCallSpan(time.Now(), uuid.Nil)},
		Decision:   egress.Allow,
		RuleSource: "policy:allowlist",
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"request":{"RunID":"11111111-2222-4333-8444-555555555555","Host":"example.com","Port":443,"Method":"GET","Path":"/p","Time":"2026-12-01T10:00:00Z"},"decision":"allow","rule_source":"policy:allowlist"}`
	if string(b) != want {
		t.Fatalf("record bytes moved:\n got %s\nwant %s", b, want)
	}
}
