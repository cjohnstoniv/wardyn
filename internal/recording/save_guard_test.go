// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// noteGuard is a SaveGuard that answers write, or fails with err, and notes what the store told it.
type noteGuard struct {
	write   bool
	err     error
	earlier bool // ask same for an earlier upload too
	same    bool
	sameErr error
	tx      bool
	admits  int
	placed  int
	written int
}

func (g *noteGuard) Placed() { g.placed++ }

func (g *noteGuard) Admit(_ context.Context, tx pgx.Tx, same func(bool) (bool, error)) (bool, error) {
	g.admits++
	g.tx = tx != nil
	g.same, g.sameErr = same(g.earlier)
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
// bytes are stored. wantTx is whether the store hands the guard its transaction; a store that does not tells the guard
// its bytes are placed, and one that does never says so.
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
	if first.admits != 1 || first.written != 1 || first.same || first.tx != wantTx || (first.placed == 1) == wantTx {
		t.Fatalf("first save: %+v", first)
	}
	if got := readKey(t, s, key); got != "one" {
		t.Fatalf("stored %q", got)
	}

	again := &noteGuard{}
	if err := save(again, "one"); err != nil || !again.same || again.written != 0 || again.placed != 0 {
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
	if err := save(refused, "three"); err == nil || refused.written != 0 || refused.placed != 0 {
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

	// An earlier upload of the same recording is what the stored bytes begin with, its interim marker left out.
	logSave := func(g *noteGuard, body string) error {
		return s.SaveCastNamed(recording.WithSaveGuard(ctx, g), run, recording.PartSuffix(3), strings.NewReader(body))
	}
	if err := logSave(&noteGuard{write: true}, "a\nb\n"); err != nil {
		t.Fatal(err)
	}
	soFar := recording.LogCutMarker(2, 2)
	for body, want := range map[string]bool{
		"a\n": true, "a\nb\n": true, "a\nb\nc\n": false, "b\n": false,
		"a\n" + soFar: true, "a\n" + string(recording.StoredLogMarker([]byte(soFar))): true, "x\n" + soFar: false,
		// The cut masked its last bytes, which may begin a secret; the final log shows what they were.
		"a\n<secret-hidden>" + soFar: true, "x\n<secret-hidden>" + soFar: false, "a\n<secret-hidden>": false,
		"a\n<secret-hidden>" + recording.LogCutMarker(math.MaxInt64, math.MaxInt64): true,
	} {
		g := &noteGuard{earlier: true}
		if err := logSave(g, body); err != nil || g.same != want {
			t.Fatalf("earlier upload %q: same %v (%v), want %v", body, g.same, err, want)
		}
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

// stepLog is the order in which saves and fences reach their steps.
type stepLog struct {
	mu    sync.Mutex
	steps []string
}

func (l *stepLog) note(step string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.steps = append(l.steps, step)
}

func (l *stepLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.steps)
}

// heldGuard is a SaveGuard that notes its steps under name, says whether the key held its bytes already (same), and,
// when admitted is set, closes it at Admit and answers only once release is closed.
type heldGuard struct {
	log               *stepLog
	name              string
	admitted, release chan struct{}
	same              bool
}

func (g *heldGuard) Admit(_ context.Context, _ pgx.Tx, same func(bool) (bool, error)) (bool, error) {
	var err error
	g.same, err = same(false)
	g.log.note(g.name + " admit")
	if g.admitted != nil {
		close(g.admitted)
		<-g.release
	}
	return true, err
}

func (g *heldGuard) Placed() {}

func (g *heldGuard) Written(context.Context, pgx.Tx) error {
	g.log.note(g.name + " written")
	return nil
}

func within[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
	panic("unreachable")
}

// stillAt fails unless, a moment on, the steps are still want: the other party waits.
func stillAt(t *testing.T, log *stepLog, want ...string) {
	t.Helper()
	time.Sleep(300 * time.Millisecond)
	if got := log.get(); !slices.Equal(got, want) {
		t.Fatalf("steps %v, want %v while the other waits", got, want)
	}
}

// lockContract is what every RunFence store does with a run's lock: a fence waits for a save its guard admitted until
// that save's write ends, a save waits for a fence, and a second save waits for one admitted before it and reads its
// bytes. On PGStore those are transactions on the run's advisory lock at once. The fence's fn gets a transaction
// exactly when wantTx.
func lockContract(t *testing.T, s recording.Store, wantTx bool) {
	ctx := context.Background()
	fence, ok := s.(recording.RunFence)
	if !ok {
		t.Fatalf("%T is no recording.RunFence", s)
	}
	run := "run-lock-" + uuid.NewString()
	save := func(g *heldGuard, body string, stream bool) <-chan error {
		var r io.Reader = strings.NewReader(body)
		if stream {
			r = struct{ io.Reader }{r} // no Len: PGStore takes its stream slot, as for an upload body
		}
		done := make(chan error, 1)
		go func() { done <- s.SaveCastNamed(recording.WithSaveGuard(ctx, g), run, recording.PartSuffix(2), r) }()
		return done
	}
	fenced := func(log *stepLog, inside, leave chan struct{}) <-chan error {
		done := make(chan error, 1)
		go func() {
			done <- fence.FenceRun(ctx, run, func(tx pgx.Tx) error {
				if (tx != nil) != wantTx {
					return fmt.Errorf("fn got a transaction: %v, want %v", tx != nil, wantTx)
				}
				log.note("fence")
				if inside != nil {
					close(inside)
					<-leave
				}
				return nil
			})
		}()
		return done
	}
	noErr := func(ch <-chan error, what string) {
		t.Helper()
		if err := within(t, ch, what); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}

	log := &stepLog{}
	held := &heldGuard{log: log, name: "save", admitted: make(chan struct{}), release: make(chan struct{})}
	saved := save(held, "one", true)
	within(t, held.admitted, "the save's Admit")
	fenceDone := fenced(log, nil, nil)
	stillAt(t, log, "save admit")
	close(held.release)
	noErr(saved, "the save")
	noErr(fenceDone, "the fence")
	if got := log.get(); !slices.Equal(got, []string{"save admit", "save written", "fence"}) {
		t.Fatalf("a fence after an admitted save: steps %v", got)
	}

	log = &stepLog{}
	inside, leave := make(chan struct{}), make(chan struct{})
	fenceDone = fenced(log, inside, leave)
	within(t, inside, "the fence")
	saved = save(&heldGuard{log: log, name: "save"}, "two", true)
	stillAt(t, log, "fence")
	close(leave)
	noErr(fenceDone, "the fence")
	noErr(saved, "the save")
	if got := log.get(); !slices.Equal(got, []string{"fence", "save admit", "save written"}) {
		t.Fatalf("a save during a fence: steps %v", got)
	}

	log = &stepLog{}
	first := &heldGuard{log: log, name: "first", admitted: make(chan struct{}), release: make(chan struct{})}
	firstDone := save(first, "three", false) // in memory: PGStore's other slot, so the two meet only at the run's lock
	within(t, first.admitted, "the first save's Admit")
	second := &heldGuard{log: log, name: "second"}
	secondDone := save(second, "three", true)
	stillAt(t, log, "first admit")
	close(first.release)
	noErr(firstDone, "the first save")
	noErr(secondDone, "the second save")
	if got := log.get(); !slices.Equal(got, []string{"first admit", "first written", "second admit", "second written"}) {
		t.Fatalf("two saves: steps %v", got)
	}
	if !second.same {
		t.Fatal("the second save did not read the bytes the first one wrote")
	}
}

func TestFSStore_RunLock(t *testing.T) {
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	lockContract(t, s, false)
}

func TestPGStore_RunLock(t *testing.T) {
	lockContract(t, recording.NewPGStore(pgPool(t)), true)
}

// failGuard is a SaveGuard that lets every save write, runs admit at Admit, and fails Written with written.
type failGuard struct {
	admit         func()
	written       error
	placed, wrote bool
}

func (g *failGuard) Placed() { g.placed = true }

func (g *failGuard) Admit(context.Context, pgx.Tx, func(bool) (bool, error)) (bool, error) {
	if g.admit != nil {
		g.admit()
	}
	return true, nil
}

func (g *failGuard) Written(context.Context, pgx.Tx) error {
	g.wrote = true
	return g.written
}

// FSStore has no transaction to undo a save: one that fails before its rename leaves the key as it was and never
// reaches Placed or Written; one whose Written fails after the rename fails the save with the new bytes in place, and
// its guard was told so.
func TestFSStore_GuardFailuresAroundTheRename(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	s, err := recording.NewFSStore(dir)
	if err != nil {
		t.Fatal(err)
	}
	run := "run-rename-" + uuid.NewString()
	key := recording.CastKey(run, recording.PartSuffix(2))
	if err := s.SaveCastNamed(ctx, run, recording.PartSuffix(2), strings.NewReader("old")); err != nil {
		t.Fatal(err)
	}
	before := &failGuard{admit: func() {
		staged, _ := filepath.Glob(filepath.Join(dir, ".tmp-cast-"+run+"*"))
		for _, p := range staged {
			_ = os.Remove(p)
		}
	}}
	if err := s.SaveCastNamed(recording.WithSaveGuard(ctx, before), run, recording.PartSuffix(2), strings.NewReader("new")); err == nil {
		t.Fatal("a save whose staged file was gone succeeded")
	}
	if before.placed || before.wrote || readKey(t, s, key) != "old" {
		t.Fatalf("a failure before the rename: Placed %v, Written %v, key holds %q", before.placed, before.wrote, readKey(t, s, key))
	}
	after := &failGuard{written: errors.New("seal write failed")}
	if err := s.SaveCastNamed(recording.WithSaveGuard(ctx, after), run, recording.PartSuffix(2), strings.NewReader("new")); err == nil {
		t.Fatal("a save whose Written failed succeeded")
	}
	if !after.placed || !after.wrote || readKey(t, s, key) != "new" {
		t.Fatalf("a failure after the rename: Placed %v, Written %v, key holds %q", after.placed, after.wrote, readKey(t, s, key))
	}
}

// A fence whose context ends while a save holds the run's lock gives up with the context's error, named as the lock's
// step (ErrRunLock), without running fn.
func TestFSStore_FenceRunGivesUpWithItsContext(t *testing.T) {
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	run := "run-stuck-" + uuid.NewString()
	held := &heldGuard{log: &stepLog{}, name: "save", admitted: make(chan struct{}), release: make(chan struct{})}
	saved := make(chan error, 1)
	go func() {
		saved <- s.SaveCastNamed(recording.WithSaveGuard(context.Background(), held), run, recording.PartSuffix(2), strings.NewReader("x"))
	}()
	within(t, held.admitted, "the save's Admit")
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	ran := false
	err = s.FenceRun(ctx, run, func(pgx.Tx) error { ran = true; return nil })
	close(held.release)
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, recording.ErrRunLock) || ran {
		t.Fatalf("FenceRun on a held lock: %v, fn ran %v", err, ran)
	}
	if err := within(t, saved, "the save"); err != nil {
		t.Fatal(err)
	}
}

// resizedPart is a store, with no header-and-tail read, whose second size read of key finds it one byte longer: a
// part replaced between headerOnlyPart's two reads.
type resizedPart struct {
	recording.Store
	key   string
	reads int
}

func (r *resizedPart) StatAndTail(ctx context.Context, key string, tailBytes int64) (int64, []byte, error) {
	size, tail, err := r.Store.StatAndTail(ctx, key, tailBytes)
	if key == r.key {
		r.reads++
		if r.reads == 2 {
			size++
		}
	}
	return size, tail, err
}

// A short last part that changed size between the two reads is not taken for a header-only part: its own tail stands.
func TestStatJoined_HeaderOnlyPartReplacedBetweenReads(t *testing.T) {
	ctx := context.Background()
	s, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	saveParts(t, s, "run-resized", partHeader+partEv1, partHeader+partEv2, partHeader)
	const short = 16
	resized := &resizedPart{Store: s, key: recording.CastKey("run-resized", recording.PartSuffix(3))}
	_, tail, err := recording.StatJoined(ctx, resized, "run-resized", short)
	if err != nil {
		t.Fatal(err)
	}
	if resized.reads != 2 || string(tail) != partHeader[len(partHeader)-short:] {
		t.Fatalf("reads %d, tail %q; want the second read and the part's own tail", resized.reads, tail)
	}
	steady := &resizedPart{Store: s}
	if _, tail, err := recording.StatJoined(ctx, steady, "run-resized", short); err != nil || string(tail) != partEv2[len(partEv2)-short:] {
		t.Fatalf("an unchanged header-only part: tail %q err %v, want the last event's", tail, err)
	}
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
