// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lsHoldSecrets holds each Put until release, or until the write's context ends, when it stores nothing. entered
// receives once per Put that reached the double.
type lsHoldSecrets struct {
	*memSecrets
	entered chan struct{}
	release chan struct{}
	puts    *atomic.Int32
}

func (s lsHoldSecrets) For(owner string) secretstore.Store {
	return lsHoldSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), entered: s.entered, release: s.release, puts: s.puts}
}

func (s lsHoldSecrets) Put(ctx context.Context, name string, v []byte) error {
	s.entered <- struct{}{}
	select {
	case <-s.release:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.puts.Add(1)
	return s.memSecrets.Put(ctx, name, v)
}

// lsFailWriteStore fails the next governance write transaction once fail is set.
type lsFailWriteStore struct {
	PG   store.PG
	fail *atomic.Bool
}

func (s lsFailWriteStore) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	if s.fail.CompareAndSwap(true, false) {
		return errors.New("injected transaction failure")
	}
	return s.PG.WriteGovernance(ctx, fn)
}

// lsProbe reads pg_locks and pg_stat_activity on a connection of its own, never the server's pool. The fixture's
// database is its own, so its rows name only this test's backends.
type lsProbe struct {
	t    *testing.T
	conn *pgx.Conn
}

func newLSProbe(t *testing.T, pool *pgxpool.Pool) *lsProbe {
	return &lsProbe{t: t, conn: testutil.PGConn(t, pool)}
}

// holder is the one backend holding the session-level advisory lock (class, 0) in this database.
func (p *lsProbe) holder(ctx context.Context, class int32) (int32, bool) {
	rows, err := p.conn.Query(ctx, `SELECT pid FROM pg_locks WHERE locktype = 'advisory' AND granted AND objsubid = 2
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid::text::bigint = $1 AND objid::text::bigint = 0`, int64(class))
	if err != nil {
		p.t.Error(err)
		return 0, false
	}
	pids, err := pgx.CollectRows(rows, pgx.RowTo[int32])
	if err != nil || len(pids) != 1 {
		p.t.Errorf("site-config holders = %v, %v; want one", pids, err)
		return 0, false
	}
	return pids[0], true
}

// waitsOn reports whether a backend of this database waits on holder in an advisory lock statement.
func (p *lsProbe) waitsOn(ctx context.Context, holder int32) bool {
	var blocked bool
	if err := p.conn.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE datname = current_database()
		AND $1 = ANY (pg_blocking_pids(pid)) AND query LIKE '%pg_advisory%lock(%')`, holder).Scan(&blocked); err != nil {
		p.t.Error(err)
	}
	return blocked
}

// granted counts the granted advisory locks of the given classes in this database.
func (p *lsProbe) granted(ctx context.Context, classes ...int32) int {
	ids := make([]int64, 0, len(classes))
	for _, c := range classes {
		ids = append(ids, int64(c))
	}
	var n int
	if err := p.conn.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid::text::bigint = ANY($1)`, ids).Scan(&n); err != nil {
		p.t.Error(err)
	}
	return n
}

func (e *lsADOEnv) activate(id uuid.UUID) *httptest.ResponseRecorder {
	return e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+id.String()+`"}`)
}

