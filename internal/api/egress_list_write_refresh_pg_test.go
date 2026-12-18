// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// onNextFetch runs f once, inside the next list fetch, after that fetch has read its file and before it returns: the
// fetch's caller holds what it read and waits while f runs.
func (e *lsEnv) onNextFetch(f func()) {
	e.srv.cfg.ListSourceFetch = func(ctx context.Context, kind, url, repo, ref, path string) ([]byte, error) {
		raw, err := e.files.fetch(ctx, kind, url, repo, ref, path)
		if g := f; g != nil {
			f = nil
			g()
		}
		return raw, err
	}
}

// refreshTo serves body at lsURL and refreshes the source as it is stored now. It returns the source after.
func (e *lsEnv) refreshTo(body string) types.EgressListSource {
	e.t.Helper()
	src, _ := e.source()
	e.files.bodies[lsURL] = body
	if err := e.srv.refreshListSource(context.Background(), src); err != nil {
		e.t.Errorf("refresh = %v", err)
	}
	got, _ := e.source()
	return got
}

// wantHolds fails unless unit id holds domains under the source's stamp at revision rev.
func (e *lsEnv) wantHolds(what string, id uuid.UUID, rev string, domains ...string) {
	e.t.Helper()
	u := e.profile(id)
	if st := u.ListStamps["allowed_domains"]; !slices.Equal(u.Ceiling.AllowedDomains, domains) || st.Revision != rev {
		e.t.Fatalf("%s: unit %s = %q %+v, want %q under revision %s", what, u.Name, u.Ceiling.AllowedDomains, u.ListStamps, domains, rev)
	}
}

// A direct write that only adds a binding fetches the file, then waits while a refresh stores a newer list (an
// allow removed upstream). The write is refused 409 governance_change_stale with nothing written: the bound unit
// keeps the refresh's list under its stamp, and the source its binding and generation. A retry fetches the file
// again and binds both units to the newer list. Old code: the write planned again from the refreshed rows with the
// list it had fetched, stamped it as fetched now, and put the removed allow back on every binding.
func TestListSourceDirectWriteAcrossARefreshIsRefused(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	before, _ := e.source()
	two := e.seedProfile("ls-two", "pypi.org")
	var refreshed types.EgressListSource
	e.onNextFetch(func() { refreshed = e.refreshTo("a.example\n") })
	w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(two.ID)))
	lsWantReason(t, "write across a refresh", w, http.StatusConflict, reasonGovernanceChangeStale)
	if refreshed.Revision == before.Revision {
		t.Fatalf("the refresh stored no new revision: %+v", refreshed)
	}
	got, _ := e.source()
	if got.Generation != before.Generation || got.Revision != refreshed.Revision || len(got.Bindings) != 1 {
		t.Fatalf("source = gen %d rev %s, %d bindings; want gen %d at the refresh's rev %s with one binding",
			got.Generation, got.Revision, len(got.Bindings), before.Generation, refreshed.Revision)
	}
	e.wantHolds("after the refused write", e.unit.ID, refreshed.Revision, "a.example")
	if u := e.profile(two.ID); len(u.ListStamps) != 0 || !slices.Equal(u.Ceiling.AllowedDomains, []string{"pypi.org"}) {
		t.Fatalf("unbound unit = %q %+v, want it untouched", u.Ceiling.AllowedDomains, u.ListStamps)
	}
	if n := len(e.rows(listSourceWriteAction)); n != 1 {
		t.Fatalf("write rows = %d, want the first write's only", n)
	}
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(two.ID))); w.Code != http.StatusOK {
		t.Fatalf("retry = %d %s", w.Code, w.Body)
	}
	e.wantHolds("after the retry", e.unit.ID, refreshed.Revision, "a.example")
	e.wantHolds("after the retry", two.ID, refreshed.Revision, "a.example")
}

