// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package secretmask implements Wardyn's output-masking layer for PTY capture
// and asciicast streams: it replaces verbatim byte-identical occurrences of
// registered secret values with the literal placeholder "<secret-hidden>".
//
// HONEST RESIDUAL: masking catches verbatim leakage only — base64/hex/encoded
// or model-narrated representations are NOT caught. The unit of protection is
// a RENDERING, not a credential: registering "Bearer sk-abc" doesn't mask a
// bare "sk-abc", so it's the REGISTERING side's job to add every rendering a
// credential can appear in (see upstreamProxy.maskValues).
//
// SECURITY (fail-closed): a recovered masker panic replaces the affected
// chunk with the placeholder instead of forwarding it verbatim — this layer
// must never emit raw, unmasked input bytes on a crash.
//
// SHARED CORPUS: wardynd gives its Registry a Backend (package maskstore) that
// commits every registration to Postgres before it returns, so every replica
// masks the same corpus and a restart loses none of it. The maps below are then
// that process's cache. A consumer calls Fresh before it masks a chunk and fails
// closed when it cannot prove the cache current. The egress proxy's own Registry
// has no Backend and is process-local.
package secretmask

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// MinLen is the minimum byte length a secret must have to be registered.
// Values shorter than this are silently ignored. Short strings risk false-
// positive masking (e.g. "ok", "id", common abbreviations).
const MinLen = 8

// placeholder is the literal bytes written in place of a masked secret.
var placeholder = []byte("<secret-hidden>")

// Registry is a thread-safe store of secret byte slices keyed by run UUID
// plus a process-global set that is applied on every masking call.
//
// A nil *Registry is safe: all methods on a nil pointer are no-ops.
type Registry struct {
	mu        sync.RWMutex
	perRun    map[uuid.UUID][][]byte                       // run id -> set of secret values
	dropGuard atomic.Pointer[func(runID uuid.UUID) func()] // brackets a Drop*Value or Evict (backend.go)
	// globals is every process-wide value masked right now, on every run: the
	// union of current, retired and rows, rebuilt by reflatten whenever one changes.
	globals [][]byte
	// current holds each credential's live values by (owner, name), so a
	// refreshed or deleted credential's old values can be let go instead of
	// living for the daemon's whole life.
	current map[globalKey][]globalValue
	// retired holds values that are no longer current. They stay masked until
	// SweepGlobals drops them: masking fails open, and an event quoting the old
	// value can still arrive after the credential moved on.
	retired []retiredValue
	// rows holds what a Backend committed, one entry per committed row. Two rows
	// can carry the same bytes (a row's identity includes its key generation),
	// so each ends on its own lifetime and the value stays masked until the last
	// row holding it is swept or dropped.
	rows map[uuid.UUID]globalRow

	// generations is the cache key below, kept per run so one run's change leaves
	// every other run's Maskers alone (run_generation.go).
	generations
	// cached holds the derived Maskers per run, keyed by generation: building
	// one clones and sorts the whole corpus, and both masking hot-path
	// consumers do that per event, so this avoids re-deriving an unchanged set
	// thousands of times per run. Evict drops a run's entry with its secrets.
	cached map[uuid.UUID]*runMaskers
	// shared is the globals' half of every run's Maskers, derived once per change of
	// globals instead of once per run; reflattenLocked drops it.
	shared *globalMasks

	// backend, when set, is the committed corpus every replica shares (see
	// Backend). The maps above are then this process's cache of it.
	backend Backend
}

type globalKey struct{ owner, name string }

// globalValue is one current value of a credential. until, when set, is the
// value's own expiry: from then on SweepGlobals treats it as retired at
// until, so a credential nobody refreshes again still lets go of it.
type globalValue struct {
	value []byte
	until time.Time
}

type retiredValue struct {
	value []byte
	at    time.Time
}

// globalRow is one committed row's hold on a credential value: current, with
// until as a globalValue's, while retiredAt is zero; retired at retiredAt after.
type globalRow struct {
	key       globalKey
	value     []byte
	until     time.Time
	retiredAt time.Time
}

// runMaskers is one run's derived masking state at a single registry generation.
// variant (the JSONEscapedVariants expansion the audit recorder needs) is built
// lazily: it triples the set and is documented O(n^2), and the PTY lane never
// asks for it.
type runMaskers struct {
	gen         uint64
	plain       Masker
	variant     Masker
	haveVariant bool
}