func (e *lsADOEnv) putSource(cred uuid.UUID, targets ...any) types.EgressListSource {
	e.t.Helper()
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(cred, targets...)); w.Code != http.StatusOK {
		e.t.Fatalf("source put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	return src
}

func lsApprovePath(id uuid.UUID) string {
	return "/api/v1/governance/changes/" + id.String() + "/approve"
}

// lsBackdate moves a version's frozen timestamps two hours back, as the clock would.
func (e *lsADOEnv) lsBackdate(id uuid.UUID) {
	e.t.Helper()
	for _, sql := range []string{
		`ALTER TABLE egress_list_credentials DISABLE TRIGGER USER`,
		`UPDATE egress_list_credentials SET retired_at = now() - interval '2 hours', put_deadline = now() - interval '2 hours' WHERE id = $1`,
		`ALTER TABLE egress_list_credentials ENABLE TRIGGER USER`,
	} {
		var args []any
		if strings.Contains(sql, "$1") {
			args = append(args, id)
		}
		if _, err := e.pool.Exec(context.Background(), sql, args...); err != nil {
			e.t.Fatal(err)
		}
	}
}

func (e *lsADOEnv) secretDeleted(id uuid.UUID) bool {
	e.t.Helper()
	var at *time.Time
	if err := e.pool.QueryRow(context.Background(), `SELECT secret_deleted_at FROM egress_list_credentials WHERE id = $1`, id).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at != nil
}

// (i4) A refresh reads with A; B is activated while the read is open. The read then returns an older list, or 401.
// Either way the result is dropped: no status, no target, no refresh row. The next refresh reads with B.
func TestListSourceADORefreshAcrossRotation(t *testing.T) {
	for _, denied := range []bool{false, true} {
		t.Run(map[bool]string{false: "older list", true: "401"}[denied], func(t *testing.T) {
			e := newLSADOEnv(t, false)
			ctx := context.Background()
			src := e.putSource(e.stage(e.alice, lsTokenA), lsUnit(e.unit.ID))
			b := e.stage(e.alice, lsTokenB)
			e.ado.files["/allow.txt"] = "c.example\n"
			e.ado.hook(func() {
				e.ado.hook(nil)
				if w := e.activate(b); w.Code != http.StatusOK {
					t.Errorf("activate during the read = %d %s", w.Code, w.Body)
				}
				if denied {
					e.ado.mu.Lock()
					e.ado.deny = lsBasic(lsTokenA)
					e.ado.mu.Unlock()
				}
			})
			if err := e.srv.refreshListSource(ctx, src); err != nil {
				t.Fatal(err)
			}
			got, _ := e.source()
			if got.Revision != src.Revision || got.FailingSince != nil || len(e.rows(listSourceRefreshAction)) != 0 {
				t.Fatalf("a read with A across the rotation changed the source: %+v", got)
			}
			if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
				t.Fatalf("unit = %q, want it unchanged", u.Ceiling.AllowedDomains)
			}
			if err := e.srv.refreshListSource(ctx, got); err != nil {
				t.Fatal(err)
			}
			if reqs := e.ado.requests(); reqs[len(reqs)-1].auth != lsBasic(lsTokenB) {
				t.Fatal("the next refresh did not read with B")
			}
			if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
				t.Fatalf("unit after B's read = %q", u.Ceiling.AllowedDomains)
			}
		})
	}
}

