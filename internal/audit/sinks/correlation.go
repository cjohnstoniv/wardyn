// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CorrelationKey is the key a run's correlation ID rides under in the data of every run-scoped event a
// sink receives. It is stamped on the way to the sinks only: the stored row, its hash chain and the
// spool never carry it, and it is a top-level audit field nowhere.
const CorrelationKey = "correlation_id"

// RunClientKey and RunEnvironmentKey carry the client and environment a run's launcher declared, in the data of
// the run's events on their way to the sinks. The fan-out owns both: it stamps the run's values and removes a key of
// either name from a run-scoped row's own data, so a sink reads only what the run row holds.
const (
	RunClientKey      = "run_client"
	RunEnvironmentKey = "run_environment"
)

// RunRef is what the fan-out stamps from a run's row. "" is a value the run does not have.
type RunRef struct{ CorrelationID, Client, Environment string }

// RunRefLookup reads a run's RunRef. found is false for a run it does not hold yet.
type RunRefLookup func(ctx context.Context, runID uuid.UUID) (ref RunRef, found bool, err error)

// RunCorrelationLookup reads a run's correlation ID. found is false for a run it does not hold yet.
type RunCorrelationLookup func(ctx context.Context, runID uuid.UUID) (id string, found bool, err error)

// RunValueMasker masks the secrets registered for runID out of b, the way the audit recorder masks an
// event's data, and reports whether that masking was provably whole: the run was covered when it ended
// and its corpus did not change meanwhile (Witnessed). The id the enricher adds comes from the run row,
// after the recorder's masking has run, so it passes through here on every emit; false leaves it off.
type RunValueMasker func(runID uuid.UUID, b []byte) ([]byte, bool)

// Witnessed is the RunValueMasker over mask: it reads the run's generation before masking and reports ok
// only if covers still holds afterwards and that generation has not moved. The generation moves on any
// change to the run's own values or to the shared values, so a corpus that was emptied, evicted or reloaded
// while mask ran is never vouched for by a coverage answer given before or after it.
func Witnessed(mask func(runID uuid.UUID, b []byte) []byte, covers RunCoverage, generation func(runID uuid.UUID) uint64) RunValueMasker {
	return func(runID uuid.UUID, b []byte) ([]byte, bool) {
		g := generation(runID)
		out := mask(runID, b)
		return out, covers(runID) && generation(runID) == g
	}
}

// RunCoverage reports whether the run's masking is provably whole here. Only then is its correlation id
// added: a fenced or erased corpus, or an answer that cannot be confirmed, is false.
type RunCoverage func(runID uuid.UUID) bool

const (
	correlationCacheMax     = 4096
	correlationCacheTTL     = 30 * time.Second
	correlationLookupBudget = 2 * time.Second
	// correlationReadPause is how long a failed read stops further reads, for every run: the store is
	// most likely down for all of them, and each read would hold the recording path up to the budget.
	correlationReadPause = 5 * time.Second
)

// correlationEnricher stamps a run's correlation ID into the data of its events. A run's ID is written
// at create and cleared only by a person's erasure, so an entry lives correlationCacheTTL: another
// replica's erasure reaches this one within that, and this replica's own is applied at once by forget.
// A run without an ID is cached as "" so it costs one read. The cache holds the raw id and mask runs on
// every emit, so a secret registered after the first hit still covers it.
// ponytail: a full cache is emptied whole; an LRU if a deployment's live run count makes refills show.
type correlationEnricher struct {
	lookup RunRefLookup
	mask   RunValueMasker
	covers RunCoverage
	now    func() time.Time
	mu     sync.Mutex
	ids    map[uuid.UUID]cachedRunRef
	gen    uint64 // bumped by forget: a read that began before it must not be cached
	// pausedUntil is set by a failed read: until then a run not in the cache goes out without its ref, unread.
	pausedUntil time.Time
}

type cachedCorrelation struct {
	id      string
	expires time.Time
}

type cachedRunRef struct {
	ref     RunRef
	expires time.Time
}

