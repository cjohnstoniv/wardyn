// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The SQL the 0.11.0-rc.10 writers use, verbatim: none of it names the prewrapped columns, which is why the read rule
// (serviceIdentityCols) and not a write is what ends a grant on a sponsor move.
const (
	spwBaseMoveSQL    = `UPDATE service_identities SET sponsor = $2, sponsor_since = clock_timestamp() WHERE name = $1`
	spwBaseSuspendSQL = `UPDATE service_identities SET suspended_at = clock_timestamp(), suspended_by = $2 WHERE name = $1`
	spwBaseResumeSQL  = `UPDATE service_identities SET suspended_at = NULL, suspended_by = NULL WHERE name = $1`
	spwBaseRetireSQL  = `UPDATE service_identities SET retired_at = clock_timestamp(), retired_by = $2 WHERE name = $1`
)

const (
	spwPrefix    = "registry.example.com/team/*"
	spwNamespace = "checks"
	spwMigration = "../db/migrations/0463_service_prewrapped_prefix.sql"
)

// spwSink records what the store emits to its SIEM sink.
type spwSink struct {
	mu  sync.Mutex
	evs []types.AuditEvent
}

func (s *spwSink) Name() string { return "spw" }

func (s *spwSink) Emit(_ context.Context, ev types.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.evs = append(s.evs, ev)
	return nil
}

func (s *spwSink) of(id uuid.UUID) []types.AuditEvent {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []types.AuditEvent
	for _, ev := range s.evs {
		if ev.ID == id {
			out = append(out, ev)
		}
	}
	return out
}

type spwEnv struct {
	t    *testing.T
	ctx  context.Context
	pool *pgxpool.Pool
	st   store.PG
	sink *spwSink
	n    int
	// auth is the authority of the identity "pw-bot", which holds spwPrefix.
	auth store.ServicePrewrappedAuthority
}

func newSPW(t *testing.T) *spwEnv {
	t.Helper()
	pool := runsPGPoolIsolated(t)
	e := &spwEnv{t: t, ctx: context.Background(), pool: pool, st: store.NewPG(pool), sink: &spwSink{}}
	e.st.SIEM = e.sink
	for _, p := range []string{"spw-sponsor-a", "spw-sponsor-b"} {
		if _, err := e.st.UpsertLoginIdentity(e.ctx, store.LoginIdentity{Principal: p, Issuer: "https://issuer.test", Email: p + "@corp.example"}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
	}
	e.auth = e.identity("pw-bot")
	return e
}

// identity creates a service identity sponsored by spw-sponsor-a and grants it spwPrefix.
func (e *spwEnv) identity(name string) store.ServicePrewrappedAuthority {
	e.t.Helper()
	if _, err := e.st.CreateServiceIdentity(e.ctx, types.ServiceIdentity{Name: name, Sponsor: "spw-sponsor-a", UserType: types.UserTypeStandard, CreatedBy: "spw-sponsor-a"}); err != nil {
		e.t.Fatal(err)
	}
	return e.grant(name, spwPrefix)
}

func (e *spwEnv) grant(name, prefix string) store.ServicePrewrappedAuthority {
	e.t.Helper()
	ch, err := e.st.UpdateServiceIdentity(e.ctx, name, store.ServiceIdentityChange{PrewrappedPrefix: &prefix, By: "admin"})
	if err != nil {
		e.t.Fatal(err)
	}
	if ch.After.PrewrappedPrefix != prefix {
		e.t.Fatalf("grant of %q reads back %q", prefix, ch.After.PrewrappedPrefix)
	}
	return store.ServicePrewrappedAuthority{Name: name, Since: ch.After.SponsorSince, Prefix: prefix}
}

func (e *spwEnv) image() string {
	e.n++
	return fmt.Sprintf("registry.example.com/team/img%d@sha256:%064x", e.n, e.n)
}

func spwAudit(action, target string) *types.AuditEvent {
	return &types.AuditEvent{ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorService, Actor: "service:pw-bot",
		Action: action, Target: target, Outcome: "success", Data: json.RawMessage(`{}`)}
}

func (e *spwEnv) reg(auth store.ServicePrewrappedAuthority, image string) store.ServicePrewrappedRegistration {
	now := time.Now().UTC()
	return store.ServicePrewrappedRegistration{
		ServicePrewrappedAuthority: auth, MaxChecking: 100, Namespace: spwNamespace, Audit: spwAudit("base_image.write", image),
		Entry: types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Name: "spw", Image: image, CreatedAt: now, UpdatedAt: now,
			Check: &types.BaseImageCheck{Attempt: uuid.New()}},
	}
}

// register registers a fresh image and returns the row and its check.
func (e *spwEnv) register(auth store.ServicePrewrappedAuthority) (types.BaseImageEntry, store.ServiceImageCheck) {
	e.t.Helper()
	r := e.reg(auth, e.image())
	got, err := e.st.RegisterServicePrewrappedImage(e.ctx, r)
	if err != nil {
		e.t.Fatalf("register: %v", err)
	}
	if got.ID != r.Entry.ID || got.RegisteredBy != types.ServicePrincipalPrefix+auth.Name {
		e.t.Fatalf("registered row = %+v, want id %s registered by service:%s", got, r.Entry.ID, auth.Name)
	}
	return got, store.ServiceImageCheck{ID: got.ID, Attempt: got.Check.Attempt, Namespace: spwNamespace, ServicePrewrappedAuthority: auth}
}

