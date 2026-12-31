// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var _ Store = (*PGStore)(nil)

// maxCastBytes bounds a single stored cast, matching maxRecordingUploadBytes so behavior
// doesn't depend on which path recorded the session; also fronts the in-process
// attach-session recorder, which has no HTTP body to bound another way. An oversized BYTEA
// row bloats the shared Postgres table/WAL/backups for every replica, so the store enforces
// its own cap rather than trusting callers upstream.
const maxCastBytes = 64 << 20 // 64 MiB

// MaxCastBytes is maxCastBytes for the upload path, which bounds what it hands the store by it.
const MaxCastBytes = maxCastBytes

// readCapped reads everything r yields, stopping at limit+1 bytes so the
// caller can tell "exactly at the cap" from "over it".
//
// A plain io.ReadAll or bytes.Buffer+io.Copy grows by reallocating, so old and new backing
// arrays are live at once — measured peak HeapAlloc for one 64 MiB cast (go1.26):
//
//	io.ReadAll(io.LimitReader(r, cap+1))        158.3 MiB
//	bytes.Buffer(1 MiB) + io.Copy                224.6 MiB   (worse)
//	64 KiB start, ONE regrow straight to cap+1    64.7 MiB   (this)
//
// Two concurrent max-size uploads is the OOMKill case this avoids by
// reaching final size in one regrow. Do not simplify this back to one of
// the others after a Go upgrade — those depend on runtime growth heuristics
// that change between releases; this doesn't.
//
// start is the first capacity (see castBufferStart): a reader that reports its
// length starts at that length plus one and so never regrows to the cap.
func readCapped(r io.Reader, limit, start int) ([]byte, error) {
	buf := make([]byte, 0, min(start, limit+1)) // min: the start must never exceed the cap

	for {
		if len(buf) == cap(buf) {
			if cap(buf) > limit {
				return buf, nil // limit+1 bytes: over the cap, caller rejects
			}
			buf = append(make([]byte, 0, limit+1), buf...)
		}
		n, err := r.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if err != nil {
			if errors.Is(err, io.EOF) {
				return buf, nil
			}
			return nil, err
		}
	}
}

// castBufferStart is readCapped's first capacity for r: 64 KiB for a stream,
// and Len+1 for a reader that reports Len, whose bytes are already in memory
// (an 8 MiB session snapshot then buffers 8 MiB, not the 64 MiB cap).
func castBufferStart(r io.Reader) int {
	if l, ok := r.(interface{ Len() int }); ok {
		return max(l.Len()+1, 1)
	}
	return 64 << 10
}

// PGStore saves are admitted against a process-wide payload-buffer budget,
// shared by every PGStore. A save holds one slot from before it buffers a byte
// until its row is sent.
//
//   - streamSaveSlots: saves read from a source that sets its own pace, such
//     as an upload body. There is one, so uploads are written one at a time
//     per process; an upload may regrow its buffer once to the 64 MiB cap.
//     Before it queues for the slot a save queues in its admission group
//     (groupSaves): the run's owner on the upload route, else the run. A
//     group so holds one place, in the slot or waiting for it, and a waiter
//     from another group is behind one holder at most. The slot goes to its
//     waiters in arrival order, so a save arriving as it is released never
//     passes one already waiting.
//   - inMemorySaveSlot: saves whose reader reports Len, so its bytes are
//     already in memory and its read cannot stall: an attach or SSH session
//     snapshot, buffered at its own length. A stream save never takes it, so
//     these never wait behind an upload.
//
// The count follows a measurement, not an estimate: pgx copies the bytea twice
// more while sending it, and the collector lets freed buffers stay resident
// between saves. Repeating one 64 MiB upload together with one 8 MiB session
// save peaked at about 370 MiB resident (VmHWM of a test process, 10 rounds,
// with GOMEMLIMIT=400MiB and without it). Two upload slots peaked between 439
// and 503 MiB under that limit and about 630 MiB without. The chart sets
// GOMEMLIMIT=400MiB under its 512 MiB memory limit.
//
// A save waits at most castSaveAdmitWait to be admitted, and the upload route
// bounds how long an admitted upload's body may take to arrive.
//
// The payload is read whole (bounded) but written in castWriteChunk pieces, so the peak above is one
// payload and a chunk's copies, not three payloads. The slot count was measured before that and is
// still one.
//
// ponytail: one upload at a time; re-measure the resident peak, then allow concurrent uploads again.
const castStreamSlots = 1

