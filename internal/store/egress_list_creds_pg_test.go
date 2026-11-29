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
	action := "governance.list_source.credential_retire." + uuid.NewString()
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

	free := staged()
	if err := retire(free.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.GetEgressListCredentialForUpdateQ(ctx, pool, free.ID); got.State != types.ListCredentialRetired || got.RetiredAt == nil {
		t.Fatalf("an unnamed staged version after the sweep = %+v, want retired with retired_at", got)
	}
	if n := auditRows(); n != 1 {
		t.Fatalf("a retirement left %d audit rows, want one", n)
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