// (i7) A process that stopped after its Put leaves B writing: an activation or a source write naming B is refused,
// the sweep retires B past its put_deadline, and A keeps refreshing.
func TestListSourceADOStoppedAfterPut(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	src := e.putSource(a, lsUnit(e.unit.ID))
	id := uuid.New()
	b, err := store.InsertEgressListCredentialQ(ctx, e.pool, types.EgressListCredential{
		ID: id, SourceName: "corp-allow", ProviderRow: ownPATRowID, Base: adoOwnPATAPIBase + "/contoso", Project: "proj",
		Repository: "app", Ref: "main", Path: "allow.txt", SecretName: types.EgressListCredentialSecretName(id),
		ExpiresOn: time.Now().UTC().AddDate(0, 1, 0).Truncate(24 * time.Hour), CreatedBy: "seed", PutDeadline: time.Now().Add(-time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}
	e.mem.m[b.SecretName] = []byte(`{"v":1,"token":"` + lsTokenB + `"}`)
	lsWantReason(t, "activation naming a writing version", e.activate(b.ID), http.StatusConflict, reasonListSourceCredentialBad)
	lsWantReason(t, "source write naming a writing version", e.call(e.alice, http.MethodPut, lsPath, lsADOBody(b.ID, lsUnit(e.unit.ID))),
		http.StatusBadRequest, reasonListSourceInvalid)
	if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if e.cred(b.ID).State != types.ListCredentialRetired || e.cred(a).State != types.ListCredentialActive {
		t.Fatalf("after the sweep: B %s, A %s", e.cred(b.ID).State, e.cred(a).State)
	}
	e.ado.files["/allow.txt"] = "c.example\n"
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
		t.Fatalf("A's refresh = %q, want it applied", u.Ceiling.AllowedDomains)
	}
	for _, r := range e.ado.requests() {
		if r.auth == lsBasic(lsTokenB) {
			t.Fatal("a request carried B's token")
		}
	}
}

// (i7) An activation whose transaction fails leaves A active and the generation unchanged, and A's refresh in
// flight across it applies.
func TestListSourceADOActivationTransactionFails(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	src := e.putSource(a, lsUnit(e.unit.ID))
	b := e.stage(e.alice, lsTokenB)
	var fail atomic.Bool
	e.srv.cfg.Store = overPG(lsFailWriteStore{PG: e.served, fail: &fail})
	e.ado.files["/allow.txt"] = "c.example\n"
	e.ado.hook(func() {
		e.ado.hook(nil)
		fail.Store(true)
		if w := e.activate(b); w.Code < http.StatusInternalServerError {
			t.Errorf("activation over a failed transaction = %d %s, want a server error", w.Code, w.Body)
		}
	})
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	got, _ := e.source()
	if got.CredentialID == nil || *got.CredentialID != a || got.Generation != src.Generation ||
		e.cred(a).State != types.ListCredentialActive || e.cred(b).State != types.ListCredentialStaged {
		t.Fatalf("after the failed activation: %+v, A %s, B %s", got, e.cred(a).State, e.cred(b).State)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
		t.Fatalf("A's refresh = %q, want it applied", u.Ceiling.AllowedDomains)
	}
}

// (i9) A late stage against the sweep, on a clock ten minutes behind the database's, so the row's put_deadline is
// already past. Paused past its write's bound, the writer sends nothing, its promotion changes no row (503) and the
// cleanup records the secret gone. Applied late within the bound, the write lands after the sweep retired the
// version; the promotion changes no row and the cleanup deletes the stored record.
func TestListSourceADOLateStage(t *testing.T) {
	for _, late := range []bool{false, true} {
		t.Run(map[bool]string{false: "past the bound", true: "applied late"}[late], func(t *testing.T) {
			e := newLSADOEnv(t, false)
			ctx := context.Background()
			if !late {
				prev := credentialPutBound
				credentialPutBound = 300 * time.Millisecond
				t.Cleanup(func() { credentialPutBound = prev })
			}
			e.srv.cfg.Now = func() time.Time { return time.Now().Add(-10 * time.Minute) }
			hold := lsHoldSecrets{memSecrets: e.mem, entered: make(chan struct{}, 1), release: make(chan struct{}), puts: &atomic.Int32{}}
			e.srv.cfg.Secrets = secretstore.Audited(hold, e.reads)
			answered := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				answered <- e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenA, "allow.txt"))
			}()
			select {
			case <-hold.entered:
			case <-time.After(20 * time.Second):
				t.Fatal("the stage never reached its Put")
			}
			var id uuid.UUID
			if err := e.pool.QueryRow(ctx, `SELECT id FROM egress_list_credentials WHERE state = 'writing'`).Scan(&id); err != nil {
				t.Fatal(err)
			}
			if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
				t.Fatal(err)
			}
			if e.cred(id).State != types.ListCredentialRetired {
				t.Fatalf("the sweep left the version %s", e.cred(id).State)
			}
			if late {
				close(hold.release)
			}
			var w *httptest.ResponseRecorder
			select {
			case w = <-answered:
			case <-time.After(20 * time.Second):
				t.Fatal("the stage never answered")
			}
			if w.Code != http.StatusServiceUnavailable || e.cred(id).State != types.ListCredentialRetired {
				t.Fatalf("stage = %d %s, version %s; want 503 and the version retired", w.Code, w.Body, e.cred(id).State)
			}
			name := types.EgressListCredentialSecretName(id)
			if _, stored := e.mem.m[name]; stored != late || hold.puts.Load() != map[bool]int32{false: 0, true: 1}[late] {
				t.Fatalf("stored %v after %d writes; want a write only when applied late", stored, hold.puts.Load())
			}
			e.lsBackdate(id)
			if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
				t.Fatal(err)
			}
			if _, stored := e.mem.m[name]; stored || !e.secretDeleted(id) {
				t.Fatalf("after the cleanup: stored %v, secret_deleted_at set %v", stored, e.secretDeleted(id))
			}
			if !late && hold.puts.Load() != 0 {
				t.Fatal("a write arrived after the cleanup")
			}
		})
	}
}