// castWriteChunk is how much of a payload one statement sends. A larger one holds more of pgx's copies at
// once; a smaller one makes the database rewrite the growing value more often (each append copies it).
var castWriteChunk = 16 << 20

// castReadSlots is how many opened casts a process holds at once. OpenCast buffers a whole payload (up to
// 64 MiB, and pgx holds a second copy while it scans), and the server sets no write timeout, so a stalled
// reader keeps its buffer pinned; an open past the limit is refused with ErrReadBusy rather than queued.
// The slot is held from before the scan until the reader is closed. A joined replay opens its parts one at
// a time, and a part after the first waits for a slot (see continuingReplay) so a replay already under
// way is never cut short by a newcomer.
//
// ponytail: two, sized with castStreamSlots against GOMEMLIMIT but not measured on the read side;
// re-measure the resident peak of two 64 MiB replays beside an upload before raising it.
const castReadSlots = 2

var (
	readSlots        = &slotQueue{size: castReadSlots}
	streamSaveSlots  = &slotQueue{size: castStreamSlots}
	inMemorySaveSlot = &slotQueue{size: 1}
	groupSavesMu     sync.Mutex
	groupSaves       = map[string]chan struct{}{} // closed when the group's save lets go
)

type admissionGroupKey struct{}

// WithAdmissionGroup names the group ctx's stream saves queue in before they
// queue for the stream slot. The upload route passes the run's owner, so one
// person's uploads wait behind each other, not ahead of everyone else's.
func WithAdmissionGroup(ctx context.Context, group string) context.Context {
	return context.WithValue(ctx, admissionGroupKey{}, group)
}

// AdmissionGroup is the group a stream save of key queues in: the one ctx
// names, else the key's run.
func AdmissionGroup(ctx context.Context, key string) string {
	if g, _ := ctx.Value(admissionGroupKey{}).(string); g != "" {
		return g
	}
	return castRun(key)
}

// castSaveAdmitWait bounds a save's wait for admission. It is longer than one
// full hold (the upload route's 60 s read window plus the write), so a waiter
// behind one holder is admitted; and 65 + 60 = 125 s stays under the proxy's
// 130 s upload timeout. One clock covers the group wait and the slot wait together, so a person's
// second slow upload, which waits out their first and then the slot, can be refused rather than only
// delayed.
var castSaveAdmitWait = 65 * time.Second

// castSaveWait runs each time a save finds what it needs held and is about to
// wait. A save waiting for a slot is already queued when it runs.
var castSaveWait = func() {}

// admitCastSave admits a save of key read from r, waiting until it may run or
// ctx ends; a waiter that leaves holds nothing.
func admitCastSave(ctx context.Context, key string, r io.Reader) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, castSaveAdmitWait)
	defer cancel()
	if _, ok := r.(interface{ Len() int }); ok {
		return inMemorySaveSlot.take(ctx)
	}
	releaseGroup, err := holdGroup(ctx, AdmissionGroup(ctx, key))
	if err != nil {
		return nil, err
	}
	releaseSlot, err := streamSaveSlots.take(ctx)
	if err != nil {
		releaseGroup()
		return nil, err
	}
	return func() { releaseSlot(); releaseGroup() }, nil
}

// slotQueue admits up to size holders at once and hands each released slot
// to its oldest waiter. A slot is free only while nobody waits.
type slotQueue struct {
	mu      sync.Mutex
	size    int
	held    int
	waiters []chan struct{} // arrival order; closed when handed a slot
}

// take waits until q hands the caller a slot or ctx ends; a waiter that
// leaves holds nothing.
func (q *slotQueue) take(ctx context.Context) (func(), error) {
	q.mu.Lock()
	if q.held < q.size {
		q.held++
		q.mu.Unlock()
		return q.release, nil
	}
	ready := make(chan struct{})
	q.waiters = append(q.waiters, ready)
	q.mu.Unlock()
	castSaveWait()
	select {
	case <-ready:
		return q.release, nil
	case <-ctx.Done():
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	select {
	case <-ready: // handed a slot as ctx ended: pass it on
		q.handOff()
	default:
		q.waiters = slices.DeleteFunc(q.waiters, func(w chan struct{}) bool { return w == ready })
	}
	return nil, ctx.Err()
}

// tryTake hands the caller a slot if one is free right now.
func (q *slotQueue) tryTake() (func(), bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held >= q.size {
		return nil, false
	}
	q.held++
	return q.release, true
}

func (q *slotQueue) release() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.handOff()
}

