// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// What holds a user type id against deletion besides its subject rows: a pool use policy listing it and a
// pending change that would write it, and the lock that orders those writes against DeleteUserType.
// Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A pool use policy naming a type holds it: the delete is refused and the count says so. Once the policy is
// cleared the delete goes through and the id can be made again.
func TestPG_UserType_PoolUsePolicyHoldsTheType(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	id := seedSubjectUserType(t, st, "pool-held")
	pool := orgPool(t, st, "Held by type "+id)
	if _, err := st.PutRunnerPoolUsePolicy(ctx, pool, nil, []types.RunnerPoolSubject{
		{SubjectType: types.CapabilitySubjectGroup, Subject: "pool-users"},
		{SubjectType: types.CapabilitySubjectUserType, Subject: id},
	}, "admin"); err != nil {
		t.Fatalf("put use policy: %v", err)
	}
	if n, err := st.UserTypeReferences(ctx, id); err != nil || n != 1 {
		t.Fatalf("references = %d, %v; want the use policy counted once", n, err)
	}
	if err := st.DeleteUserType(ctx, id); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("delete while a use policy names it = %v, want ErrConflict", err)
	}
	if err := st.DeleteRunnerPoolUsePolicy(ctx, pool); err != nil {
		t.Fatalf("clear use policy: %v", err)
	}
	if err := st.DeleteUserType(ctx, id); err != nil {
		t.Fatalf("delete once the policy is gone: %v", err)
	}
	if _, err := st.CreateUserType(ctx, types.UserType{ID: id, Name: "Again " + id}); err != nil {
		t.Fatalf("recreate a released id: %v", err)
	}

	// A use policy can never be written for a type that has no row.
	ghost := "ghost-" + uuid.NewString()[:8]
	_, err := st.PutRunnerPoolUsePolicy(ctx, pool, nil, []types.RunnerPoolSubject{{SubjectType: types.CapabilitySubjectUserType, Subject: ghost}}, "admin")
	var unknown *store.ErrUserTypeSubjectUnknown
	if !errors.As(err, &unknown) || unknown.ID != ghost {
		t.Fatalf("use policy for a missing type = %v, want ErrUserTypeSubjectUnknown naming %s", err, ghost)
	}
}

// heldTypeChange is a pending change of kind whose payload names the given user types, in the shape that
// kind's proposer writes.
func heldTypeChange(kind string, unit uuid.UUID, ids ...string) types.GovernanceChange {
	var payload any
	op := "upsert"
	switch kind {
	case types.GovernanceTargetCapabilityGrant:
		payload = map[string]any{"subject_type": "user_type", "subject": ids[0], "capability": "agent", "value": "held", "effect": "allow"}
	case types.GovernanceTargetMembership:
		payload = map[string]any{"subject_type": "user_type", "subject": ids[0], "unit_id": unit, "priority": 1}
	case types.GovernanceTargetRunnerPoolUsePolicy:
		subjects := []map[string]string{{"subject_type": "group", "subject": "pool-users"}}
		for _, id := range ids {
			subjects = append(subjects, map[string]string{"subject_type": "user_type", "subject": id})
		}
		payload, op = map[string]any{"subjects": subjects}, "set"
	}
	raw, _ := json.Marshal(payload)
	return types.GovernanceChange{
		TargetKind: kind, Op: op, TargetKey: uuid.NewString(), Payload: raw, Diff: json.RawMessage(`{"changed":[]}`),
		BaseHash: `"base"`, DeploymentHash: `"dep"`, ProposedBy: "alice",
	}
}

var heldTypeKinds = []string{types.GovernanceTargetCapabilityGrant, types.GovernanceTargetMembership, types.GovernanceTargetRunnerPoolUsePolicy}

