// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TraceIDKey is the data key the fan-out stamps a traced run's trace id under, on the way to the sinks only.
const TraceIDKey = "trace_id"

// TraceUnavailableKey is the data key the fan-out stamps (true) when it could not read the run's trace id: the row
// is not known to be untraced, so the otlp sink gives it no trace or span id rather than one the caller's
// correlation id could choose. Like TraceIDKey it is removed from the caller's data first.
const TraceUnavailableKey = "trace_unavailable"

// RunTraceLookup reads a run's minted trace id ("" for an untraced run). found is false for a run that does not exist.
type RunTraceLookup func(ctx context.Context, runID uuid.UUID) (traceID string, found bool, err error)

// traceEnricher looks up a run's trace id. A minted id never changes and is not caller data, so an entry lives
// correlationCacheTTL for the sake of a run's first reads only and needs no erasure path. A run without an id is
// cached as "" so it costs one read.
// ponytail: a full cache is emptied whole, as the correlation cache is.
type traceEnricher struct {
	lookup RunTraceLookup
	now    func() time.Time
	mu     sync.Mutex
	ids    map[uuid.UUID]cachedCorrelation
}

// idOf is the run's valid trace id, "" for an untraced run, an unknown run and an id that is not one. unavailable
// is true for a failed read, which says nothing about whether the run is traced.
func (t *traceEnricher) idOf(ctx context.Context, runID uuid.UUID) (id string, unavailable bool) {
	t.mu.Lock()
	hit, ok := t.ids[runID]
	t.mu.Unlock()
	if ok && t.now().Before(hit.expires) {
		return hit.id, false
	}
	started := t.now()
	ctx, cancel := context.WithTimeout(ctx, correlationLookupBudget)
	defer cancel()
	id, found, err := t.lookup(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "sinks: reading a run's trace id failed; its event goes out without trace ids", slog.Any("err", err))
		return "", true
	}
	if !found {
		return "", false
	}
	if !tracectx.ValidTraceID(id) {
		id = ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.ids) >= correlationCacheMax {
		clear(t.ids)
	}
	t.ids[runID] = cachedCorrelation{id: id, expires: started.Add(correlationCacheTTL)}
	return id, false
}

// EnrichTraces makes the fan-out stamp TraceIDKey on each row of a traced run. The value is the id wardynd minted,
// never caller text, so it needs no masking or coverage gate. Call it once at boot, before the first Emit.
func (f *Fanout) EnrichTraces(lookup RunTraceLookup) {
	f.traces = &traceEnricher{lookup: lookup, now: time.Now, ids: map[uuid.UUID]cachedCorrelation{}}
}

// stampTrace removes any trace id the caller's data holds, then adds the run's own when it has one. The caller's
// event is never changed: a changed row gets a new data slice.
func (f *Fanout) stampTrace(ctx context.Context, ev types.AuditEvent) types.AuditEvent {
	id, unavailable := "", false
	if f.traces != nil && ev.RunID != nil && *ev.RunID != uuid.Nil {
		id, unavailable = f.traces.idOf(ctx, *ev.RunID)
	}
	if id == "" && !unavailable && !mayHoldTraceKey(ev.Data) {
		return ev
	}
	if data, ok := rewriteTraceID(ev.Data, id, unavailable); ok {
		ev.Data = data
	}
	return ev
}

// mayHoldTraceKey is false only when data cannot spell either key: no backslash escape and no "trace_id" or
// "trace_unavailable" in any case.
func mayHoldTraceKey(data json.RawMessage) bool {
	if bytes.IndexByte(data, '\\') >= 0 {
		return true
	}
	for i := 0; i+len(TraceIDKey) <= len(data); i++ {
		if data[i] != 't' && data[i] != 'T' {
			continue
		}
		if bytes.EqualFold(data[i:i+len(TraceIDKey)], []byte(TraceIDKey)) ||
			(i+len(TraceUnavailableKey) <= len(data) && bytes.EqualFold(data[i:i+len(TraceUnavailableKey)], []byte(TraceUnavailableKey))) {
			return true
		}
	}
	return false
}

// rewriteTraceID returns data without any top-level trace_id or trace_unavailable key (in any case) and, when id is
// not "", with TraceIDKey set to it, or, when unavailable, with TraceUnavailableKey true. A payload that is not
// exactly one JSON object is left alone (false), and the encoder reads it as not an object too (readSpanRow).
func rewriteTraceID(data json.RawMessage, id string, unavailable bool) (json.RawMessage, bool) {
	obj := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := decodeOneObject(trimmed, &obj); err != nil || obj == nil {
			return data, false
		}
	}
	changed := false
	for k := range obj {
		if strings.EqualFold(k, TraceIDKey) || strings.EqualFold(k, TraceUnavailableKey) {
			delete(obj, k)
			changed = true
		}
	}
	if unavailable {
		obj[TraceUnavailableKey] = json.RawMessage("true")
		changed = true
	}
	if id != "" {
		quoted, err := json.Marshal(id)
		if err != nil {
			return data, false
		}
		obj[TraceIDKey] = quoted
		changed = true
	}
	if !changed {
		return data, false
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return data, false
	}
	return out, true
}
