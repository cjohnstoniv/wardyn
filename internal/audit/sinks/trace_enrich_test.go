// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
)

const minted = "4bf92f3577b34da6a3ce929d0e0e4736"

func lookupOf(id string, found bool, err error) sinks.RunTraceLookup {
	return func(context.Context, uuid.UUID) (string, bool, error) { return id, found, err }
}

func TestTraceEnricher_ScrubsCallerTraceID(t *testing.T) {
	runID := uuid.New()
	const forged = `{"trace_id":"0af7651916cd43dd8448eb211c80319c","Trace_ID":"x","n":1}`
	cases := []struct {
		name   string
		lookup sinks.RunTraceLookup
		run    *uuid.UUID
		want   string // the trace_id the sink sees, "" for none
	}{
		{"no lookup", nil, &runID, ""},
		{"lookup error", lookupOf("", false, errors.New("down")), &runID, ""},
		{"no run id", lookupOf(minted, true, nil), nil, ""},
		{"untraced run", lookupOf("", true, nil), &runID, ""},
		{"unknown run", lookupOf(minted, false, nil), &runID, ""},
		{"traced run", lookupOf(minted, true, nil), &runID, minted},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sink := &lastSink{}
			f := sinks.NewFanout(sink)
			if tc.lookup != nil {
				f.EnrichTraces(tc.lookup)
			}
			stored := runEvent(tc.run, forged)
			if err := f.Emit(context.Background(), stored); err != nil {
				t.Fatal(err)
			}
			got := dataOf(t, sink.ev)
			if got["n"] != float64(1) {
				t.Errorf("the other keys changed: %v", got)
			}
			if _, ok := got["Trace_ID"]; ok {
				t.Errorf("a key spelt in another case survived: %v", got)
			}
			if tc.want == "" {
				if _, ok := got[sinks.TraceIDKey]; ok {
					t.Errorf("the caller's trace_id reached the sink: %v", got)
				}
			} else if got[sinks.TraceIDKey] != tc.want {
				t.Errorf("trace_id = %v, want only the looked-up %s", got[sinks.TraceIDKey], tc.want)
			}
			if string(stored.Data) != forged {
				t.Errorf("the caller's event changed: %s", stored.Data)
			}
		})
	}
	if sinks.TraceIDKey != "trace_id" {
		t.Errorf("the key is %q; the sinks and docs name trace_id", sinks.TraceIDKey)
	}
}

func TestTraceEnricher_StampsUngated(t *testing.T) {
	runID := uuid.New()
	// A run whose masking is not whole gets no correlation id, and still its trace id.
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichRuns(lookupCorr("build-42"), func(_ uuid.UUID, b []byte) ([]byte, bool) { return b, false }, nil)
	f.EnrichTraces(lookupOf(minted, true, nil))
	if err := f.Emit(context.Background(), runEvent(&runID, `{"k":1}`)); err != nil {
		t.Fatal(err)
	}
	got := dataOf(t, sink.ev)
	if got[sinks.TraceIDKey] != minted {
		t.Errorf("trace_id = %v, want %s", got[sinks.TraceIDKey], minted)
	}
	if _, ok := got[sinks.CorrelationKey]; ok {
		t.Errorf("a run whose masking is not whole got a correlation id: %v", got)
	}

	// An id that is not a trace id is not stamped.
	for _, bad := range []string{"not-hex", "0000000000000000000000000000000", "00000000000000000000000000000000", "4BF92F3577B34DA6A3CE929D0E0E4736"} {
		sink := &lastSink{}
		f := sinks.NewFanout(sink)
		f.EnrichTraces(lookupOf(bad, true, nil))
		if err := f.Emit(context.Background(), runEvent(&runID, `{"k":1}`)); err != nil {
			t.Fatal(err)
		}
		if _, ok := dataOf(t, sink.ev)[sinks.TraceIDKey]; ok {
			t.Errorf("the invalid id %q was stamped", bad)
		}
	}

	// A payload that is not an object goes through as it is; an empty one gets the key.
	for _, raw := range []string{`[1,2]`, `"text"`, `not json`} {
		sink := &lastSink{}
		f := sinks.NewFanout(sink)
		f.EnrichTraces(lookupOf(minted, true, nil))
		if err := f.Emit(context.Background(), runEvent(&runID, raw)); err != nil {
			t.Fatal(err)
		}
		if string(sink.ev.Data) != raw {
			t.Errorf("payload %s became %s", raw, sink.ev.Data)
		}
	}
	for _, raw := range []string{``, `null`} {
		sink := &lastSink{}
		f := sinks.NewFanout(sink)
		f.EnrichTraces(lookupOf(minted, true, nil))
		if err := f.Emit(context.Background(), runEvent(&runID, raw)); err != nil {
			t.Fatal(err)
		}
		if got := dataOf(t, sink.ev); got[sinks.TraceIDKey] != minted {
			t.Errorf("payload %q gave %v", raw, got)
		}
	}
}

func TestTraceEnricher_ReadsEachRunOnce(t *testing.T) {
	runID := uuid.New()
	var reads atomic.Int32
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichTraces(func(context.Context, uuid.UUID) (string, bool, error) { reads.Add(1); return minted, true, nil })
	for i := 0; i < 3; i++ {
		if err := f.Emit(context.Background(), runEvent(&runID, `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Emit(context.Background(), runEvent(nil, `{}`)); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 1 {
		t.Errorf("%d reads for one run and one event with no run; want 1", reads.Load())
	}
	var m map[string]json.RawMessage
	if json.Unmarshal(sink.ev.Data, &m) != nil || len(m) != 0 {
		t.Errorf("an event with no run got keys: %s", sink.ev.Data)
	}
}

// A failed read pauses reads for every run, as the correlation enricher's does.
func TestTraceEnricher_AReadFailurePausesFurtherReads(t *testing.T) {
	var reads atomic.Int32
	f := sinks.NewFanout(&lastSink{})
	f.EnrichTraces(func(context.Context, uuid.UUID) (string, bool, error) {
		reads.Add(1)
		return "", false, errors.New("down")
	})
	for _, id := range []uuid.UUID{uuid.New(), uuid.New()} {
		if err := f.Emit(context.Background(), runEvent(&id, `{}`)); err != nil {
			t.Fatal(err)
		}
	}
	if reads.Load() != 1 {
		t.Errorf("%d reads after a failed one; want the failed read only", reads.Load())
	}
}

func lookupCorr(id string) sinks.RunCorrelationLookup {
	return func(context.Context, uuid.UUID) (string, bool, error) { return id, true, nil }
}