// (q) After A is retired by activating B, A's value stays masked until SweepGlobals passes RunSecretGrace, and B stays
// masked. The service-grant reconciler, with no model provider configured, retires neither. A new process over the
// same store masks B and, through the grace, A.
func TestListSourceADOMaskGrace(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	e.putSource(e.stage(e.alice, lsTokenA), lsUnit(e.unit.ID))
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	e.srv.reconcileServiceGrantMasks(ctx)
	if !e.masked(lsTokenA) || !e.masked(lsTokenB) {
		t.Fatal("the service-grant reconciler retired a list source mask")
	}
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) { c.MaskRegistry = reg })
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	restarted.reconcileServiceGrantMasks(ctx)
	m := reg.JSONVariantMasker(uuid.Nil)
	for _, v := range []string{lsTokenA, lsTokenB} {
		if strings.Contains(string(m.Mask([]byte(v))), v) {
			t.Errorf("a new process does not mask %s", v)
		}
	}
	e.masks.SweepGlobals(time.Now().Add(-RunSecretGrace))
	if !e.masked(lsTokenA) {
		t.Fatal("A's mask ended inside the grace")
	}
	e.masks.SweepGlobals(time.Now().Add(time.Minute))
	if e.masked(lsTokenA) || !e.masked(lsTokenB) {
		t.Fatalf("past the grace: A masked %v, B masked %v; want only B", e.masked(lsTokenA), e.masked(lsTokenB))
	}
}

// (p) The marker tokens appear in no log line, at any level, and no answer: a stage refused by Azure DevOps, a stage
// whose secret write fails, a staged one, the source write, a refresh refused 401 and the GETs. The generic secrets
// API refuses a version's reserved name.
func TestListSourceADOTokenNeverShown(t *testing.T) {
	var logs lockedBuffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newLSADOEnv(t, false)
	var bodies []string
	keep := func(w *httptest.ResponseRecorder) { bodies = append(bodies, w.Body.String()) }
	e.ado.mu.Lock()
	e.ado.status = http.StatusUnauthorized
	e.ado.mu.Unlock()
	w := e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenA, "allow.txt"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("stage refused by Azure DevOps = %d %s", w.Code, w.Body)
	}
	keep(w)
	e.ado.mu.Lock()
	e.ado.status = 0
	e.ado.mu.Unlock()
	*e.putFail = true
	if w = e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenA, "allow.txt")); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("stage over a failed write = %d %s", w.Code, w.Body)
	}
	keep(w)
	*e.putFail = false
	b := e.stage(e.alice, lsTokenB)
	src := e.putSource(b, lsUnit(e.unit.ID))
	keep(e.call(e.alice, http.MethodGet, "/api/v1/governance/list-sources", ""))
	e.ado.mu.Lock()
	e.ado.deny = lsBasic(lsTokenB)
	e.ado.mu.Unlock()
	if err := e.srv.refreshListSource(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassADORefused {
		t.Fatalf("refresh refused 401 = %q, want ado_refused", got.LastError)
	}
	keep(e.call(e.alice, http.MethodGet, "/api/v1/governance/list-sources", ""))
	for _, body := range bodies {
		if strings.Contains(body, "listsrc-marker-token") {
			t.Errorf("an answer carries a token: %s", body)
		}
	}
	if strings.Contains(logs.String(), "listsrc-marker-token") {
		t.Errorf("a log line carries a token:\n%s", logs.String())
	}
	name := types.EgressListCredentialSecretName(b)
	lsWantReason(t, "generic secret write of a version's name", e.call(e.alice, http.MethodPut, "/api/v1/secrets/"+name,
		`{"value":"sk-test-a-long-enough-value"}`), http.StatusForbidden, reasonSecretNameReserved)
	if w := e.call(e.alice, http.MethodDelete, "/api/v1/secrets/"+name, ""); w.Code != http.StatusForbidden {
		t.Errorf("generic secret delete of a version's name = %d %s, want 403", w.Code, w.Body)
	}
	if _, ok := e.mem.m[name]; !ok {
		t.Fatal("the generic secrets API removed a version's secret")
	}
}

// The Azure DevOps read goes through the guarded transport: with no test transport, a destination in loopback space
// is refused before any connection, and the server sees no request.
func TestListSourceADOReadIsGuarded(t *testing.T) {
	e := newLSADOEnv(t, false)
	listADOTransport = nil
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1) }))
	t.Cleanup(srv.Close)
	fp := listFingerprint{ProviderRow: ownPATRowID, Base: srv.URL + "/tfs/Coll", Project: "proj", Repository: "app"}
	_, err := e.srv.adoListRead(context.Background(), fp, "main", "allow.txt", lsTokenA)
	var fe *egresslist.Error
	if !errors.As(err, &fe) || fe.Class != egresslist.ClassFetchRefusedAddress || hits.Load() != 0 {
		t.Fatalf("guarded read of loopback = %v, %d requests; want fetch_refused_address and none", err, hits.Load())
	}
}

