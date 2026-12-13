// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lsRefreshOutcomes is the outcome of each refresh row, by sequence, and how many refresh rows reached the sink.
func (e *lsEnv) lsRefreshOutcomes() (outcomes []any, sent int) {
	for _, r := range e.rows(listSourceRefreshAction) {
		outcomes = append(outcomes, r.Data["outcome"])
	}
	for _, ev := range e.sink.sent() {
		if ev.Action == listSourceRefreshAction {
			sent++
		}
	}
	return outcomes, sent
}

// Two refreshes read the source at the same attempt, as a second sweep leader's does for a moment. The first
// fetches, then waits while the second fetches a newer list and commits it; then the first goes on. Whether the first
// fetched the older list or failed, it is dropped: the source keeps the second's revision and attempt, the target the
// second's list under its stamp, and the second's row is the only refresh row. Old code: the first compared only the
// generation and the credential version, which a refresh never moves, so it put the older list back, or marked the
// source failing with a failing row.
func TestListSourceOverlappingRefreshesKeepTheNewer(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(map[bool]string{false: "older list", true: "failure"}[fail], func(t *testing.T) {
			e := newLSEnv(t, false)
			if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
				t.Fatalf("put = %d %s", w.Code, w.Body)
			}
			src, _ := e.source()
			ctx := context.Background()
			if fail {
				e.files.fail[lsURL] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
			}
			var second types.EgressListSource
			hook := func() {
				delete(e.files.fail, lsURL)
				e.files.bodies[lsURL] = "c.example\n"
				if err := e.srv.refreshListSource(ctx, src); err != nil {
					t.Errorf("second refresh = %v", err)
				}
				second, _ = e.source()
			}
			e.srv.cfg.ListSourceFetch = func(ctx context.Context, kind, url, repo, ref, path string) ([]byte, error) {
				raw, err := e.files.fetch(ctx, kind, url, repo, ref, path)
				if f := hook; f != nil {
					hook = nil
					f() // the first refresh has fetched and waits; the second runs to its commit
				}
				return raw, err
			}
			if err := e.srv.refreshListSource(ctx, src); err != nil {
				t.Fatal(err)
			}
			if second.Revision == src.Revision {
				t.Fatalf("the second refresh did not commit a new revision: %+v", second)
			}
			got, _ := e.source()
			if got.Revision != second.Revision || !got.LastAttemptAt.Equal(second.LastAttemptAt) || got.FailingSince != nil || got.LastError != "" {
				t.Fatalf("source = rev %s at %s, failing %v %q; want the second refresh's rev %s at %s",
					got.Revision, got.LastAttemptAt, got.FailingSince, got.LastError, second.Revision, second.LastAttemptAt)
			}
			u := e.profile(e.unit.ID)
			if stamp := u.ListStamps["allowed_domains"]; !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) ||
				stamp.Revision != second.Revision || stamp.SourceID != src.ID {
				t.Fatalf("target = %q %+v, want the second refresh's list under its stamp", u.Ceiling.AllowedDomains, u.ListStamps)
			}
			if outcomes, sent := e.lsRefreshOutcomes(); !slices.Equal(outcomes, []any{"updated"}) || sent != 1 {
				t.Fatalf("refresh rows = %v, %d at the sink; want the second's updated row only", outcomes, sent)
			}
		})
	}
}

// A failing source: a refresh fails again and plans that failure (no row: the source is already failing). Before it
// commits, another refresh recovers the source at the same revision, which changes nothing the first plan was built
// from. The failure is dropped under the commit's row lock: the source stays recovered at the recovery's attempt,
// with one failing row and one recovery row. Old code: the commit found nothing moved, wrote the failure back, and
// left the source failing with no failing row for it.
func TestListSourceStaleFailureAfterARecoveryIsDropped(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	ctx := context.Background()
	e.files.fail[lsURL] = &egresslist.Error{Class: egresslist.ClassFetchStatus}
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	failing, _ := e.source()
	if failing.FailingSince == nil {
		t.Fatalf("source = %+v, want it failing", failing)
	}
	var recovered types.EgressListSource
	hook := func() {
		delete(e.files.fail, lsURL)
		if err := e.srv.refreshListSource(ctx, failing); err != nil {
			t.Errorf("recovery = %v", err)
		}
		recovered, _ = e.source()
	}
	e.srv.cfg.Store = overPG(lsDryHookStore{PG: e.served, hook: &hook}) // after the failure's plan read, before its commit
	if err := e.srv.refreshListSource(ctx, failing); err != nil {
		t.Fatal(err)
	}
	if recovered.FailingSince != nil || recovered.LastAttemptAt.Equal(failing.LastAttemptAt) {
		t.Fatalf("the recovery did not commit: %+v", recovered)
	}
	got, _ := e.source()
	if got.FailingSince != nil || got.LastError != "" || !got.LastAttemptAt.Equal(recovered.LastAttemptAt) || got.Revision != src.Revision {
		t.Fatalf("source = failing %v %q at %s, rev %s; want the recovery's at %s", got.FailingSince, got.LastError,
			got.LastAttemptAt, got.Revision, recovered.LastAttemptAt)
	}
	if u := e.profile(e.unit.ID); u.ListStamps["allowed_domains"].Revision != src.Revision {
		t.Fatalf("target stamp = %+v, want rev %s", u.ListStamps, src.Revision)
	}
	if outcomes, sent := e.lsRefreshOutcomes(); !slices.Equal(outcomes, []any{"failing", "unchanged"}) || sent != 2 {
		t.Fatalf("refresh rows = %v, %d at the sink; want the failing row and the recovery only", outcomes, sent)
	}
}

// A failing source writes one refresh row for an outage that keeps one class and one more when the class changes,
// still naming the failing_since the outage began; the unit's binding shows the current class and no more.
func TestListSourceRefreshFailureClassChange(t *testing.T) {
	e := newLSEnv(t, false)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsBody("allowed_domains", lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("put = %d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	refresh := func(class string) {
		t.Helper()
		e.files.fail[lsURL] = &egresslist.Error{Class: class}
		cur, _ := e.source()
		if err := e.srv.refreshListSource(ctx, cur); err != nil {
			t.Fatal(err)
		}
	}
	refresh(egresslist.ClassFetchStatus)
	refresh(egresslist.ClassFetchStatus)
	if n := len(e.rows(listSourceRefreshAction)); n != 1 {
		t.Fatalf("refresh rows after two identical failures = %d, want 1", n)
	}
	refresh(egresslist.ClassFetchTLS)
	rows := e.rows(listSourceRefreshAction)
	if len(rows) != 2 || rows[1].Data["class"] != egresslist.ClassFetchTLS || rows[1].Data["failing_since"] != rows[0].Data["failing_since"] {
		t.Fatalf("refresh rows = %+v, want a second failing row for the new class with the outage's start", rows)
	}
	bindings, err := e.srv.unitListBindings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := bindings(e.profile(e.unit.ID).ListStamps)
	if len(got) != 1 || got[0].FailureClass != egresslist.ClassFetchTLS {
		t.Fatalf("unit bindings = %+v, want failure_class %s", got, egresslist.ClassFetchTLS)
	}
}
