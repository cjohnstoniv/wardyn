// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// countFilterStore is recordingRunsStore that also keeps the filter of every hidden-count read.
type countFilterStore struct {
	*recordingRunsStore
	cmu     sync.Mutex
	counted []store.RunFilter
}

func (s *countFilterStore) CountHiddenRuns(ctx context.Context, f store.RunFilter) (int, int, error) {
	s.cmu.Lock()
	s.counted = append(s.counted, f)
	s.cmu.Unlock()
	return s.recordingRunsStore.CountHiddenRuns(ctx, f)
}

var _ store.RunsFilteredPager = (*countFilterStore)(nil)

func endedAfterFixture(t *testing.T) (*Server, *countFilterStore) {
	t.Helper()
	ast := newAuthzStore()
	rec := &countFilterStore{recordingRunsStore: &recordingRunsStore{fakeRunsFilteredStore: &fakeRunsFilteredStore{ast}}}
	h := newHarness(t)
	cfg := baseTestConfig(h, rec)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.Approvals = newAuthzApprovals(ast)
	return New(cfg), rec
}

// ended_after reaches the ended arm of the list read and is echoed; the hidden counts never read it.
func TestListRunsFiltered_EndedAfterReachesTheEndedArm(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	cut := strings.TrimSuffix(base.Format(time.RFC3339), "Z") + ".5Z"

	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&ended_after="+cut, sess, "")
	if w.Code != http.StatusOK {
		t.Fatalf("ended_after: status = %d, body=%s", w.Code, w.Body.String())
	}
	want := base.Add(500 * time.Millisecond)
	listed := rec.seen()
	if len(listed) != 1 || !listed[0].EndedAfter.Equal(want) {
		t.Errorf("the list read saw %+v, want one filter with EndedAfter %v", listed, want)
	}
	rec.cmu.Lock()
	counted := append([]store.RunFilter(nil), rec.counted...)
	rec.cmu.Unlock()
	if len(counted) != 1 || !counted[0].EndedAfter.IsZero() {
		t.Errorf("the hidden-count read saw %+v, want one filter with a zero EndedAfter", counted)
	}
	if got := w.Header().Get("X-Wardyn-Ended-After"); got != cut {
		t.Errorf("X-Wardyn-Ended-After = %q, want %q", got, cut)
	}

	plain := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user", sess, "")
	if plain.Code != http.StatusOK {
		t.Fatalf("no ended_after: status = %d, body=%s", plain.Code, plain.Body.String())
	}
	listed = rec.seen()
	if len(listed) != 2 || !listed[1].EndedAfter.IsZero() {
		t.Errorf("the read without ended_after saw %+v, want a zero EndedAfter", listed)
	}
	if _, ok := plain.Header()["X-Wardyn-Ended-After"]; ok {
		t.Error("a read without ended_after sent X-Wardyn-Ended-After")
	}
}

// A cut that is not an RFC 3339 time is refused with its own reason; an empty one is no cut.
func TestListRunsFiltered_EndedAfterRefusesAMalformedTime(t *testing.T) {
	srv, _ := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	for _, v := range []string{"yesterday", time.Now().Format(time.DateOnly)} {
		w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&ended_after="+v, sess, "")
		if w.Code != http.StatusBadRequest {
			t.Errorf("ended_after=%s: status = %d, want 400; body=%s", v, w.Code, w.Body.String())
		}
		if got := errorReason(w); got != reasonInvalidEndedAfterParam {
			t.Errorf("ended_after=%s: reason = %q, want %q", v, got, reasonInvalidEndedAfterParam)
		}
	}
	if w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&ended_after=", sess, ""); w.Code != http.StatusOK {
		t.Errorf("ended_after= (empty): status = %d, want 200; body=%s", w.Code, w.Body.String())
	}
}

// status=needs answers live rows only, so it never reads the cut and never echoes it.
func TestListRunsFiltered_NeedsIgnoresEndedAfter(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&status=needs&ended_after="+time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), sess, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if _, ok := w.Header()["X-Wardyn-Ended-After"]; ok {
		t.Error("status=needs echoed X-Wardyn-Ended-After")
	}
	for _, f := range rec.seen() {
		if !f.EndedAfter.IsZero() {
			t.Errorf("status=needs read with EndedAfter %v", f.EndedAfter)
		}
	}
}

// A malformed cut is refused in every view, status=needs included, where a valid one is ignored, and the list is
// never read for it.
func TestListRunsFiltered_NeedsRefusesAMalformedEndedAfter(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	for _, v := range []string{"yesterday", time.Now().Format(time.DateOnly)} {
		w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&status=needs&ended_after="+v, sess, "")
		if w.Code != http.StatusBadRequest || errorReason(w) != reasonInvalidEndedAfterParam {
			t.Errorf("status=needs with ended_after=%s = %d %q, want 400 %s; body=%s", v, w.Code, errorReason(w), reasonInvalidEndedAfterParam, w.Body.String())
		}
	}
	if listed := rec.seen(); len(listed) != 0 {
		t.Errorf("a refused cut still read the list: %+v", listed)
	}
}