func (e *spwEnv) count(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(e.ctx, sql, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
	return n
}

func (e *spwEnv) exec(sql string, args ...any) {
	e.t.Helper()
	if _, err := e.pool.Exec(e.ctx, sql, args...); err != nil {
		e.t.Fatalf("%s: %v", sql, err)
	}
}

func (e *spwEnv) work(owner string) int {
	return e.count(`SELECT count(*)::int FROM service_image_check_work WHERE registered_by = $1`, types.ServicePrincipalPrefix+owner)
}

func (e *spwEnv) workOf(attempt uuid.UUID) int {
	return e.count(`SELECT count(*)::int FROM service_image_check_work WHERE attempt = $1`, attempt)
}

func (e *spwEnv) auditRows(id uuid.UUID) int {
	return e.count(`SELECT count(*)::int FROM audit_events WHERE id = $1`, id)
}

func (e *spwEnv) heartbeat(attempt uuid.UUID) time.Time {
	e.t.Helper()
	var at time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT heartbeat_at FROM service_image_check_work WHERE attempt = $1`, attempt).Scan(&at); err != nil {
		e.t.Fatal(err)
	}
	return at
}

func (e *spwEnv) live(c store.ServiceImageCheck, startBy time.Duration) bool {
	e.t.Helper()
	ok, err := e.st.ServiceImageCheckLive(e.ctx, c, startBy)
	if err != nil {
		e.t.Fatal(err)
	}
	return ok
}

func (e *spwEnv) prefixOf(name string) string {
	e.t.Helper()
	si, err := e.st.GetServiceIdentity(e.ctx, name)
	if err != nil {
		e.t.Fatal(err)
	}
	return si.PrewrappedPrefix
}

func (e *spwEnv) rerunMigration() {
	e.t.Helper()
	sql, err := os.ReadFile(spwMigration)
	if err != nil {
		e.t.Fatal(err)
	}
	e.exec(string(sql))
}

func spwWant(t *testing.T, what string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("%s = %v, want %v", what, err, want)
	}
}

func TestPG_ServicePrewrappedGrant_BoundToSponsorship(t *testing.T) {
	e := newSPW(t)
	if got := e.prefixOf("pw-bot"); got != spwPrefix {
		t.Fatalf("a granted prefix reads %q, want %q", got, spwPrefix)
	}
	first, chk := e.register(e.auth)
	if !e.live(chk, 0) {
		t.Fatal("a fresh check is not live")
	}

	// The base writer's sponsor move names no prefix column: the read rule alone ends the grant.
	e.exec(spwBaseMoveSQL, "pw-bot", "spw-sponsor-b")
	if got := e.prefixOf("pw-bot"); got != "" {
		t.Errorf("after the base sponsor move the prefix reads %q, want none", got)
	}
	_, err := e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(e.auth, e.image()))
	spwWant(t, "registration with the old Since", err, store.ErrServiceIdentityInactive)
	moved, err := e.st.GetServiceIdentity(e.ctx, "pw-bot")
	if err != nil {
		t.Fatal(err)
	}
	newAuth := store.ServicePrewrappedAuthority{Name: "pw-bot", Since: moved.SponsorSince, Prefix: spwPrefix}
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(newAuth, e.image()))
	spwWant(t, "registration with the new Since", err, store.ErrServiceIdentityInactive)
	if e.live(chk, 0) {
		t.Error("a check registered before the sponsor move is still live")
	}
	admit := spwAudit("base_image.admit", first.Image)
	_, err = e.st.FinishServiceImageCheck(e.ctx, chk, types.BaseImageCheckReady, "", []string{"amd64"}, admit)
	spwWant(t, "a verdict after the sponsor move", err, store.ErrServiceIdentityInactive)
	if e.auditRows(admit.ID) != 0 {
		t.Error("a refused verdict wrote its admit row")
	}
	if row, err := e.st.GetBaseImage(e.ctx, first.ID); err != nil || row.Check.Status != types.BaseImageCheckChecking {
		t.Errorf("a refused verdict changed the row: %+v, %v", row.Check, err)
	}

	// A grant made now is bound to the new sponsorship; suspend and retire (the base SQL) end it, resume restores it.
	auth := e.grant("pw-bot", spwPrefix)
	e.register(auth)
	e.exec(spwBaseSuspendSQL, "pw-bot", "admin")
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(auth, e.image()))
	spwWant(t, "registration while suspended", err, store.ErrServiceIdentityInactive)
	e.exec(spwBaseResumeSQL, "pw-bot")
	e.register(auth)

	e.rerunMigration()
	if got := e.prefixOf("pw-bot"); got != spwPrefix {
		t.Errorf("after the migration file ran again the prefix reads %q, want %q", got, spwPrefix)
	}
	e.register(auth)

	e.exec(spwBaseRetireSQL, "pw-bot", "admin")
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(auth, e.image()))
	spwWant(t, "registration once retired", err, store.ErrServiceIdentityInactive)

	// A sponsor move through UpdateServiceIdentity that names the prefix binds it to the new sponsor_since.
	old := e.identity("pw-bot-two")
	to, prefix := "spw-sponsor-b", spwPrefix
	ch, err := e.st.UpdateServiceIdentity(e.ctx, "pw-bot-two", store.ServiceIdentityChange{Sponsor: &to, PrewrappedPrefix: &prefix, By: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(old, e.image()))
	spwWant(t, "registration with the Since before the move", err, store.ErrServiceIdentityInactive)
	e.register(store.ServicePrewrappedAuthority{Name: "pw-bot-two", Since: ch.After.SponsorSince, Prefix: spwPrefix})
	// ...and a move that names none leaves the new sponsor with none.
	plain := e.identity("pw-bot-three")
	if ch, err = e.st.UpdateServiceIdentity(e.ctx, "pw-bot-three", store.ServiceIdentityChange{Sponsor: &to, By: "admin"}); err != nil || ch.After.PrewrappedPrefix != "" {
		t.Errorf("a sponsor move that names no prefix leaves %q (%v), want none", ch.After.PrewrappedPrefix, err)
	}
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, e.reg(plain, e.image()))
	spwWant(t, "registration after a move that cleared the prefix", err, store.ErrServiceIdentityInactive)
}

func TestPG_RegisterServicePrewrapped_Fence(t *testing.T) {
	e := newSPW(t)
	refused := func(what string, r store.ServicePrewrappedRegistration, want error) {
		t.Helper()
		_, err := e.st.RegisterServicePrewrappedImage(e.ctx, r)
		spwWant(t, what, err, want)
		if e.count(`SELECT count(*)::int FROM base_images WHERE image = $1`, r.Entry.Image) != 0 || e.workOf(r.Entry.Check.Attempt) != 0 || e.auditRows(r.Audit.ID) != 0 {
			t.Errorf("%s wrote something", what)
		}
	}
	wrongPrefix := e.auth
	wrongPrefix.Prefix = "registry.example.com/other/*"
	refused("a prefix mismatch", e.reg(wrongPrefix, e.image()), store.ErrServiceIdentityInactive)
	wrongSince := e.auth
	wrongSince.Since = wrongSince.Since.Add(time.Second)
	refused("a Since mismatch", e.reg(wrongSince, e.image()), store.ErrServiceIdentityInactive)
	nobody := e.auth
	nobody.Name = "pw-nobody"
	refused("an unknown identity", e.reg(nobody, e.image()), store.ErrNotFound)
	e.exec(spwBaseSuspendSQL, "pw-bot", "admin")
	refused("a suspended identity", e.reg(e.auth, e.image()), store.ErrServiceIdentityInactive)
	e.exec(spwBaseResumeSQL, "pw-bot")
	noAudit := e.reg(e.auth, e.image())
	noAudit.Audit = nil
	if _, err := e.st.RegisterServicePrewrappedImage(e.ctx, noAudit); err == nil {
		t.Error("a registration with no prepared audit row succeeded")
	}
	if e.count(`SELECT count(*)::int FROM base_images WHERE image = $1`, noAudit.Entry.Image) != 0 {
		t.Error("a registration with no prepared audit row wrote a row")
	}
	e.exec(spwBaseRetireSQL, "pw-bot", "admin")
	refused("a retired identity", e.reg(e.auth, e.image()), store.ErrServiceIdentityInactive)
}

func TestPG_RegisterServicePrewrapped_AuditInSameCommit(t *testing.T) {
	e := newSPW(t)
	dsn := e.pool.Config().ConnString()

	r := e.reg(e.auth, e.image())
	got, err := e.st.RegisterServicePrewrappedImage(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := pgx.Connect(e.ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(e.ctx) //nolint:errcheck
	var rows, audits, work int
	if err := conn.QueryRow(e.ctx, `SELECT (SELECT count(*) FROM base_images WHERE id = $1), (SELECT count(*) FROM audit_events WHERE id = $2),
		(SELECT count(*) FROM service_image_check_work WHERE attempt = $3)`, got.ID, r.Audit.ID, got.Check.Attempt).Scan(&rows, &audits, &work); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || audits != 1 || work != 1 {
		t.Errorf("a fresh connection sees %d row, %d audit row, %d work row, want one of each", rows, audits, work)
	}
	var rowHash string
	if err := conn.QueryRow(e.ctx, `SELECT COALESCE(row_hash, '') FROM audit_events WHERE id = $1`, r.Audit.ID).Scan(&rowHash); err != nil {
		t.Fatal(err)
	}
	if sent := e.sink.of(r.Audit.ID); len(sent) != 1 || sent[0].RowHash == "" || sent[0].RowHash != rowHash {
		t.Errorf("the SIEM sink got %+v, want the row once with its stored hash %q", sent, rowHash)
	}
	// An identity hit writes nothing and emits nothing.
	again := e.reg(e.auth, r.Entry.Image)
	if hit, err := e.st.RegisterServicePrewrappedImage(e.ctx, again); err != nil || hit.ID != got.ID {
		t.Fatalf("the same image again = %+v, %v; want the first row", hit, err)
	}
	if e.auditRows(again.Audit.ID) != 0 || len(e.sink.of(again.Audit.ID)) != 0 || e.workOf(again.Entry.Check.Attempt) != 0 {
		t.Error("an identity hit wrote or emitted an audit row, or wrote a work row")
	}

	// With the chain lock held and the wait shortened, neither the row nor its audit row exists.
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 300 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })
	release := holdChainLock(t, dsn)
	blocked := e.reg(e.auth, e.image())
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, blocked)
	release()
	if err == nil {
		t.Fatal("a registration committed while the audit chain lock was held")
	}
	if e.count(`SELECT count(*)::int FROM base_images WHERE id = $1`, blocked.Entry.ID) != 0 || e.workOf(blocked.Entry.Check.Attempt) != 0 ||
		e.auditRows(blocked.Audit.ID) != 0 || len(e.sink.of(blocked.Audit.ID)) != 0 {
		t.Error("a registration whose audit append failed left a row, a work row or an emitted audit row")
	}
}

func TestPG_RegisterServicePrewrapped_ProcessStopAfterCommit(t *testing.T) {
	e := newSPW(t)
	r := e.reg(e.auth, e.image())
	r.MaxChecking = 1
	row, err := e.st.RegisterServicePrewrappedImage(e.ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if row.Check.Status != types.BaseImageCheckChecking || e.auditRows(r.Audit.ID) != 1 || e.workOf(row.Check.Attempt) != 1 {
		t.Fatalf("a registered row with no worker = %+v, audit rows %d, work rows %d", row.Check, e.auditRows(r.Audit.ID), e.workOf(row.Check.Attempt))
	}
	busy := func(what string) {
		t.Helper()
		next := e.reg(e.auth, e.image())
		next.MaxChecking = 1
		_, err := e.st.RegisterServicePrewrappedImage(e.ctx, next)
		spwWant(t, what, err, store.ErrPrewrappedChecksBusy)
	}
	e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() - interval '1 second' WHERE id = $1`, row.ID)
	// The general sweep still spares the attempt: its work row is the service reaper's until it releases it.
	live, err := e.st.LiveImageCheckAttempts(e.ctx)
	if err != nil || !live[row.Check.Attempt] {
		t.Errorf("LiveImageCheckAttempts after the deadline = %v, %v; want the attempt kept while its work row stands", live, err)
	}
	busy("a registration while the first attempt's deadline has passed")
	if _, err := e.st.ClaimImageCheck(e.ctx, row.ID, uuid.New()); err != nil {
		t.Fatalf("claim of an expired check: %v", err)
	}
	if e.workOf(row.Check.Attempt) != 1 {
		t.Error("a re-claim dropped the first attempt's work row")
	}
	busy("a registration after the first attempt was re-claimed")

	if got, err := e.st.ClaimStaleServiceImageCheckWork(e.ctx, time.Hour, time.Hour, 10); err != nil || len(got) != 0 {
		t.Errorf("a fresh heartbeat claimed as stale: %v, %v", got, err)
	}
	e.exec(`UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() - interval '10 minutes' WHERE attempt = $1`, row.Check.Attempt)
	got, err := e.st.ClaimStaleServiceImageCheckWork(e.ctx, 5*time.Minute, time.Hour, 10)
	if err != nil || len(got) != 1 || got[0].Attempt != row.Check.Attempt || got[0].Namespace != spwNamespace || got[0].Fenced {
		t.Fatalf("stale claim = %+v, %v; want the attempt, in %q, not fenced", got, err, spwNamespace)
	}
	if again, err := e.st.ClaimStaleServiceImageCheckWork(e.ctx, 5*time.Minute, time.Hour, 10); err != nil || len(again) != 0 {
		t.Errorf("a claimed attempt came back at once: %v, %v", again, err)
	}
	e.exec(`UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() - interval '10 minutes',
		created_at = clock_timestamp() - interval '2 hours' WHERE attempt = $1`, row.Check.Attempt)
	if got, err = e.st.ClaimStaleServiceImageCheckWork(e.ctx, 5*time.Minute, time.Hour, 10); err != nil || len(got) != 1 || !got[0].Fenced {
		t.Fatalf("stale claim of an old row = %+v, %v; want it fenced", got, err)
	}
	busy("a registration before the work row is released")
	if err := e.st.ReleaseServiceImageCheckWork(e.ctx, row.Check.Attempt); err != nil {
		t.Fatal(err)
	}
	next := e.reg(e.auth, e.image())
	next.MaxChecking = 1
	if _, err := e.st.RegisterServicePrewrappedImage(e.ctx, next); err != nil {
		t.Errorf("a registration after the release = %v, want it admitted", err)
	}
}

