// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package recordingtest provides a reusable conformance suite for any
// recording.Store implementation, holding a blessed default and any future
// alternate to the identical contract. Keys are process-unique (uuid-suffixed)
// so the suite is safe to run against a shared backing store too.
package recordingtest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
)

// RunConformance exercises the recording.Store contract. newStore must return
// a usable store on each call (it need not be empty; the suite uses
// process-unique keys).
func RunConformance(t *testing.T, newStore func(t *testing.T) recording.Store) {
	ctx := context.Background()
	uniq := func(p string) string { return "conformance-" + p + "-" + uuid.NewString() }

	t.Run("save_open_roundtrip", func(t *testing.T) {
		s := newStore(t)
		runID := uniq("run")
		want := []byte("asciicast-v2\x00binary\xffbytes")
		if err := s.SaveCast(ctx, runID, bytes.NewReader(want)); err != nil {
			t.Fatalf("SaveCast: %v", err)
		}
		rc, err := s.OpenCast(ctx, runID)
		if err != nil {
			t.Fatalf("OpenCast: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, want) {
			t.Fatalf("round-trip mismatch: got %q want %q", got, want)
		}
	})

	t.Run("open_missing_returns_ErrNotFound", func(t *testing.T) {
		s := newStore(t)
		if _, err := s.OpenCast(ctx, uniq("nope")); err != recording.ErrNotFound {
			t.Fatalf("OpenCast(missing) = %v, want ErrNotFound", err)
		}
	})

	t.Run("save_replaces", func(t *testing.T) {
		s := newStore(t)
		runID := uniq("r")
		_ = s.SaveCast(ctx, runID, bytes.NewReader([]byte("first")))
		_ = s.SaveCast(ctx, runID, bytes.NewReader([]byte("second")))
		rc, err := s.OpenCast(ctx, runID)
		if err != nil {
			t.Fatalf("OpenCast: %v", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if string(got) != "second" {
			t.Fatalf("save did not replace: %q", got)
		}
	})

	t.Run("save_report", func(t *testing.T) { checkSaveReport(ctx, t, newStore(t), uniq("rep")) })

	t.Run("rejects_invalid_keys", func(t *testing.T) {
		// Key validation is part of the CONTRACT, not an fs detail: every
		// backend must refuse these with the same "invalid run id" error.
		s := newStore(t)
		for _, key := range []string{"", "../etc/passwd", "../../etc/shadow", "run/../../secret", "run\x00bad", "/abs/path"} {
			if err := s.SaveCast(ctx, key, bytes.NewReader([]byte("x"))); err == nil {
				t.Errorf("SaveCast(%q) should have been rejected", key)
			}
			if _, err := s.OpenCast(ctx, key); err == nil {
				t.Errorf("OpenCast(%q) should have been rejected", key)
			}
		}
	})

	t.Run("named_isolation", func(t *testing.T) {
		// A bare-runID batch cast and a "<runID>~<suffix>" attach cast must not clobber each other.
		s := newStore(t)
		runID := uniq("run")
		if err := s.SaveCast(ctx, runID, bytes.NewReader([]byte("batch"))); err != nil {
			t.Fatalf("SaveCast: %v", err)
		}
		if err := s.SaveCastNamed(ctx, runID, "sess-a", bytes.NewReader([]byte("attach"))); err != nil {
			t.Fatalf("SaveCastNamed: %v", err)
		}
		batch, _ := s.OpenCast(ctx, runID)
		b, _ := io.ReadAll(batch)
		_ = batch.Close()
		attach, _ := s.OpenCast(ctx, recording.CastKey(runID, "sess-a"))
		a, _ := io.ReadAll(attach)
		_ = attach.Close()
		if string(b) != "batch" || string(a) != "attach" {
			t.Fatalf("named isolation broken: batch=%q attach=%q", b, a)
		}
	})

	t.Run("erases_a_run_and_repeats_after_a_cancelled_attempt", func(t *testing.T) {
		// Erasure is part of the contract: a store that cannot do it is refused before it records (recording.New).
		// An attempt whose context is already done either fails or completes; repeating it must finish the erasure. This
		// is not a store's own partial failure, which a conformance suite cannot make a store have.
		s := newStore(t)
		if err := recording.RequireRunDeleter(s); err != nil {
			t.Fatalf("the store is not a RunDeleter: %v", err)
		}
		del := s.(recording.RunDeleter)
		runID := uniq("run")
		if err := s.SaveCast(ctx, runID, bytes.NewReader([]byte("batch"))); err != nil {
			t.Fatalf("SaveCast: %v", err)
		}
		if err := s.SaveCastNamed(ctx, runID, "sess-a", bytes.NewReader([]byte("attach"))); err != nil {
			t.Fatalf("SaveCastNamed: %v", err)
		}
		cut, cancel := context.WithCancel(ctx)
		cancel()
		_, _ = del.DeleteRun(cut, runID) // either answer is fine; the store must still be able to finish
		if _, err := del.DeleteRun(ctx, runID); err != nil {
			t.Fatalf("DeleteRun after a cut attempt: %v", err)
		}
		if _, err := del.DeleteRun(ctx, runID); err != nil {
			t.Fatalf("DeleteRun repeated: %v", err)
		}
		for _, key := range []string{runID, recording.CastKey(runID, "sess-a")} {
			if _, err := s.OpenCast(ctx, key); !errors.Is(err, recording.ErrErased) {
				t.Errorf("OpenCast(%q) after erasure = %v, want ErrErased", key, err)
			}
		}
		if err := s.SaveCast(ctx, runID, bytes.NewReader([]byte("late"))); !errors.Is(err, recording.ErrErased) {
			t.Errorf("SaveCast after erasure = %v, want ErrErased", err)
		}
	})

	t.Run("stat_and_tail", func(t *testing.T) {
		// Proves the CONTRACT (right size, right tail bytes), not the mechanism.
		s := newStore(t)
		if _, _, err := s.StatAndTail(ctx, uniq("nope"), 16); err != recording.ErrNotFound {
			t.Fatalf("StatAndTail(missing) = %v, want ErrNotFound", err)
		}

		runID := uniq("run")
		body := []byte("0123456789abcdefghij") // 20 bytes
		if err := s.SaveCast(ctx, runID, bytes.NewReader(body)); err != nil {
			t.Fatalf("SaveCast: %v", err)
		}

		if size, tail, err := s.StatAndTail(ctx, runID, 6); err != nil {
			t.Fatalf("StatAndTail: %v", err)
		} else if size != int64(len(body)) {
			t.Errorf("size = %d, want %d", size, len(body))
		} else if string(tail) != "efghij" {
			t.Errorf("tail(6) = %q, want the last 6 bytes %q", tail, "efghij")
		}

		// tailBytes larger than the cast clamps down to the whole payload,
		// never an error and never padded.
		if size, tail, err := s.StatAndTail(ctx, runID, 1000); err != nil {
			t.Fatalf("StatAndTail(tail > size): %v", err)
		} else if size != int64(len(body)) || string(tail) != string(body) {
			t.Errorf("StatAndTail(tail > size) = (%d, %q), want (%d, %q)", size, tail, len(body), body)
		}
	})
}

// checkSaveReport is the save_report subtest: a new part, the same bytes again, a shorter upload over the part and
// other bytes of the same length, each reported as RunConformance's contract says.
func checkSaveReport(ctx context.Context, t *testing.T, s recording.Store, runID string) {
	save := func(body string) recording.SaveReport {
		t.Helper()
		var rep recording.SaveReport
		if err := s.SaveCastNamed(recording.WithSaveReport(ctx, &rep), runID, "part-2", bytes.NewReader([]byte(body))); err != nil {
			t.Fatalf("SaveCastNamed(%q): %v", body, err)
		}
		return rep
	}
	if rep := save("newer, longer part"); rep.Replaced {
		t.Fatalf("a new part reported %+v, want nothing replaced", rep)
	}
	if rep := save("newer, longer part"); rep.Replaced {
		t.Fatalf("the same bytes again reported %+v, want nothing replaced", rep)
	}
	if rep, want := save("older"), (recording.SaveReport{Replaced: true, PrevBytes: 18, Bytes: 5}); rep != want {
		t.Fatalf("a shorter upload over the part reported %+v, want %+v", rep, want)
	}
	if rep, want := save("other"), (recording.SaveReport{Replaced: true, PrevBytes: 5, Bytes: 5}); rep != want {
		t.Fatalf("other bytes of the same length reported %+v, want %+v", rep, want)
	}
}
