// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package approval_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sealKeys is an audit.SealKeys over a map; erase destroys a person's keys.
type sealKeys struct {
	keys map[string]map[uuid.UUID][]byte
}

func (k *sealKeys) Current(_ context.Context, owner, _ string) (uuid.UUID, []byte, error) {
	for h, key := range k.keys[owner] {
		if key != nil {
			return h, bytes.Clone(key), nil
		}
	}
	h, key := uuid.New(), make([]byte, 32)
	_, _ = rand.Read(key)
	if k.keys[owner] == nil {
		k.keys[owner] = map[uuid.UUID][]byte{}
	}
	k.keys[owner][h] = key
	return h, bytes.Clone(key), nil // the sealer clears the key it is given
}

func (k *sealKeys) Key(_ context.Context, _ string, handle uuid.UUID) ([]byte, error) {
	for _, gens := range k.keys {
		if key, ok := gens[handle]; ok && key != nil {
			return bytes.Clone(key), nil
		}
	}
	return nil, audit.ErrKeyErased
}

// sealDir is an audit.SubjectDirectory of people with identity rows and their erasures.
type sealDir struct {
	ids    map[string]string
	erased map[string]time.Time
}

func (d *sealDir) AuditSubjectFor(_ context.Context, p string) (string, bool, error) {
	id, ok := d.ids[p]
	return id, ok, nil
}

func (d *sealDir) AuditPrincipalOf(_ context.Context, id string) (string, bool, error) {
	for p, i := range d.ids {
		if i == id {
			return p, true, nil
		}
	}
	return "", false, nil
}

func (d *sealDir) AuditKeyDestroyedAt(_ context.Context, p string) (time.Time, bool, error) {
	at, ok := d.erased[p]
	return at, ok, nil
}

func (d *sealDir) AuditSubjectEras(context.Context, string) ([]audit.SubjectEra, error) {
	return nil, nil
}

func (d *sealDir) AuditSubjectReleased(context.Context, string, time.Time) (string, bool, error) {
	return "", false, nil
}

// A person's Close puts them in the actor column, so a full seal stores their subject, not their name, and an
// erasure leaves the row naming nobody; the reason they typed is sealed and erased with them. The automated close stays the system actor, which the seal leaves alone.
func TestCloseStaleActorIsSealedAndErased(t *testing.T) {
	ctx := context.Background()
	const person, typed = "owner@example.com", "asked Sam, not needed"
	keys, dir := &sealKeys{keys: map[string]map[uuid.UUID][]byte{}}, &sealDir{ids: map[string]string{person: uuid.NewString()}, erased: map[string]time.Time{}}
	pending := make([]byte, 32)
	_, _ = rand.Read(pending)
	s := &audit.Sealer{Keys: keys, Pending: func() []byte { return pending }, Subjects: dir, SealActor: true}

	row := types.ApprovalRequest{ID: uuid.New(), RunID: uuid.New(), Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled,
		DecidedBy: "system", Reason: "policy_changed", PolicyGeneration: 1, PolicyDigest: "d1"}
	st := &staleCloserStore{fakeStore: &fakeStore{}, closed: row}
	if _, err := approval.CloseStale(ctx, st, row.ID, types.ActorHuman, person, typed); err != nil || len(st.audit) != 1 {
		t.Fatalf("close: %v, %d rows; want one row", err, len(st.audit))
	}
	sealed, waits, err := s.Seal(ctx, st.audit[0])
	if err != nil || waits {
		t.Fatalf("Seal = waits %v, %v", waits, err)
	}
	if want := audit.SubjectActorPrefix + dir.ids[person]; sealed.Actor != want || strings.Contains(string(sealed.Data), person) || strings.Contains(string(sealed.Data), typed) {
		t.Fatalf("stored actor %q, data %s; want %q, and neither the person nor their reason in the data", sealed.Actor, sealed.Data, want)
	}
	if back, err := s.Unseal(ctx, []types.AuditEvent{sealed}); err != nil || back[0].Actor != person || !strings.Contains(string(back[0].Data), typed) {
		t.Fatalf("read before the erasure = %+v, %v; want %q and %q", back, err, person, typed)
	}
	for h := range keys.keys[person] {
		keys.keys[person][h] = nil
	}
	dir.erased[person] = sealed.Time.Add(time.Minute)
	if back, err := s.Unseal(ctx, []types.AuditEvent{sealed}); err != nil || back[0].Actor != audit.ErasedValue || strings.Contains(string(back[0].Data), typed) {
		t.Fatalf("read after the erasure = %+v, %v; want %q and no reason", back, err, audit.ErasedValue)
	}

	auto, waits, err := s.Seal(ctx, approval.PolicyCancelEvent(row))
	if err != nil || waits || auto.ActorType != types.ActorSystem || auto.Actor != "wardyn/approval-cancel" {
		t.Fatalf("automated close sealed as %s/%s (waits %v, %v); want system/wardyn/approval-cancel", auto.ActorType, auto.Actor, waits, err)
	}
}