// handOff passes a held slot to the oldest waiter, or frees it. q.mu is held.
func (q *slotQueue) handOff() {
	if len(q.waiters) == 0 {
		q.held--
		return
	}
	close(q.waiters[0])
	q.waiters = q.waiters[1:]
}

// holdGroup waits until no other stream save of group is admitted or waiting for a slot.
func holdGroup(ctx context.Context, group string) (func(), error) {
	for {
		groupSavesMu.Lock()
		held, busy := groupSaves[group]
		if !busy {
			mine := make(chan struct{})
			groupSaves[group] = mine
			groupSavesMu.Unlock()
			return func() {
				groupSavesMu.Lock()
				delete(groupSaves, group)
				groupSavesMu.Unlock()
				close(mine)
			}, nil
		}
		groupSavesMu.Unlock()
		castSaveWait()
		select {
		case <-held:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// PGStore is a Postgres-backed Store. Unlike FSStore (per-pod directory), a cast saved via
// one replica is immediately visible through any other. The zero value is unusable; use
// NewPGStore.
type PGStore struct {
	pool *pgxpool.Pool
}

// NewPGStore returns a Store backed by pool, the same pgxpool the rest of the control
// plane uses.
func NewPGStore(pool *pgxpool.Pool) *PGStore {
	return &PGStore{pool: pool}
}

// SaveCastNamed persists r under the composite "<runID>~<suffix>" key (see Store's doc for
// the addressing contract). validSuffix is shared verbatim with FSStore so a suffix is
// accepted or rejected identically regardless of the selected store.
func (s *PGStore) SaveCastNamed(ctx context.Context, runID, suffix string, r io.Reader) error {
	if err := validSuffix(suffix); err != nil {
		return err
	}
	return s.SaveCast(ctx, CastKey(runID, suffix), r)
}

// SaveCast persists the asciicast bytestream from r under cast_key = runID,
// replacing any prior cast stored under that same key (upsert), bounded by
// maxCastBytes.
func (s *PGStore) SaveCast(ctx context.Context, runID string, r io.Reader) error {
	if err := validKey(runID); err != nil {
		return err
	}
	// Admitted before the first byte is buffered, held until the row is sent.
	release, err := admitCastSave(ctx, runID, r)
	if err != nil {
		return err
	}
	defer release()
	// Read fully (bounded), not streamed: pgx sends a bytea parameter as a
	// single []byte, so a too-large cast is rejected before any INSERT.
	data, err := readCapped(contextReader{ctx, r}, maxCastBytes, castBufferStart(r))
	if err != nil {
		return fmt.Errorf("recording: read cast %q: %w", runID, err)
	}
	if len(data) > maxCastBytes {
		return fmt.Errorf("recording: cast %q exceeds %d byte limit", runID, maxCastBytes)
	}
	// Written in castWriteChunk pieces in one transaction: pgx copies a bytea parameter twice more
	// while sending it, so a whole 64 MiB payload in one statement peaked at three copies of it,
	// and a chunk's copies are a fraction. A reader still sees the old row or the whole new one.
	// A save with a guard (WithSaveGuard) asks it in the same transaction, under the run's lock.
	guard := saveGuardOf(ctx)
	rep := saveReportOf(ctx)
	var replaced SaveReport
	err = s.runTx(ctx, runID, false, func(tx pgx.Tx) error {
		if guard != nil {
			write, err := guard.Admit(ctx, tx, func(earlier bool) (bool, error) {
				if earlier {
					return beginsCastTx(ctx, tx, runID, data)
				}
				return sameCastTx(ctx, tx, runID, data)
			})
			if err != nil || !write {
				return err
			}
		}
		if rep != nil {
			replaced = replacedCastTx(ctx, tx, runID, data)
		}
		if err := writeCastTx(ctx, tx, runID, data); err != nil {
			return err
		}
		if guard != nil {
			return guard.Written(ctx, tx)
		}
		return nil
	})
	if err == nil && rep != nil {
		*rep = replaced
	}
	return err
}

// writeCastTx writes data under key in tx, replacing what was there.
func writeCastTx(ctx context.Context, tx pgx.Tx, key string, data []byte) error {
	first := data[:min(len(data), castWriteChunk)]
	_, err := tx.Exec(ctx, `
	INSERT INTO recordings (cast_key, payload, size_bytes, tail, stat_updated_at)
	VALUES ($1, $2, $3, $4, now())
	ON CONFLICT (cast_key) DO UPDATE
		SET payload = EXCLUDED.payload, size_bytes = EXCLUDED.size_bytes, tail = EXCLUDED.tail,
		    stat_updated_at = now(), updated_at = now()`,
		key, first, len(data), data[max(len(data)-castTailKept, 0):],
	)
	if err != nil {
		return fmt.Errorf("recording: save cast %q: %w", key, err)
	}
	for rest := data[len(first):]; len(rest) > 0; rest = rest[min(len(rest), castWriteChunk):] {
		if _, err := tx.Exec(ctx, `UPDATE recordings SET payload = payload || $2 WHERE cast_key = $1`,
			key, rest[:min(len(rest), castWriteChunk)]); err != nil {
			return fmt.Errorf("recording: save cast %q: %w", key, err)
		}
	}
	return nil
}

// sameCastTx reports, in tx, whether key holds exactly data.
func sameCastTx(ctx context.Context, tx pgx.Tx, key string, data []byte) (bool, error) {
	sum := sha256.Sum256(data)
	var same bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recordings
		WHERE cast_key = $1 AND octet_length(payload) = $2 AND sha256(payload) = $3)`, key, len(data), sum[:]).Scan(&same)
	if err != nil {
		return false, fmt.Errorf("recording: compare cast %q: %w", key, err)
	}
	return same, nil
}

// beginsCastTx reports, in tx, whether key's bytes begin with data, less its interim marker (interimLen).
func beginsCastTx(ctx context.Context, tx pgx.Tx, key string, data []byte) (bool, error) {
	data = data[:interimLen(data[max(len(data)-LogCutMarkerMax, 0):], int64(len(data)))]
	sum := sha256.Sum256(data)
	var begins bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recordings
		WHERE cast_key = $1 AND octet_length(payload) >= $2::int AND sha256(substring(payload FROM 1 FOR $2::int)) = $3)`,
		key, len(data), sum[:]).Scan(&begins)
	if err != nil {
		return false, fmt.Errorf("recording: compare cast %q: %w", key, err)
	}
	return begins, nil
}

// replacedCastTx is, in tx, what writing data under key replaces (SaveReport): nothing when key holds no cast or holds
// exactly data. Its reads fail no save, since the save never read the row before: each runs under its own savepoint
// (underSavepoint), so a failed one is undone and tx goes on. A length it could not read is not reported; bytes it could
// not compare are reported replaced, since they cannot be shown to be the same. The length read locks the row, and its
// savepoint is released before the compare, so the lock holds to the end of tx whatever the compare does: a sweep
// cannot delete the row before the write. The bytes are compared only when the lengths are equal.
func replacedCastTx(ctx context.Context, tx pgx.Tx, key string, data []byte) SaveReport {
	var prev int64
	if !underSavepoint(ctx, tx, func(sp pgx.Tx) error {
		return sp.QueryRow(ctx, `SELECT octet_length(payload) FROM recordings WHERE cast_key = $1 FOR UPDATE`, key).Scan(&prev)
	}) {
		return SaveReport{} // no row: nothing stored; any other error: unknown
	}
	if prev == int64(len(data)) {
		var same bool
		if underSavepoint(ctx, tx, func(sp pgx.Tx) (err error) {
			same, err = compareCast(ctx, sp, key, data)
			return err
		}) && same {
			return SaveReport{}
		}
	}
	return SaveReport{Replaced: true, PrevBytes: prev, Bytes: int64(len(data))}
}

// compareCast is replacedCastTx's compare; a variable so a test can fail it.
var compareCast = sameCastTx

// underSavepoint runs fn under a savepoint of tx and reports whether fn succeeded and the savepoint was released, which
// keeps what fn locked locked to the end of tx. When fn fails, tx is rolled back to the savepoint and goes on.
func underSavepoint(ctx context.Context, tx pgx.Tx, fn func(pgx.Tx) error) bool {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return false
	}
	if err := fn(sp); err != nil {
		_ = sp.Rollback(ctx)
		return false
	}
	return sp.Commit(ctx) == nil
}