// globalMasks is the process-global values (and, lazily, their JSON-escaped
// variants) prepared for masking: filtered, sorted longest-first, immutable, and
// shared by every run's Maskers. The sets let a run's own values skip what the
// shared half already holds.
type globalMasks struct {
	plain, variant       [][]byte
	plainSet, variantSet map[string]struct{}
	haveVariant          bool
}

// NewRegistry returns an empty, ready-to-use Registry.
func NewRegistry() *Registry {
	return &Registry{perRun: make(map[uuid.UUID][][]byte), cached: map[uuid.UUID]*runMaskers{}, current: map[globalKey][]globalValue{}, rows: map[uuid.UUID]globalRow{}}
}

// Add registers value as a secret for runID. Values shorter than MinLen are
// ignored. The value is copied so the caller may reuse the backing array.
// Never logs the secret value.
//
// With a Backend the value is committed to it before Add returns. An error means
// the caller must not hand the credential out; the value may still be on record.
func (r *Registry) Add(runID uuid.UUID, value []byte) error {
	if r == nil || len(value) < MinLen {
		return nil
	}
	// Re-registering a value the run already has commits nothing (settledRun):
	// masking is exact-match over a set, so a duplicate masks nothing new. A
	// value that is only in the global set is NOT known: a global is let go
	// when its credential is replaced or deleted, and a run that was handed
	// the value before then still holds it. There is deliberately no CAP
	// here: dropping a registered secret past a ceiling would fail OPEN and
	// emit it unmasked, the one thing this package exists to prevent.
	r.mu.RLock()
	known := containsSlice(r.perRun[runID], value)
	b := r.backend
	r.mu.RUnlock()
	if known {
		return settledRun(b, runID, value)
	}
	// Commit first, cache second: a failed commit must leave the value unknown here, or the retry would see
	// it as known and never persist it. A backend that caches (runCacher) has put it here itself.
	if b != nil {
		if err := b.PutRun(runID, value); err != nil || cachesRuns(b) {
			return err
		}
	}
	r.AddLocal(runID, value)
	return nil
}

// AddLocal is Add into this process's cache only, for a value that is already
// committed elsewhere (a masking manifest's renderings, a row another replica
// wrote). It never fails. It reports whether it added the value, so a caller can RemoveLocal exactly that.
func (r *Registry) AddLocal(runID uuid.UUID, value []byte) bool {
	if r == nil || len(value) < MinLen {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if containsSlice(r.perRun[runID], value) {
		return false
	}
	r.perRun[runID] = append(r.perRun[runID], bytes.Clone(value))
	r.bumpRun(runID)
	return true
}

// AddGlobal registers values as the CURRENT values of one credential (owner,
// name), masked process-wide on every run; a value left out of this call is
// retired (not dropped — SweepGlobals drops it later, keyed off now).
// Repeats and values shorter than MinLen are ignored. generation must be the
// GlobalGeneration snapshot from before obtaining the credential.
func (r *Registry) AddGlobal(generation int64, owner, name string, now time.Time, values ...[]byte) error {
	return r.setGlobal(generation, owner, name, now, false, time.Time{}, nil, values)
}

// AddGlobalUntil is AddGlobal for a credential with one expiring value (a
// short-lived access token): it is let go once SweepGlobals sees until past
// its grace, even if nothing replaces it. Lasting values carry no expiry.
func (r *Registry) AddGlobalUntil(generation int64, owner, name string, now, until time.Time, expiring []byte, lasting ...[]byte) error {
	return r.setGlobal(generation, owner, name, now, false, until, expiring, lasting)
}

// MergeGlobal is AddGlobal that retires nothing — for a caller holding a
// possibly-stale read of the credential, which must not retire values a
// concurrent refresh just made current.
func (r *Registry) MergeGlobal(generation int64, owner, name string, values ...[]byte) error {
	return r.setGlobal(generation, owner, name, time.Time{}, true, time.Time{}, nil, values)
}

// MergeGlobalUntil is MergeGlobal with AddGlobalUntil's expiring value. An
// expiring value already current keeps the later of its two expiries.
func (r *Registry) MergeGlobalUntil(generation int64, owner, name string, until time.Time, expiring []byte, lasting ...[]byte) error {
	return r.setGlobal(generation, owner, name, time.Time{}, true, until, expiring, lasting)
}

// setGlobal's now is unused on a merge, which retires nothing. With a Backend
// the change is committed and read back first; an error refuses credential use.
func (r *Registry) setGlobal(generation int64, owner, name string, now time.Time, merge bool, until time.Time, expiring []byte, lasting [][]byte) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	b := r.backend
	r.mu.RUnlock()
	if b != nil && owner != "" {
		var puts []GlobalPut
		if len(expiring) >= MinLen {
			puts = append(puts, GlobalPut{Value: expiring, Until: until})
		}
		for _, v := range lasting {
			if len(v) >= MinLen {
				puts = append(puts, GlobalPut{Value: v})
			}
		}
		if len(puts) == 0 {
			return nil
		}
		// The backend applies its committed read; a second, unversioned cache
		// write here could restore a value erased while PutGlobal returned.
		return b.PutGlobal(generation, owner, name, puts, merge, now)
	}
	r.setGlobalLocal(owner, name, now, merge, until, expiring, lasting)
	return nil
}

