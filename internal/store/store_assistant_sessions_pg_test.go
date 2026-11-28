// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func newAssistantSession(principal string, run *uuid.UUID, purpose types.AssistantPurpose) types.AssistantSession {
	state := types.AssistantSessionStarting
	if run == nil {
		state = types.AssistantSessionFetching
	}
	return types.AssistantSession{
		ID: uuid.New(), RunID: run, Principal: principal, Email: principal + "@example.com", Role: "admin", UserType: "contractor",
		Groups: []string{"g1"}, GroupsTruncated: true, Purpose: purpose, TargetKind: types.AssistantTargetUnit, TargetKey: "u1",
		Binding: types.AssistantBinding{ProviderID: "p", ProviderUID: "uid-1", Model: "m"}, State: state,
		Draft: []byte(`{"a":1}`), PersonLetters: map[string]string{"Person A": "x@example.com"}, PreviewDigest: "d",
	}
}

func assistantStore(t *testing.T) (context.Context, store.AssistantSessionStore, func(*testing.T) uuid.UUID, *pgxpool.Pool) {
	t.Helper()
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	run := func(t *testing.T) uuid.UUID {
		t.Helper()
		return persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	}
	return ctx, store.NewPG(pool), run, pool
}

// One live session per run, and one per person and purpose; an ended one frees both.
func TestAssistantSessionsOneLivePerRunAndPerPersonPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run1, run2 := newRunID(t), newRunID(t)
	person := "ada-" + uuid.NewString()
	first, err := st.CreateAssistantSession(ctx, newAssistantSession(person, &run1, types.AssistantCompose))
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if _, err := st.CreateAssistantSession(ctx, newAssistantSession("other-"+uuid.NewString(), &run1, types.AssistantCompose)); !errors.Is(err, store.ErrAssistantSessionLive) {
		t.Errorf("a second live session on one run: %v, want ErrAssistantSessionLive", err)
	}
	if _, err := st.CreateAssistantSession(ctx, newAssistantSession(person, &run2, types.AssistantCompose)); !errors.Is(err, store.ErrAssistantSessionLive) {
		t.Errorf("a second live session for one person and purpose: %v, want ErrAssistantSessionLive", err)
	}
	if _, err := st.CreateAssistantSession(ctx, newAssistantSession(person, &run2, types.AssistantReview)); err != nil {
		t.Errorf("the same person, another purpose: %v", err)
	}
	if ended, ran, err := st.EndAssistantSession(ctx, first.ID, types.AssistantEndPerson); err != nil || !ended || ran == nil || *ran != run1 {
		t.Fatalf("end = %v on %v, %v; want true on %s", ended, ran, err, run1)
	}
	if again, ran, err := st.EndAssistantSession(ctx, first.ID, types.AssistantEndIdle); err != nil || again || ran != nil {
		t.Errorf("a second end = %v on %v, %v, want false on none", again, ran, err)
	}
	got, err := st.GetAssistantSession(ctx, first.ID, person)
	if err != nil || got.EndReason != types.AssistantEndPerson {
		t.Fatalf("read back = %+v, %v: the first end reason must stay", got, err)
	}
	if _, err := st.GetAssistantSession(ctx, first.ID, "someone-else"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("another principal read it: %v", err)
	}
	if _, err := st.GetAssistantSession(ctx, first.ID, ""); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an empty principal read it: %v", err)
	}
	if _, err := st.CreateAssistantSession(ctx, newAssistantSession("third-"+uuid.NewString(), &run1, types.AssistantCompose)); err != nil {
		t.Errorf("a new session on an ended session's run: %v", err)
	}
}