func TestPG_RegisterServicePrewrapped_ConcurrentSameImageWritesNothing(t *testing.T) {
	e := newSPW(t)
	image := e.image()
	upsertID := uuid.New()
	// The inserting transaction holds a connection outside the pool, so the poll below is not a nested acquire.
	tx, err := outsideConn(t, e.pool).Begin(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(e.ctx) //nolint:errcheck
	if _, err := tx.Exec(e.ctx, `INSERT INTO base_images (id, kind, name, image, steps, created_at, updated_at, check_status, check_attempt, check_deadline)
		VALUES ($1, 'prewrapped', 'admin-row', $2, NULL, '2020-01-01', '2020-01-02', 'checking', $3, clock_timestamp() + interval '10 minutes')`,
		upsertID, image, uuid.New()); err != nil {
		t.Fatal(err)
	}
	r := e.reg(e.auth, image)
	type result struct {
		row types.BaseImageEntry
		err error
	}
	done := make(chan result, 1)
	go func() {
		row, err := e.st.RegisterServicePrewrappedImage(e.ctx, r)
		done <- result{row, err}
	}()
	// The registration is waiting on this test's uncommitted insert once a backend running the registration's
	// ON CONFLICT insert is blocked by this transaction's own backend, and by no other.
	var inserter int32
	if err := tx.QueryRow(e.ctx, `SELECT pg_backend_pid()`).Scan(&inserter); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for e.count(`SELECT count(*)::int FROM pg_stat_activity WHERE $1 = ANY(pg_blocking_pids(pid)) AND query LIKE '%INSERT INTO base_images%ON CONFLICT%'`, inserter) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("the registration never waited on this test's concurrent insert")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := tx.Commit(e.ctx); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil || res.row.ID != upsertID || res.row.RegisteredBy != "" {
		t.Fatalf("the registration that lost the race = %+v, %v; want the winner's row, registered by nobody", res.row, res.err)
	}
	if e.auditRows(r.Audit.ID) != 0 || e.workOf(r.Entry.Check.Attempt) != 0 || len(e.sink.of(r.Audit.ID)) != 0 {
		t.Error("the losing registration wrote an audit row or a work row")
	}
	var updated time.Time
	if err := e.pool.QueryRow(e.ctx, `SELECT updated_at FROM base_images WHERE id = $1`, upsertID).Scan(&updated); err != nil || !updated.Equal(time.Date(2020, 1, 2, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("the winner's updated_at = %v, %v; want it unchanged", updated, err)
	}
}

func TestPG_RegisterServicePrewrapped_BusyCountsPossibleWork(t *testing.T) {
	e := newSPW(t)
	capped := func(image string) store.ServicePrewrappedRegistration {
		r := e.reg(e.auth, image)
		r.MaxChecking = 4
		return r
	}
	// Someone else's work rows do not count.
	for range 4 {
		e.exec(`INSERT INTO service_image_check_work (attempt, registered_by, base_image_id, namespace) VALUES ($1, 'service:someone-else', $2, $3)`,
			uuid.New(), uuid.New(), spwNamespace)
	}
	rows := make([]types.BaseImageEntry, 4)
	for i := range rows {
		got, err := e.st.RegisterServicePrewrappedImage(e.ctx, capped(e.image()))
		if err != nil {
			t.Fatalf("registration %d: %v", i, err)
		}
		rows[i] = got
	}
	_, err := e.st.RegisterServicePrewrappedImage(e.ctx, capped(e.image()))
	spwWant(t, "a fifth registration", err, store.ErrPrewrappedChecksBusy)

	// A released row does not count.
	if err := e.st.ReleaseServiceImageCheckWork(e.ctx, rows[3].Check.Attempt); err != nil {
		t.Fatal(err)
	}
	if rows[3], err = e.st.RegisterServicePrewrappedImage(e.ctx, capped(e.image())); err != nil {
		t.Fatalf("a registration after a release: %v", err)
	}
	// Ended, deleted and re-claimed attempts all still count.
	e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, rows[0].ID)
	if _, err := e.st.DeleteBaseImage(e.ctx, rows[1].ID, false); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, rows[2].ID)
	if _, err := e.st.ClaimImageCheck(e.ctx, rows[2].ID, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if got := e.work("pw-bot"); got != 4 {
		t.Fatalf("work rows after the changes = %d, want 4", got)
	}
	_, err = e.st.RegisterServicePrewrappedImage(e.ctx, capped(e.image()))
	spwWant(t, "a registration while four attempts may be running", err, store.ErrPrewrappedChecksBusy)

	// An identity hit is answered before the cap, and writes no work row.
	hit := capped(rows[3].Image)
	got, err := e.st.RegisterServicePrewrappedImage(e.ctx, hit)
	if err != nil || got.ID != rows[3].ID {
		t.Errorf("the same image while busy = %+v, %v; want the existing row", got, err)
	}
	if e.workOf(hit.Entry.Check.Attempt) != 0 || e.work("pw-bot") != 4 {
		t.Error("an identity hit wrote a work row")
	}
}

func TestPG_RegisterServicePrewrapped_ConcurrentCap(t *testing.T) {
	e := newSPW(t)
	const tries = 8
	errs := make([]error, tries)
	regs := make([]store.ServicePrewrappedRegistration, tries)
	for i := range regs {
		regs[i] = e.reg(e.auth, e.image())
		regs[i].MaxChecking = 4
	}
	var wg sync.WaitGroup
	for i := range regs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = e.st.RegisterServicePrewrappedImage(e.ctx, regs[i])
		}()
	}
	wg.Wait()
	ok, busy := 0, 0
	for _, err := range errs {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, store.ErrPrewrappedChecksBusy):
			busy++
		default:
			t.Errorf("registration failed with %v", err)
		}
	}
	if ok != 4 || busy != 4 || e.work("pw-bot") != 4 {
		t.Errorf("%d admitted, %d busy, %d work rows; want 4, 4 and 4", ok, busy, e.work("pw-bot"))
	}
}