// OpenCast returns a ReadCloser over the stored bytes for key (either a bare
// runID or a "<runID>~<suffix>" composite). Returns ErrNotFound when absent, and ErrReadBusy when
// castReadSlots casts are already open.
func (s *PGStore) OpenCast(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := validKey(key); err != nil {
		return nil, err
	}
	release, err := admitCastRead(ctx)
	if err != nil {
		return nil, err
	}
	var payload []byte
	err = s.runTx(ctx, key, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx,
			`SELECT payload FROM recordings WHERE cast_key = $1`, key,
		).Scan(&payload)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		release()
		return nil, ErrNotFound
	}
	if err != nil {
		release()
		return nil, fmt.Errorf("recording: open cast %q: %w", key, err)
	}
	return &heldCast{Reader: bytes.NewReader(payload), release: sync.OnceFunc(release)}, nil
}

type continuingReplayKey struct{}

// continuingReplay marks ctx as belonging to a joined replay that already read its first part.
func continuingReplay(ctx context.Context) context.Context {
	return context.WithValue(ctx, continuingReplayKey{}, true)
}

// admitCastRead takes a read slot: at once or not at all for a new open, and by waiting for a part of a
// replay under way.
func admitCastRead(ctx context.Context) (func(), error) {
	if cont, _ := ctx.Value(continuingReplayKey{}).(bool); cont {
		return readSlots.take(ctx)
	}
	release, ok := readSlots.tryTake()
	if !ok {
		return nil, ErrReadBusy
	}
	return release, nil
}

