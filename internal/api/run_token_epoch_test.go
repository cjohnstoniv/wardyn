// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/identity/embedded"
	"github.com/cjohnstoniv/wardyn/internal/identity/identitytest"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// epochRuStore is the recover door's test store with a run token epoch.
type epochRuStore struct {
	*ruStore
	*epochFake
}

const (
	epochMintPath  = "/api/v1/internal/credentials/mint"
	epochRenewPath = "/api/v1/internal/token/renew"
)

// newEpochEnv is a server over a RUNNING run whose lineage is jti and whose stopped pause gen was cut (gen 0: never
// stopped).
func newEpochEnv(t *testing.T, run types.AgentRun, jti string, gen int64) (*ruEnv, *epochFake) {
	t.Helper()
	rs := newRuStore()
	rs.runs[run.ID] = run
	ep := newEpochFake()
	ep.gate, ep.jti = true, jti
	if gen != 0 {
		ep.cuts[gen] = store.PauseRevoke{Cut: true}
	}
	return newRuEnv(t, &epochRuStore{ruStore: rs, epochFake: ep}, nil, nil), ep
}

func epochRun() types.AgentRun {
	return types.AgentRun{ID: uuid.New(), CreatedBy: ruSub, State: types.RunRunning}
}

// epochTok is a live run token for runID with id jti.
func (e *ruEnv) epochTok(runID uuid.UUID, jti string) string {
	return ruToken(e.t, e.key, runID, jti, internalAudience, -time.Hour)
}

func priorEpoch(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusUnauthorized && strings.Contains(w.Body.String(), `"`+reasonRunTokenPriorEpoch+`"`)
}

// TestRunTokenEpoch_PriorLineageRefusedFreshAllowed: after a stopped pause, a run token from before it is refused
// with 401 at a gated door and the revive's fresh token is accepted at once; a never-stopped run's tokens pass; a
// lineage that cannot be read refuses with a retryable 503.
func TestRunTokenEpoch_PriorLineageRefusedFreshAllowed(t *testing.T) {
	run, old, fresh := epochRun(), uuid.NewString(), uuid.NewString()
	e, ep := newEpochEnv(t, run, fresh, 7)
	if w := e.do(http.MethodPost, epochMintPath, e.epochTok(run.ID, old), uuid.Nil); !priorEpoch(w) {
		t.Fatalf("pre-cut token = %d %s; want 401 %s", w.Code, w.Body.String(), reasonRunTokenPriorEpoch)
	}
	if n := ruAuthFailRows(e.audit)[reasonRunTokenPriorEpoch]; n == 0 {
		t.Fatalf("auth-failed rows %v; want one for the refused token", ruAuthFailRows(e.audit))
	}
	if w := e.do(http.MethodPost, epochMintPath, e.epochTok(run.ID, fresh), uuid.Nil); priorEpoch(w) {
		t.Fatalf("fresh token = %d %s; want it past the gate", w.Code, w.Body.String())
	}

	ep.mu.Lock()
	ep.cuts = map[int64]store.PauseRevoke{}
	ep.mu.Unlock()
	if w := e.do(http.MethodPost, epochMintPath, e.epochTok(run.ID, old), uuid.Nil); priorEpoch(w) {
		t.Fatalf("never-stopped run = %d %s; want the gate to pass", w.Code, w.Body.String())
	}

	ep.mu.Lock()
	ep.cuts[7], ep.readErr = store.PauseRevoke{Cut: true}, errors.New("database down")
	ep.mu.Unlock()
	w := e.do(http.MethodPost, epochMintPath, e.epochTok(run.ID, fresh), uuid.Nil)
	if w.Code != http.StatusServiceUnavailable || ruRead(t, w).Reason != reasonRunTokenEpochUnreadable {
		t.Fatalf("unreadable lineage = %d %s; want 503 %s", w.Code, w.Body.String(), reasonRunTokenEpochUnreadable)
	}
}

