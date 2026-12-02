// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sinkResourceRow is the data of an audit.sink_resource.set row.
type sinkResourceRow struct {
	Sink               string            `json:"sink"`
	ReplicaID          string            `json:"replica_id"`
	ReplicaHost        string            `json:"replica_host,omitempty"`
	Instance           string            `json:"instance,omitempty"`
	ServiceName        string            `json:"service_name"`
	ResourceAttributes map[string]string `json:"resource_attributes"`
}

// recordSinkResource writes one audit.sink_resource.set row when the otlp sink sets service_name or
// resource_attributes: the resource the replica named by holder (replica_host and replica_id) sends on its logs and spans, as this boot
// configured it. A boot that sets neither writes no row, and a boot can still fail after the row is written, so the
// rows are not a continuous serving history.
func recordSinkResource(ctx context.Context, sinksJSON, holder string, rec audit.Recorder) error {
	name, attrs, set, err := sinks.OTLPResource([]byte(sinksJSON))
	if err != nil {
		return fmt.Errorf("audit sink resource: %w", err)
	}
	if !set {
		return nil
	}
	if attrs == nil {
		attrs = map[string]string{}
	}
	// holder is "<host name>/<per-process id>"; the host name sits under its own key so the hostname redaction
	// class and the host-detail projection see it.
	host, id := "", holder
	if i := strings.LastIndex(holder, "/"); i >= 0 {
		host, id = holder[:i], holder[i+1:]
	}
	b, err := json.Marshal(sinkResourceRow{Sink: "otlp", ReplicaID: id, ReplicaHost: host, Instance: sinks.Source, ServiceName: name, ResourceAttributes: attrs})
	if err != nil {
		return fmt.Errorf("audit sink resource: %w", err)
	}
	return rec.Record(ctx, types.AuditEvent{
		ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "wardynd",
		Action: "audit.sink_resource.set", Target: "audit_sinks", Outcome: "success", Data: b,
	})
}

// bootSinkResource records the row; a failed record is logged, not fatal, because ParseSinks has already validated
// the config.
func bootSinkResource(ctx context.Context, sinksJSON, holder string, rec audit.Recorder) {
	if err := recordSinkResource(ctx, sinksJSON, holder, rec); err != nil {
		slog.Error("wardynd: audit.sink_resource.set not recorded", slog.Any("err", err))
	}
}
