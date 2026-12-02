// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recoverKeyed asks the recover door off the relay, carrying key in identity.RecoveryKeyHeader when it is set.
func (e *ruEnv) recoverKeyed(token, key string) *httptest.ResponseRecorder {
	e.t.Helper()
	r := httptest.NewRequest(http.MethodPost, ruRecoverPath, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if key != "" {
		r.Header.Set(identity.RecoveryKeyHeader, key)
	}
	r.Host = "127.0.0.1"
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	e.direct.ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// ruStampLands makes st's stamp land as the store's does: the stamped token becomes the lineage, stamped now on the
// database's clock, with the seal the stamp stored.
func ruStampLands(st *ruStore) {
	st.onStamp = func(s *ruStore) {
		s.mu.Lock()
		defer s.mu.Unlock()
		last := s.stamps[len(s.stamps)-1]
		s.lineage = store.TokenLineage{JTI: last.jti, RenewedAt: s.dbNow, RecoverySeal: last.seal}
	}
}

// ruReplayAnswer is a 200's body.
type ruReplayAnswer struct {
	Token     string `json:"token"`
	ExpiresAt string `json:"expires_at"`
}

// TestRecover_LostAnswerIsTakenBackBySameProxy: a recovery whose 200 never reaches the proxy is asked again with the
// same expired token and recovery key, after the server already rotated. The ask gets the same token and expiry back,
// with no second mint or stamp, one run.token.recover row and one run.token.recover.replay row, and the token handed
// back is the run's current one. A party holding only the expired token (no key, or another key) is still refused
// token_lineage_retired, with no token and no replay row.
func TestRecover_LostAnswerIsTakenBackBySameProxy(t *testing.T) {
	runID, jti := uuid.New(), uuid.NewString()
	st := ruPassingStore(runID, jti)
	st.dbNow = time.Now()
	ruStampLands(st)
	e := newRuEnv(t, st, nil, nil)
	expired, key := e.expired(runID, jti, 2*time.Hour), identity.NewRecoveryKey()

	lost := e.recoverKeyed(expired, key) // the answer the proxy never reads
	if lost.Code != http.StatusOK {
		t.Fatalf("first recover = %d %s, want 200", lost.Code, lost.Body.String())
	}
	var first, again ruReplayAnswer
	if err := json.Unmarshal(lost.Body.Bytes(), &first); err != nil || first.Token == "" {
		t.Fatalf("first answer %q: %v", lost.Body.String(), err)
	}
	var successor string
	st.with(func(s *ruStore) {
		if len(s.stamps) != 1 || len(s.stamps[0].seal) == 0 {
			t.Fatalf("stamps = %+v, want one carrying the sealed answer", s.stamps)
		}
		successor = s.stamps[0].jti
	})

	retry := e.recoverKeyed(expired, key)
	if retry.Code != http.StatusOK {
		t.Fatalf("retried recover = %d %s, want 200 with the lost token", retry.Code, retry.Body.String())
	}
	if err := json.Unmarshal(retry.Body.Bytes(), &again); err != nil || again != first {
		t.Fatalf("retried answer = %+v (%v), want the lost answer %+v", again, err, first)
	}
	claims, err := e.idp.Verify(context.Background(), again.Token, internalAudience)
	if err != nil || claims.JTI != successor || claims.RunID != runID {
		t.Fatalf("the token handed back = %+v, %v, want the run's current token %s", claims, err, successor)
	}
	st.with(func(s *ruStore) {
		if len(s.stamps) != 1 {
			t.Errorf("stamp calls = %d, want 1: a replay rotates nothing", len(s.stamps))
		}
	})
	if rows := e.audit.eventsFor(runID, "run.token.recover"); len(rows) != 1 || rows[0].Target != successor {
		t.Errorf("run.token.recover rows = %+v, want one, for %s", rows, successor)
	}
	replays := e.audit.eventsFor(runID, "run.token.recover.replay")
	if len(replays) != 1 || replays[0].Outcome != "success" || replays[0].Target != successor || replays[0].ActorType != types.ActorAgent {
		t.Fatalf("run.token.recover.replay rows = %+v, want one success for %s", replays, successor)
	}
	var d struct {
		PrevJTI   string `json:"prev_jti"`
		ExpiresAt string `json:"expires_at"`
	}
	if err := json.Unmarshal(replays[0].Data, &d); err != nil || d.PrevJTI != jti || d.ExpiresAt != first.ExpiresAt {
		t.Errorf("replay row data = %s, want prev_jti %s and expires_at %s", replays[0].Data, jti, first.ExpiresAt)
	}

	for name, otherKey := range map[string]string{"no key": "", "another key": identity.NewRecoveryKey(), "a malformed key": "AAAA"} {
		w := e.recoverKeyed(expired, otherKey)
		if ans := ruRead(t, w); w.Code != http.StatusServiceUnavailable || ans.Reason != reasonTokenLineageRetired || ans.Token != "" {
			t.Errorf("%s: recover = %d %s, want 503 %s with no token", name, w.Code, w.Body.String(), reasonTokenLineageRetired)
		}
	}
	if n := len(e.audit.eventsFor(runID, "run.token.recover.replay")); n != 1 {
		t.Errorf("replay rows = %d after refused asks, want 1", n)
	}
}

// TestRecover_ReplayEndsWithTheRecoveredToken: the lost answer is handed back only while it is still the run's
// current, unexpired token and every final check still passes; an older proxy that sent no key at its recovery has no
// seal to take back.
func TestRecover_ReplayEndsWithTheRecoveredToken(t *testing.T) {
	cases := []struct {
		name   string
		noKey  bool // the first recovery was asked without a key
		after  func(s *ruStore, runID uuid.UUID)
		status int
		reason string
	}{
		{name: "an older proxy's recovery", noKey: true, status: http.StatusServiceUnavailable, reason: reasonTokenLineageRetired},
		{name: "the token renewed since", status: http.StatusServiceUnavailable, reason: reasonTokenLineageRetired,
			after: func(s *ruStore, _ uuid.UUID) { s.lineage.PrevJTI, s.lineage.JTI = s.lineage.JTI, "jti-renewed" }},
		{name: "the recovered token expired", status: http.StatusServiceUnavailable, reason: reasonTokenLineageRetired,
			after: func(s *ruStore, _ uuid.UUID) { s.dbNow = s.lineage.RenewedAt.Add(identity.RunTokenTTL) }},
		{name: "the lineage cut since", status: http.StatusForbidden, reason: reasonRunTokenCut,
			after: func(s *ruStore, _ uuid.UUID) { s.lineage.JTI = store.TokenCutPrefix + "3" }},
		{name: "the run stopped since", status: http.StatusForbidden, reason: "run_terminal",
			after: func(s *ruStore, runID uuid.UUID) {
				run := s.runs[runID]
				run.State = types.RunStopped
				s.runs[runID] = run
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID, jti := uuid.New(), uuid.NewString()
			st := ruPassingStore(runID, jti)
			st.dbNow = time.Now()
			ruStampLands(st)
			e := newRuEnv(t, st, nil, nil)
			expired, key := e.expired(runID, jti, 2*time.Hour), identity.NewRecoveryKey()
			firstKey := key
			if c.noKey {
				firstKey = ""
			}
			if w := e.recoverKeyed(expired, firstKey); w.Code != http.StatusOK {
				t.Fatalf("first recover = %d %s, want 200", w.Code, w.Body.String())
			}
			if c.after != nil {
				st.with(func(s *ruStore) { c.after(s, runID) })
			}
			w := e.recoverKeyed(expired, key)
			if ans := ruRead(t, w); w.Code != c.status || ans.Reason != c.reason || ans.Token != "" {
				t.Fatalf("retried recover = %d %s, want %d %s with no token", w.Code, w.Body.String(), c.status, c.reason)
			}
			if n := len(e.audit.eventsFor(runID, "run.token.recover.replay")); n != 0 {
				t.Errorf("replay rows = %d, want 0", n)
			}
			st.with(func(s *ruStore) {
				if len(s.stamps) != 1 {
					t.Errorf("stamp calls = %d, want 1", len(s.stamps))
				}
			})
		})
	}
}