func TestPG_ServiceImageCheckWork_Ledger(t *testing.T) {
	e := newSPW(t)
	e.st.SIEM = nil

	// The work row commits with its base_images row, or neither does.
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 300 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })
	release := holdChainLock(t, e.pool.Config().ConnString())
	failing := e.reg(e.auth, e.image())
	_, err := e.st.RegisterServicePrewrappedImage(e.ctx, failing)
	release()
	if err == nil || e.workOf(failing.Entry.Check.Attempt) != 0 || e.count(`SELECT count(*)::int FROM base_images WHERE id = $1`, failing.Entry.ID) != 0 {
		t.Fatalf("a registration whose audit append failed = %v, work rows %d", err, e.workOf(failing.Entry.Check.Attempt))
	}
	// An empty namespace is refused before any statement.
	noNS := e.reg(e.auth, e.image())
	noNS.Namespace = ""
	if _, err := e.st.RegisterServicePrewrappedImage(e.ctx, noNS); err == nil ||
		e.count(`SELECT count(*)::int FROM base_images WHERE id = $1`, noNS.Entry.ID) != 0 || e.workOf(noNS.Entry.Check.Attempt) != 0 {
		t.Errorf("a registration with no namespace = %v, or it wrote a row", err)
	}

	row, chk := e.register(e.auth)
	var namespace string
	if err := e.pool.QueryRow(e.ctx, `SELECT namespace FROM service_image_check_work WHERE attempt = $1`, row.Check.Attempt).Scan(&namespace); err != nil || namespace != spwNamespace {
		t.Errorf("the work row's namespace = %q, %v; want %q", namespace, err, spwNamespace)
	}
	hit := e.reg(e.auth, row.Image)
	if _, err := e.st.RegisterServicePrewrappedImage(e.ctx, hit); err != nil || e.workOf(hit.Entry.Check.Attempt) != 0 {
		t.Errorf("an identity hit = %v, work rows %d; want a hit and none", err, e.workOf(hit.Entry.Check.Attempt))
	}

	// Nothing about base_images changes the count.
	other, _ := e.register(e.auth)
	steps := []struct {
		what string
		do   func()
	}{
		{"a SQL change of check_deadline", func() { e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, row.ID) }},
		{"a SQL change of check_status", func() { e.exec(`UPDATE base_images SET check_status = 'refused' WHERE id = $1`, row.ID) }},
		{"ClaimImageCheck", func() {
			if _, err := e.st.ClaimImageCheck(e.ctx, row.ID, uuid.New()); err != nil {
				t.Fatal(err)
			}
		}},
		{"a prefix change that ends the identity's checks", func() {
			p := "registry.example.com/other/*"
			if ch, err := e.st.UpdateServiceIdentity(e.ctx, "pw-bot", store.ServiceIdentityChange{PrewrappedPrefix: &p, By: "admin"}); err != nil || ch.ChecksEnded == 0 {
				t.Fatalf("prefix change = %+v, %v; want checks ended", ch, err)
			}
		}},
		{"DeleteBaseImage", func() {
			if _, err := e.st.DeleteBaseImage(e.ctx, row.ID, false); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, s := range steps {
		s.do()
		if e.work("pw-bot") != 2 || e.workOf(row.Check.Attempt) != 1 {
			t.Errorf("after %s the ledger holds %d rows, want 2 (and the first attempt's)", s.what, e.work("pw-bot"))
		}
	}

	// Release deletes exactly one attempt, and again is nil.
	if err := e.st.ReleaseServiceImageCheckWork(e.ctx, row.Check.Attempt); err != nil {
		t.Fatal(err)
	}
	if err := e.st.ReleaseServiceImageCheckWork(e.ctx, row.Check.Attempt); err != nil {
		t.Errorf("a second release = %v, want nil", err)
	}
	if e.workOf(row.Check.Attempt) != 0 || e.workOf(other.Check.Attempt) != 1 {
		t.Error("a release did not delete exactly that attempt")
	}
	_ = chk

	// Fenced reads created_at only: the heartbeat's age plays no part.
	e.exec(`UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() - interval '1 hour' WHERE attempt = $1`, other.Check.Attempt)
	got, err := e.st.ClaimStaleServiceImageCheckWork(e.ctx, time.Minute, time.Hour, 10)
	if err != nil || len(got) != 1 || got[0].Fenced {
		t.Fatalf("a stale heartbeat on a young row = %+v, %v; want it claimed and not fenced", got, err)
	}

	// Two concurrent claims never return one attempt, and a claimed attempt stays out until stale passes again.
	for range 8 {
		e.exec(`INSERT INTO service_image_check_work (attempt, registered_by, base_image_id, namespace, heartbeat_at)
			VALUES ($1, 'service:pw-bot', $2, $3, clock_timestamp() - interval '1 hour')`, uuid.New(), uuid.New(), spwNamespace)
	}
	var wg sync.WaitGroup
	claimed := make([][]store.StaleServiceImageCheck, 2)
	errs := make([]error, 2)
	for i := range claimed {
		wg.Add(1)
		go func() {
			defer wg.Done()
			claimed[i], errs[i] = e.st.ClaimStaleServiceImageCheckWork(e.ctx, time.Minute, time.Hour, 8)
		}()
	}
	wg.Wait()
	seen := map[uuid.UUID]bool{}
	for i, list := range claimed {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		for _, w := range list {
			if seen[w.Attempt] {
				t.Errorf("attempt %s was claimed twice", w.Attempt)
			}
			seen[w.Attempt] = true
		}
	}
	if len(seen) != 8 {
		t.Errorf("two concurrent claims returned %d distinct attempts, want 8", len(seen))
	}
	if again, err := e.st.ClaimStaleServiceImageCheckWork(e.ctx, time.Minute, time.Hour, 8); err != nil || len(again) != 0 {
		t.Errorf("claimed attempts came back at once: %v, %v", again, err)
	}

	before := e.count(`SELECT count(*)::int FROM service_image_check_work`)
	e.rerunMigration()
	if after := e.count(`SELECT count(*)::int FROM service_image_check_work`); after != before {
		t.Errorf("the migration file run again changed the ledger from %d to %d rows", before, after)
	}
}

func TestPG_ServiceImageCheckLive(t *testing.T) {
	e := newSPW(t)
	_, c := e.register(e.auth)
	e.exec(`UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() - interval '1 hour' WHERE attempt = $1`, c.Attempt)
	stale := e.heartbeat(c.Attempt)
	if !e.live(c, 0) {
		t.Fatal("a fresh check under its authority is not live")
	}
	if !e.heartbeat(c.Attempt).After(stale) {
		t.Error("a liveness read did not advance the heartbeat")
	}
	if !e.live(c, time.Minute) {
		t.Error("a young check is not live under a start-by")
	}
	e.exec(`UPDATE service_image_check_work SET created_at = clock_timestamp() - interval '10 minutes' WHERE attempt = $1`, c.Attempt)
	if e.live(c, time.Minute) || !e.live(c, 0) {
		t.Error("a start-by must refuse a work row older than it, and the watch (0) must not")
	}

	cases := []struct {
		name string
		do   func(e *spwEnv, c *store.ServiceImageCheck)
	}{
		{"a prefix change", func(e *spwEnv, c *store.ServiceImageCheck) {
			p := "registry.example.com/other/*"
			if _, err := e.st.UpdateServiceIdentity(e.ctx, c.Name, store.ServiceIdentityChange{PrewrappedPrefix: &p, By: "admin"}); err != nil {
				t.Fatal(err)
			}
		}},
		{"the base sponsor move", func(e *spwEnv, c *store.ServiceImageCheck) { e.exec(spwBaseMoveSQL, c.Name, "spw-sponsor-b") }},
		{"a suspend", func(e *spwEnv, c *store.ServiceImageCheck) { e.exec(spwBaseSuspendSQL, c.Name, "admin") }},
		{"a retire", func(e *spwEnv, c *store.ServiceImageCheck) { e.exec(spwBaseRetireSQL, c.Name, "admin") }},
		{"the deadline passing", func(e *spwEnv, c *store.ServiceImageCheck) {
			e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, c.ID)
		}},
		{"a re-claim of the attempt", func(e *spwEnv, c *store.ServiceImageCheck) {
			e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, c.ID)
			if _, err := e.st.ClaimImageCheck(e.ctx, c.ID, uuid.New()); err != nil {
				t.Fatal(err)
			}
		}},
		{"the base image deleted", func(e *spwEnv, c *store.ServiceImageCheck) {
			if _, err := e.st.DeleteBaseImage(e.ctx, c.ID, false); err != nil {
				t.Fatal(err)
			}
		}},
		{"the work row released", func(e *spwEnv, c *store.ServiceImageCheck) {
			if err := e.st.ReleaseServiceImageCheckWork(e.ctx, c.Attempt); err != nil {
				t.Fatal(err)
			}
		}},
		{"another namespace", func(e *spwEnv, c *store.ServiceImageCheck) { c.Namespace = "elsewhere" }},
	}
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			auth := e.identity(fmt.Sprintf("pw-live-%d", i))
			_, c := e.register(auth)
			if !e.live(c, 0) {
				t.Fatal("not live before the change")
			}
			tc.do(e, &c)
			exists := e.workOf(c.Attempt) == 1
			if exists {
				e.exec(`UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() - interval '1 hour' WHERE attempt = $1`, c.Attempt)
			}
			before := time.Now().Add(-30 * time.Minute)
			if e.live(c, 0) {
				t.Errorf("a check is still live after %s", tc.name)
			}
			if exists && !e.heartbeat(c.Attempt).After(before) {
				t.Errorf("the heartbeat did not advance on a false answer after %s", tc.name)
			}
		})
	}
}

