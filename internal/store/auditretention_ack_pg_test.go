// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A retention drop whose COMMIT answer is lost is answered from the anchor its own transaction wrote, and only
// when the anchor names this partition, digest and actor. Otherwise the outcome stays unknown, and the drop is
// never sent again. Guarded by WARDYN_TEST_PG through newRetChain.
func TestPG_RetentionDrop_LostCommitAnswer(t *testing.T) {
	const partition, actor = "audit_events_legacy", "ops@example.com"
	lost := errors.New("connection reset by peer")
	// rollBack loses the answer of a commit that never happened.
	rollBack := func(ctx context.Context, tx pgx.Tx) error { _ = tx.Rollback(ctx); return lost }
	anchors := func(t *testing.T, c *retChain) int {
		t.Helper()
		return scalar[int](t, c.pool, `SELECT count(*)::int FROM audit_chain_anchors WHERE partition_name = $1`, partition)
	}

	t.Run("committed, answer lost", func(t *testing.T) {
		c := newRetChain(t)
		digest := c.digest(t, partition)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		defer store.SetAuditCallCommit(func(ctx context.Context, tx pgx.Tx) error {
			if err := tx.Commit(ctx); err != nil {
				return err
			}
			cancel() // the caller's context ends after the COMMIT was sent: the re-read must not ride it
			return lost
		})()

		d, err := store.NewPG(c.pool).DropAuditPartition(ctx, partition, digest, actor, types.ActorHuman)
		if err != nil {
			t.Fatalf("drop = %v, want the receipt of the drop that committed", err)
		}
		eventSeq := scalar[int64](t, c.pool, `SELECT event_seq FROM audit_chain_anchors WHERE partition_name = $1`, partition)
		if d.Partition != partition || d.Rows != 5 || d.Digest != digest || d.EventSeq != eventSeq {
			t.Errorf("drop = %+v, want %s, 5 rows, digest %s, event seq %d", d, partition, digest, eventSeq)
		}
		if c.hasPartition(t, partition) {
			t.Error("the partition is still listed")
		}
		if n := anchors(t, c); n != 1 {
			t.Errorf("%d anchors name the partition, want one: the drop is never repeated", n)
		}
		if n := scalar[int](t, c.pool, `SELECT count(*)::int FROM audit_events WHERE action = 'audit.retention.partition_dropped' AND target = $1`, partition); n != 1 {
			t.Errorf("%d partition_dropped rows target it, want one", n)
		}
	})

	t.Run("not committed, answer lost", func(t *testing.T) {
		c := newRetChain(t)
		defer store.SetAuditCallCommit(rollBack)()

		_, err := store.NewPG(c.pool).DropAuditPartition(context.Background(), partition, c.digest(t, partition), actor, types.ActorHuman)
		if err == nil {
			t.Fatal("drop = nil, want the outcome left unknown")
		}
		if errors.As(err, new(*store.AuditRetentionRefused)) || errors.Is(err, store.ErrNotFound) {
			t.Errorf("drop = %v, want neither a refusal nor not found, so the API keeps its unknown answer", err)
		}
		if !c.hasPartition(t, partition) || anchors(t, c) != 0 {
			t.Errorf("partition listed %t, anchors %d, want it listed and no anchor", c.hasPartition(t, partition), anchors(t, c))
		}
	})

	// Each planted anchor differs from the caller's drop in one field only: the first has the chain's own digest
	// and another actor, the second has this actor and another digest. Neither establishes this caller's drop,
	// so dropping either filter of the receipt read alone lets one of them answer, and the drop reports success.
	t.Run("another actor's anchor, and this actor's with another digest", func(t *testing.T) {
		c := newRetChain(t)
		digest := c.digest(t, partition)
		c.exec(t, `INSERT INTO audit_chain_anchors (kind, partition_name, row_count, digest, actor) VALUES ('drop', $1, 5, $2, 'other@example.com')`, partition, digest)
		c.exec(t, `INSERT INTO audit_chain_anchors (kind, partition_name, row_count, digest, actor) VALUES ('drop', $1, 5, 'deadbeef', $2)`, partition, actor)
		defer store.SetAuditCallCommit(rollBack)()

		if _, err := store.NewPG(c.pool).DropAuditPartition(context.Background(), partition, digest, actor, types.ActorHuman); err == nil {
			t.Fatal("drop = nil, want an anchor by someone else, or of another digest, not to establish this caller's drop")
		}
		if !c.hasPartition(t, partition) {
			t.Error("the partition is gone")
		}
	})
}