// A pending change that would write the type holds it until it is decided: the delete is refused while it
// waits, goes through once it is rejected, and the rejected change can never be applied to a type made
// again at the id.
func TestPG_UserType_PendingChangeHoldsTheType(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit := seedGovernanceUnit(t, st, "held-type-unit-"+uuid.NewString()[:8])
	for _, kind := range heldTypeKinds {
		t.Run(kind, func(t *testing.T) {
			id := seedSubjectUserType(t, st, "held")
			ch, _, err := st.ProposeGovernanceChange(ctx, heldTypeChange(kind, unit.ID, id), time.Hour)
			if err != nil {
				t.Fatalf("propose: %v", err)
			}
			if n, err := st.UserTypeReferences(ctx, id); err != nil || n != 1 {
				t.Fatalf("references = %d, %v; want the pending change counted", n, err)
			}
			if err := st.DeleteUserType(ctx, id); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("delete while a change waits = %v, want ErrConflict", err)
			}
			if _, err := st.CreateUserType(ctx, types.UserType{ID: id, Name: "Twin " + id}); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("create at a held id = %v, want ErrConflict", err)
			}
			if _, err := st.DecideGovernanceChange(ctx, ch.ID, store.GovernanceDecision{To: types.GovernanceChangeRejected, By: "bob"}, nil); err != nil {
				t.Fatalf("reject: %v", err)
			}
			if err := st.DeleteUserType(ctx, id); err != nil {
				t.Fatalf("delete once the change is rejected: %v", err)
			}
			if _, err := st.CreateUserType(ctx, types.UserType{ID: id, Name: "Again " + id}); err != nil {
				t.Fatalf("recreate: %v", err)
			}
			applied := false
			_, err = st.DecideGovernanceChange(ctx, ch.ID, store.GovernanceDecision{To: types.GovernanceChangeApplied, By: "bob"},
				func(store.Querier, types.GovernanceChange) error { applied = true; return nil })
			var notPending *store.ErrGovernanceChangeNotPending
			if !errors.As(err, &notPending) || applied {
				t.Fatalf("replaying the rejected change = %v (applied %v), want ErrGovernanceChangeNotPending and nothing run", err, applied)
			}
		})
	}

	// An expired change holds nothing.
	id := seedSubjectUserType(t, st, "lapsed")
	ch, _, err := st.ProposeGovernanceChange(ctx, heldTypeChange(types.GovernanceTargetCapabilityGrant, unit.ID, id), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE governance_changes SET expires_at = now() - interval '1 second' WHERE id = $1`, ch.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.DeleteUserType(ctx, id); err != nil {
		t.Fatalf("delete with only a lapsed change naming it: %v", err)
	}
}

// A proposal waiting on the type's lock while a delete holds it finds the type gone and stores nothing:
// it never stays pending against a missing type.
func TestPG_UserType_ProposalWaitsOnADelete(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	unit := seedGovernanceUnit(t, st, "held-type-wait")
	for _, kind := range heldTypeKinds {
		t.Run(kind, func(t *testing.T) {
			keep, gone := seedSubjectUserType(t, st, "keep"), seedSubjectUserType(t, st, "gone")
			ids := []string{gone}
			if kind == types.GovernanceTargetRunnerPoolUsePolicy {
				ids = []string{keep, gone}
			}
			// Held on a connection outside pool: waitForAdvisoryWaiter polls through pool on this goroutine (WARDYN_TEST_POOL_GUARD).
			tx, err := outsideConn(t, pool).BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(ctx) }()
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('user_types:' || $1, 0))`, gone); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.Exec(ctx, `DELETE FROM user_types WHERE id = $1`, gone); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, _, err := st.ProposeGovernanceChange(ctx, heldTypeChange(kind, unit.ID, ids...), time.Hour)
				done <- err
			}()
			waitForAdvisoryWaiter(t, st)
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var unknown *store.ErrUserTypeSubjectUnknown
			if err := <-done; !errors.As(err, &unknown) || unknown.ID != gone {
				t.Fatalf("proposal after the delete = %v, want ErrUserTypeSubjectUnknown naming %s", err, gone)
			}
			if n := pendingNaming(t, st, gone); n != 0 {
				t.Fatalf("%d pending changes name the deleted type", n)
			}
		})
	}
}