func TestPG_FinishServiceImageCheck_Fence(t *testing.T) {
	e := newSPW(t)
	finish := func(c store.ServiceImageCheck) (*types.AuditEvent, types.BaseImageEntry, error) {
		admit := spwAudit("base_image.admit", "x")
		row, err := e.st.FinishServiceImageCheck(e.ctx, c, types.BaseImageCheckReady, "", []string{"amd64"}, admit)
		return admit, row, err
	}
	row, c := e.register(e.auth)
	admit, got, err := finish(c)
	if err != nil || got.Check.Status != types.BaseImageCheckReady || e.auditRows(admit.ID) != 1 || len(e.sink.of(admit.ID)) != 1 {
		t.Fatalf("a verdict under the authority = %+v, %v, audit rows %d; want ready and one admit row", got.Check, err, e.auditRows(admit.ID))
	}
	if again, _, err := finish(c); !errors.Is(err, store.ErrConflict) || e.auditRows(again.ID) != 0 {
		t.Errorf("a second verdict for the attempt = %v, want ErrConflict and no row", err)
	}
	_ = row

	for _, tc := range []struct {
		name string
		do   func(c store.ServiceImageCheck)
		want error
	}{
		{"the base sponsor move", func(c store.ServiceImageCheck) { e.exec(spwBaseMoveSQL, c.Name, "spw-sponsor-b") }, store.ErrServiceIdentityInactive},
		{"a suspend", func(c store.ServiceImageCheck) { e.exec(spwBaseSuspendSQL, c.Name, "admin") }, store.ErrServiceIdentityInactive},
		{"a retire", func(c store.ServiceImageCheck) { e.exec(spwBaseRetireSQL, c.Name, "admin") }, store.ErrServiceIdentityInactive},
		{"the checks being ended", func(c store.ServiceImageCheck) {
			e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, c.ID)
		}, store.ErrConflict},
		{"an admin's re-check", func(c store.ServiceImageCheck) {
			e.exec(`UPDATE base_images SET check_deadline = clock_timestamp() WHERE id = $1`, c.ID)
			if _, err := e.st.ClaimImageCheck(e.ctx, c.ID, uuid.New()); err != nil {
				t.Fatal(err)
			}
		}, store.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := e.identity(fmt.Sprintf("pw-fin-%d", e.n))
			row, c := e.register(auth)
			tc.do(c)
			admit, _, err := finish(c)
			spwWant(t, "a verdict after "+tc.name, err, tc.want)
			if e.auditRows(admit.ID) != 0 || len(e.sink.of(admit.ID)) != 0 {
				t.Error("a refused verdict wrote or emitted its admit row")
			}
			if after, err := e.st.GetBaseImage(e.ctx, row.ID); err != nil || after.Check.Status == types.BaseImageCheckReady {
				t.Errorf("a refused verdict published: %+v, %v", after.Check, err)
			}
		})
	}
	if _, err := e.st.FinishServiceImageCheck(e.ctx, c, types.BaseImageCheckReady, "", nil, nil); err == nil {
		t.Error("a verdict with no prepared admit row succeeded")
	}
}

