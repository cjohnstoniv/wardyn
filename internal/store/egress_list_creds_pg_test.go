// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_RetireUnheldStagedListCredential: the sweep reads the pending changes, a change naming a staged version is
// proposed, and then the sweep retires that version. The retirement finds the change itself, leaves the version
// staged and writes no audit row; a staged version no pending change names is retired with its row, and a version
// not staged is ErrNotFound.
func TestPG_RetireUnheldStagedListCredential(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	staged := func() types.EgressListCredential {
		c, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE egress_list_credentials SET state = 'staged' WHERE id = $1`, c.ID); err != nil {
			t.Fatal(err)
		}
		return c
	}
	action := "governance.list_source_credential.retire." + uuid.NewString()
	auditRows := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = $1`, action).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	retire := func(id uuid.UUID) error {
		ev := types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: "wardynd", Action: action, Outcome: "success"}
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{})
		if err != nil {
			t.Fatal(err)
		}
		if err := store.RetireUnheldStagedListCredentialQ(ctx, tx, id, &ev); err != nil {
			_ = tx.Rollback(ctx)
			return err
		}
		return tx.Commit(ctx)
	}
	state := func(id uuid.UUID) string {
		got, err := store.GetEgressListCredentialForUpdateQ(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.State
	}

	held := staged()
	if pending, err := st.ListGovernanceChanges(ctx, types.GovernanceChangePending); err != nil || len(pending) != 0 {
		t.Fatalf("the sweep's read of the pending changes = %d, %v; want none yet", len(pending), err)
	}
	ch := newChange(uuid.NewString())
	ch.TargetKind, ch.Op, ch.TargetKey = types.GovernanceTargetEgressListSource, "put", "ado-src"
	payload, _ := json.Marshal(map[string]any{"name": "ado-src", "body": map[string]any{"kind": "azure_devops", "credential_id": held.ID}})
	ch.Payload = payload
	if _, _, err := st.ProposeGovernanceChange(ctx, ch, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := retire(held.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retiring a version a pending change names = %v, want ErrNotFound", err)
	}
	if got := state(held.ID); got != types.ListCredentialStaged {
		t.Fatalf("a version a pending change names is %q, want staged", got)
	}
	if n := auditRows(); n != 0 {
		t.Fatalf("a refused retirement left %d audit rows, want none", n)
	}

	// The same change past its deadline, still stored pending, no longer holds the version.
	if _, err := pool.Exec(ctx, `UPDATE governance_changes SET expires_at = now() - interval '1 second' WHERE target_key = 'ado-src' AND state = 'pending'`); err != nil {
		t.Fatal(err)
	}
	if err := retire(held.ID); err != nil {
		t.Fatalf("retiring a version whose only pending change is past its deadline = %v, want retired", err)
	}
	if got := state(held.ID); got != types.ListCredentialRetired {
		t.Fatalf("a version whose only pending change is past its deadline is %q, want retired", got)
	}
	if n := auditRows(); n != 1 {
		t.Fatalf("that retirement left %d audit rows, want one", n)
	}

	free := staged()
	if err := retire(free.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetEgressListCredentialForUpdateQ(ctx, pool, free.ID); got.State != types.ListCredentialRetired || got.RetiredAt == nil {
		t.Fatalf("an unnamed staged version after the sweep = %+v, want retired with retired_at", got)
	}
	if n := auditRows(); n != 2 {
		t.Fatalf("a second retirement left %d audit rows in all, want two", n)
	}
	writing, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
	if err != nil {
		t.Fatal(err)
	}
	if err := retire(writing.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("retiring a writing version = %v, want ErrNotFound", err)
	}
	if err := store.RetireUnheldStagedListCredentialQ(ctx, pool, free.ID, nil); err == nil {
		t.Fatal("a retirement on a pool (not a transaction) must be refused")
	}
}

// TestPG_ListCredentialProposalAndRetireOverlap: a proposal and the sweep's retirement of the version it names, each
// inside the other's open transaction. A proposal made while the retirement is uncommitted waits for it and is then
// refused; a retirement made while a proposal's transaction holds the version waits for it and then finds the
// change, leaving the version staged. A version neither staged nor active cannot be proposed at all.
func TestPG_ListCredentialProposalAndRetireOverlap(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	st := store.NewPG(pool)
	cred := func(state string) types.EgressListCredential {
		c, err := store.InsertEgressListCredentialQ(ctx, pool, credentialFixture("ado-src"))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE egress_list_credentials SET state = $2 WHERE id = $1`, c.ID, state); err != nil {
			t.Fatal(err)
		}
		return c
	}
	change := func(credID uuid.UUID) types.GovernanceChange {
		ch := newChange(uuid.NewString())
		ch.TargetKind, ch.Op = types.GovernanceTargetEgressListSource, "put"
		payload, _ := json.Marshal(map[string]any{"name": ch.TargetKey, "body": map[string]any{"kind": "azure_devops", "credential_id": credID}})
		ch.Payload = payload
		return ch
	}
	state := func(id uuid.UUID) string {
		got, err := store.GetEgressListCredentialForUpdateQ(ctx, pool, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.State
	}

	for _, s := range []string{types.ListCredentialWriting, types.ListCredentialRetired} {
		if _, _, err := st.ProposeGovernanceChange(ctx, change(cred(s).ID), time.Hour); !errors.Is(err, store.ErrListCredentialNotLive) {
			t.Fatalf("proposing a %s version = %v, want ErrListCredentialNotLive", s, err)
		}
	}
	if _, _, err := st.ProposeGovernanceChange(ctx, change(uuid.New()), time.Hour); !errors.Is(err, store.ErrListCredentialNotLive) {
		t.Fatalf("proposing a version that does not exist = %v, want ErrListCredentialNotLive", err)
	}
	for _, s := range []string{types.ListCredentialStaged, types.ListCredentialActive} {
		if _, _, err := st.ProposeGovernanceChange(ctx, change(cred(s).ID), time.Hour); err != nil {
			t.Fatalf("proposing a %s version = %v", s, err)
		}
	}

	// The held transactions below sit on a pool of their own: this goroutine then polls through pool
	// (WARDYN_TEST_POOL_GUARD).
	holdPool, err := pgxpool.New(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer holdPool.Close()

	// The retirement is uncommitted when the proposal runs.
	gone := cred(types.ListCredentialStaged)
	rtx, err := holdPool.BeginTx(ctx, pgx.TxOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rtx.Rollback(ctx) }()
	if err := store.RetireUnheldStagedListCredentialQ(ctx, rtx, gone.ID, nil); err != nil {
		t.Fatal(err)
	}
	proposed := make(chan error, 1)
	goneChange := change(gone.ID)
	go func() {
		_, _, err := st.ProposeGovernanceChange(ctx, goneChange, time.Hour)
		proposed <- err
	}()
	waitLockWaiters(ctx, t, pool, "", 1, proposed)
	if err := rtx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-proposed; !errors.Is(err, store.ErrListCredentialNotLive) {
		t.Fatalf("a proposal that waited on the version's retirement = %v, want ErrListCredentialNotLive", err)
	}
	if got, err := st.ListGovernanceChanges(ctx, types.GovernanceChangePending); err != nil {
		t.Fatal(err)
	} else {
		for _, ch := range got {
			if ch.TargetKey == goneChange.TargetKey {
				t.Fatalf("a refused proposal left pending change %s naming a retired version", ch.ID)
			}
		}
	}

	// The proposal's transaction holds the version, and its change becomes pending when it commits.
	held := cred(types.ListCredentialStaged)
	heldChange, _, err := st.ProposeGovernanceChange(ctx, change(held.ID), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE governance_changes SET state = 'expired', decided_at = now() WHERE id = $1`, heldChange.ID); err != nil {
		t.Fatal(err)
	}
	ptx, err := holdPool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ptx.Rollback(ctx) }()
	if _, err := ptx.Exec(ctx, `SELECT 1 FROM egress_list_credentials WHERE id = $1 FOR SHARE`, held.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := ptx.Exec(ctx, `UPDATE governance_changes SET state = 'pending', decided_at = NULL WHERE id = $1`, heldChange.ID); err != nil {
		t.Fatal(err)
	}
	retired := make(chan error, 1)
	go func() {
		tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
		if err != nil {
			retired <- err
			return
		}
		if err := store.RetireUnheldStagedListCredentialQ(ctx, tx, held.ID, nil); err != nil {
			_ = tx.Rollback(ctx)
			retired <- err
			return
		}
		retired <- tx.Commit(ctx)
	}()
	waitLockWaiters(ctx, t, pool, "", 1, retired)
	if err := ptx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-retired; !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("a retirement that waited on a proposal naming the version = %v, want ErrNotFound", err)
	}
	if got := state(held.ID); got != types.ListCredentialStaged {
		t.Fatalf("a version a change committed while the sweep waited names is %q, want staged", got)
	}
}