// setGlobalLocal is setGlobal into this process's cache only.
func (r *Registry) setGlobalLocal(owner, name string, now time.Time, merge bool, until time.Time, expiring []byte, lasting [][]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k := globalKey{owner, name}
	var keep []globalValue
	if merge {
		keep = slices.Clone(r.current[k])
	}
	add := func(v []byte, until time.Time) {
		if len(v) < MinLen {
			return
		}
		i := slices.IndexFunc(keep, func(gv globalValue) bool { return bytes.Equal(gv.value, v) })
		switch {
		case i < 0:
			keep = append(keep, globalValue{value: bytes.Clone(v), until: until})
		case merge:
			keep[i].until = laterExpiry(keep[i].until, until)
		default:
			keep[i].until = until
		}
	}
	add(expiring, until)
	for _, v := range lasting {
		add(v, time.Time{})
	}
	if len(keep) == 0 {
		return
	}
	if !merge {
		r.retireLocked(k, keep, now)
	}
	r.current[k] = keep
	// A value that comes back is current again, not waiting to be swept.
	r.retired = slices.DeleteFunc(r.retired, func(rv retiredValue) bool { return containsValue(keep, rv.value) })
	r.reflattenLocked()
}

// laterExpiry returns the later of two expiries, where zero means none.
func laterExpiry(a, b time.Time) time.Time {
	if a.IsZero() || b.IsZero() {
		return time.Time{}
	}
	if a.After(b) {
		return a
	}
	return b
}

func containsValue(set []globalValue, v []byte) bool {
	return slices.ContainsFunc(set, func(gv globalValue) bool { return bytes.Equal(gv.value, v) })
}

// EvictGlobal retires every current value of the credential (owner, name): the
// credential was deleted. The values stay masked until SweepGlobals drops them.
// Idempotent. now is read as on AddGlobal. With a Backend the committed rows
// are tombstoned first, and an error means they are still there.
func (r *Registry) EvictGlobal(owner, name string, now time.Time) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	b := r.backend
	r.mu.RUnlock()
	if b != nil {
		if err := b.EvictGlobal(owner, name, now); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	k := globalKey{owner, name}
	r.retireLocked(k, nil, now)
	r.retireRowsLocked(func(g globalKey) bool { return g == k }, now)
	r.reflattenLocked()
	return nil
}

// ForgetGlobal drops the current values of the credential (owner, name) from this process at once, without the
// grace EvictGlobal keeps: for values registered ahead of a check that then refused them, which were never stored
// or handed out. A value another credential holds stays masked under that one. It forgets this process's cache
// only, so a credential whose values a Backend committed (a non-empty owner) is refused and stays masked.
func (r *Registry) ForgetGlobal(owner, name string) error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.backend != nil && owner != "" {
		return errors.New("secretmask: a committed credential's values are retired, never forgotten")
	}
	delete(r.current, globalKey{owner, name})
	r.reflattenLocked()
	return nil
}

