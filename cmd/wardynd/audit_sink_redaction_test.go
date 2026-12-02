// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Built, not written out, so no key-shaped literal sits in the source.
var redactionSecret = strings.Repeat("0123456789abcdef", 2)

func redactionSinks(t *testing.T) string {
	t.Helper()
	return `{"redact_key":{"id":"2026-12","secret":"` + redactionSecret + `"},` +
		`"file":{"path":"` + t.TempDir() + `/audit.log","redact":{"drop":["path"],"hash":["requester"]}},` +
		`"webhook":{"url":"https://siem.example.com/ingest"}}`
}

func TestRecordSinkRedaction_RowShape(t *testing.T) {
	rec := &fakeAuditRecorder{}
	if err := recordSinkRedaction(context.Background(), redactionSinks(t), rec); err != nil {
		t.Fatal(err)
	}
	ev := rec.last
	if rec.calls != 1 || ev.Action != "audit.sink_redaction.set" || ev.ActorType != types.ActorSystem || ev.Actor != "wardynd" ||
		ev.Target != "audit_sinks" || ev.Outcome != "success" {
		t.Fatalf("row = %+v after %d calls", ev, rec.calls)
	}
	if strings.Contains(string(ev.Data), redactionSecret) {
		t.Fatalf("the row carries the secret: %s", ev.Data)
	}
	var data struct {
		KeyID string `json:"key_id"`
		Sinks map[string]struct {
			Drop, Hash []string
			Digest     string
		} `json:"sinks"`
	}
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	file, hook := data.Sinks["file"], data.Sinks["webhook"]
	if data.KeyID != "2026-12" || len(data.Sinks) != 2 || len(file.Drop) != 1 || file.Drop[0] != "path" || len(file.Hash) != 1 || file.Hash[0] != "requester" ||
		len(file.Digest) != 12 || hook.Digest != "none" || len(hook.Drop) != 0 {
		t.Errorf("data = %s", ev.Data)
	}
}

func TestRecordSinkRedaction_NoSinksNoRow(t *testing.T) {
	for _, cfg := range []string{"", `{}`, `{"otlp_metrics":{"endpoint":"https://o.example.com"}}`} {
		rec := &fakeAuditRecorder{}
		if err := recordSinkRedaction(context.Background(), cfg, rec); err != nil || rec.calls != 0 {
			t.Errorf("config %q: %d rows, %v; want none", cfg, rec.calls, err)
		}
	}
}

func TestSinkRedactionConfigGauge(t *testing.T) {
	got := sinkRedactionDigests(redactionSinks(t))
	if len(got) != 2 || got["webhook"] != "none" || len(got["file"]) != 12 || got["file"] == "none" {
		t.Errorf("digests = %v, want one per sink: a 12-hex digest for file and none for webhook", got)
	}
	if got := sinkRedactionDigests(""); got != nil {
		t.Errorf("no sinks: digests = %v, want nil", got)
	}
}
