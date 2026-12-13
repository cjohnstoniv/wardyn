// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// signinBlockedKillRunner is signinFakeRunner whose KillSandbox waits for the test to release it, as a teardown
// that stalls.
type signinBlockedKillRunner struct {
	*signinFakeRunner
	entered chan struct{}
	release chan struct{}
}

func (r signinBlockedKillRunner) KillSandbox(ctx context.Context, _ string) error {
	close(r.entered)
	select {
	case <-r.release:
	case <-ctx.Done():
	}
	return nil
}

// signinCountingListStore is signinTestStore recording the size of every page the sweep reads.
type signinCountingListStore struct {
	*signinTestStore
	pages *[]int
}

func (s signinCountingListStore) ListOpenDesktopSignins(ctx context.Context, afterBeganAt time.Time, afterID uuid.UUID, limit int) ([]types.DesktopSignin, error) {
	out, err := s.signinTestStore.ListOpenDesktopSignins(ctx, afterBeganAt, afterID, limit)
	*s.pages = append(*s.pages, len(out))
	return out, err
}

// openOnEndedRun adds a sign-in begun at began on a run that has ended, which the sweep closes at once.
func (s *signinTestStore) openOnEndedRun(t *testing.T, began time.Time) uuid.UUID {
	t.Helper()
	run := types.AgentRun{ID: uuid.New(), CreatedBy: signinOwner, State: types.RunKilled}
	s.putRun(run)
	si := types.DesktopSignin{ID: uuid.New(), RunID: run.ID, Holder: signinOwner, BeganAt: began, ExpiresAt: began.Add(desktopSigninWindow)}
	if err := s.BeginDesktopSignin(context.Background(), si); err != nil {
		t.Fatal(err)
	}
	return si.ID
}

func (s *signinTestStore) closed(id uuid.UUID) bool {
	s.smu.Lock()
	defer s.smu.Unlock()
	return s.signins[id].EndedAt != nil
}

// TestDesktopSignin_AStalledSandboxDoesNotHoldTheSweep: the sign-in of a killed run whose sandbox teardown stalls
// holds one of the sweep's workers; a due sign-in of another run, begun later, closes while it waits, and the stalled
// one closes once its teardown answers.
func TestDesktopSignin_AStalledSandboxDoesNotHoldTheSweep(t *testing.T) {
	kills := 0
	f := signinOwedFixture(t, nil, &kills)
	blocked := signinBlockedKillRunner{f.rn, make(chan struct{}), make(chan struct{})}
	f.srv.cfg.Runner = blocked
	stalled := f.st.only(t).ID
	due := f.st.openOnEndedRun(t, time.Now().Add(time.Minute))

	done := make(chan error, 1)
	go func() { done <- f.srv.sweepDesktopSignins(context.Background()) }()
	<-blocked.entered
	deadline := time.Now().Add(10 * time.Second)
	for !f.st.closed(due) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !f.st.closed(due) {
		t.Fatal("the due sign-in stayed open while another run's teardown stalled")
	}
	if f.st.closed(stalled) {
		t.Fatal("the stalled sign-in closed before its teardown answered")
	}
	close(blocked.release)
	if err := <-done; err != nil {
		t.Fatalf("sweep = %v, want nil", err)
	}
	if !f.st.closed(stalled) {
		t.Error("the stalled sign-in stayed open after its teardown answered")
	}
}

// TestDesktopSignin_TheSweepReadsOpenRowsInBoundedPages: more open sign-ins than one page are all visited, each
// page no larger than signinSweepPage.
func TestDesktopSignin_TheSweepReadsOpenRowsInBoundedPages(t *testing.T) {
	f := newSigninFixture(t)
	var pages []int
	f.srv.cfg.Store = signinCountingListStore{f.st, &pages}
	base := time.Now().Add(-time.Hour)
	var ids []uuid.UUID
	for i := range 2*signinSweepPage + 5 {
		ids = append(ids, f.st.openOnEndedRun(t, base.Add(time.Duration(i)*time.Second)))
	}
	if err := f.srv.sweepDesktopSignins(context.Background()); err != nil {
		t.Fatalf("sweep = %v, want nil", err)
	}
	for _, id := range ids {
		if !f.st.closed(id) {
			t.Fatalf("sign-in %s stayed open: a page was never visited", id)
		}
	}
	if len(pages) < 3 {
		t.Errorf("pages read = %v, want at least 3", pages)
	}
	for _, n := range pages {
		if n > signinSweepPage {
			t.Errorf("a page held %d rows, want at most %d", n, signinSweepPage)
		}
	}
}