// RetireOwnerGlobals retires every current credential value of owner, as
// EvictGlobal does for one credential: the values stay masked until
// SweepGlobals drops them. Idempotent. With a Backend the committed rows are
// retired first, and an error means they are still current.
func (r *Registry) RetireOwnerGlobals(ctx context.Context, owner string, now time.Time) error {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	b := r.backend
	r.mu.RUnlock()
	if b != nil {
		if err := b.RetireOwnerGlobals(ctx, owner, now); err != nil {
			return err
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for k := range r.current {
		if k.owner == owner {
			r.retireLocked(k, nil, now)
		}
	}
	r.retireRowsLocked(func(g globalKey) bool { return g.owner == owner }, now)
	r.reflattenLocked()
	return nil
}

// SweepGlobals drops the values retired before cutoff, and the current values
// whose expiry (AddGlobalUntil) is before cutoff, and reports how many it
// dropped. The production caller is api.Server.SweepRunSecrets, with the same
// grace a finished run's corpus gets.
func (r *Registry) SweepGlobals(cutoff time.Time) int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	dropped := len(r.retired)
	r.retired = slices.DeleteFunc(r.retired, func(rv retiredValue) bool { return rv.at.Before(cutoff) })
	dropped -= len(r.retired)
	for k, vs := range r.current {
		n := len(vs)
		vs = slices.DeleteFunc(vs, func(gv globalValue) bool { return !gv.until.IsZero() && gv.until.Before(cutoff) })
		dropped += n - len(vs)
		if len(vs) == 0 {
			delete(r.current, k)
		} else {
			r.current[k] = vs
		}
	}
	for id, row := range r.rows {
		at := row.retiredAt
		if at.IsZero() {
			at = row.until
		}
		if !at.IsZero() && at.Before(cutoff) {
			delete(r.rows, id)
			dropped++
		}
	}
	r.reflattenLocked()
	return dropped
}

// retireLocked moves k's current values that are not in keep to retired and
// forgets k. A value with an expiry is retired at the later of now and that
// expiry: replacing an access token does not end it, and a cached copy may
// still be served until it expires. The caller holds r.mu.
func (r *Registry) retireLocked(k globalKey, keep []globalValue, now time.Time) {
	for _, gv := range r.current[k] {
		if !containsValue(keep, gv.value) {
			at := now
			if gv.until.After(at) {
				at = gv.until
			}
			r.retired = append(r.retired, retiredValue{value: gv.value, at: at})
		}
	}
	delete(r.current, k)
}

// retireRowsLocked retires the current committed rows of the credentials match
// selects, each as retireLocked retires a value. The caller holds r.mu.
func (r *Registry) retireRowsLocked(match func(globalKey) bool, now time.Time) {
	for id, row := range r.rows {
		if match(row.key) && row.retiredAt.IsZero() {
			row.retiredAt = now
			if row.until.After(now) {
				row.retiredAt = row.until
			}
			r.rows[id] = row
		}
	}
}

// reflattenLocked rebuilds globals from current, retired and rows, and bumps gen only
// when the masked set changed: retiring a value masks exactly what it did
// before, so it must not invalidate every run's cached Masker. The caller
// holds r.mu.
func (r *Registry) reflattenLocked() {
	seen := map[string]bool{}
	var out [][]byte
	add := func(v []byte) {
		if !seen[string(v)] {
			seen[string(v)] = true
			out = append(out, v)
		}
	}
	for _, vs := range r.current {
		for _, gv := range vs {
			add(gv.value)
		}
	}
	for _, rv := range r.retired {
		add(rv.value)
	}
	for _, row := range r.rows {
		add(row.value)
	}
	if len(out) == len(r.globals) && !slices.ContainsFunc(r.globals, func(v []byte) bool { return !seen[string(v)] }) {
		return
	}
	r.globals = out
	r.shared = nil
	r.bumpGlobal()
}

// Snapshot returns the combined set of secrets for runID (per-run + global).
// The returned slice is a copy; callers may use it without holding a lock.
func (r *Registry) Snapshot(runID uuid.UUID) [][]byte {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.snapshotLocked(runID)
}

// Masker returns a Masker over runID's combined corpus (per-run + global),
// built ONCE per registry generation and shared thereafter — the accessor
// masking hot paths use instead of NewMasker(Snapshot(id)), which clones and
// sorts the whole set on every masked event.
//
// The returned Masker is immutable by contract, so sharing it across callers
// is safe. A nil *Registry returns a zero Masker (masks nothing).
func (r *Registry) Masker(runID uuid.UUID) Masker {
	if r == nil {
		return Masker{}
	}
	r.mu.RLock()
	if c := r.cached[runID]; c != nil && c.gen == r.runGen(runID) {
		m := c.plain
		r.mu.RUnlock()
		return m
	}
	r.mu.RUnlock()
	return r.rebuild(runID, false).plain
}

// JSONVariantMasker returns a Masker over runID's corpus expanded with
// JSONEscapedVariants, the set the audit recorder needs since ev.Data is JSON
// and a secret bearing a newline or quote lands there escaped. Cached on the
// same generation as Masker, built lazily since the expansion triples the
// set, so the PTY lane never pays for it.
func (r *Registry) JSONVariantMasker(runID uuid.UUID) Masker {
	if r == nil {
		return Masker{}
	}
	r.mu.RLock()
	if c := r.cached[runID]; c != nil && c.gen == r.runGen(runID) && c.haveVariant {
		m := c.variant
		r.mu.RUnlock()
		return m
	}
	r.mu.RUnlock()
	return r.rebuild(runID, true).variant
}

// rebuild derives runID's Maskers at the CURRENT generation and caches them,
// re-checking under the write lock: two masked events racing on a cold cache
// would otherwise both build, the second overwriting a newer entry.
func (r *Registry) rebuild(runID uuid.UUID, withVariant bool) *runMaskers {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cached[runID]
	if c == nil || c.gen != r.runGen(runID) {
		g := r.sharedLocked()
		c = &runMaskers{gen: r.runGen(runID), plain: newMaskerOver(r.perRun[runID], g.plain, g.plainSet)}
		if r.cached == nil {
			r.cached = map[uuid.UUID]*runMaskers{}
		}
		r.cached[runID] = c
	}
	if withVariant && !c.haveVariant {
		g := r.sharedLocked()
		if !g.haveVariant {
			g.variant = NewMasker(JSONEscapedVariants(g.plain)).secrets
			g.variantSet = setOf(g.variant)
			g.haveVariant = true
		}
		own := ownValues(r.perRun[runID], g.plainSet)
		c.variant = newMaskerOver(JSONEscapedVariants(own), g.variant, g.variantSet)
		c.haveVariant = true
	}
	return c
}

// sharedLocked returns the globals' shared masking state, deriving it once after
// each change of globals. The caller holds r.mu for writing.
func (r *Registry) sharedLocked() *globalMasks {
	if r.shared == nil {
		g := &globalMasks{}
		g.plain = NewMasker(r.globals).secrets
		g.plainSet = setOf(g.plain)
		r.shared = g
	}
	return r.shared
}

func setOf(secrets [][]byte) map[string]struct{} {
	set := make(map[string]struct{}, len(secrets))
	for _, s := range secrets {
		set[string(s)] = struct{}{}
	}
	return set
}

// ownValues is a run's own values without those the shared set already holds.
func ownValues(own [][]byte, shared map[string]struct{}) [][]byte {
	out := make([][]byte, 0, len(own))
	for _, v := range own {
		if _, dup := shared[string(v)]; !dup {
			out = append(out, v)
		}
	}
	return out
}

// snapshotLocked is Snapshot's body without the lock. The caller holds r.mu.
// A value the run also holds is in the set once; the run's values are indexed,
// so the cost follows the corpus size, not globals times run values.
func (r *Registry) snapshotLocked(runID uuid.UUID) [][]byte {
	perRun, globals := r.perRun[runID], r.globals
	out := make([][]byte, 0, len(globals))
	held := make(map[string]struct{}, len(perRun))
	for _, v := range perRun {
		out = append(out, bytes.Clone(v))
		held[string(v)] = struct{}{}
	}
	for _, v := range globals {
		if _, dup := held[string(v)]; !dup {
			out = append(out, bytes.Clone(v))
		}
	}
	return out
}

// Evict removes all per-run secrets for runID from this process's cache
// (process-global secrets unaffected). Idempotent. It touches no committed row:
// with a Backend those are the retention pass's (PurgeRuns), so one replica's
// sweep never strips another's corpus.
//
// The production caller evicts LATE, a grace period after the run goes
// terminal: masking sites Snapshot lazily at use time, and the audit
// recorder's finalize event happens after terminal. SECURITY: since this
// layer fails OPEN by design, evicting early would unmask exactly that event.
func (r *Registry) Evict(runID uuid.UUID) {
	if r == nil {
		return
	}
	defer r.guardDrop(runID)() // brackets the removal: nothing vouches for the run until it is done
	r.mu.Lock()
	_, hadSecrets := r.perRun[runID]
	delete(r.perRun, runID)
	delete(r.cached, runID)
	// An eviction that deleted no per-run secrets changed nothing a Masker was
	// built from; one that did moves this run's generation (bumpEvicted).
	if hadSecrets {
		r.bumpEvicted(runID)
	}
	r.mu.Unlock()
}

// RunIDs returns the run ids the registry holds anything for (a per-run
// corpus, a cached Masker, or both) — the eviction lane's input.
//
// The UNION, not just perRun: Masker caches an entry even for a run with no
// per-run secrets (its corpus is the process globals), so perRun alone would
// hide those ids from the sweep and leak their cached clones for the process
// lifetime.
func (r *Registry) RunIDs() []uuid.UUID {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]uuid.UUID, 0, len(r.cached))
	for id := range r.perRun {
		out = append(out, id)
	}
	for id := range r.cached {
		if _, dup := r.perRun[id]; !dup {
			out = append(out, id)
		}
	}
	return out
}

