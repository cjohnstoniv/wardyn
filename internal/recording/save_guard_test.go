// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// noteGuard is a SaveGuard that answers write, or fails with err, and notes what the store told it.
type noteGuard struct {
	write   bool
	err     error
	same    bool
	sameErr error
	tx      bool
	admits  int
	written int
}

func (g *noteGuard) Admit(_ context.Context, tx pgx.Tx, same func() (bool, error)) (bool, error) {
	g.admits++
	g.tx = tx != nil
	g.same, g.sameErr = same()
	if g.sameErr != nil {
		return false, g.sameErr
	}
	return g.write, g.err
}

func (g *noteGuard) Written(context.Context, pgx.Tx) error {
	g.written++
	return nil
}

func readKey(t *testing.T, s recording.Store, key string) string {
	t.Helper()
	rc, err := s.OpenCast(context.Background(), key)
	if errors.Is(err, recording.ErrNotFound) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	b, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// guardContract is what every store that asks a SaveGuard does: same says whether the stored bytes are the save's,
// write false keeps them and succeeds, an Admit error stores nothing and fails the save, and Written runs once the
// bytes are stored. wantTx is whether the store hands the guard its transaction.
func guardContract(t *testing.T, s recording.Store, wantTx bool) {
	ctx := context.Background()
	run := "run-guard-" + uuid.NewString()
	key := recording.CastKey(run, recording.PartSuffix(2))
	save := func(g *noteGuard, body string) error {
		return s.SaveCastNamed(recording.WithSaveGuard(ctx, g), run, recording.PartSuffix(2), strings.NewReader(body))
	}

	first := &noteGuard{write: true}
	if err := save(first, "one"); err != nil {
		t.Fatal(err)
	}
	if first.admits != 1 || first.written != 1 || first.same || first.tx != wantTx {
		t.Fatalf("first save: %+v", first)
	}
	if got := readKey(t, s, key); got != "one" {
		t.Fatalf("stored %q", got)
	}

	again := &noteGuard{}
	if err := save(again, "one"); err != nil || !again.same || again.written != 0 {
		t.Fatalf("the same bytes again, not written: %+v %v", again, err)
	}
	other := &noteGuard{}
	if err := save(other, "two"); err != nil || other.same || other.written != 0 {
		t.Fatalf("other bytes, not written: %+v %v", other, err)
	}
	if got := readKey(t, s, key); got != "one" {
		t.Fatalf("a save the guard kept out changed the key: %q", got)
	}
	longer := &noteGuard{}
	if err := save(longer, "one and more"); err != nil || longer.same {
		t.Fatalf("a longer body read as the same: %+v %v", longer, err)
	}

	refused := &noteGuard{err: errors.New("refused")}
	if err := save(refused, "three"); err == nil || refused.written != 0 {
		t.Fatalf("a refused save: %+v %v", refused, err)
	}
	if got := readKey(t, s, key); got != "one" {
		t.Fatalf("a refused save changed the key: %q", got)
	}

	replaced := &noteGuard{write: true}
	if err := save(replaced, "four"); err != nil || replaced.written != 1 || replaced.same {
		t.Fatalf("a save the guard lets write: %+v %v", replaced, err)
	}
	if got := readKey(t, s, key); got != "four" {
		t.Fatalf("stored %q, want four", got)
	}

	// A save without a guard is as before.
	if err := s.SaveCastNamed(ctx, run, recording.PartSuffix(2), strings.NewReader("five")); err != nil || readKey(t, s, key) != "five" {
		t.Fatalf("a save with no guard: %v", err)
	}
}

func TestFSStore_SaveGuard(t *testing.T) {
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	guardContract(t, s, false)
}

func TestPGStore_SaveGuard(t *testing.T) {
	guardContract(t, recording.NewPGStore(pgPool(t)), true)
}

// The every-part path keeps the cast's last events as its tail when the final part holds only the header line, also
// when the tail asked for is shorter than that header.
func TestStatJoined_HeaderOnlyLastPartShortTail(t *testing.T) {
	ctx := context.Background()
	p1, p2 := partHeader+partEv1, partHeader+partEv2+partEv3
	marked, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, marked, "run-short", p1, p2, partHeader)
	const short = 16
	if short >= len(partHeader) {
		t.Fatalf("the tail asked for (%d) must be shorter than the header (%d)", short, len(partHeader))
	}
	wantSize, wantTail, err := recording.StatJoined(ctx, marked, "run-short", short)
	if err != nil {
		t.Fatal(err)
	}
	if string(wantTail) != partEv3[len(partEv3)-short:] {
		t.Fatalf("headStatter path tail %q, want the last event's end", wantTail)
	}
	size, tail, err := recording.StatJoined(ctx, noHeadStat{marked}, "run-short", short)
	if err != nil {
		t.Fatal(err)
	}
	if size != wantSize || string(tail) != string(wantTail) {
		t.Fatalf("every-part path: size %d tail %q, want %d %q", size, tail, wantSize, wantTail)
	}
	// A last part with events keeps its own tail on the every-part path, however short the tail asked for.
	plain, _ := recording.NewFSStore(t.TempDir())
	saveParts(t, plain, "run-short", p1, p2)
	if _, tail, err := recording.StatJoined(ctx, noHeadStat{plain}, "run-short", short); err != nil || string(tail) != string(wantTail) {
		t.Fatalf("no marker: tail %q err %v", tail, err)
	}
}

// A cast whose last part is exactly the part limit joins every part; a part beyond the limit is never joined.
func TestOpenJoined_FinalPartAtTheLimit(t *testing.T) {
	ctx := context.Background()
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := "run-limit"
	if err := s.SaveCast(ctx, run, strings.NewReader(partHeader+partEv1)); err != nil {
		t.Fatal(err)
	}
	for n := 2; n <= types.RecordingMaxParts+1; n++ {
		body := partHeader
		if n == types.RecordingMaxParts {
			body += partEv2
		}
		if n == types.RecordingMaxParts+1 {
			body += partEv3
		}
		if err := s.SaveCastNamed(ctx, run, recording.PartSuffix(n), strings.NewReader(body)); err != nil {
			t.Fatal(err)
		}
	}
	rc, err := recording.OpenJoined(ctx, s, run)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(rc)
	_ = rc.Close()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != partHeader+partEv1+partEv2 {
		t.Fatalf("joined %q, want the events up to the limit's part and none beyond", b)
	}
}