// heldCast is an opened cast that holds a read slot until it is closed; closing also drops the bytes, so
// a caller that keeps the reader does not keep the payload after its slot is gone.
type heldCast struct {
	*bytes.Reader
	release func()
}

func (c *heldCast) Close() error {
	c.Reader = bytes.NewReader(nil)
	c.release()
	return nil
}

// castTailKept is how many of a cast's last bytes SaveCast stores beside it, so StatAndTail reads a
// tail up to this long without detoasting the payload; a longer tail is computed from the payload.
const castTailKept = 8 << 10

// StatAndTail reports the cast's byte size and its last tailBytes, computed and sliced
// server-side so a caller wanting only a size and duration never pulls the whole payload
// across the wire. tailBytes is clamped to size when the cast is smaller. A row whose stored
// size and tail were not written with its current payload (stat_updated_at differs from updated_at:
// a binary from before those columns saved it) is read from its payload.
func (s *PGStore) StatAndTail(ctx context.Context, key string, tailBytes int64) (int64, []byte, error) {
	if err := validKey(key); err != nil {
		return 0, nil, err
	}
	var size int64
	var tail []byte
	err := s.runTx(ctx, key, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
		SELECT CASE WHEN fresh THEN size_bytes ELSE octet_length(payload) END,
		       CASE WHEN fresh AND ($2::int <= $3::int OR size_bytes <= $3::int)
		            THEN substring(tail from greatest(octet_length(tail) - $2::int + 1, 1)::int for $2::int)
		            ELSE substring(payload from greatest(octet_length(payload) - $2::int + 1, 1)::int for $2::int)
		       END
		FROM (SELECT payload, size_bytes, tail, stat_updated_at = updated_at AS fresh
		      FROM recordings WHERE cast_key = $1) r`,
			key, tailBytes, castTailKept,
		).Scan(&size, &tail)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, ErrNotFound
	}
	if err != nil {
		return 0, nil, fmt.Errorf("recording: stat cast %q: %w", key, err)
	}
	return size, tail, nil
}

// castHeadProbe is the head statHeadTail slices first; a cast header is one short JSON line, so this is almost
// always all of it, and a TOAST prefix slice reads no more of the payload.
const castHeadProbe = 4 << 10

// maxJoinHeaderBytes bounds the header line StatJoined reads from a part, newline included. A cast header is one
// short JSON line; a part with none inside this bound has no header the list compares, so a recording list never
// reads a whole body to find one. Replay's own join (joinedHeader) keeps its larger bound.
const maxJoinHeaderBytes = 64 << 10

// statHeadTail is StatAndTail plus the cast's header line, read in one statement, so all three come from one row
// version. The header ends at its newline: inside the probe when it fits, otherwise searched in the payload's first
// maxJoinHeaderBytes+1 bytes, never further; a header longer than maxJoinHeaderBytes comes back nil.
func (s *PGStore) statHeadTail(ctx context.Context, key string, tailBytes int64) (int64, []byte, []byte, error) {
	if err := validKey(key); err != nil {
		return 0, nil, nil, err
	}
	var size int64
	var header, tail []byte
	err := s.runTx(ctx, key, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `
		SELECT CASE WHEN fresh THEN size_bytes ELSE octet_length(payload) END,
		       CASE WHEN fresh AND ($2::int <= $3::int OR size_bytes <= $3::int)
		            THEN substring(tail from greatest(octet_length(tail) - $2::int + 1, 1)::int for $2::int)
		            ELSE substring(payload from greatest(octet_length(payload) - $2::int + 1, 1)::int for $2::int)
		       END,
		       CASE WHEN position('\x0a'::bytea in probe) > 0
		            THEN substring(probe from 1 for position('\x0a'::bytea in probe))
		            ELSE substring(substring(payload from 1 for $4::int + 1) from 1 for coalesce(
		                     nullif(position('\x0a'::bytea in substring(payload from 1 for $4::int + 1)), 0),
		                     $4::int + 1))
		       END
		FROM (SELECT payload, size_bytes, tail, stat_updated_at = updated_at AS fresh,
		             substring(payload from 1 for $5::int) AS probe
		      FROM recordings WHERE cast_key = $1) r`,
			key, tailBytes, castTailKept, maxJoinHeaderBytes, castHeadProbe,
		).Scan(&size, &tail, &header)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil, nil, ErrNotFound
	}
	if err != nil {
		return 0, nil, nil, fmt.Errorf("recording: stat cast %q: %w", key, err)
	}
	if len(header) > maxJoinHeaderBytes {
		header = nil // longer than the list compares: part 1 counts alone
	}
	return size, header, tail, nil
}

// Sweep deletes every cast row last written more than olderThan ago, returning how many
// rows it removed. Measured on updated_at, not created_at, so a re-saved cast is never
// swept from under an in-progress session. Deliberately not part of the Store interface —
// retention is a storage-backend concern, reached via the unexported recordingSweepable
// interface instead.
func (s *PGStore) Sweep(olderThan time.Duration) (int, error) {
	// Bounded: the caller runs this synchronously on the sweep loop, so an unbounded DELETE
	// would stall shutdown. Timing out just skips a sweep; the next tick retries.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	tag, err := s.pool.Exec(ctx,
		`DELETE FROM recordings WHERE updated_at < now() - $1::interval`,
		olderThan.String(),
	)
	if err != nil {
		return 0, fmt.Errorf("recording: sweep: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

var _ RunDeleter = (*PGStore)(nil)

// DeleteRun durably fences the run and removes its bare and suffixed casts in
// one transaction. Absent casts are not an error.
func (s *PGStore) DeleteRun(ctx context.Context, key string) (int, error) {
	if err := validKey(key); err != nil {
		return 0, err
	}
	var removed int
	err := s.runTx(ctx, key, true, func(tx pgx.Tx) error {
		run := key
		if _, err := tx.Exec(ctx, `INSERT INTO recording_erasures (run_id) VALUES ($1) ON CONFLICT DO NOTHING`, run); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx,
			`DELETE FROM recordings WHERE cast_key = $1 OR starts_with(cast_key, $1 || $2)`, run, castSep)
		removed = int(tag.RowsAffected())
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("recording: delete run %q: %w", key, err)
	}
	return removed, nil
}

func init() {
	Register("pg", func(d Deps) (Store, error) {
		if d.Pool == nil {
			// wardynd always has a pool by store-selection time, so nil here is a wiring bug — fail loud.
			return nil, errors.New("recording: pg store requires a pool (Deps.Pool is nil)")
		}
		return NewPGStore(d.Pool), nil
	})
}