// JSONEscapedVariants returns snap plus, for each secret, its JSON-escaped
// rendering as it appears INSIDE a JSON string value (an audit event's Data
// field, an asciicast "o" event body) — a raw-value Masker otherwise misses
// a multi-line SSH key's escaped newlines. Covers both JSON encoders wardyn
// uses: Go's default json.Marshal (HTML-escaping on) and SetEscapeHTML(false)
// (asciinema). No variant for a secret with no JSON-special bytes;
// duplicates dropped.
//
// The de-dup is a set seeded from the originals, not a scan of the output: a
// run's corpus carries every person's global values, so it grows with the
// organisation, not the run.
func JSONEscapedVariants(snap [][]byte) [][]byte {
	out := make([][]byte, len(snap))
	copy(out, snap)
	seen := make(map[string]struct{}, len(snap))
	for _, s := range snap {
		seen[string(s)] = struct{}{}
	}
	for _, s := range snap {
		for _, escapeHTML := range [...]bool{false, true} {
			esc, ok := jsonStringEscape(s, escapeHTML)
			if !ok {
				continue
			}
			if _, dup := seen[string(esc)]; dup {
				continue
			}
			seen[string(esc)] = struct{}{}
			out = append(out, esc)
		}
	}
	return out
}

// jsonStringEscape returns the bytes of s as they appear INSIDE a JSON string
// (json.Marshal's output minus surrounding quotes). escapeHTML selects the
// encoder mode: false matches asciinema's cast bytes, true matches Go's
// default json.Marshal. ok=false only on encode failure or a degenerate result.
func jsonStringEscape(s []byte, escapeHTML bool) ([]byte, bool) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(escapeHTML)
	if err := enc.Encode(string(s)); err != nil {
		return nil, false
	}
	b := bytes.TrimRight(buf.Bytes(), "\n") // Encoder.Encode appends a '\n'
	if len(b) < 2 {
		return nil, false
	}
	return bytes.Clone(b[1 : len(b)-1]), true // strip surrounding quotes
}