// A proposal and a delete of the same type, run together: exactly one of them wins, and no pending change
// is ever left naming a missing type.
func TestPG_UserType_ProposalAndDeleteRace(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit := seedGovernanceUnit(t, st, "held-type-race-"+uuid.NewString()[:8])
	for _, kind := range heldTypeKinds {
		for range 5 {
			id := seedSubjectUserType(t, st, "race")
			var wg sync.WaitGroup
			var proposeErr, deleteErr error
			wg.Add(2)
			go func() {
				defer wg.Done()
				_, _, proposeErr = st.ProposeGovernanceChange(ctx, heldTypeChange(kind, unit.ID, id), time.Hour)
			}()
			go func() { defer wg.Done(); deleteErr = st.DeleteUserType(ctx, id) }()
			wg.Wait()
			var unknown *store.ErrUserTypeSubjectUnknown
			switch {
			case proposeErr == nil && errors.Is(deleteErr, store.ErrConflict):
			case deleteErr == nil && errors.As(proposeErr, &unknown):
			default:
				t.Fatalf("%s: propose = %v, delete = %v; want exactly one to win", kind, proposeErr, deleteErr)
			}
			if _, err := st.GetUserType(ctx, id); errors.Is(err, store.ErrNotFound) && pendingNaming(t, st, id) != 0 {
				t.Fatalf("%s: a pending change names deleted type %s", kind, id)
			}
			if _, err := st.Pool.Exec(ctx, `DELETE FROM governance_changes WHERE proposed_by = 'alice' AND payload::text LIKE '%' || $1 || '%'`, id); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// waitForAdvisoryWaiter returns once some session is waiting on an advisory lock.
func waitForAdvisoryWaiter(t *testing.T, st store.PG) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		var n int
		if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Fatal("no session waited on the user type lock")
}

func pendingNaming(t *testing.T, st store.PG, id string) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM governance_changes WHERE state = 'pending' AND payload::text LIKE '%"' || $1 || '"%'`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A pending delete only removes a row, so it holds nothing: a held removal of a grant that names a type does
// not stop the type's delete, while the same change as an upsert does.
func TestPG_UserType_PendingDeleteHoldsNothing(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit := seedGovernanceUnit(t, st, "held-type-del-"+uuid.NewString()[:8])
	id := seedSubjectUserType(t, st, "del-held")
	removal := heldTypeChange(types.GovernanceTargetCapabilityGrant, unit.ID, id)
	removal.Op = "delete"
	if _, _, err := st.ProposeGovernanceChange(ctx, removal, time.Hour); err != nil {
		t.Fatalf("propose a removal: %v", err)
	}
	if n, err := st.UserTypeReferences(ctx, id); err != nil || n != 0 {
		t.Fatalf("references = %d, %v; want a pending removal not counted", n, err)
	}
	if err := st.DeleteUserType(ctx, id); err != nil {
		t.Fatalf("delete with only a pending removal naming it: %v", err)
	}
}

// An approval admitted before the change lapsed, whose apply runs after the hold expired and the type was
// deleted and made again at the same id, is refused as lapsed: nothing is written for the new type and the
// change ends expired.
func TestPG_UserType_ApprovalAcrossTheExpiryIsRefused(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	unit := seedGovernanceUnit(t, st, "held-type-exp-"+uuid.NewString()[:8])
	id := seedSubjectUserType(t, st, "exp")
	ch, _, err := st.ProposeGovernanceChange(ctx, heldTypeChange(types.GovernanceTargetCapabilityGrant, unit.ID, id), time.Second)
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	admitted, resume := make(chan struct{}), make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(resume) }) }
	t.Cleanup(release) // a failed test still lets the approval finish
	done := make(chan error, 1)
	go func() {
		_, err := st.DecideGovernanceChange(ctx, ch.ID, store.GovernanceDecision{To: types.GovernanceChangeApplied, By: "bob"},
			func(q store.Querier, _ types.GovernanceChange) error {
				close(admitted)
				<-resume
				_, err := store.UpsertCapabilityGrantQ(ctx, q, types.CapabilityGrant{ID: uuid.New(), SubjectType: types.CapabilitySubjectUserType,
					Subject: id, Capability: "agent", Value: "held", Effect: "allow", CreatedBy: "alice"})
				return err
			})
		done <- err
	}()
	<-admitted
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		var lapsed bool
		if err := st.Pool.QueryRow(ctx, `SELECT expires_at < now() FROM governance_changes WHERE id = $1`, ch.ID).Scan(&lapsed); err != nil {
			t.Fatal(err)
		}
		if lapsed {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the change never lapsed")
		}
	}
	if err := st.DeleteUserType(ctx, id); err != nil {
		t.Fatalf("delete once the hold lapsed: %v", err)
	}
	if _, err := st.CreateUserType(ctx, types.UserType{ID: id, Name: "Replacement " + id}); err != nil {
		t.Fatalf("make the type again: %v", err)
	}
	release()
	err = <-done
	var notPending *store.ErrGovernanceChangeNotPending
	if !errors.As(err, &notPending) || !notPending.Lapsed {
		t.Fatalf("the resumed approval = %v, want ErrGovernanceChangeNotPending with Lapsed", err)
	}
	var grants int
	if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM capability_grants WHERE subject_type = 'user_type' AND subject = $1`, id).Scan(&grants); err != nil || grants != 0 {
		t.Fatalf("grants naming the new type = %d, %v; want none", grants, err)
	}
	if got, err := st.GetGovernanceChange(ctx, ch.ID); err != nil || got.State != types.GovernanceChangeExpired {
		t.Fatalf("change after the refused apply = %+v, %v; want expired", got, err)
	}
}
