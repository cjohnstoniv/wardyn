// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// versionIngestFake counts the records the store is asked to ingest and records every refusal.
type versionIngestFake struct {
	*refuseStoreFake
	ingested []runnerspool.Record
}

func (f *versionIngestFake) IngestRunnerDecision(_ context.Context, _ uuid.UUID, r runnerspool.Record, _ func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (bool, error) {
	f.ingested = append(f.ingested, r)
	return true, nil
}

// baseSpoolRecord is a spool record of run as a runner from before record versions sent it.
func baseSpoolRecord(runID uuid.UUID) runnerspool.Record {
	return runnerspool.Record{SpoolID: uuid.New(), Seq: 1, Hash: "00", Decision: egress.DecisionLog{
		Request: egress.Request{RunID: runID, Host: "example.test", Time: time.Now().UTC()}, Decision: egress.Allow, RuleSource: "policy:allowed"}}
}

// baseRecord is baseSpoolRecord as a JSON object.
func baseRecord(t *testing.T, runID uuid.UUID) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(mustJSON(baseSpoolRecord(runID)), &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// ingestVersioned sends data as a spool event of run through the runner event door. It returns the store fake, which
// holds the records the store was asked to ingest and the refusals recorded, and the door's error.
func ingestVersioned(t *testing.T, runID uuid.UUID, data []byte) (*versionIngestFake, error) {
	t.Helper()
	now := time.Now()
	fake := &versionIngestFake{refuseStoreFake: &refuseStoreFake{}}
	srv := refuseTestServer(fake, &now)
	err := srv.eventFromRunner(t.Context(), uuid.New(), "", runnerwire.Event{Kind: runnerwire.EventSpool, RunID: &runID, Data: data})
	return fake, err
}

// A record a later release wrote (the version after this build's, with a top-level field and a decision field this build does not know)
// is the transient errSpoolRecordAhead: no refusal row, nothing stored, and the link replays it. The strict decode
// alone would have refused the same bytes for good.
func TestRunnerDecisions_FutureRecordIsTransient(t *testing.T) {
	runID := uuid.New()
	m := baseRecord(t, runID)
	m["v"], m["future"] = runnerspool.RecordVersion+1, map[string]any{"x": 1}
	m["decision"].(map[string]any)["future_field"] = "FUTUREMARKER"
	data := mustJSON(m)
	fake, err := ingestVersioned(t, runID, data)
	var refusal *runnerwire.EventRefusal
	if !errors.Is(err, errSpoolRecordAhead) || errors.Is(err, errSpoolShape) || errors.As(err, &refusal) {
		t.Fatalf("a later record = %v, want the transient errSpoolRecordAhead", err)
	}
	if len(fake.recorded()) != 0 || len(fake.ingested) != 0 {
		t.Fatalf("%d refusals, %d stored; want none", len(fake.recorded()), len(fake.ingested))
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(new(runnerspool.Record)) == nil {
		t.Fatal("the strict decode took the later record: the test no longer shows the version check matters")
	}
}

// A record that carries a policy version or a TLS group is version 3: a body declaring 3 is stored, and one declaring 2
// is refused for good, since its fields need more than it says.
func TestRunnerDecisions_PolicyVersionNeedsRecordVersion3(t *testing.T) {
	runID := uuid.New()
	for _, fv := range [][2]string{{"policy_version", "opa:wardyn-egress/1+0123456789ab"}, {"agent_tls_group", "X25519MLKEM768"}, {"origin_tls_group", "plaintext"}} {
		field, value := fv[0], fv[1]
		for v, stored := range map[int]bool{3: true, 2: false} {
			m := baseRecord(t, runID)
			m["v"] = v
			m["decision"].(map[string]any)[field] = value
			fake, err := ingestVersioned(t, runID, mustJSON(m))
			if stored && (err != nil || len(fake.ingested) != 1) || !stored && (!errors.Is(err, errSpoolShape) || len(fake.ingested) != 0) {
				t.Fatalf("%s v%d: err %v, %d stored; want stored %v", field, v, err, len(fake.ingested), stored)
			}
		}
	}
}

// A record at a version this build reads, or with a version that is not a non-negative integer, keeps today's
// permanent refusal.
func TestRunnerDecisions_MalformedSupportedIsRefused(t *testing.T) {
	runID := uuid.New()
	for name, edit := range map[string]func(map[string]any){
		"v2 with an unknown field": func(m map[string]any) { m["v"], m["unknown"] = 2, 1 },
		`v "x"`:                    func(m map[string]any) { m["v"] = "x" },
		"v -1":                     func(m map[string]any) { m["v"] = -1 },
	} {
		m := baseRecord(t, runID)
		edit(m)
		fake, err := ingestVersioned(t, runID, mustJSON(m))
		var refusal *runnerwire.EventRefusal
		if !errors.Is(err, errSpoolShape) || !errors.As(err, &refusal) || len(fake.ingested) != 0 {
			t.Fatalf("%s = %v (%d stored), want the permanent errSpoolShape", name, err, len(fake.ingested))
		}
	}
}

// A version that cannot be read is malformed: the permanent errSpoolShape, never the transient errSpoolRecordAhead,
// and nothing is stored. The same record with v genuinely missing ingests as before.
func TestRunnerDecisions_VersionReadErrorIsShape(t *testing.T) {
	runID := uuid.New()
	withKey := func(k string, v any) []byte {
		m := baseRecord(t, runID)
		m[k] = v
		return mustJSON(m)
	}
	for name, data := range map[string][]byte{"null data": []byte(`null`), `"v":null`: withKey("v", nil), `"V":3`: withKey("V", 3)} {
		fake, err := ingestVersioned(t, runID, data)
		var refusal *runnerwire.EventRefusal
		if !errors.Is(err, errSpoolShape) || errors.Is(err, errSpoolRecordAhead) || !errors.As(err, &refusal) || len(fake.ingested) != 0 {
			t.Fatalf("%s = %v (%d stored), want the permanent errSpoolShape", name, err, len(fake.ingested))
		}
	}
	if fake, err := ingestVersioned(t, runID, mustJSON(baseRecord(t, runID))); err != nil || len(fake.ingested) != 1 {
		t.Fatalf("v missing = %v (%d stored), want it ingested", err, len(fake.ingested))
	}
}

// A base-shaped record ingests as before, with its fields as sent.
func TestRunnerDecisions_V1Unchanged(t *testing.T) {
	runID := uuid.New()
	data := mustJSON(baseSpoolRecord(runID))
	fake, err := ingestVersioned(t, runID, data)
	if err != nil || len(fake.ingested) != 1 {
		t.Fatalf("base record = %v (%d stored), want it ingested", err, len(fake.ingested))
	}
	if got := mustJSON(fake.ingested[0]); !bytes.Equal(got, data) {
		t.Fatalf("stored\n%s\nwant\n%s", got, data)
	}
}

// A record whose declared version (absent, 0 or 1) is below what it holds (a span id, or a call record) is the
// permanent errSpoolShape and stores nothing; the same content declared at version 2 ingests, and so does a genuine
// version-1 record declared each way.
func TestRunnerDecisions_UnderDeclaredVersionIsShape(t *testing.T) {
	runID := uuid.New()
	spanID := func(m map[string]any) { m["decision"].(map[string]any)["span_id"] = "00f067aa0ba902b7" }
	callEnd := func(m map[string]any) {
		d := m["decision"].(map[string]any)
		d["decision"], d["span_id"] = string(egress.CallEnded), "00f067aa0ba902b7"
		d["call"] = map[string]any{"span_id": "00f067aa0ba902b7", "context": "run", "started_at": time.Now().UTC(),
			"sent_at": time.Now().UTC(), "ended_at": time.Now().UTC(), "ending": "error"}
	}
	declare := map[string]func(map[string]any){
		"v absent": func(m map[string]any) { delete(m, "v") },
		"v 0":      func(m map[string]any) { m["v"] = 0 },
		"v 1":      func(m map[string]any) { m["v"] = 1 },
	}
	for name, set := range declare {
		for kind, content := range map[string]func(map[string]any){"span id": spanID, "call record": callEnd} {
			m := baseRecord(t, runID)
			content(m)
			set(m)
			fake, err := ingestVersioned(t, runID, mustJSON(m))
			var refusal *runnerwire.EventRefusal
			if !errors.Is(err, errSpoolShape) || !errors.As(err, &refusal) || len(fake.ingested) != 0 {
				t.Fatalf("%s with a %s = %v (%d stored), want the permanent errSpoolShape", name, kind, err, len(fake.ingested))
			}
			m["v"] = 2
			if fake, err := ingestVersioned(t, runID, mustJSON(m)); err != nil || len(fake.ingested) != 1 {
				t.Fatalf("v 2 with a %s = %v (%d stored), want it ingested", kind, err, len(fake.ingested))
			}
		}
		m := baseRecord(t, runID)
		set(m)
		if fake, err := ingestVersioned(t, runID, mustJSON(m)); err != nil || len(fake.ingested) != 1 {
			t.Fatalf("a genuine version-1 record, %s = %v (%d stored), want it ingested", name, err, len(fake.ingested))
		}
	}
}