// A session in fetching holds no run; attach moves it to starting; the identity values read back.
func TestAssistantSessionFetchingAndSnapshotPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	person := "bob-" + uuid.NewString()
	in := newAssistantSession(person, nil, types.AssistantCompose)
	created, err := st.CreateAssistantSession(ctx, in)
	if err != nil {
		t.Fatalf("create fetching: %v", err)
	}
	if created.Email != in.Email || created.UserType != "contractor" || !created.GroupsTruncated || len(created.Groups) != 1 ||
		created.Binding != in.Binding || created.PersonLetters["Person A"] != "x@example.com" {
		t.Errorf("the snapshot did not read back: %+v", created)
	}
	run := newRunID(t)
	if err := st.AttachAssistantRun(ctx, created.ID, run); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if err := st.AttachAssistantRun(ctx, created.ID, run); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("a second attach: %v, want ErrNotFound", err)
	}
	live, err := st.LiveAssistantSessionForRun(ctx, run)
	if err != nil || live.ID != created.ID || live.State != types.AssistantSessionStarting {
		t.Errorf("live for run = %+v, %v", live, err)
	}
	ids, err := st.AssistantRunIDs(ctx, []uuid.UUID{run, uuid.New()})
	if err != nil || len(ids) != 1 || ids[0] != run {
		t.Errorf("AssistantRunIDs = %v, %v", ids, err)
	}
	made, err := st.AssistantRunIDsCreated(ctx, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
	if err != nil || len(made) == 0 {
		t.Errorf("AssistantRunIDsCreated = %v, %v", made, err)
	}
}

// A fetching session expires only while it still fetches with no run and is past the cutoff: an expiry that wins
// ends it as idle with its files dropped, and a confirmation can no longer attach or replace it; a confirmation that
// wins, by attaching a run to the same id or by replacing the row, is never undone by a later expiry.
func TestAssistantFetchingExpiryAgainstConfirmPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	fetching := func(t *testing.T) types.AssistantSession {
		t.Helper()
		created, err := st.CreateAssistantSession(ctx, newAssistantSession("fx-"+uuid.NewString(), nil, types.AssistantCompose))
		if err != nil {
			t.Fatalf("create fetching: %v", err)
		}
		return created
	}
	past := time.Now().Add(time.Minute)

	early := fetching(t)
	if ended, err := st.ExpireAssistantFetching(ctx, early.ID, time.Now().Add(-time.Hour)); err != nil || ended {
		t.Fatalf("an expiry before the cutoff = %v, %v, want false", ended, err)
	}

	expired := fetching(t)
	if ended, err := st.ExpireAssistantFetching(ctx, expired.ID, past); err != nil || !ended {
		t.Fatalf("expire = %v, %v, want true", ended, err)
	}
	got, err := st.GetAssistantSession(ctx, expired.ID, expired.Principal)
	if err != nil || got.State != types.AssistantSessionEnded || got.EndReason != types.AssistantEndIdle || len(got.Draft) != 0 {
		t.Fatalf("after the expiry = %s/%s holding %d bytes, %v; want ended as idle, files dropped", got.State, got.EndReason, len(got.Draft), err)
	}
	if err := st.AttachAssistantRun(ctx, expired.ID, newRunID(t)); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("attach after the expiry: %v, want ErrNotFound", err)
	}
	zRun := newRunID(t)
	if _, _, err := st.ReplaceAssistantSession(ctx, expired.ID, newAssistantSession(expired.Principal, &zRun, types.AssistantCompose), nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("replace after the expiry: %v, want ErrNotFound", err)
	}

	attached := fetching(t)
	attachedRun := newRunID(t)
	if err := st.AttachAssistantRun(ctx, attached.ID, attachedRun); err != nil {
		t.Fatalf("attach: %v", err)
	}
	if ended, err := st.ExpireAssistantFetching(ctx, attached.ID, past); err != nil || ended {
		t.Fatalf("expire after the attach = %v, %v, want false", ended, err)
	}
	if got, err := st.GetAssistantSession(ctx, attached.ID, attached.Principal); err != nil || got.State != types.AssistantSessionStarting || len(got.Draft) == 0 {
		t.Errorf("the attached session = %s holding %d bytes, %v; want starting with its draft", got.State, len(got.Draft), err)
	}
	// A start that read the row before the attach replaces it: the store answers the run the row held then.
	yRun := newRunID(t)
	if _, ran, err := st.ReplaceAssistantSession(ctx, attached.ID, newAssistantSession(attached.Principal, &yRun, types.AssistantCompose), nil); err != nil || ran == nil || *ran != attachedRun {
		t.Errorf("replace of the attached session = %v, %v; want its run %s", ran, err, attachedRun)
	}

	replaced := fetching(t)
	zRun = newRunID(t)
	z, _, err := st.ReplaceAssistantSession(ctx, replaced.ID, newAssistantSession(replaced.Principal, &zRun, types.AssistantCompose), nil)
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	if ended, err := st.ExpireAssistantFetching(ctx, replaced.ID, past); err != nil || ended {
		t.Fatalf("expire after the replace = %v, %v, want false", ended, err)
	}
	if live, err := st.LiveAssistantSession(ctx, replaced.Principal, types.AssistantCompose); err != nil || live.ID != z.ID {
		t.Errorf("the live session after the replace = %v, %v; want %s", live.ID, err, z.ID)
	}
	if got, _ := st.GetAssistantSession(ctx, replaced.ID, replaced.Principal); got.EndReason != types.AssistantEndReplaced {
		t.Errorf("the replaced row ended as %s, want replaced", got.EndReason)
	}
}