// scanned, when a test points it somewhere, adds up the sizes of the sets
// containsSlice is asked to search: how a test shows a caller does not scan a
// set once per element. Nil outside tests.
var scanned *int

// searched, when a test points it somewhere, counts the secrets runs searches p for.
var searched *int

func containsSlice(set [][]byte, v []byte) bool {
	if scanned != nil {
		*scanned += len(set)
	}
	for _, s := range set {
		if bytes.Equal(s, v) {
			return true
		}
	}
	return false
}

// ─── Masker ──────────────────────────────────────────────────────────────────

// Masker applies multi-secret exact masking over a fixed set of values.
// Build it from a Snapshot and reuse it across calls (immutable after
// construction). It is safe for concurrent use.
type Masker struct {
	// secrets sorted longest-first so overlapping values mask cleanly.
	secrets [][]byte
	// maxLen is the length of the longest secret (0 if no secrets).
	maxLen int
}

// NewMasker builds a Masker from the given secret values. Values shorter than
// MinLen are silently dropped. The returned Masker is immutable.
func NewMasker(secrets [][]byte) Masker {
	var kept [][]byte
	for _, s := range secrets {
		if len(s) >= MinLen {
			kept = append(kept, bytes.Clone(s))
		}
	}
	// Sort longest first for deterministic overlap handling.
	sort.Slice(kept, func(i, j int) bool { return len(kept[i]) > len(kept[j]) })

	maxLen := 0
	for _, s := range kept {
		if len(s) > maxLen {
			maxLen = len(s)
		}
	}
	return Masker{secrets: kept, maxLen: maxLen}
}