// epochNonInternalAuth are the internal routes outside internalAuth, each with its own rules: the host sensor's
// ingest and the expired-token recovery door.
var epochNonInternalAuth = map[string]string{
	"POST /api/v1/internal/groundtruth":   "its own middleware and audience: a host sensor, not a run token",
	"POST /api/v1/internal/token/recover": "verifies an expired run token itself and refuses a cut lineage",
}

// TestInternalDoors_EpochGate walks every mounted internal route (Secrets set) with a bound run's pre-cut token:
// each answers 401 run_token_prior_epoch unless it is an exempt telemetry door or outside internalAuth.
func TestInternalDoors_EpochGate(t *testing.T) {
	run, old := epochRun(), uuid.NewString()
	key := ruKey(t)
	idp, err := embedded.New(key, "wardyn.local", identitytest.NewMemRevocationStore(), &syncAudit{})
	if err != nil {
		t.Fatal(err)
	}
	rs := newRuStore()
	rs.runs[run.ID] = run
	ep := newEpochFake()
	ep.gate, ep.jti, ep.cuts[3] = true, uuid.NewString(), store.PauseRevoke{Cut: true}
	srv, _, _, _ := newAuthzMatrixServer(t, everyInternalMount, func(c *Config) {
		c.Identity, c.Store = idp, &epochRuStore{ruStore: rs, epochFake: ep}
	})
	tok := ruToken(t, key, run.ID, old, internalAudience, -time.Hour)
	param := regexp.MustCompile(`\{([^}:]*)[^}]*\}`)
	walked := map[string]bool{}
	type route struct{ method, pattern, path string }
	var routes []route
	if err := chi.Walk(srv.router, func(method, pattern string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if !strings.HasPrefix(pattern, InternalPathPrefix) {
			return nil
		}
		path := param.ReplaceAllStringFunc(pattern, func(m string) string {
			switch param.FindStringSubmatch(m)[1] {
			case "runID":
				return run.ID.String()
			case "part":
				return "1"
			}
			return uuid.NewString()
		})
		if strings.HasSuffix(path, "*") {
			path = strings.TrimSuffix(path, "*") + "x"
		}
		walked[method+" "+pattern] = true
		routes = append(routes, route{method, pattern, path})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for key := range epochNonInternalAuth {
		if !walked[key] {
			t.Errorf("%s is on the non-internalAuth list and is not mounted", key)
		}
	}
	for _, key := range []string{"POST " + epochMintPath, "POST " + epochRenewPath, "POST /api/v1/internal/gateway-identity"} {
		if !walked[key] {
			t.Fatalf("%s is not walked: %v", key, slices.Sorted(maps.Keys(walked)))
		}
	}
	h := panicFails(t, srv.Handler())
	for _, rt := range routes {
		key := rt.method + " " + rt.pattern
		if _, ok := epochNonInternalAuth[key]; ok {
			continue
		}
		r := httptest.NewRequest(rt.method, rt.path, nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
		w := httptest.NewRecorder()
		h.ServeHTTP(deadlineRecorder{w}, r)
		switch {
		case epochExemptDoors[rt.method+" "+rt.path]:
			if priorEpoch(w) {
				t.Errorf("%s: exempt telemetry door refused a pre-cut token", key)
			}
		case !priorEpoch(w):
			t.Errorf("%s: pre-cut token = %d %s; want 401 %s", key, w.Code, w.Body.String(), reasonRunTokenPriorEpoch)
		}
	}
}

// TestInternalDoors_EpochGateExemptsTelemetry: the exempt list is exactly decisions, activity and proxy/loaded, by
// exact method and path; an escaped spelling of an exempt path is gated.
func TestInternalDoors_EpochGateExemptsTelemetry(t *testing.T) {
	want := []string{
		"POST " + InternalPathPrefix + "activity",
		"POST " + InternalPathPrefix + "decisions",
		"POST " + InternalPathPrefix + "proxy/loaded",
	}
	if got := slices.Sorted(maps.Keys(epochExemptDoors)); !slices.Equal(got, want) {
		t.Fatalf("exempt doors %v; want %v", got, want)
	}
	if got := slices.Sorted(maps.Keys(epochNonInternalAuth)); len(got) != 2 {
		t.Fatalf("non-internalAuth list %v; want groundtruth and the recover door", got)
	}
	run, old := epochRun(), uuid.NewString()
	e, _ := newEpochEnv(t, run, uuid.NewString(), 5)
	claims := &identity.Claims{RunID: run.ID, JTI: old}
	for _, door := range want {
		method, path, _ := strings.Cut(door, " ")
		r := httptest.NewRequest(method, path, nil)
		if e.srv.refusePriorEpochToken(httptest.NewRecorder(), r, claims) {
			t.Fatalf("%s: refused a pre-cut token at an exempt door", door)
		}
		r.URL.RawPath = path
		if !e.srv.refusePriorEpochToken(httptest.NewRecorder(), r, claims) {
			t.Fatalf("%s with an escaped spelling: not gated", door)
		}
		r = httptest.NewRequest(http.MethodGet, path, nil)
		if !e.srv.refusePriorEpochToken(httptest.NewRecorder(), r, claims) {
			t.Fatalf("GET %s: another method of an exempt path is not gated", path)
		}
	}
}

// TestRenew_RefusesStoppedPause: a renewal on a stopped pause whose generation is not cut yet answers 503
// run_renew_paused and mints nothing; once the generation is cut, a token of the lineage re-opened after the cut (a
// move's commit) is served, and a pre-cut token is refused by the gate first.
func TestRenew_RefusesStoppedPause(t *testing.T) {
	at := microNow()
	run, cur := epochRun(), uuid.NewString()
	run.PausedAt, run.PausedReason = &at, types.PauseStopped
	gen := pauseGen(run)
	e, ep := newEpochEnv(t, run, cur, 0)
	w := e.do(http.MethodPost, epochRenewPath, e.epochTok(run.ID, cur), uuid.Nil)
	if w.Code != http.StatusServiceUnavailable || ruRead(t, w).Reason != reasonRunRenewPaused || ruRead(t, w).Token != "" {
		t.Fatalf("renew on a stopped pause before its cut = %d %s; want 503 %s and no token", w.Code, w.Body.String(), reasonRunRenewPaused)
	}

	dest := uuid.NewString()
	ep.mu.Lock()
	ep.cuts[gen], ep.jti = store.PauseRevoke{Cut: true}, dest
	ep.mu.Unlock()
	if w := e.do(http.MethodPost, epochRenewPath, e.epochTok(run.ID, cur), uuid.Nil); !priorEpoch(w) {
		t.Fatalf("pre-cut token at renew = %d %s; want 401 %s", w.Code, w.Body.String(), reasonRunTokenPriorEpoch)
	}
	w = e.do(http.MethodPost, epochRenewPath, e.epochTok(run.ID, dest), uuid.Nil)
	if priorEpoch(w) || strings.Contains(w.Body.String(), reasonRunRenewPaused) {
		t.Fatalf("re-opened lineage at renew = %d %s; want it served past the stop", w.Code, w.Body.String())
	}
}

// TestRenew_ResumingFirstRenewServed: a Resume marks the row resuming at a later generation before the replacement
// proxy starts, so that proxy's first renewal on the fresh lineage is never refused as paused, though its own
// generation has no cut.
func TestRenew_ResumingFirstRenewServed(t *testing.T) {
	stoppedAt := microNow()
	resumeAt := stoppedAt.Add(time.Second)
	run, fresh := epochRun(), uuid.NewString()
	run.PausedAt, run.PausedReason = &resumeAt, types.PauseResuming
	e, _ := newEpochEnv(t, run, fresh, pauseGen(types.AgentRun{PausedAt: &stoppedAt}))
	w := e.do(http.MethodPost, epochRenewPath, e.epochTok(run.ID, fresh), uuid.Nil)
	if priorEpoch(w) || strings.Contains(w.Body.String(), reasonRunRenewPaused) {
		t.Fatalf("first renewal under a resuming row = %d %s; want it served", w.Code, w.Body.String())
	}
	if e.srv.refuseStoppedRenew(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, epochRenewPath, nil),
		&identity.Claims{RunID: run.ID, JTI: fresh}, run) {
		t.Fatal("refuseStoppedRenew refused a resuming row")
	}
}