// Event seq is assigned under the row lock, a reset continues the old session's count, and the relay's next
// turn is a person's message or a reset, with the first one flagged.
func TestAssistantEventsAndTurnsPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run := newRunID(t)
	s1, err := st.CreateAssistantSession(ctx, newAssistantSession("cy-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	for i, kind := range []string{types.AssistantEventState, types.AssistantEventUserMessage, types.AssistantEventText, types.AssistantEventUserMessage} {
		ev, err := st.AppendAssistantEvent(ctx, s1.ID, kind, []byte(`{"text":"x"}`))
		if err != nil || ev.Seq != int64(i+1) {
			t.Fatalf("append %s = seq %d, %v", kind, ev.Seq, err)
		}
	}
	turn, first, err := st.NextAssistantTurn(ctx, s1.ID, 0)
	if err != nil || turn.Seq != 2 || !first {
		t.Errorf("first turn = seq %d first %v, %v, want seq 2 first", turn.Seq, first, err)
	}
	turn, first, err = st.NextAssistantTurn(ctx, s1.ID, 2)
	if err != nil || turn.Seq != 4 || first {
		t.Errorf("second turn = seq %d first %v, %v, want seq 4 not first", turn.Seq, first, err)
	}
	if _, _, err := st.NextAssistantTurn(ctx, s1.ID, 4); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("no turn left: %v", err)
	}
	if _, err := st.AppendAssistantEvent(ctx, uuid.New(), types.AssistantEventText, nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an event on a missing session: %v", err)
	}
	s2, _, err := st.ReplaceAssistantSession(ctx, s1.ID, newAssistantSession("cy2-"+uuid.NewString(), &run, types.AssistantCompose), []byte(`{"turn":"reset"}`))
	if err != nil {
		t.Fatalf("replace: %v", err)
	}
	old, err := st.GetAssistantSession(ctx, s1.ID, s1.Principal)
	if err != nil || old.State != types.AssistantSessionEnded || old.EndReason != types.AssistantEndReplaced {
		t.Errorf("replaced session = %+v, %v", old, err)
	}
	turn, first, err = st.NextAssistantTurn(ctx, s2.ID, 4)
	if err != nil || turn.Seq != 5 || !first {
		t.Errorf("reset turn = seq %d first %v, %v, want seq 5 first: one run, one count", turn.Seq, first, err)
	}
	page, err := st.ReadAssistantEvents(ctx, s2.ID, s2.Principal, 0, 10)
	if err != nil || len(page.Events) != 1 {
		t.Errorf("events of the new session = %d, %v", len(page.Events), err)
	}
	if _, err := st.AppendAssistantEvent(ctx, s1.ID, types.AssistantEventText, nil); !errors.Is(err, store.ErrAssistantSessionEnded) {
		t.Errorf("an event on the replaced session: %v, want ErrAssistantSessionEnded", err)
	}
	if _, _, err := st.ReplaceAssistantSession(ctx, s1.ID, newAssistantSession("cy3-"+uuid.NewString(), &run, types.AssistantCompose), nil); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("replacing an ended session: %v, want ErrNotFound and no new session", err)
	}
}