// forget drops runs' entries and invalidates reads in flight, so the next emit of each reads the row again.
func (c *correlationEnricher) forget(runIDs []uuid.UUID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	for _, id := range runIDs {
		delete(c.ids, id)
	}
}

func (c *correlationEnricher) apply(ctx context.Context, ev types.AuditEvent) types.AuditEvent {
	if ev.RunID == nil {
		return ev
	}
	var ref RunRef
	if c.covers != nil && !c.covers(*ev.RunID) {
		// Asked on every emit, before the cache: a fence applies at once, warm or cold. A fence or a manifest not
		// yet complete leaves the correlation id off, except a strict W3C traceparent on the rows written before
		// the manifest completes. The declared client and environment go on those rows too, unmasked, as the run's
		// gateway tokens carry them. Their form check does not keep a secret out; the docs tell callers never to
		// put one there.
		if writtenBeforeMasking[ev.Action] {
			if r, ok := c.refOf(ctx, *ev.RunID); ok {
				ref = RunRef{Client: r.Client, Environment: r.Environment}
				if strictTraceparent(r.CorrelationID) {
					ref.CorrelationID = r.CorrelationID
				}
			}
		}
	} else if r, ok := c.refOf(ctx, *ev.RunID); ok {
		ref = c.maskedRef(*ev.RunID, r)
	}
	ev.Data = stampRunRef(ev.Data, ref) // a new slice when it changes: the caller's event, which the store already took, is untouched
	return ev
}

// writtenBeforeMasking names the rows a run writes at create and in dispatch, before its masking manifest is
// complete: the only rows that carry a strict traceparent correlation id while the run is not covered.
var writtenBeforeMasking = map[string]bool{
	"run.create":                 true,
	"run.ceiling.reassert":       true,
	"run.upstream_proxy.resolve": true,
}

// strictTraceparent reports whether id is a W3C traceparent under the audit sinks' strict rule.
func strictTraceparent(id string) bool {
	_, _, ok := tracectx.Strict(id)
	return ok
}

// masked is id with the run's registered secrets replaced, "" when what comes back is not a JSON string
// (the key is then left off rather than sent unmasked).
func (c *correlationEnricher) masked(runID uuid.UUID, id string) (string, bool) {
	quoted, err := json.Marshal(id)
	if err != nil {
		return "", false
	}
	quoted, whole := c.mask(runID, quoted)
	var out string
	if !whole || json.Unmarshal(quoted, &out) != nil {
		return "", false
	}
	return out, true
}

// maskedRef is r with the run's registered secrets masked out of each value. The masker also vouches that the run
// stayed covered and that this run's generation did not move while it masked. That generation moves on any change to
// the run's own values or to the shared values: an erasure or eviction that emptied the corpus during the read or the
// masking, and a reload that refilled it and held the run again, both move it. A value whose masking is not whole, or
// comes back "", is left off. So is a client or environment that is no longer a label value: masking writes
// <secret-hidden>, so a masked value goes off rather than out half-masked. The correlation id keeps its masked form.
// With no masker it returns r unchanged.
func (c *correlationEnricher) maskedRef(runID uuid.UUID, r RunRef) RunRef {
	if c.mask == nil {
		return r
	}
	one := func(v string, label bool) string {
		if v == "" {
			return ""
		}
		out, whole := c.masked(runID, v)
		if !whole || out == "" || (label && !types.ValidRunnerLabelValue(out)) {
			return ""
		}
		return out
	}
	return RunRef{CorrelationID: one(r.CorrelationID, false), Client: one(r.Client, true), Environment: one(r.Environment, true)}
}

