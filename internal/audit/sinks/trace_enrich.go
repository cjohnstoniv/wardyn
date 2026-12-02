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

// idOf is the run's valid trace id, "" for an untraced run, a failed read, an unknown run and an id that is not one.
func (t *traceEnricher) idOf(ctx context.Context, runID uuid.UUID) string {
	t.mu.Lock()
	hit, ok := t.ids[runID]
	t.mu.Unlock()
	if ok && t.now().Before(hit.expires) {
		return hit.id
	}
	started := t.now()
	ctx, cancel := context.WithTimeout(ctx, correlationLookupBudget)
	defer cancel()
	id, found, err := t.lookup(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "sinks: reading a run's trace id failed; its event goes out without it", slog.Any("err", err))
		return ""
	}
	if !found {
		return ""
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
	return id
}

// EnrichTraces makes the fan-out stamp TraceIDKey on each row of a traced run. The value is the id wardynd minted,
// never caller text, so it needs no masking or coverage gate. Call it once at boot, before the first Emit.
func (f *Fanout) EnrichTraces(lookup RunTraceLookup) {
	f.traces = &traceEnricher{lookup: lookup, now: time.Now, ids: map[uuid.UUID]cachedCorrelation{}}
}

// stampTrace removes any trace id the caller's data holds, then adds the run's own when it has one. The caller's
// event is never changed: a changed row gets a new data slice.
func (f *Fanout) stampTrace(ctx context.Context, ev types.AuditEvent) types.AuditEvent {
	id := ""
	if f.traces != nil && ev.RunID != nil && *ev.RunID != uuid.Nil {
		id = f.traces.idOf(ctx, *ev.RunID)
	}
	if id == "" && !mayHoldTraceID(ev.Data) {
		return ev
	}
	if data, ok := rewriteTraceID(ev.Data, id); ok {
		ev.Data = data
	}
	return ev
}

// mayHoldTraceID is false only when data cannot spell the key: no backslash escape and no "trace_id" in any case.
func mayHoldTraceID(data json.RawMessage) bool {
	if bytes.IndexByte(data, '\\') >= 0 {
		return true
	}
	n := len(TraceIDKey)
	for i := 0; i+n <= len(data); i++ {
		if (data[i] == 't' || data[i] == 'T') && bytes.EqualFold(data[i:i+n], []byte(TraceIDKey)) {
			return true
		}
	}
	return false
}

// rewriteTraceID returns data without any top-level trace_id key (in any case) and, when id is not "", with
// TraceIDKey set to it. A payload that is not a JSON object is left alone (false).
func rewriteTraceID(data json.RawMessage, id string) (json.RawMessage, bool) {
	obj := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return data, false
		}
	}
	changed := false
	for k := range obj {
		if strings.EqualFold(k, TraceIDKey) {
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