// (y) No hang across the site-config and graph locks. A unit PUT holds the site-config door; an Azure DevOps refresh
// commit, or a held source approval, started then waits on that door rather than holding the graph lock the PUT's
// transaction needs. Both finish.
func TestListSourceADONoHangAcrossTheDoor(t *testing.T) {
	for _, held := range []bool{false, true} {
		t.Run(map[bool]string{false: "refresh", true: "held approval"}[held], func(t *testing.T) {
			e := newLSADOEnv(t, false)
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			a := e.stage(e.alice, lsTokenA)
			src := e.putSource(a, lsUnit(e.unit.ID))
			other := e.seedProfile("ls-other", "pypi.org")
			e.ado.files["/allow.txt"] = "c.example\n"
			actor := func() error { return e.srv.refreshListSource(ctx, src) }
			if held {
				t.Setenv(envGovernanceSecondHuman, "true")
				ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID), lsUnit(e.seedProfile("ls-two", "pypi.org").ID))))
				t.Setenv(envGovernanceSecondHuman, "false")
				actor = func() error {
					if w := doSSO(t, e.srv, http.MethodPost, lsApprovePath(ch.ID), e.bob, ""); w.Code != http.StatusOK {
						return errors.New("approve = " + w.Body.String())
					}
					return nil
				}
			}
			probe := newLSProbe(t, e.pool)
			done := make(chan error, 1)
			started := false
			hook := func() {
				holder, ok := probe.holder(ctx, db.SiteConfigLockClass)
				if !ok || probe.waitsOn(ctx, holder) {
					t.Error("the PUT's site-config holder was not alone before the actor started")
					return
				}
				started = true
				go func() { done <- actor() }()
				for !probe.waitsOn(ctx, holder) {
					select {
					case err := <-done:
						done <- err
						t.Errorf("the actor never waited on the PUT's site-config lock (it returned %v)", err)
						return
					case <-ctx.Done():
						t.Error("the actor is still not waiting on the PUT's site-config lock at the timeout")
						return
					case <-time.After(10 * time.Millisecond):
					}
				}
			}
			e.srv.cfg.Store = overPG(beforeWriteGovernanceStore{PG: e.served, hook: &hook})
			if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+other.ID.String(), profileBody("ls-other", "q.example")); w.Code != http.StatusOK {
				t.Fatalf("unit PUT = %d %s", w.Code, w.Body)
			}
			if !started {
				t.FailNow()
			}
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-ctx.Done():
				t.Fatal("the actor is still waiting after the PUT finished")
			}
			if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
				t.Fatalf("unit = %q, want the actor's revision", u.Ceiling.AllowedDomains)
			}
		})
	}
}