func TestPG_EndServicePrewrappedChecks(t *testing.T) {
	e := newSPW(t)
	to, prefix := "spw-sponsor-b", "registry.example.com/other/*"
	yes := true
	for _, tc := range []struct {
		name string
		do   func(name string) (store.ServiceIdentityChanged, error)
	}{
		{"a prefix change", func(n string) (store.ServiceIdentityChanged, error) {
			return e.st.UpdateServiceIdentity(e.ctx, n, store.ServiceIdentityChange{PrewrappedPrefix: &prefix, By: "admin"})
		}},
		{"a sponsor move", func(n string) (store.ServiceIdentityChanged, error) {
			return e.st.UpdateServiceIdentity(e.ctx, n, store.ServiceIdentityChange{Sponsor: &to, By: "admin"})
		}},
		{"a suspend", func(n string) (store.ServiceIdentityChanged, error) {
			return e.st.UpdateServiceIdentity(e.ctx, n, store.ServiceIdentityChange{Suspended: &yes, By: "admin"})
		}},
		{"a retire", func(n string) (store.ServiceIdentityChanged, error) {
			return e.st.RetireServiceIdentity(e.ctx, n, "admin")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ended, control := fmt.Sprintf("pw-end-%d", e.n), fmt.Sprintf("pw-ctl-%d", e.n)
			e.n++
			endedRow, _ := e.register(e.identity(ended))
			controlRow, _ := e.register(e.identity(control))
			ch, err := tc.do(ended)
			if err != nil || ch.ChecksEnded != 1 {
				t.Fatalf("%s = %+v, %v; want one check ended", tc.name, ch, err)
			}
			if _, err := e.st.FinishImageCheck(e.ctx, endedRow.ID, endedRow.Image, endedRow.Check.Attempt, types.BaseImageCheckReady, "", []string{"amd64"}); !errors.Is(err, store.ErrConflict) {
				t.Errorf("a verdict for an ended check = %v, want ErrConflict", err)
			}
			live, err := e.st.LiveImageCheckAttempts(e.ctx)
			if err != nil {
				t.Fatal(err)
			}
			if !live[endedRow.Check.Attempt] || !live[controlRow.Check.Attempt] {
				t.Errorf("live attempts = %v; want both kept while their work rows stand", live)
			}
			if err := e.st.ReleaseServiceImageCheckWork(e.ctx, endedRow.Check.Attempt); err != nil {
				t.Fatal(err)
			}
			if live, err = e.st.LiveImageCheckAttempts(e.ctx); err != nil || live[endedRow.Check.Attempt] || !live[controlRow.Check.Attempt] {
				t.Errorf("live attempts after the release = %v, %v; want the released one omitted and the other kept", live, err)
			}
		})
	}
}