// newMaskerOver is NewMasker over own plus shared, where shared is already filtered,
// sorted longest-first and not to be modified: it is referenced, not cloned, so runs
// built over one shared set hold it once. A value of own that shared holds is left out.
func newMaskerOver(own [][]byte, shared [][]byte, sharedSet map[string]struct{}) Masker {
	mine := NewMasker(ownValues(own, sharedSet)).secrets
	merged := make([][]byte, 0, len(shared))
	i, j := 0, 0
	for i < len(mine) || j < len(shared) {
		if j == len(shared) || (i < len(mine) && len(mine[i]) > len(shared[j])) {
			merged = append(merged, mine[i])
			i++
		} else {
			merged = append(merged, shared[j])
			j++
		}
	}
	m := Masker{secrets: merged}
	if len(merged) > 0 {
		m.maxLen = len(merged[0])
	}
	return m
}

// Secrets returns the masking set, longest-first, filtered to values of at
// least MinLen (exactly the set Mask applies), for a caller needing the
// corpus as well as the masking to read it off the cached Masker instead of
// taking a second Snapshot.
//
// The returned slices are the Masker's own; callers must READ them only.
func (m Masker) Secrets() [][]byte { return m.secrets }

// Mask replaces all verbatim occurrences of each registered secret in p with
// "<secret-hidden>". Exact byte match only — no regex, no entropy scoring.
// Occurrences that overlap or nest are one run, replaced by one placeholder, so
// no byte of any secret present in p is returned. Returns p unchanged when no
// secret occurs in it.
//
// HONEST RESIDUAL: base64/hex/encoded/model-narrated representations are NOT
// masked. This only catches verbatim byte-identical leakage.
func (m Masker) Mask(p []byte) []byte {
	runs := m.runs(p)
	if len(runs) == 0 {
		return p
	}
	out := make([]byte, 0, len(p))
	last := 0
	for _, r := range runs {
		out = append(append(out, p[last:r[0]]...), placeholder...)
		last = r[1]
	}
	return append(out, p[last:]...)
}

// runs is the maximal [start, end) runs of p covered by occurrences of a secret, in order. Occurrences that
// overlap join one run; occurrences that only touch stay two.
func (m Masker) runs(p []byte) [][2]int {
	var occ [][2]int
	var present [256]bool
	for _, b := range p {
		present[b] = true
	}
	for _, s := range m.secrets {
		if !present[s[0]] {
			continue
		}
		if searched != nil {
			*searched++
		}
		for i := 0; ; {
			j := bytes.Index(p[i:], s)
			if j < 0 {
				break
			}
			occ = append(occ, [2]int{i + j, i + j + len(s)})
			i += j + 1
		}
	}
	if len(occ) == 0 {
		return nil
	}
	slices.SortFunc(occ, func(a, b [2]int) int { return a[0] - b[0] })
	out := occ[:1]
	for _, o := range occ[1:] {
		if last := &out[len(out)-1]; o[0] < last[1] {
			last[1] = max(last[1], o[1])
		} else {
			out = append(out, o)
		}
	}
	return out
}

// covered is where the run that the first hidden bytes of p belong to ends, given p's runs.
func covered(hidden int, runs [][2]int) int {
	for _, r := range runs {
		if r[0] < hidden {
			hidden = max(hidden, r[1])
		}
	}
	return hidden
}

// ─── MaskingWriter ───────────────────────────────────────────────────────────

// MaskingWriter wraps a downstream io.Writer and masks secret values in the
// stream, even when a secret spans two adjacent Write calls (chunked PTY or
// asciicast frames).
//
// Invariant (the retention bound): after each Write it holds back exactly the
// longest end of the stream that is the start of a secret (cutPrefixLen, so at
// most maxSecretLen-1 bytes), as it arrived, and forwards everything before it.
// A secret that begins in those bytes is seen whole by a later Write or by
// Close; one that begins earlier is already whole, since a secret that began
// earlier and ran past the end would make a longer such end. Bytes that cannot
// begin a secret are never held, so a streamed frame is not delayed by them.
// A run of overlapping secrets that crosses into the held bytes is forwarded as
// its placeholder at once, and hidden records how many held bytes it stands
// for, so they are never forwarded and a secret overlapping them joins the run.
// Close() flushes the held bytes masked.
//
// A nil downstream or a Masker with no secrets is safe (pass-through).
type MaskingWriter struct {
	m      Masker
	dst    io.Writer
	tail   []byte // held bytes not yet forwarded, as they arrived
	hidden int    // leading bytes of tail an already-forwarded placeholder stands for
}

// NewMaskingWriter wraps dst with masking. If m has no secrets the writer
// still works correctly (pass-through without masking overhead).
func NewMaskingWriter(dst io.Writer, m Masker) *MaskingWriter {
	return &MaskingWriter{m: m, dst: dst}
}