// The same race on the held path: the approval of a binding-only change fetches, then waits while a refresh stores a
// newer list. The approval is refused 409 list_source_fetch_failed naming source_changed, the change stays pending,
// and the bound unit keeps the refresh's list. Approving again fetches again and applies the newer list to both
// units. Old code: the fence compared only the source's id and generation, which a refresh does not move.
func TestListSourceApprovalAcrossARefreshStaysPending(t *testing.T) {
	e := newLSEnv(t, true)
	if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	two := e.seedProfile("ls-two", "pypi.org")
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(two.ID))))
	var refreshed types.EgressListSource
	e.onNextFetch(func() { refreshed = e.refreshTo("a.example\n") })
	w := e.call(e.bob, http.MethodPost, lsApprovePath(ch.ID), "")
	if w.Code != http.StatusConflict || errorReason(w) != reasonListSourceFetchFailed || !strings.Contains(w.Body.String(), egresslist.ClassSourceChanged) {
		t.Fatalf("approve across a refresh = %d %s, want 409 list_source_fetch_failed naming %s", w.Code, w.Body, egresslist.ClassSourceChanged)
	}
	if got, err := e.pg.GetGovernanceChange(context.Background(), ch.ID); err != nil || got.State != types.GovernanceChangePending {
		t.Fatalf("change = %+v, %v; want it pending", got, err)
	}
	if got, _ := e.source(); got.Revision != refreshed.Revision || len(got.Bindings) != 1 {
		t.Fatalf("source = rev %s, %d bindings; want the refresh's rev %s with one binding", got.Revision, len(got.Bindings), refreshed.Revision)
	}
	e.wantHolds("after the refused approval", e.unit.ID, refreshed.Revision, "a.example")
	if w := e.call(e.bob, http.MethodPost, lsApprovePath(ch.ID), ""); w.Code != http.StatusOK {
		t.Fatalf("approve again = %d %s", w.Code, w.Body)
	}
	e.wantHolds("after approving again", e.unit.ID, refreshed.Revision, "a.example")
	e.wantHolds("after approving again", two.ID, refreshed.Revision, "a.example")
}

// A write that moves the source to another file is not refused by a refresh of the old file that lands during its
// fetch: the source takes the new file's list, and the unit holds it under the new revision.
func TestListSourceMoveAcrossARefreshApplies(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	const moved = "https://lists.example.com/b.txt"
	e.files.bodies[moved] = "c.example\n"
	var refreshed types.EgressListSource
	e.onNextFetch(func() { refreshed = e.refreshTo("a.example\n") })
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBodyAt("allowed_domains", moved, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("move across a refresh = %d %s, want 200", w.Code, w.Body)
	}
	got, _ := e.source()
	if got.URL != moved || got.Revision == refreshed.Revision || got.Generation != refreshed.Generation+1 {
		t.Fatalf("source = %s rev %s gen %d; want the moved file's list at gen %d", got.URL, got.Revision, got.Generation, refreshed.Generation+1)
	}
	e.wantHolds("after the move", e.unit.ID, got.Revision, "c.example")
}

// failNextPlan makes the next plan read be followed by a refresh that fails: it installs, inside the next fetch, a
// hook that runs after the next governance read (the plan's). A failed refresh moves the source's last attempt and
// nothing a plan's state hash names.
func (e *lsEnv) failNextPlan() {
	fail := func() {
		e.files.fail[lsURL] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
		src, _ := e.source()
		if err := e.srv.refreshListSource(context.Background(), src); err != nil {
			e.t.Errorf("refresh = %v", err)
		}
	}
	e.onNextFetch(func() { e.srv.cfg.Store = overPG(lsDryHookStore{PG: e.served, hook: &fail}) })
}

