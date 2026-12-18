// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/recording"
)

func TestPGStore_FenceLockCancellation(t *testing.T) {
	pool, other := pgPool(t), pgPool(t)
	s := recording.NewPGStore(other)
	run := uuid.NewString()
	tx, err := pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if _, err := tx.Exec(t.Context(), `SELECT pg_advisory_xact_lock($1, hashtext($2))`, db.RecordingLockClass, run); err != nil {
		t.Fatal(err)
	}
	for _, action := range []string{"save", "erase", "open", "stat"} {
		t.Run(action, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 75*time.Millisecond)
			defer cancel()
			var err error
			switch action {
			case "save":
				err = s.SaveCast(ctx, run+"~part-2", strings.NewReader("late"))
			case "erase":
				_, err = s.DeleteRun(ctx, run)
			case "open":
				_, err = s.OpenCast(ctx, run)
			case "stat":
				_, _, err = s.StatAndTail(ctx, run, 32)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancelled %s = %v", action, err)
			}
			if action == "save" && (!errors.Is(err, recording.ErrRunLock) || errors.Is(err, recording.ErrRunLockDatabase)) {
				t.Fatalf("a save that waited on the held lock = %v, want the lock's wait named, not the database", err)
			}
		})
	}
	if err := s.SaveCast(t.Context(), uuid.NewString(), strings.NewReader("distinct")); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveCast(t.Context(), run, strings.NewReader("after cancellation")); err != nil {
		t.Fatal(err)
	}
}

func TestPGStore_FenceSurvivesSweepAndRecreatedRow(t *testing.T) {
	pool := pgPool(t)
	s := recording.NewPGStore(pool)
	run := uuid.NewString()
	if _, err := s.DeleteRun(t.Context(), run); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Sweep(time.Hour); err != nil {
		t.Fatal(err)
	}
	s = recording.NewPGStore(pgPool(t))
	for _, key := range []string{run, run + "~part-2"} {
		if _, err := pool.Exec(t.Context(), `INSERT INTO recordings (cast_key,payload) VALUES ($1,$2)`, key, []byte("external writer")); err != nil {
			t.Fatal(err)
		}
		assertErased(t, s, key)
		if err := s.SaveCast(t.Context(), key, strings.NewReader("late")); !errors.Is(err, recording.ErrErased) {
			t.Fatalf("late save after sweep/restart = %v", err)
		}
	}
	if n, err := s.DeleteRun(t.Context(), run); err != nil || n != 2 {
		t.Fatalf("repeat erasure = %d, %v", n, err)
	}
}

// With no database to reach, a fence and a save fail at the lock step and say that the database failed
// (ErrRunLockDatabase), not that they waited on the run's lock; the fence runs nothing.
func TestPGStore_LockStepWithNoDatabase(t *testing.T) {
	pool, err := pgxpool.New(t.Context(), "postgres://wardyn@127.0.0.1:1/wardyn?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	s := recording.NewPGStore(pool)
	run := uuid.NewString()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	ran := false
	err = s.FenceRun(ctx, run, func(pgx.Tx) error { ran = true; return nil })
	if !errors.Is(err, recording.ErrRunLock) || !errors.Is(err, recording.ErrRunLockDatabase) || ran {
		t.Fatalf("a fence with no database = %v, fn ran %v; want the lock step's database failure", err, ran)
	}
	if err := s.SaveCast(ctx, run, strings.NewReader("x")); !errors.Is(err, recording.ErrRunLock) || !errors.Is(err, recording.ErrRunLockDatabase) {
		t.Fatalf("a save with no database = %v, want the lock step's database failure", err)
	}
}
