// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

type memRecordingOutput struct {
	requested, completed int64
	token                uuid.UUID
	claimedAt            time.Time
	erased               bool
}

func (m *memRunOutputs) recordingEligible(ctx context.Context, id uuid.UUID, retention time.Duration) bool {
	run, err := m.Store.GetRun(ctx, id)
	if err != nil || run.Interactive || retention > 0 && run.EndedAt != nil && time.Since(*run.EndedAt) > retention {
		return false
	}
	r, found := m.rows[id]
	return !found || r.CapturedAt == nil || r.Source == recordingOutputSource || r.Source == "stdout" && (r.CaptureGap || r.Incomplete)
}

func (m *memRunOutputs) recordingFence(id uuid.UUID) error {
	if m.erased[id] {
		return store.ErrRunOutputErased
	}
	if m.recording[id].erased {
		return store.ErrRecordingOutputErased
	}
	return nil
}

func (m *memRunOutputs) QueueRecordingRunOutput(ctx context.Context, id uuid.UUID, retention, retryAfter time.Duration, newRecording bool) error {
	if d := m.queueDelay; d > 0 { // a slow store: the write waits, and gives up with its context
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.recordingFence(id); err != nil {
		return err
	}
	if !m.recordingEligible(ctx, id, retention) {
		return nil
	}
	if r, found := m.rows[id]; !newRecording && found && r.Source == recordingOutputSource && r.CapturedAt != nil && !r.CaptureGap {
		return nil
	}
	p, found := m.recording[id]
	if !found || newRecording || p.requested == p.completed && time.Since(p.claimedAt) > retryAfter {
		p.requested++
		m.recording[id] = p
	}
	return nil
}

func (m *memRunOutputs) ClaimRecordingRunOutput(ctx context.Context, id uuid.UUID, retention, staleAfter time.Duration) (store.RecordingOutputClaim, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	claim := store.RecordingOutputClaim{RunID: id, Token: uuid.New()}
	if err := m.recordingFence(id); err != nil {
		return claim, false, err
	}
	p := m.recording[id]
	if !m.recordingEligible(ctx, id, retention) {
		p.completed, p.token = p.requested, uuid.Nil
		m.recording[id] = p
		return claim, false, nil
	}
	run, err := m.Store.GetRun(ctx, id)
	if err != nil || !run.State.IsTerminal() || p.requested == p.completed || p.token != uuid.Nil && time.Since(p.claimedAt) < staleAfter {
		return claim, false, err
	}
	p.token, p.claimedAt, claim.Generation = claim.Token, time.Now(), p.requested
	m.recording[id] = p
	return claim, true, nil
}

// SaveRecordingRunOutput keeps PG's rules without a chunk table: recordingUncovered answers a row with bytes as the
// coverage check does, recordingGapChunks stands for the run's ordinary live chunks (stored, then gone, in place of a
// row without bytes, only over a pending row or none), a row without bytes never replaces a stdout gap with some, and
// incomplete direct stdout gives way only to a recording row of its mask scope that continues it and holds more (a
// fill, kept in fills as PG keeps fills_stdout, carried to a recording row that replaces it).
func (m *memRunOutputs) SaveRecordingRunOutput(ctx context.Context, claim store.RecordingOutputClaim, o store.RunOutput, retention time.Duration, _ string, _ int) (store.RecordingSaved, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.recordingFence(claim.RunID); err != nil {
		return store.RecordingSavedNone, err
	}
	if m.failSave > 0 {
		m.failSave--
		return store.RecordingSavedNone, errors.New("postgres is down")
	}
	p := m.recording[claim.RunID]
	if p.token != claim.Token {
		return store.RecordingSavedNone, nil
	}
	empty := o.CaptureGap || len(o.Output) == 0
	if m.recordingUncovered && !empty {
		return store.RecordingSavedNone, store.ErrRecordingOutputUncovered // rolled back: the claim is still held
	}
	eligible := m.recordingEligible(ctx, claim.RunID, retention)
	p.token = uuid.Nil
	if eligible && p.requested != claim.Generation {
		m.recording[claim.RunID] = p
		return store.RecordingSavedNone, nil
	}
	p.completed = p.requested
	m.recording[claim.RunID] = p
	if !eligible {
		return store.RecordingSavedNone, nil
	}
	prior, found := m.rows[claim.RunID]
	final := found && prior.CapturedAt != nil
	now := time.Now()
	if empty && m.recordingGapChunks != nil {
		if final {
			return store.RecordingSavedNone, nil // the chunks' row is a capture gap: never over a final row
		}
		m.rows[claim.RunID] = store.RunOutput{RunID: claim.RunID, Output: m.recordingGapChunks, Source: "stdout",
			CaptureGap: true, Incomplete: true, CapturedAt: &now, ClaimedAt: now}
		m.recordingGapChunks = nil
		m.saves[claim.RunID]++
		return store.RecordingSavedChunks, nil
	}
	if o.CaptureGap && final || empty && final && prior.Source == "stdout" && prior.CaptureGap && len(prior.Output) != 0 {
		return store.RecordingSavedNone, nil
	}
	if sum := sha256.Sum256(prior.Output); final && prior.Source == "stdout" && !prior.CaptureGap && (prior.Truncated ||
		prior.MaskScope != o.MaskScope || !bytes.Equal(o.Continues, sum[:]) ||
		!o.Truncated && (len(o.Output) <= len(prior.Output) || !bytes.HasPrefix(o.Output, prior.Output))) {
		return store.RecordingSavedNone, nil // incomplete direct stdout gives way only to a recording that continues it
	}
	m.fills[claim.RunID] = !o.CaptureGap && final && (prior.Source == "stdout" && !prior.CaptureGap || prior.Source == recordingOutputSource && m.fills[claim.RunID])
	o.Output = append([]byte{}, o.Output...)
	o.CapturedAt, o.ClaimedAt, o.Incomplete = &now, now, true
	m.rows[claim.RunID] = o
	m.saves[claim.RunID]++
	return store.RecordingSavedRow, nil
}

func (m *memRunOutputs) ListPendingRecordingRunOutputs(ctx context.Context, staleAfter time.Duration, limit int) ([]uuid.UUID, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var ids []uuid.UUID
	for id, p := range m.recording {
		if p.erased || p.requested == p.completed || p.token != uuid.Nil && time.Since(p.claimedAt) < staleAfter || len(ids) >= limit {
			continue
		}
		if run, err := m.Store.GetRun(ctx, id); err == nil && run.State.IsTerminal() {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (m *memRunOutputs) EraseRecordingRunOutputs(_ context.Context, ids []uuid.UUID) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, id := range ids {
		p := m.recording[id]
		p.erased, p.completed, p.token = true, p.requested, uuid.Nil
		m.recording[id] = p
		if r, found := m.rows[id]; found && r.Source == recordingOutputSource {
			delete(m.rows, id)
			delete(m.fills, id)
			n++
		}
	}
	return n, nil
}

var _ store.RunOutputStore = (*memRunOutputs)(nil)
