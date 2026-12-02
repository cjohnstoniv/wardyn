// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const resourceSinks = `{"otlp":{"endpoint":"https://o.example.com","service_name":"agents-staging","resource_attributes":{"deployment.environment.name":"staging"}}}`

func withAuditSource(t *testing.T, v string) {
	t.Helper()
	orig := sinks.Source
	sinks.Source = v
	t.Cleanup(func() { sinks.Source = orig })
}

// Not t.Parallel(): sinks.Source is process-global.
func TestRecordSinkResource_WritesOneRow(t *testing.T) {
	withAuditSource(t, "prod-us-east")
	rec := &fakeAuditRecorder{}
	if err := recordSinkResource(context.Background(), resourceSinks, "host-a/0f0e0000", rec); err != nil {
		t.Fatal(err)
	}
	ev := rec.last
	if rec.calls != 1 || ev.Action != "audit.sink_resource.set" || ev.ActorType != types.ActorSystem || ev.Actor != "wardynd" ||
		ev.Target != "audit_sinks" || ev.Outcome != "success" {
		t.Fatalf("row = %+v after %d calls", ev, rec.calls)
	}
	const want = `{"sink":"otlp","replica_id":"0f0e0000","replica_host":"host-a","instance":"prod-us-east","service_name":"agents-staging","resource_attributes":{"deployment.environment.name":"staging"}}`
	if string(ev.Data) != want {
		t.Errorf("data = %s\nwant   %s", ev.Data, want)
	}
}

// Not t.Parallel(): sinks.Source is process-global.
func TestRecordSinkResource_TwoReplicasDiffer(t *testing.T) {
	withAuditSource(t, "")
	var data []string
	for _, holder := range []string{"host-a/aaaa", "host-a/bbbb"} {
		rec := &fakeAuditRecorder{}
		if err := recordSinkResource(context.Background(), resourceSinks, holder, rec); err != nil || rec.calls != 1 {
			t.Fatalf("%s: %d rows, %v", holder, rec.calls, err)
		}
		data = append(data, string(rec.last.Data))
	}
	if data[0] == data[1] || !strings.Contains(data[0], `"replica_id":"aaaa"`) || !strings.Contains(data[1], `"replica_id":"bbbb"`) {
		t.Errorf("the rows do not differ in replica: %v", data)
	}
	for _, d := range data {
		if strings.Contains(d, `"instance"`) {
			t.Errorf("instance present with WARDYN_AUDIT_SOURCE unset: %s", d)
		}
	}
}

func TestRecordSinkResource_NoRowWhenUnset(t *testing.T) {
	for _, cfg := range []string{"", "  ", `{}`, `{"webhook":{"url":"https://siem.example.com/ingest"}}`, `{"otlp":{"endpoint":"https://o.example.com"}}`} {
		rec := &fakeAuditRecorder{}
		if err := recordSinkResource(context.Background(), cfg, "host-a/aaaa", rec); err != nil || rec.calls != 0 {
			t.Errorf("config %q: %d rows, %v; want none", cfg, rec.calls, err)
		}
	}
}

// Not t.Parallel(): sinks.Source is process-global.
func TestRecordSinkResource_EmptyMapNotNull(t *testing.T) {
	withAuditSource(t, "")
	rec := &fakeAuditRecorder{}
	cfg := `{"otlp":{"endpoint":"https://o.example.com","service_name":"agents-staging"}}`
	if err := recordSinkResource(context.Background(), cfg, "host-a/aaaa", rec); err != nil || rec.calls != 1 {
		t.Fatalf("%d rows, %v", rec.calls, err)
	}
	if !strings.Contains(string(rec.last.Data), `"resource_attributes":{}`) {
		t.Errorf("data = %s, want resource_attributes {}", rec.last.Data)
	}
}

// The host name sits under a key the hostname class names, so a sink that drops hostnames exports the row without it.
// Not t.Parallel(): sinks.Source is process-global.
func TestRecordSinkResource_HostnameClassRedactsTheHost(t *testing.T) {
	withAuditSource(t, "")
	rec := &fakeAuditRecorder{}
	if err := recordSinkResource(context.Background(), resourceSinks, "host-a/0f0e0000", rec); err != nil || rec.calls != 1 {
		t.Fatalf("%d rows, %v", rec.calls, err)
	}
	path := filepath.Join(t.TempDir(), "audit.log")
	got, err := sinks.ParseSinks([]byte(`{"file":{"path":"` + path + `","redact":{"drop":["hostname"]}}}`))
	if err != nil || len(got) != 1 {
		t.Fatalf("ParseSinks: %v, %v", got, err)
	}
	if err := got[0].Emit(context.Background(), rec.last); err != nil {
		t.Fatal(err)
	}
	if c, ok := got[0].(interface{ Close() error }); ok {
		_ = c.Close()
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "host-a") || !strings.Contains(string(b), "0f0e0000") {
		t.Errorf("exported row = %s, want the host name gone and the replica id kept", b)
	}
}