// An ended session yields no turn, so a poll that read the session live just before the end delivers nothing.
func TestAssistantNextTurnSkipsAnEndedSessionPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run := newRunID(t)
	s, err := st.CreateAssistantSession(ctx, newAssistantSession("di-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendAssistantEvent(ctx, s.ID, types.AssistantEventUserMessage, []byte(`{"text":"x"}`)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.NextAssistantTurn(ctx, s.ID, 0); err != nil {
		t.Fatalf("the live session's turn: %v", err)
	}
	if ended, _, err := st.EndAssistantSession(ctx, s.ID, types.AssistantEndPerson); err != nil || !ended {
		t.Fatalf("end = %v, %v", ended, err)
	}
	if _, _, err := st.NextAssistantTurn(ctx, s.ID, 0); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an ended session's turn: %v, want ErrNotFound", err)
	}
}

// The filtered read takes only the kinds and the seq window it names, never more than the read cap, and the
// newest ones come back oldest first.
func TestAssistantFindEventsPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run := newRunID(t)
	s, err := st.CreateAssistantSession(ctx, newAssistantSession("gus-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < store.AssistantEventsReadMax+20; i++ {
		kind := types.AssistantEventText
		if i%2 == 0 {
			kind = types.AssistantEventPersonEdit
		}
		if _, err := st.AppendAssistantEvent(ctx, s.ID, kind, nil); err != nil {
			t.Fatal(err)
		}
	}
	all, err := st.FindAssistantEvents(ctx, s.ID, store.AssistantEventFilter{Limit: 100000})
	if err != nil || len(all) != store.AssistantEventsReadMax {
		t.Fatalf("an unbounded ask = %d events, %v, want the cap %d", len(all), err, store.AssistantEventsReadMax)
	}
	newest, err := st.FindAssistantEvents(ctx, s.ID, store.AssistantEventFilter{Kinds: []string{types.AssistantEventPersonEdit}, Before: 20, Limit: 3, Newest: true})
	if err != nil || len(newest) != 3 || newest[0].Seq != 15 || newest[2].Seq != 19 {
		t.Errorf("newest edits before 20 = %+v, %v, want seqs 15, 17, 19", newest, err)
	}
	for _, e := range newest {
		if e.Kind != types.AssistantEventPersonEdit {
			t.Errorf("kind %s leaked into a person_edit read", e.Kind)
		}
	}
}