// (y2) A held apply holds no lock across its fetch: while the read is open no graph or site-config lock is granted in
// this database, the change row takes FOR UPDATE NOWAIT, and a unit PUT finishes. Then the fence: a same-destination
// successor activated, the provider row repointed, or the row disabled, between the read and the approval's locks,
// is a 409 list_source_fetch_failed naming its class with the change still pending; approving again applies with the
// successor.
func TestListSourceADOHeldApplyHoldsNoLockAcrossItsFetch(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	two := e.seedProfile("ls-two", "pypi.org")
	other := e.seedProfile("ls-other", "pypi.org")
	propose := func(targets ...any) types.GovernanceChange {
		t.Setenv(envGovernanceSecondHuman, "true")
		defer t.Setenv(envGovernanceSecondHuman, "false")
		return e.pending(e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, targets...)))
	}
	ch := propose(lsUnit(e.unit.ID), lsUnit(two.ID))
	probe := newLSProbe(t, e.pool)
	entered, release := make(chan struct{}), make(chan struct{})
	e.ado.hook(func() {
		e.ado.hook(nil)
		close(entered)
		<-release
	})
	approved := make(chan *httptest.ResponseRecorder, 1)
	go func() { approved <- doSSO(t, e.srv, http.MethodPost, lsApprovePath(ch.ID), e.bob, "") }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("the approval never read")
	}
	func() {
		defer close(release)
		if n := probe.granted(ctx, db.GovernanceGraphLockClass, db.SiteConfigLockClass); n != 0 {
			t.Errorf("%d graph or site-config locks granted during the held apply's fetch", n)
		}
		if _, err := probe.conn.Exec(ctx, `SELECT 1 FROM governance_changes WHERE id = $1 FOR UPDATE NOWAIT`, ch.ID); err != nil {
			t.Errorf("the change row is locked during the fetch: %v", err)
		}
		if w := e.call(e.alice, http.MethodPut, "/api/v1/governance/units/"+other.ID.String(), profileBody("ls-other", "q.example")); w.Code != http.StatusOK {
			t.Errorf("unit PUT during the fetch = %d %s", w.Code, w.Body)
		}
	}()
	select {
	case w := <-approved:
		if w.Code != http.StatusOK {
			t.Fatalf("approve = %d %s", w.Code, w.Body)
		}
	case <-ctx.Done():
		t.Fatal("the approval never finished")
	}
	if src, _ := e.source(); len(src.Bindings) != 2 {
		t.Fatalf("source = %+v, want both bindings", src)
	}

	off, repointed := ownPATTestRow(), ownPATTestRow()
	off.Disabled = true
	repointed.BaseURLs = []string{"https://dev.azure.com/fabrikam"}
	site := func(row types.GitProvider) func() {
		return func() {
			if _, err := e.pg.PutSiteConfig(ctx, adoSite(row)); err != nil {
				t.Error(err)
			}
		}
	}
	b := e.stage(e.alice, lsTokenB)
	held := propose(lsUnit(e.unit.ID))
	for _, c := range []struct {
		name, class string
		window      func()
	}{
		{"repointed", egresslist.ClassCredentialDestinationChanged, site(repointed)},
		{"disabled", egresslist.ClassADORowMissing, site(off)},
		{"successor", egresslist.ClassSourceChanged, func() {
			if w := e.activate(b); w.Code != http.StatusOK {
				t.Errorf("activate = %d %s", w.Code, w.Body)
			}
		}},
	} {
		ran := make(chan struct{})
		e.ado.hook(func() {
			e.ado.hook(nil)
			go func() { defer close(ran); c.window() }()
			select {
			case <-ran:
			case <-ctx.Done():
				t.Errorf("%s: the window's write waited on the approval", c.name)
			}
		})
		w := doSSO(t, e.srv, http.MethodPost, lsApprovePath(held.ID), e.bob, "")
		if w.Code != http.StatusConflict || errorReason(w) != reasonListSourceFetchFailed || !strings.Contains(w.Body.String(), c.class) {
			t.Fatalf("%s: approve = %d %s, want 409 list_source_fetch_failed naming %s", c.name, w.Code, w.Body, c.class)
		}
		if got, err := e.pg.GetGovernanceChange(ctx, held.ID); err != nil || got.State != types.GovernanceChangePending {
			t.Fatalf("%s: change = %+v, %v; want it pending", c.name, got, err)
		}
		site(ownPATTestRow())()
	}
	if w := doSSO(t, e.srv, http.MethodPost, lsApprovePath(held.ID), e.bob, ""); w.Code != http.StatusOK {
		t.Fatalf("approve again = %d %s", w.Code, w.Body)
	}
	if src, _ := e.source(); src.CredentialID == nil || *src.CredentialID != b || len(src.Bindings) != 1 {
		t.Fatalf("source = %+v, want the successor and one binding", src)
	}
}

// (j2) A version six days from its expiry gives the warn row naming the source. Past its expiry the refresh is
// credential_expired and the double records no request.
func TestListSourceADOExpiry(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	body := strings.Replace(lsStageBody(lsTokenA, "allow.txt"), time.Now().UTC().AddDate(0, 0, 30).Format(time.DateOnly),
		time.Now().UTC().AddDate(0, 0, 6).Format(time.DateOnly), 1)
	w := e.call(e.alice, http.MethodPost, lsPath+"/credentials", body)
	var v listCredView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &v) != nil {
		t.Fatalf("stage = %d %s", w.Code, w.Body)
	}
	src := e.putSource(v.CredentialID, lsUnit(e.unit.ID))
	chk, ok := e.srv.listSourcesSetupRow(ctx)
	if !ok || chk.Status != "warn" || chk.Cause != causeListSourcesExpiring || !strings.Contains(chk.Detail, "`corp-allow`") {
		t.Fatalf("setup row six days out = %+v, %v", chk, ok)
	}
	e.srv.cfg.Now = func() time.Time { return time.Now().AddDate(0, 0, 7) }
	before := len(e.ado.requests())
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassCredentialExpired || len(e.ado.requests()) != before {
		t.Fatalf("refresh past expiry = %q, %d requests; want credential_expired and none", got.LastError, len(e.ado.requests())-before)
	}
}

