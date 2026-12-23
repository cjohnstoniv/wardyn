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

// TraceUnavailableKey is the data key the otlp sink sets (true) on its own queued copy of a row whose run's trace id
// the fan-out could not read: the row is not known to be untraced, so it gets no trace or span id rather than one
// the caller's correlation id could choose. The fan-out removes it from the caller's data, as it removes TraceIDKey.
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
	// pausedUntil is set by a failed read, as correlationEnricher's is.
	pausedUntil time.Time
}

// idOf is the run's valid trace id, "" for an untraced run, an unknown run and an id that is not one. unavailable
// is true for a failed read, which says nothing about whether the run is traced.
func (t *traceEnricher) idOf(ctx context.Context, runID uuid.UUID) (id string, unavailable bool) {
	t.mu.Lock()
	hit, ok := t.ids[runID]
	paused := t.pausedUntil
	t.mu.Unlock()
	if ok && t.now().Before(hit.expires) {
		return hit.id, false
	}
	if t.now().Before(paused) {
		return "", true
	}
	started := t.now()
	ctx, cancel := context.WithTimeout(ctx, correlationLookupBudget)
	defer cancel()
	id, found, err := t.lookup(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "sinks: reading a run's trace id failed; its event goes out without trace ids", slog.Any("err", err))
		t.mu.Lock()
		t.pausedUntil = t.now().Add(correlationReadPause)
		t.mu.Unlock()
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

// traceAuthority is what the fan-out knows of a run's trace when it hands a row to its children: the run's minted
// id, or that the id could not be read. It travels in the context, never in the row's data, so a payload that is
// not an object, and a sink's redaction of the data, cannot change which trace the otlp sink puts the row in.
type traceAuthority struct {
	id          string // the run's valid minted trace id; "" when unavailable
	unavailable bool
}

type traceAuthorityCtx struct{}

func traceAuthorityFrom(ctx context.Context) (traceAuthority, bool) {
	a, ok := ctx.Value(traceAuthorityCtx{}).(traceAuthority)
	return a, ok
}

// stamp is data, for the otlp sink's own queued copy, with TraceIDKey the authority's id, or TraceUnavailableKey
// true when the id could not be read; any key of those names that was there (the caller's, or a redaction's hash)
// is removed first. Data that is not exactly one JSON object has nothing the sink reads (a correlation id, runner
// labels, ids), so it is replaced by the bare object there. Every other sink and the stored row keep the original.
func (a traceAuthority) stamp(data json.RawMessage) json.RawMessage {
	obj := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := decodeOneObject(trimmed, &obj); err != nil || obj == nil {
			obj = map[string]json.RawMessage{}
		}
	}
	for k := range obj {
		if strings.EqualFold(k, TraceIDKey) || strings.EqualFold(k, TraceUnavailableKey) {
			delete(obj, k)
		}
	}
	if a.unavailable {
		obj[TraceUnavailableKey] = json.RawMessage("true")
	} else {
		quoted, _ := json.Marshal(a.id) // a string cannot fail to marshal
		obj[TraceIDKey] = quoted
	}
	out, _ := json.Marshal(obj) // a map of RawMessage cannot fail to marshal
	return out
}

// stampTrace removes any trace id the caller's data holds, then adds the run's own when it has one. It also puts the
// run's trace authority in the returned context. The caller's event is never changed: a changed row gets a new data
// slice.
func (f *Fanout) stampTrace(ctx context.Context, ev types.AuditEvent) (context.Context, types.AuditEvent) {
	id, unavailable := "", false
	if f.traces != nil && ev.RunID != nil && *ev.RunID != uuid.Nil {
		id, unavailable = f.traces.idOf(ctx, *ev.RunID)
	}
	if id != "" || unavailable {
		ctx = context.WithValue(ctx, traceAuthorityCtx{}, traceAuthority{id: id, unavailable: unavailable})
	}
	if id == "" && !mayHoldTraceKey(ev.Data) {
		return ctx, ev
	}
	if data, ok := rewriteTraceID(ev.Data, id); ok {
		ev.Data = data
	}
	return ctx, ev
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
// not "", with TraceIDKey set to it. A payload that is not exactly one JSON object is left alone (false), and the
// encoder reads it as not an object too (readSpanRow).
func rewriteTraceID(data json.RawMessage, id string) (json.RawMessage, bool) {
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