func (c *correlationEnricher) refOf(ctx context.Context, runID uuid.UUID) (RunRef, bool) {
	c.mu.Lock()
	hit, ok := c.ids[runID]
	gen := c.gen
	paused := c.pausedUntil
	c.mu.Unlock()
	if ok && c.now().Before(hit.expires) {
		return hit.ref, true
	}
	if c.now().Before(paused) {
		return RunRef{}, false
	}
	started := c.now() // the entry's clock starts before the read, so a slow read cannot stretch the bound after an erasure
	ctx, cancel := context.WithTimeout(ctx, correlationLookupBudget)
	defer cancel()
	ref, found, err := c.lookup(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "sinks: reading a run's correlation id failed; its event goes out without it", slog.Any("err", err))
		c.mu.Lock()
		c.pausedUntil = c.now().Add(correlationReadPause)
		c.mu.Unlock()
		return RunRef{}, false
	}
	if !found {
		return RunRef{}, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gen != gen {
		return RunRef{}, false // an erasure ran while this read was in flight: what it read may be the id it cleared
	}
	if len(c.ids) >= correlationCacheMax {
		clear(c.ids)
	}
	c.ids[runID] = cachedRunRef{ref: ref, expires: started.Add(correlationCacheTTL)}
	return ref, true
}

// mayHoldRunContextKey is false only when data cannot spell either key: no backslash escape and neither
// run_client nor run_environment.
func mayHoldRunContextKey(data json.RawMessage) bool {
	return bytes.IndexByte(data, '\\') >= 0 || bytes.Contains(data, []byte(RunClientKey)) || bytes.Contains(data, []byte(RunEnvironmentKey))
}

// stampRunRef returns data with CorrelationKey set to ref's correlation id when it has one, and RunClientKey and
// RunEnvironmentKey set from ref's client and environment, or removed when ref has none: the fan-out owns both keys. A
// payload that is not a JSON object is left alone: the sinks must still get the event. CorrelationKey is set only,
// never removed.
func stampRunRef(data json.RawMessage, ref RunRef) json.RawMessage {
	if ref == (RunRef{}) && !mayHoldRunContextKey(data) {
		return data
	}
	obj := map[string]json.RawMessage{}
	if trimmed := bytes.TrimSpace(data); len(trimmed) > 0 && !bytes.Equal(trimmed, []byte("null")) {
		if err := json.Unmarshal(trimmed, &obj); err != nil || obj == nil {
			return data
		}
	}
	set := func(key, v string) bool {
		if v == "" {
			delete(obj, key)
			return true
		}
		quoted, err := json.Marshal(v)
		if err != nil {
			return false
		}
		obj[key] = quoted
		return true
	}
	if ref.CorrelationID != "" && !set(CorrelationKey, ref.CorrelationID) {
		return data
	}
	if !set(RunClientKey, ref.Client) || !set(RunEnvironmentKey, ref.Environment) {
		return data
	}
	out, err := json.Marshal(obj)
	if err != nil {
		return data
	}
	return out
}

// EnrichRunRefs has Emit stamp each run-scoped event's data with that run's correlation ID, client and environment
// (RunRefLookup), under mask and covers as EnrichRuns says. Call it once at boot, before the first Emit.
func (f *Fanout) EnrichRunRefs(lookup RunRefLookup, mask RunValueMasker, covers RunCoverage) {
	f.enrich = &correlationEnricher{lookup: lookup, mask: mask, covers: covers, now: time.Now, ids: map[uuid.UUID]cachedRunRef{}}
}

// EnrichRuns is EnrichRunRefs for a lookup that reads the correlation ID alone. It has Emit stamp each run-scoped
// event's data with that run's correlation ID, so every child sink sees data.correlation_id and no emit site changes.
// mask, when set, is applied to the id on every emit and must vouch for it (Witnessed), and covers, when set, gates it
// first, before the cache: a run it does not vouch for gets no id.
func (f *Fanout) EnrichRuns(lookup RunCorrelationLookup, mask RunValueMasker, covers RunCoverage) {
	f.EnrichRunRefs(func(ctx context.Context, runID uuid.UUID) (RunRef, bool, error) {
		id, found, err := lookup(ctx, runID)
		return RunRef{CorrelationID: id}, found, err
	}, mask, covers)
}

// ForgetRuns drops what EnrichRunRefs cached for runIDs, for a person's erasure of their runs' correlation IDs, clients and environments
// on this replica: call it after the rows are cleared. Other replicas follow within the cache's 30 seconds.
func (f *Fanout) ForgetRuns(runIDs []uuid.UUID) {
	if f.enrich != nil {
		f.enrich.forget(runIDs)
	}
}