// (k) A repository URL carrying a name, password or query is refused 400 list_source_invalid by the source write and
// by the credential stage, and neither answer repeats the secret in it. Nothing is stored.
func TestListSourceADORepoURLCarriesNoSecret(t *testing.T) {
	e := newLSADOEnv(t, false)
	a := e.stage(e.alice, lsTokenA)
	const secret = "repo-url-secret-marker-0003"
	for _, repo := range []string{
		"https://user:" + secret + "@dev.azure.com/contoso/proj/_git/app",
		"https://" + secret + "@dev.azure.com/contoso/proj/_git/app",
		lsADORepo + "?token=" + secret,
		lsADORepo + "#" + secret,
	} {
		put := strings.Replace(lsADOBody(a, lsUnit(e.unit.ID)), `"`+lsADORepo+`"`, `"`+repo+`"`, 1)
		stage := strings.Replace(lsStageBody(lsTokenB, "allow.txt"), `"`+lsADORepo+`"`, `"`+repo+`"`, 1)
		for what, w := range map[string]*httptest.ResponseRecorder{
			"source write": e.call(e.alice, http.MethodPut, lsPath, put),
			"stage":        e.call(e.alice, http.MethodPost, lsPath+"/credentials", stage),
		} {
			if w.Code != http.StatusBadRequest || errorReason(w) != reasonListSourceInvalid || strings.Contains(w.Body.String(), secret) {
				t.Fatalf("%s with %q = %d %s; want 400 list_source_invalid without the secret", what, repo, w.Code, w.Body)
			}
		}
	}
	if _, ok := e.source(); ok {
		t.Fatal("a refused write stored the source")
	}
}

// (k2) A read by a process that did not stage the version masks the token, its encoded credential and the Basic
// authorization value sent with it. The process has a registry of its own, so only the read's registration masks.
func TestListSourceADOReadMasksTheEncodedToken(t *testing.T) {
	e := newLSADOEnv(t, false)
	src := e.putSource(e.stage(e.alice, lsTokenA), lsUnit(e.unit.ID))
	reg := secretmask.NewRegistry()
	other := e.otherServer(func(c *Config) { c.MaskRegistry = reg })
	before := len(e.ado.requests())
	if err := other.refreshListSource(context.Background(), src); err != nil {
		t.Fatal(err)
	}
	if len(e.ado.requests()) == before {
		t.Fatal("the refresh did not read the file")
	}
	m := reg.JSONVariantMasker(uuid.Nil)
	encoded := base64.StdEncoding.EncodeToString([]byte(":" + lsTokenA))
	for _, v := range []string{lsTokenA, encoded, "Basic " + encoded} {
		if strings.Contains(string(m.Mask([]byte("x "+v+" y"))), v) {
			t.Errorf("%q is not masked after the read", v)
		}
	}
}

// lsClockSecrets moves the clock on every Get, as a slow secret store does.
type lsClockSecrets struct {
	*memSecrets
	moved func()
}

func (s lsClockSecrets) For(owner string) secretstore.Store {
	return lsClockSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), moved: s.moved}
}

func (s lsClockSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	raw, err := s.memSecrets.Get(ctx, name)
	s.moved()
	return raw, err
}

// A refresh whose clock crosses the version's expiry while its secret is read sends no request: the source records
// credential_expired and the provider double sees nothing.
func TestListSourceADORefreshStopsWhenExpiryPassesDuringSecretRead(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	src := e.putSource(e.stage(e.alice, lsTokenA), lsUnit(e.unit.ID))
	var offset time.Duration
	srv := e.otherServer(func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(offset) }
		c.Secrets = secretstore.Audited(lsClockSecrets{memSecrets: e.mem, moved: func() { offset = 40 * 24 * time.Hour }}, e.reads)
	})
	before := len(e.ado.requests())
	if err := srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassCredentialExpired || len(e.ado.requests()) != before {
		t.Fatalf("refresh whose expiry passed during the secret read = %q, %d requests; want credential_expired and none",
			got.LastError, len(e.ado.requests())-before)
	}
}