// The same race, judged under the commit's lock: a refresh that fails lands after the write's or the approval's plan
// read the source. Only the commit's compare of the source's last attempt sees it. The write is refused 409
// governance_change_stale, the approval 409 source_changed with the change pending, and the source keeps its failure
// and its one binding. Once the file reads again, a retry or a second approval binds both units. Old code: the
// commit wrote the list fetched before the failure, cleared the failure and stamped the list as fetched then.
func TestListSourceWriteAcrossAFailedRefreshIsRefusedAtTheCommit(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "write", true: "approval"}[held], func(t *testing.T) {
			e := newLSEnv(t, held)
			if w := e.admin(http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
				t.Fatalf("put = %d %s", w.Code, w.Body)
			}
			before, _ := e.source()
			two := e.seedProfile("ls-two", "pypi.org")
			both := lsBody("allowed_domains", lsUnit(e.unit.ID), lsUnit(two.ID))
			again := func() *httptest.ResponseRecorder { return e.call(e.alice, http.MethodPut, lsPath, both) }
			if held {
				ch := e.pending(again())
				again = func() *httptest.ResponseRecorder { return e.call(e.bob, http.MethodPost, lsApprovePath(ch.ID), "") }
				e.failNextPlan()
				w := again()
				if w.Code != http.StatusConflict || errorReason(w) != reasonListSourceFetchFailed || !strings.Contains(w.Body.String(), egresslist.ClassSourceChanged) {
					t.Fatalf("approve = %d %s, want 409 list_source_fetch_failed naming %s", w.Code, w.Body, egresslist.ClassSourceChanged)
				}
				if got, err := e.pg.GetGovernanceChange(context.Background(), ch.ID); err != nil || got.State != types.GovernanceChangePending {
					t.Fatalf("change = %+v, %v; want it pending", got, err)
				}
			} else {
				e.failNextPlan()
				lsWantReason(t, "write", again(), http.StatusConflict, reasonGovernanceChangeStale)
			}
			got, _ := e.source()
			if got.LastError != egresslist.ClassFetchStatus || got.FailingSince == nil || got.Generation != before.Generation || len(got.Bindings) != 1 {
				t.Fatalf("source = %q since %v, gen %d, %d bindings; want it failing at gen %d with one binding",
					got.LastError, got.FailingSince, got.Generation, len(got.Bindings), before.Generation)
			}
			if u := e.profile(two.ID); len(u.ListStamps) != 0 {
				t.Fatalf("unbound unit = %+v, want it untouched", u.ListStamps)
			}
			delete(e.files.fail, lsURL)
			if w := again(); w.Code != http.StatusOK {
				t.Fatalf("again = %d %s", w.Code, w.Body)
			}
			e.wantHolds("after the retry", two.ID, before.Revision, "a.example", "b.example")
		})
	}
}

// A write, an approval and a refresh stamp the source as fetched when the fetch returned, not when the commit was
// planned or made: the clock moves on after the plan's read, and fetched_at and last_attempt_at keep the fetch's
// time. Old code stamped the plan's time (a write, an approval) or the commit's (a refresh).
func TestListSourceStampsTheFetchTime(t *testing.T) {
	for _, path := range []string{"write", "approval", "refresh"} {
		t.Run(path, func(t *testing.T) {
			e := newLSEnv(t, path == "approval")
			var ch types.GovernanceChange
			if path == "approval" {
				ch = e.pending(e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))))
			} else if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
				t.Fatalf("put = %d %s", w.Code, w.Body)
			}
			clock := time.Now().UTC().Truncate(time.Microsecond)
			e.srv.cfg.Now = func() time.Time { return clock }
			fetched := clock.Add(time.Second)
			later := func() { clock = fetched.Add(time.Minute) }
			e.onNextFetch(func() {
				clock = fetched
				e.srv.cfg.Store = overPG(lsDryHookStore{PG: e.served, hook: &later}) // the next read is the plan's
			})
			switch path {
			case "write":
				if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
					t.Fatalf("write = %d %s", w.Code, w.Body)
				}
			case "approval":
				if w := e.call(e.bob, http.MethodPost, lsApprovePath(ch.ID), ""); w.Code != http.StatusOK {
					t.Fatalf("approve = %d %s", w.Code, w.Body)
				}
			default:
				src, _ := e.source()
				e.files.bodies[lsURL] = "a.example\n"
				if err := e.srv.refreshListSource(context.Background(), src); err != nil {
					t.Fatal(err)
				}
			}
			if got, _ := e.source(); !got.FetchedAt.Equal(fetched) || !got.LastAttemptAt.Equal(fetched) {
				t.Fatalf("fetched_at %v, last_attempt_at %v; want the fetch's time %v", got.FetchedAt, got.LastAttemptAt, fetched)
			}
		})
	}
}