// The retention sweep deletes an ended session's events past the window and clears its payload, keeping the
// audit fields; a live session and one inside the window keep theirs.
func TestAssistantSweepPG(t *testing.T) {
	ctx, st, newRunID, pool := assistantStore(t)
	run1, run2, run3 := newRunID(t), newRunID(t), newRunID(t)
	mk := func(run uuid.UUID, purpose types.AssistantPurpose) types.AssistantSession {
		s, err := st.CreateAssistantSession(ctx, newAssistantSession("dee-"+uuid.NewString(), &run, purpose))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendAssistantEvent(ctx, s.ID, types.AssistantEventUserMessage, []byte(`{"text":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	old, recent, live := mk(run1, types.AssistantCompose), mk(run2, types.AssistantCompose), mk(run3, types.AssistantCompose)
	for _, s := range []types.AssistantSession{old, recent} {
		if _, _, err := st.EndAssistantSession(ctx, s.ID, types.AssistantEndPerson); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE assistant_sessions SET ended_at = $2 WHERE id = $1`, old.ID, time.Now().Add(-48*time.Hour)); err != nil {
		t.Fatal(err)
	}
	before := time.Now().Add(-24 * time.Hour)
	due, err := st.AssistantSessionsToSweep(ctx, before, store.AssistantSweepCursor{}, 10)
	if err != nil || len(due) != 1 || due[0].ID != old.ID {
		t.Fatalf("due = %v (%v), want the old session alone", due, err)
	}
	n, err := st.SweepAssistantSessions(ctx, before, []uuid.UUID{old.ID, recent.ID, live.ID})
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v, want 1", n, err)
	}
	got, err := st.GetAssistantSession(ctx, old.ID, old.Principal)
	if err != nil {
		t.Fatal(err)
	}
	if got.Draft != nil || got.PersonLetters != nil || len(got.Groups) != 0 || got.Email != "" {
		t.Errorf("payload survived the sweep: %+v", got)
	}
	if got.Principal != old.Principal || got.Role != "admin" || got.UserType != "contractor" || !got.GroupsTruncated || got.Purpose != old.Purpose ||
		got.TargetKind != old.TargetKind || got.TargetKey != old.TargetKey || got.Binding != old.Binding || got.State != types.AssistantSessionEnded ||
		got.PreviewDigest != "d" || got.RunID == nil || *got.RunID != run1 || got.EndedAt == nil || got.EndReason != types.AssistantEndPerson {
		t.Errorf("an audit field changed: %+v", got)
	}
	if page, err := st.ReadAssistantEvents(ctx, old.ID, old.Principal, 0, 10); err != nil || len(page.Events) != 0 {
		t.Errorf("events survived the sweep: %d, %v", len(page.Events), err)
	}
	for _, s := range []types.AssistantSession{recent, live} {
		if page, err := st.ReadAssistantEvents(ctx, s.ID, s.Principal, 0, 10); err != nil || len(page.Events) != 1 {
			t.Errorf("session %s lost events: %d, %v", s.ID, len(page.Events), err)
		}
		kept, err := st.GetAssistantSession(ctx, s.ID, s.Principal)
		if err != nil || kept.Draft == nil || kept.PersonLetters == nil {
			t.Errorf("session %s lost its payload: %+v, %v", s.ID, kept, err)
		}
	}
}

// Erasing a person ends their live session as erased, returns it with its run, deletes their transcript text,
// blanks the principal and e-mail, and turns their address into the erased marker in another person's letters.
// The person's read of the session finds no session they own, so neither the events it keeps nor its letters
// reach them, and another person's read hands them their letters as the erasure left them.
func TestAssistantEraseSessionsPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run, otherRun := newRunID(t), newRunID(t)
	person := "eve-" + uuid.NewString()
	s, err := st.CreateAssistantSession(ctx, newAssistantSession(person, &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	other := newAssistantSession("fay-"+uuid.NewString(), &otherRun, types.AssistantCompose)
	other.PersonLetters = map[string]string{"Person A": strings.ToUpper(person), "Person B": "kim@example.com"}
	if other, err = st.CreateAssistantSession(ctx, other); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{types.AssistantEventUserMessage, types.AssistantEventPersonEdit, types.AssistantEventText, types.AssistantEventToolRecord} {
		if _, err := st.AppendAssistantEvent(ctx, s.ID, kind, []byte(`{"text":"private"}`)); err != nil {
			t.Fatal(err)
		}
	}
	page, err := st.ReadAssistantEvents(ctx, s.ID, person, 0, 10)
	if err != nil || len(page.Events) != 4 || page.State != s.State || page.Letters["Person A"] != "x@example.com" {
		t.Fatalf("the person's read before the erasure = %+v, %v, want 4 events, the state and the letters", page, err)
	}
	if page, err := st.ReadAssistantEvents(ctx, s.ID, person, 4, 10); err != nil || len(page.Events) != 0 || page.State != s.State {
		t.Errorf("the person's read with nothing new = %+v, %v, want the session and an empty page", page, err)
	}
	if _, err := st.ReadAssistantEvents(ctx, s.ID, "", 0, 10); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("an empty principal's read: %v, want ErrNotFound", err)
	}
	ended, n, err := st.EraseAssistantSessionPersonalFields(ctx, []string{person})
	if err != nil || n != 1 || len(ended) != 1 || ended[0].ID != s.ID || ended[0].RunID == nil || *ended[0].RunID != run {
		t.Fatalf("erase = %+v, %d, %v", ended, n, err)
	}
	kept, err := st.GetAssistantSession(ctx, other.ID, other.Principal)
	if err != nil || kept.PersonLetters["Person A"] != types.AssistantErasedPrincipal || kept.PersonLetters["Person B"] != "kim@example.com" || !kept.Live() {
		t.Errorf("another person's session after the erasure = %+v, %v, want only the erased address replaced", kept, err)
	}
	if _, err := st.AppendAssistantEvent(ctx, s.ID, types.AssistantEventText, nil); !errors.Is(err, store.ErrAssistantSessionEnded) {
		t.Errorf("an event on the erased session: %v, want ErrAssistantSessionEnded", err)
	}
	if _, err := st.GetAssistantSession(ctx, s.ID, person); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the erased principal still owns the session: %v", err)
	}
	got, err := st.GetAssistantSession(ctx, s.ID, types.AssistantErasedPrincipal)
	if err != nil || got.EndReason != types.AssistantEndErased || got.Email != "" || got.Draft != nil || got.PersonLetters != nil || len(got.Groups) != 0 {
		t.Errorf("erased row = %+v, %v", got, err)
	}
	evs, _ := st.FindAssistantEvents(ctx, s.ID, store.AssistantEventFilter{Limit: 10})
	if len(evs) != 1 || evs[0].Kind != types.AssistantEventToolRecord {
		t.Errorf("events after erasure = %+v, want only the tool record", evs)
	}
	if page, err := st.ReadAssistantEvents(ctx, s.ID, person, 0, 10); !errors.Is(err, store.ErrNotFound) || len(page.Events) != 0 || page.Letters != nil {
		t.Errorf("the erased person's read = %+v, %v, want ErrNotFound and nothing of the session", page, err)
	}
	theirs, err := st.ReadAssistantEvents(ctx, other.ID, other.Principal, 0, 10)
	if err != nil || theirs.State != other.State || len(theirs.Letters) != 2 || theirs.Letters["Person A"] != types.AssistantErasedPrincipal || theirs.Letters["Person B"] != "kim@example.com" {
		t.Errorf("another person's read after the erasure = %+v, %v, want the erased address replaced", theirs, err)
	}
}