// An activation whose version expires after it was planned and before its commit is refused, and neither the active
// version nor the source's generation moves.
func TestListSourceADOActivateRefusedWhenVersionExpiresBeforeCommit(t *testing.T) {
	e := newLSADOEnv(t, false)
	first := e.stage(e.alice, lsTokenA)
	src := e.putSource(first, lsUnit(e.unit.ID))
	second := e.stage(e.alice, lsTokenB)
	var hook func()
	var offset time.Duration
	srv := e.otherServer(func(c *Config) {
		c.Now = func() time.Time { return time.Now().Add(offset) }
		c.Store = overPG(beforeWriteGovernanceStore{PG: c.Store.(store.PG), hook: &hook})
	})
	hook = func() { offset = 40 * 24 * time.Hour }
	w := doSSO(t, srv, http.MethodPut, lsPath+"/credential", e.alice, `{"credential_id":"`+second.String()+`"}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), egresslist.ClassCredentialExpired) {
		t.Fatalf("activate a version that expired before the commit = %d %s, want 409 naming credential_expired", w.Code, w.Body)
	}
	if got := e.cred(first); got.State != types.ListCredentialActive {
		t.Fatalf("the first version is %q, want active", got.State)
	}
	if got, _ := e.source(); got.Generation != src.Generation || got.CredentialID == nil || *got.CredentialID != first {
		t.Fatalf("source = generation %d credential %v, want %d and the first version", got.Generation, got.CredentialID, src.Generation)
	}
}

// lsSnapHookStore runs *hook once inside the list-source collection read: before its first statement on the
// credential versions, or else when the read's own transaction is done with, so a rotation commits between the
// collection's read of the sources and its read of their versions.
type lsSnapHookStore struct {
	PG   store.PG
	hook *func()
}

func (s lsSnapHookStore) fire() {
	if f := *s.hook; f != nil {
		*s.hook = nil
		f()
	}
}

// around runs fn on q, hooked only while the hook is still to run: the rotation's own reads get the bare transaction.
func (s lsSnapHookStore) around(fn func(store.Querier) error) func(store.Querier) error {
	return func(q store.Querier) error {
		if *s.hook == nil {
			return fn(q)
		}
		err := fn(lsSnapHookQ{q, s})
		s.fire()
		return err
	}
}

func (s lsSnapHookStore) DryRunGovernance(ctx context.Context, fn func(store.Querier) error) error {
	return s.PG.DryRunGovernance(ctx, s.around(fn))
}

func (s lsSnapHookStore) ReadEgressListsSnapshot(ctx context.Context, fn func(store.Querier) error) error {
	return s.PG.ReadEgressListsSnapshot(ctx, s.around(fn))
}

type lsSnapHookQ struct {
	store.Querier
	s lsSnapHookStore
}

func (q lsSnapHookQ) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "FROM egress_list_credentials") {
		q.s.fire()
	}
	return q.Querier.Query(ctx, sql, args...)
}

// A collection read that a rotation overlaps answers one rotation state: the source's credential_id is the version
// it lists as active.
func TestListSourceADOCollectionReadIsOneRotationState(t *testing.T) {
	e := newLSADOEnv(t, false)
	first := e.stage(e.alice, lsTokenA)
	e.putSource(first, lsUnit(e.unit.ID))
	second := e.stage(e.alice, lsTokenB)
	fired := false
	// The rotation runs on a goroutine of its own, as a concurrent writer would: the read's goroutine holds the
	// snapshot's connection, and a second acquire from it trips WARDYN_TEST_POOL_GUARD.
	hook := func() {
		fired = true
		done := make(chan struct{})
		go func() {
			defer close(done)
			if w := e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+second.String()+`"}`); w.Code != http.StatusOK {
				t.Errorf("activate during the read = %d %s", w.Code, w.Body)
			}
		}()
		<-done
	}
	e.srv.cfg.Store = overPG(lsSnapHookStore{PG: e.served, hook: &hook})
	w := e.call(e.alice, http.MethodGet, "/api/v1/governance/list-sources", "")
	var body struct{ Sources []listSourceView }
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || len(body.Sources) != 1 {
		t.Fatalf("GET = %d %s", w.Code, w.Body)
	}
	if !fired {
		t.Fatal("the rotation never ran inside the read")
	}
	v := body.Sources[0]
	if v.CredentialID == nil || !slices.ContainsFunc(v.Credentials, func(c listCredView) bool {
		return c.CredentialID == *v.CredentialID && c.State == types.ListCredentialActive
	}) {
		t.Fatalf("credential_id %v with versions %+v: the active version is not the one listed active", v.CredentialID, v.Credentials)
	}
}
