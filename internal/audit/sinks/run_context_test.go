// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// refLookup serves refs by run id.
func refLookup(refs map[uuid.UUID]sinks.RunRef) sinks.RunRefLookup {
	return func(_ context.Context, id uuid.UUID) (sinks.RunRef, bool, error) {
		r, ok := refs[id]
		return r, ok, nil
	}
}

func emitData(t *testing.T, f *sinks.Fanout, sink *lastSink, ev types.AuditEvent) map[string]any {
	t.Helper()
	if err := f.Emit(context.Background(), ev); err != nil {
		t.Fatal(err)
	}
	return dataOf(t, sink.ev)
}

// A covered run's rows carry its client and environment. A value a registered secret equals, or sits inside, masks to
// <secret-hidden>, which is not a label value, so that key is left off while the other is still sent; the correlation
// id keeps its masked form.
func TestEnrichRunRefs_Covered(t *testing.T) {
	const secret = "zq-throwaway-ctx-1"
	reg := secretmask.NewRegistry()
	plain, whole, inside := uuid.New(), uuid.New(), uuid.New()
	for _, id := range []uuid.UUID{whole, inside} {
		if err := reg.Add(id, []byte(secret)); err != nil {
			t.Fatal(err)
		}
	}
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichRunRefs(refLookup(map[uuid.UUID]sinks.RunRef{
		plain:  {CorrelationID: "build-7", Client: "acme", Environment: "prod"},
		whole:  {CorrelationID: secret, Client: secret, Environment: "prod"},
		inside: {Client: "acme-" + secret, Environment: "prod"},
	}), registryMasker(reg), func(uuid.UUID) bool { return true })

	got := emitData(t, f, sink, runEvent(&plain, `{"k":1}`))
	if got[sinks.RunClientKey] != "acme" || got[sinks.RunEnvironmentKey] != "prod" || got[sinks.CorrelationKey] != "build-7" {
		t.Errorf("a covered run's data = %v; want client, environment and correlation id", got)
	}
	got = emitData(t, f, sink, runEvent(&whole, `{"k":1}`))
	if _, has := got[sinks.RunClientKey]; has || got[sinks.RunEnvironmentKey] != "prod" || got[sinks.CorrelationKey] != "<secret-hidden>" {
		t.Errorf("a client equal to a secret: data = %v; want no run_client, run_environment prod, a masked correlation id", got)
	}
	got = emitData(t, f, sink, runEvent(&inside, `{"k":1}`))
	if _, has := got[sinks.RunClientKey]; has || got[sinks.RunEnvironmentKey] != "prod" {
		t.Errorf("a client holding a secret: data = %v; want no run_client, run_environment prod", got)
	}
}

// Before the run's masking is complete, run.create carries both values unmasked, and a row outside the early set gets
// neither.
func TestEnrichRunRefs_BeforeMasking(t *testing.T) {
	id := uuid.New()
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichRunRefs(refLookup(map[uuid.UUID]sinks.RunRef{id: {CorrelationID: "free text", Client: "acme", Environment: "prod"}}),
		nil, func(uuid.UUID) bool { return false })

	got := emitData(t, f, sink, runEvent(&id, `{"k":1}`))
	if got[sinks.RunClientKey] != "acme" || got[sinks.RunEnvironmentKey] != "prod" {
		t.Errorf("run.create data = %v; want both values", got)
	}
	if _, has := got[sinks.CorrelationKey]; has {
		t.Errorf("run.create data = %v; a correlation id that is not a traceparent must stay off", got)
	}
	late := runEvent(&id, `{"k":1}`)
	late.Action = "run.policy.resolve"
	got = emitData(t, f, sink, late)
	if _, c := got[sinks.RunClientKey]; c {
		t.Errorf("run.policy.resolve data = %v; want neither value", got)
	}
	if _, e := got[sinks.RunEnvironmentKey]; e {
		t.Errorf("run.policy.resolve data = %v; want neither value", got)
	}
}

// The fan-out owns both keys: a run with no client or environment reaches a sink without a row's own key of either
// name, however it is spelled.
func TestEnrichRunRefs_RemovesForgedKeys(t *testing.T) {
	id := uuid.New()
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichRunRefs(refLookup(map[uuid.UUID]sinks.RunRef{id: {}}), nil, nil)

	for name, data := range map[string]string{
		"plain":        `{"run_client":"evil","run_environment":"evil","k":1}`,
		"escaped":      `{"run\u005fclient":"evil","k":1}`,
		"escaped env":  `{"run_environm\u0065nt":"evil","k":1}`,
		"case variant": `{"run_Client":"forged","RUN_ENVIRONMENT":"forged","k":1}`,
	} {
		got := emitData(t, f, sink, runEvent(&id, data))
		if _, has := got[sinks.RunClientKey]; has {
			t.Errorf("%s: run_client survived: %v", name, got)
		}
		if _, has := got[sinks.RunEnvironmentKey]; has {
			t.Errorf("%s: run_environment survived: %v", name, got)
		}
		if got["k"] != float64(1) {
			t.Errorf("%s: the row's other keys changed: %v", name, got)
		}
	}
	// A row with no run id is never stamped or stripped, so a sink reads no run context from it.
	got := emitData(t, f, sink, runEvent(nil, `{"run_client":"forged","k":1}`))
	if got[sinks.RunClientKey] != "forged" {
		t.Errorf("a row with no run id: data = %v; want it left as written", got)
	}
}

// ForgetRuns drops the cached values, so an erased run's next row carries none.
func TestEnrichRunRefs_Forget(t *testing.T) {
	id := uuid.New()
	refs := map[uuid.UUID]sinks.RunRef{id: {Client: "acme", Environment: "prod"}}
	sink := &lastSink{}
	f := sinks.NewFanout(sink)
	f.EnrichRunRefs(refLookup(refs), nil, nil)

	if got := emitData(t, f, sink, runEvent(&id, `{"k":1}`)); got[sinks.RunClientKey] != "acme" {
		t.Fatalf("before the erasure: data = %v; want run_client acme", got)
	}
	refs[id] = sinks.RunRef{}
	if got := emitData(t, f, sink, runEvent(&id, `{"k":1}`)); got[sinks.RunClientKey] != "acme" {
		t.Fatalf("a warm cache read the row again: data = %v", got)
	}
	f.ForgetRuns([]uuid.UUID{id})
	got := emitData(t, f, sink, runEvent(&id, `{"k":1}`))
	if _, has := got[sinks.RunClientKey]; has {
		t.Errorf("after ForgetRuns: data = %v; want no run_client", got)
	}
	if _, has := got[sinks.RunEnvironmentKey]; has {
		t.Errorf("after ForgetRuns: data = %v; want no run_environment", got)
	}
}