// When a request carries both an over-long q and a malformed ended_after, the q refusal comes first: both answer
// 400, and the reason says which parameter was judged.
func TestListRunsFiltered_LongQueryIsRefusedBeforeMalformedEndedAfter(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	long := strings.Repeat("a", maxRunsListQueryLen+1)
	for name, path := range map[string]string{
		"both bad":                "/api/v1/runs?view=user&q=" + long + "&ended_after=yesterday",
		"both bad, q after":       "/api/v1/runs?view=user&ended_after=yesterday&q=" + long,
		"both bad, status=needs":  "/api/v1/runs?view=user&status=needs&q=" + long + "&ended_after=yesterday",
		"only q bad, valid after": "/api/v1/runs?view=user&q=" + long + "&ended_after=" + time.Now().UTC().Add(-time.Hour).Format(time.RFC3339),
	} {
		if w := doSSO(t, srv, http.MethodGet, path, sess, ""); w.Code != http.StatusBadRequest || errorReason(w) != reasonRunsSearchQueryTooLong {
			t.Errorf("%s = %d %q, want 400 %s; body=%s", name, w.Code, errorReason(w), reasonRunsSearchQueryTooLong, w.Body.String())
		}
	}
	if w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?view=user&q=ok&ended_after=yesterday", sess, ""); errorReason(w) != reasonInvalidEndedAfterParam {
		t.Errorf("a short q with a malformed cut = %d %q, want %s", w.Code, errorReason(w), reasonInvalidEndedAfterParam)
	}
	if listed := rec.seen(); len(listed) != 0 {
		t.Errorf("a refused request still read the list: %+v", listed)
	}
}

// ended_after on its own, with no view, still takes the filtered route: it is validated and echoed.
func TestListRunsFiltered_EndedAfterAloneTakesTheFilteredRoute(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	cut := time.Now().UTC().Truncate(time.Second).Add(-time.Hour).Format(time.RFC3339)

	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?ended_after="+cut, sess, "")
	if w.Code != http.StatusOK {
		t.Fatalf("standalone ended_after: status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Wardyn-Ended-After"); got != cut {
		t.Errorf("X-Wardyn-Ended-After = %q, want %q", got, cut)
	}
	if listed := rec.seen(); len(listed) != 1 || listed[0].EndedAfter.IsZero() {
		t.Errorf("the list read saw %+v, want one filter carrying the cut", listed)
	}

	bad := doSSO(t, srv, http.MethodGet, "/api/v1/runs?ended_after=yesterday", sess, "")
	if bad.Code != http.StatusBadRequest {
		t.Fatalf("standalone invalid ended_after: status = %d, want 400; body=%s", bad.Code, bad.Body.String())
	}
	if got := errorReason(bad); got != reasonInvalidEndedAfterParam {
		t.Errorf("reason = %q, want %q", got, reasonInvalidEndedAfterParam)
	}
}

// A member's standalone ended_after is still scoped to the member's own runs.
func TestListRunsFiltered_EndedAfterAloneKeepsAMemberInScope(t *testing.T) {
	srv, rec := endedAfterFixture(t)
	sess := ssoSession(t, "sub-cut", "cut@corp.example", oidc.RoleUser)
	seed := func(createdBy string) uuid.UUID {
		id := uuid.New()
		ast := rec.recordingRunsStore.fakeRunsFilteredStore.authzStore
		ast.mu.Lock()
		ast.runs[id] = types.AgentRun{ID: id, CreatedBy: createdBy, State: types.RunRunning, Agent: "claude-code"}
		ast.mu.Unlock()
		return id
	}
	own, foreign := seed("sub-cut"), seed("someone-else")

	cut := time.Now().UTC().Truncate(time.Second).Add(-time.Hour).Format(time.RFC3339)
	w := doSSO(t, srv, http.MethodGet, "/api/v1/runs?ended_after="+cut, sess, "")
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body=%s", w.Code, w.Body.String())
	}
	if got := w.Header().Get("X-Wardyn-Ended-After"); got != cut {
		t.Errorf("X-Wardyn-Ended-After = %q, want %q: the filtered route did not run", got, cut)
	}
	if listed := rec.seen(); len(listed) != 1 || listed[0].Owner != "sub-cut" {
		t.Errorf("the list read saw %+v, want one filter scoped to the member", listed)
	}
	var ids []uuid.UUID
	for _, run := range decodeJSON[[]types.AgentRun](t, w) {
		ids = append(ids, run.ID)
	}
	if !slices.Contains(ids, own) || slices.Contains(ids, foreign) {
		t.Errorf("listed runs = %v, want the member's %s and not %s", ids, own, foreign)
	}
}