// Write masks p (with any retained tail prepended) and forwards the safe
// prefix downstream, retaining only a tail that could begin a secret.
//
// Fail-CLOSED on masker panic: a recovered panic causes the placeholder (not
// the raw input) to be written downstream, then returns the panic as an error
// so the caller can record the anomaly.
func (w *MaskingWriter) Write(p []byte) (n int, err error) {
	if len(p) == 0 {
		return 0, nil
	}
	// Append new data to retained tail to detect cross-boundary secrets.
	buf := append(w.tail, p...) //nolint:gocritic // intentional re-use

	// The retention bound is enforced here: the held bytes start at at.
	at := len(buf) - w.m.cutPrefixLen(buf)
	runs := w.m.runs(buf)
	lo := covered(w.hidden, runs) // bytes before lo are already forwarded as a placeholder
	end := at
	for _, r := range runs {
		if r[0] < at && r[1] > at {
			end = r[1] // a run crossing at is forwarded whole, as its placeholder
		}
	}
	var masked []byte
	var panicErr error
	if lo < at {
		// Apply masking with panic recovery (fail-closed: see safeMask).
		masked, panicErr = safeMask(w.m, buf[lo:end])
	}
	w.tail, w.hidden = bytes.Clone(buf[at:]), max(lo, end)-at

	if len(masked) > 0 {
		if _, werr := w.dst.Write(masked); werr != nil {
			return 0, werr
		}
	}
	return len(p), panicErr
}

// Close flushes the retained tail (after a final mask pass) to dst.
//
// OWNERSHIP: Close does NOT close dst — dst is borrowed, not owned. Closing a
// borrowed stream here could hide the caller's source error behind a clean
// EOF, making a truncated recording look like a successful upload.
func (w *MaskingWriter) Close() error { return w.flush(0) }

// CloseCut is Close for a stream cut short where it ends: a trailing run that begins a secret, the part of
// it that arrived before the cut, is masked as well.
func (w *MaskingWriter) CloseCut() error { return w.flush(w.m.cutPrefixLen(w.tail)) }

// flush forwards the held tail masked, its last cut bytes, with any run of secrets they overlap, as a placeholder.
func (w *MaskingWriter) flush(cut int) error {
	tail, runs := w.tail, w.m.runs(w.tail)
	lo := covered(w.hidden, runs)
	w.tail, w.hidden = nil, 0
	q := len(tail) - cut
	for _, r := range runs {
		if cut > 0 && r[0] < q && r[1] > q {
			q = r[0]
		}
	}
	if q < lo {
		return nil // the cut run joins the run a placeholder already stands for
	}
	var masked []byte
	if lo < q {
		masked, _ = safeMask(w.m, tail[lo:q])
	}
	if cut > 0 {
		masked = append(masked[:len(masked):len(masked)], placeholder...)
	}
	if len(masked) == 0 {
		return nil
	}
	_, err := w.dst.Write(masked)
	return err
}

// cutPrefixLen is the length of the longest end of p that is the start of a secret.
func (m Masker) cutPrefixLen(p []byte) int {
	best := 0
	for _, s := range m.secrets {
		for k := min(len(s)-1, len(p)); k > best; k-- {
			if bytes.HasSuffix(p, s[:k]) {
				best = k
				break
			}
		}
	}
	return best
}

// MaskCallForTest is a package-level seam so that tests can inject a panicking
// masker and prove the fail-CLOSED path never emits raw input. Production code
// leaves it at the default, which simply calls Masker.Mask. It is exported only
// because the test lives in the external secretmask_test package; it must NOT be
// reassigned outside of tests.
var MaskCallForTest = func(m Masker, p []byte) []byte { return m.Mask(p) }

// safeMask wraps Mask with panic recovery. On a recovered panic it FAILS
// CLOSED: returns the placeholder (not the original bytes) plus an error, so
// no unmasked secret can leak downstream and the caller can log the anomaly.
func safeMask(m Masker, p []byte) (out []byte, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			// Fail-CLOSED: substitute the placeholder so raw input bytes are
			// never written.
			out = placeholder
			// Surface the panic as a non-fatal error for the caller to log.
			err = &maskPanicError{rec}
		}
	}()
	return MaskCallForTest(m, p), nil
}

// maskPanicError wraps a recovered panic value as an error.
type maskPanicError struct{ val any }

func (e *maskPanicError) Error() string {
	return "secretmask: recovered panic in Masker.Mask (fail-closed: chunk replaced with placeholder)"
}
