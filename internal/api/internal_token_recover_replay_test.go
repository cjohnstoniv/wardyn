// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/ecdsa"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/identity/identitytest"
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
// with no second mint or stamp, one run.token.recover row and one run.token.replay row, and the token handed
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
	replays := e.audit.eventsFor(runID, "run.token.replay")
	if len(replays) != 1 || replays[0].Outcome != "success" || replays[0].Target != successor || replays[0].ActorType != types.ActorAgent {
		t.Fatalf("run.token.replay rows = %+v, want one success for %s", replays, successor)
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
	if n := len(e.audit.eventsFor(runID, "run.token.replay")); n != 1 {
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
			if n := len(e.audit.eventsFor(runID, "run.token.replay")); n != 0 {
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

// ruServiceStore is ruStore with a service identity row the recover door reads for a service's run.
type ruServiceStore struct {
	*ruStore
	store.ServiceIdentityStore // nil: only GetServiceIdentity is answered

	svcMu  sync.Mutex
	svc    types.ServiceIdentity
	svcErr error
	// handedOver, when set, is a sponsor change since the run started: ServiceStillSponsored answers false.
	handedOver bool
}

func (s *ruServiceStore) GetServiceIdentity(context.Context, string) (types.ServiceIdentity, error) {
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	return s.svc, s.svcErr
}

func (s *ruServiceStore) ServiceStillSponsored(context.Context, string, string, time.Time) (bool, error) {
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	return !s.handedOver, nil
}

func (s *ruServiceStore) ServiceSponsorStanding(ctx context.Context, name, sponsor string, asOf time.Time, _ bool) (bool, error) {
	return s.ServiceStillSponsored(ctx, name, sponsor, asOf)
}

func (s *ruServiceStore) setService(f func(*ruServiceStore)) {
	s.svcMu.Lock()
	defer s.svcMu.Unlock()
	f(s)
}

// ruTokenAs is ruToken for subject sub with sponsor, expiring (or expired, for a negative d) d from now.
func ruTokenAs(t *testing.T, key *ecdsa.PrivateKey, runID uuid.UUID, jti, sub, sponsor string, d time.Duration) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.ES256, Key: key}, (&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(d)
	c := ruTokenClaims{Claims: jwt.Claims{
		Issuer: "spiffe://wardyn.local", Subject: sub, Audience: jwt.Audience{internalAudience}, ID: jti,
		IssuedAt: jwt.NewNumericDate(exp.Add(-time.Hour)), NotBefore: jwt.NewNumericDate(exp.Add(-time.Hour)), Expiry: jwt.NewNumericDate(exp),
	}, Sponsor: sponsor}
	c.Act.Sub = "spiffe://wardyn.local/agent-run/" + runID.String()
	tok, err := jwt.Signed(signer).Claims(c).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// TestRecover_ServiceReplayReadsStandingFirst: a service run's lost answer is handed back only while the service is
// neither retired nor suspended, its row can be read, it has had no new sponsor since the run started, and its
// sponsor is still the one the sealed token carries. A retired or suspended service, or a hand-over since the run
// started (suspended too), is refused 403 service_identity_inactive, a failed read is retryable, and a sponsor that
// differs from the sealed token's refuses the old token token_lineage_retired; none of them writes a replay row or
// stamps again.
func TestRecover_ServiceReplayReadsStandingFirst(t *testing.T) {
	const svcSub = types.ServicePrincipalPrefix + "nightly-bot"
	cases := []struct {
		name   string
		change func(*ruServiceStore)
		status int
		reason string // "" for the 200 replay
	}{
		{name: "unchanged", status: http.StatusOK},
		{name: "retired", change: func(s *ruServiceStore) { now := time.Now(); s.svc.RetiredAt = &now },
			status: http.StatusForbidden, reason: reasonServiceIdentityInactive},
		{name: "suspended", change: func(s *ruServiceStore) { now := time.Now(); s.svc.SuspendedAt = &now },
			status: http.StatusForbidden, reason: reasonServiceIdentityInactive},
		{name: "handed over", change: func(s *ruServiceStore) { s.svc.Sponsor, s.handedOver = "bob@example.com", true },
			status: http.StatusForbidden, reason: reasonServiceIdentityInactive},
		{name: "suspended and handed over", change: func(s *ruServiceStore) {
			now := time.Now()
			s.svc.Sponsor, s.svc.SuspendedAt, s.handedOver = "bob@example.com", &now, true
		}, status: http.StatusForbidden, reason: reasonServiceIdentityInactive},
		{name: "sponsor transferred", change: func(s *ruServiceStore) { s.svc.Sponsor = "bob@example.com" },
			status: http.StatusServiceUnavailable, reason: reasonTokenLineageRetired},
		{name: "lookup failed", change: func(s *ruServiceStore) { s.svcErr = errRuRead }, status: http.StatusInternalServerError},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID, jti := uuid.New(), uuid.NewString()
			base := ruPassingStore(runID, jti)
			base.dbNow = time.Now()
			ruStampLands(base)
			// The run is the service's: its standing is read from the run's creator.
			run := base.runs[runID]
			run.CreatedBy = svcSub
			base.runs[runID] = run
			st := &ruServiceStore{ruStore: base, svc: types.ServiceIdentity{Name: "nightly-bot", Sponsor: ruSub}}
			e := newRuEnv(t, st, nil, nil)
			expired, key := ruTokenAs(t, e.key, runID, jti, svcSub, ruSub, -2*time.Hour), identity.NewRecoveryKey()
			lost := e.recoverKeyed(expired, key)
			if lost.Code != http.StatusOK {
				t.Fatalf("first recover = %d %s, want 200", lost.Code, lost.Body.String())
			}
			if c.change != nil {
				st.setService(c.change)
			}
			w := e.recoverKeyed(expired, key)
			if w.Code != c.status {
				t.Fatalf("retried recover = %d %s, want %d %q", w.Code, w.Body.String(), c.status, c.reason)
			}
			replays := len(e.audit.eventsFor(runID, "run.token.replay"))
			if c.status == http.StatusOK {
				if w.Body.String() != lost.Body.String() || replays != 1 {
					t.Fatalf("replay = %s with %d replay rows, want the lost answer and one row", w.Body.String(), replays)
				}
				return
			}
			if c.reason != "" {
				if ans := ruRead(t, w); ans.Reason != c.reason || ans.Token != "" {
					t.Fatalf("answer = %+v, want %s with no token", ans, c.reason)
				}
			}
			if replays != 0 {
				t.Errorf("replay rows = %d, want 0", replays)
			}
			base.with(func(s *ruStore) {
				if len(s.stamps) != 1 {
					t.Errorf("stamp calls = %d, want 1", len(s.stamps))
				}
			})
		})
	}
}

// ruFailJTIRevocations is an in-memory revocation store whose read fails for one jti only.
type ruFailJTIRevocations struct {
	*identitytest.MemRevocationStore
	mu   sync.Mutex
	fail string
}

func (r *ruFailJTIRevocations) IsRevoked(ctx context.Context, jti string, runID uuid.UUID) (bool, error) {
	r.mu.Lock()
	fail := r.fail
	r.mu.Unlock()
	if fail != "" && jti == fail {
		return false, errRuRead
	}
	return r.MemRevocationStore.IsRevoked(ctx, jti, runID)
}

// TestRecover_ReplayVerifiesTheSealedToken: the sealed token is verified by the provider before it is handed back. A
// sealed token past its own expiry (while the database's deadline is still ahead) and a token revoked on its own are
// refused token_lineage_retired; a revocation read that fails for it answers recovery_read_failed, retryable. None
// writes a replay row.
func TestRecover_ReplayVerifiesTheSealedToken(t *testing.T) {
	cases := []struct {
		name   string
		after  func(t *testing.T, e *ruEnv, st *ruStore, revs *ruFailJTIRevocations, runID uuid.UUID, presented, successor string, key []byte)
		reason string
	}{
		{name: "its own expiry passed", reason: reasonTokenLineageRetired,
			after: func(t *testing.T, e *ruEnv, st *ruStore, _ *ruFailJTIRevocations, runID uuid.UUID, presented, successor string, key []byte) {
				ruReseal(t, st, runID, presented, successor, key,
					ruTokenAs(t, e.key, runID, successor, ruSub, ruSub, -2*time.Minute), time.Now().Add(-2*time.Minute))
			}},
		{name: "inside the verifier's leeway past its expiry", reason: reasonTokenLineageRetired,
			after: func(t *testing.T, e *ruEnv, st *ruStore, _ *ruFailJTIRevocations, runID uuid.UUID, presented, successor string, key []byte) {
				// 10 s past its exp: Verify's leeway still takes it, the sealed text claims an hour left, and the
				// database's deadline is ahead; the replay must still refuse it.
				ruReseal(t, st, runID, presented, successor, key,
					ruTokenAs(t, e.key, runID, successor, ruSub, ruSub, -10*time.Second), time.Now().Add(time.Hour))
			}},
		{name: "revoked on its own", reason: reasonTokenLineageRetired,
			after: func(t *testing.T, _ *ruEnv, _ *ruStore, revs *ruFailJTIRevocations, runID uuid.UUID, _, successor string, _ []byte) {
				if err := revs.RevokeJTI(context.Background(), successor, runID); err != nil {
					t.Fatal(err)
				}
			}},
		{name: "its revocation read failed", reason: reasonRecoveryReadFailed,
			after: func(_ *testing.T, _ *ruEnv, _ *ruStore, revs *ruFailJTIRevocations, _ uuid.UUID, _, successor string, _ []byte) {
				revs.mu.Lock()
				revs.fail = successor
				revs.mu.Unlock()
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID, jti := uuid.New(), uuid.NewString()
			st := ruPassingStore(runID, jti)
			st.dbNow = time.Now()
			ruStampLands(st)
			revs := &ruFailJTIRevocations{MemRevocationStore: identitytest.NewMemRevocationStore()}
			e := newRuEnv(t, st, revs, nil)
			expired, keyText := e.expired(runID, jti, 2*time.Hour), identity.NewRecoveryKey()
			key, _ := identity.ParseRecoveryKey(keyText)
			if w := e.recoverKeyed(expired, keyText); w.Code != http.StatusOK {
				t.Fatalf("first recover = %d %s, want 200", w.Code, w.Body.String())
			}
			var successor string
			st.with(func(s *ruStore) { successor = s.stamps[0].jti })
			c.after(t, e, st, revs, runID, jti, successor, key)
			w := e.recoverKeyed(expired, keyText)
			if ans := ruRead(t, w); w.Code != http.StatusServiceUnavailable || ans.Reason != c.reason || ans.Token != "" {
				t.Fatalf("retried recover = %d %s, want 503 %s with no token", w.Code, w.Body.String(), c.reason)
			}
			if n := len(e.audit.eventsFor(runID, "run.token.replay")); n != 0 {
				t.Errorf("replay rows = %d, want 0", n)
			}
		})
	}
}

// ruReseal replaces st's sealed answer with tok and the expiry text exp, sealed as the door seals, and keeps the
// database's deadline ahead (the stamp is now).
func ruReseal(t *testing.T, st *ruStore, runID uuid.UUID, presented, successor string, key []byte, tok string, exp time.Time) {
	t.Helper()
	body, err := json.Marshal(tokenRenewResponse{Token: tok, ExpiresAt: exp.UTC().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	seal, err := identity.SealRecovery(key, runID, presented, successor, body)
	if err != nil {
		t.Fatal(err)
	}
	st.with(func(s *ruStore) { s.lineage.RecoverySeal, s.lineage.RenewedAt = seal, s.dbNow })
}

// TestRecover_ReplayAnswersTheVerifiedExpiry: a replay's expires_at is the expiry the provider verified on the token,
// not the text sealed beside it, in the answer and in the replay row.
func TestRecover_ReplayAnswersTheVerifiedExpiry(t *testing.T) {
	runID, jti := uuid.New(), uuid.NewString()
	st := ruPassingStore(runID, jti)
	st.dbNow = time.Now()
	ruStampLands(st)
	e := newRuEnv(t, st, nil, nil)
	expired, keyText := e.expired(runID, jti, 2*time.Hour), identity.NewRecoveryKey()
	key, _ := identity.ParseRecoveryKey(keyText)
	if w := e.recoverKeyed(expired, keyText); w.Code != http.StatusOK {
		t.Fatalf("first recover = %d %s, want 200", w.Code, w.Body.String())
	}
	var successor string
	st.with(func(s *ruStore) { successor = s.stamps[0].jti })
	tok := ruTokenAs(t, e.key, runID, successor, ruSub, ruSub, 20*time.Minute)
	claims, err := e.idp.Verify(context.Background(), tok, internalAudience)
	if err != nil {
		t.Fatal(err)
	}
	want := claims.Expiry.UTC().Format(time.RFC3339)
	ruReseal(t, st, runID, jti, successor, key, tok, time.Now().Add(3*time.Hour)) // the sealed text overstates it
	w := e.recoverKeyed(expired, keyText)
	var got ruReplayAnswer
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != http.StatusOK || err != nil || got.Token != tok || got.ExpiresAt != want {
		t.Fatalf("replay = %d %s, want 200 with the token and its verified expiry %s", w.Code, w.Body.String(), want)
	}
	rows := e.audit.eventsFor(runID, "run.token.replay")
	var d struct {
		ExpiresAt string `json:"expires_at"`
	}
	if len(rows) != 1 || json.Unmarshal(rows[0].Data, &d) != nil || d.ExpiresAt != want {
		t.Fatalf("replay rows = %+v, want one naming expires_at %s", rows, want)
	}
}