// A run's append past AssistantSessionEventsMax events is refused and writes nothing; the server's own append is
// not capped, so the person's message and the session's end still land.
func TestAssistantRunEventsCappedPG(t *testing.T) {
	ctx, st, newRunID, pool := assistantStore(t)
	run := newRunID(t)
	s, err := st.CreateAssistantSession(ctx, newAssistantSession("cap-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO assistant_session_events (session_id, seq, kind, payload)
		SELECT $1, g, 'text', '{}'::jsonb FROM generate_series(1, $2::int) g`, s.ID, store.AssistantSessionEventsMax-1); err != nil {
		t.Fatal(err)
	}
	if _, err := st.AppendAssistantRunEvent(ctx, s.ID, types.AssistantEventText, nil); err != nil {
		t.Fatalf("the last event under the cap: %v", err)
	}
	if _, err := st.AppendAssistantRunEvent(ctx, s.ID, types.AssistantEventText, nil); !errors.Is(err, store.ErrAssistantSessionFull) {
		t.Fatalf("an event past the cap: %v, want ErrAssistantSessionFull", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM assistant_session_events WHERE session_id = $1`, s.ID).Scan(&n); err != nil || n != store.AssistantSessionEventsMax {
		t.Errorf("%d events after the refusal (%v), want %d", n, err, store.AssistantSessionEventsMax)
	}
	if _, err := st.AppendAssistantEvent(ctx, s.ID, types.AssistantEventUserMessage, nil); err != nil {
		t.Errorf("the server's own append past the cap: %v", err)
	}
}

// A session ended after its run ended takes the run's end time, so a late end does not restart the window; one
// ended while its run is live takes the time it ended. Only sessions on ended or missing runs are listed for the
// sweep to end, and the sweep cleans only the ids it is given that are past the window.
func TestAssistantSessionEndTakesTheRunsEndPG(t *testing.T) {
	ctx, st, newRunID, pool := assistantStore(t)
	ended := persistRun(t, ctx, pool, newRun(types.RunCompleted)).ID
	runEnd := time.Now().Add(-100 * time.Hour).UTC().Truncate(time.Microsecond)
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET ended_at = $2 WHERE id = $1`, ended, runEnd); err != nil {
		t.Fatal(err)
	}
	liveRun := newRunID(t)
	mk := func(run uuid.UUID, purpose types.AssistantPurpose) types.AssistantSession {
		s, err := st.CreateAssistantSession(ctx, newAssistantSession("eve-"+uuid.NewString(), &run, purpose))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := st.AppendAssistantEvent(ctx, s.ID, types.AssistantEventUserMessage, []byte(`{"text":"hello"}`)); err != nil {
			t.Fatal(err)
		}
		return s
	}
	abandoned, live := mk(ended, types.AssistantCompose), mk(liveRun, types.AssistantCompose)

	listed, err := st.LiveAssistantSessionsOnEndedRuns(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed, func(s types.AssistantSession) bool { return s.ID == abandoned.ID }) ||
		slices.ContainsFunc(listed, func(s types.AssistantSession) bool { return s.ID == live.ID }) {
		t.Fatalf("sessions on ended runs = %v, want the abandoned one and not the live run's", listed)
	}

	for _, s := range []types.AssistantSession{abandoned, live} {
		if _, _, err := st.EndAssistantSession(ctx, s.ID, types.AssistantEndRunEnded); err != nil {
			t.Fatal(err)
		}
	}
	got, err := st.GetAssistantSession(ctx, abandoned.ID, abandoned.Principal)
	if err != nil || got.EndedAt == nil || !got.EndedAt.Equal(runEnd) {
		t.Fatalf("the late end = %v (%v), want the run's end %v", got.EndedAt, err, runEnd)
	}
	got, err = st.GetAssistantSession(ctx, live.ID, live.Principal)
	if err != nil || got.EndedAt == nil || time.Since(*got.EndedAt) > time.Minute {
		t.Fatalf("an end on a live run = %v (%v), want now", got.EndedAt, err)
	}

	before := time.Now().Add(-72 * time.Hour)
	due, err := st.AssistantSessionsToSweep(ctx, before, store.AssistantSweepCursor{}, 10)
	if err != nil || len(due) != 1 || due[0].ID != abandoned.ID {
		t.Fatalf("due = %v (%v), want the abandoned session alone", due, err)
	}
	past := store.AssistantSweepCursor{EndedAt: *due[0].EndedAt, ID: due[0].ID}
	if rest, err := st.AssistantSessionsToSweep(ctx, before, past, 10); err != nil || len(rest) != 0 {
		t.Fatalf("due past the abandoned session = %v (%v), want none", rest, err)
	}
	n, err := st.SweepAssistantSessions(ctx, before, []uuid.UUID{abandoned.ID, live.ID})
	if err != nil || n != 1 {
		t.Fatalf("sweep = %d, %v, want 1: the live run's session ended inside the window", n, err)
	}
	if evs, _ := st.FindAssistantEvents(ctx, abandoned.ID, store.AssistantEventFilter{Limit: 10}); len(evs) != 0 {
		t.Errorf("the abandoned session kept %d events", len(evs))
	}
	if evs, _ := st.FindAssistantEvents(ctx, live.ID, store.AssistantEventFilter{Limit: 10}); len(evs) != 1 {
		t.Errorf("the session inside the window kept %d events, want 1", len(evs))
	}
}

// A turn_end posted again for a turn it names that already ended writes nothing and answers the stored end. One
// that names no turn ends the oldest turn still open, and with none open answers the newest end. The session
// counts one end per turn.
func TestAssistantTurnEndRepeatPG(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run := newRunID(t)
	s, err := st.CreateAssistantSession(ctx, newAssistantSession("frank-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	app := func(kind, payload string) types.AssistantEvent {
		t.Helper()
		e, err := st.AppendAssistantRunEvent(ctx, s.ID, kind, []byte(payload))
		if err != nil {
			t.Fatal(err)
		}
		return e
	}
	turnOf := func(e types.AssistantEvent) int64 {
		var p struct {
			TurnSeq int64 `json:"turn_seq"`
		}
		_ = json.Unmarshal(e.Payload, &p)
		return p.TurnSeq
	}
	first := app(types.AssistantEventUserMessage, `{"turn":"hi"}`)
	second := app(types.AssistantEventUserMessage, `{"turn":"and then"}`)
	named := fmt.Sprintf(`{"turn_seq":%d}`, first.Seq)
	end := app(types.AssistantEventTurnEnd, named)
	if again := app(types.AssistantEventTurnEnd, named); again.Seq != end.Seq || turnOf(end) != first.Seq {
		t.Fatalf("a repeat = seq %d, want the stored end %d naming turn %d (%s)", again.Seq, end.Seq, first.Seq, end.Payload)
	}
	next := app(types.AssistantEventTurnEnd, `{}`)
	if next.Seq == end.Seq || turnOf(next) != second.Seq {
		t.Fatalf("an end naming no turn = %d %s, want a new end of the open turn %d", next.Seq, next.Payload, second.Seq)
	}
	if again := app(types.AssistantEventTurnEnd, `{}`); again.Seq != next.Seq {
		t.Fatalf("an end with no turn open = seq %d, want the newest end %d", again.Seq, next.Seq)
	}
	if n, err := st.AssistantTurnCount(ctx, s.ID); err != nil || n != 2 {
		t.Fatalf("turns = %d (%v), want 2", n, err)
	}
}

// Served records are written under the session's lock: polls of one turn at once write one, a turn older than the
// newest on record writes none, and an ended session refuses.
func TestPG_RecordAssistantTurnServed(t *testing.T) {
	ctx, st, newRunID, _ := assistantStore(t)
	run := newRunID(t)
	s, err := st.CreateAssistantSession(ctx, newAssistantSession("gina-"+uuid.NewString(), &run, types.AssistantCompose))
	if err != nil {
		t.Fatal(err)
	}
	count := func() int {
		evs, err := st.FindAssistantEvents(ctx, s.ID, store.AssistantEventFilter{Kinds: []string{types.AssistantEventTurnServed}, Limit: 100})
		if err != nil {
			t.Fatal(err)
		}
		return len(evs)
	}
	var wrote atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.RecordAssistantTurnServed(ctx, s.ID, 5)
			if err != nil {
				t.Error(err)
			}
			if ok {
				wrote.Add(1)
			}
		}()
	}
	wg.Wait()
	if wrote.Load() != 1 || count() != 1 {
		t.Fatalf("8 records of turn 5 at once wrote %d and left %d, want 1 and 1", wrote.Load(), count())
	}
	if ok, err := st.RecordAssistantTurnServed(ctx, s.ID, 3); err != nil || ok || count() != 1 {
		t.Fatalf("an older turn = %v, %v with %d records, want nothing written", ok, err, count())
	}
	if ok, err := st.RecordAssistantTurnServed(ctx, s.ID, 9); err != nil || !ok || count() != 2 {
		t.Fatalf("a newer turn = %v, %v with %d records, want one more", ok, err, count())
	}
	if _, _, err := st.EndAssistantSession(ctx, s.ID, types.AssistantEndPerson); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordAssistantTurnServed(ctx, s.ID, 11); !errors.Is(err, store.ErrAssistantSessionEnded) {
		t.Errorf("an ended session = %v, want ErrAssistantSessionEnded", err)
	}
}
