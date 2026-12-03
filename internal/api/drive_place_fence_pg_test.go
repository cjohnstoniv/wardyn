// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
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

// The place-write fence against a real database. The server's store pool carries the label of a build whose version
// was not bumped past the floor, so every test also shows that a process never refuses itself.
const (
	gbSelfLabel = "wardynd/0.11.0-rc.8/gb-self"
	gbOldLabel  = "wardynd/0.11.0-rc.8/old"
	gbStated    = `,"old_servers_stopped":true`
)

// gbEnv is a server over its own database, with a fake clock the fence's window reads, one claimed organisation
// runner and two kept drives, A and B. The switch is on unless the test asked for it off.
type gbEnv struct {
	t      *testing.T
	dsn    string
	pool   *pgxpool.Pool
	st     store.PG
	srv    *Server
	audit  *recRecorder
	now    time.Time
	runner uuid.UUID
	a, b   types.UserDrive
	held   []*pgx.Conn
}

// gbOpts shapes the harness: the label of the server's store pool, sessions opened before the database is migrated
// and kept, and whether the switch starts off.
type gbOpts struct {
	self      string
	held      []string
	switchOff bool
}

// gbDatabase creates an empty database on the WARDYN_TEST_PG server, dropped with the test, and returns its DSN.
func gbDatabase(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("WARDYN_TEST_PG")
	if dsn == "" {
		t.Skip("WARDYN_TEST_PG not set; skipping Postgres-backed test")
	}
	ctx := context.Background()
	admin, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	name := "wardyn_gb_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close()
		t.Fatalf("create database %s: %v", name, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()`, name)
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name)
		admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse WARDYN_TEST_PG: %v", err)
	}
	u.Path = "/" + name
	return u.String()
}

// gbPool opens a pool on dsn whose sessions all carry label, closed with the test.
func gbPool(t *testing.T, dsn, label string) *pgxpool.Pool {
	t.Helper()
	pool, err := db.Connect(context.Background(), dsn, db.WithApplicationName(label))
	if err != nil {
		t.Fatalf("connect as %q: %v", label, err)
	}
	t.Cleanup(pool.Close)
	return pool
}

// gbWaitFor polls until ok reports true: a session that has closed lingers in pg_stat_activity until the server has
// retired its backend.
func gbWaitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// gbConnect opens one session on pool's database as the harness's own login with application_name label.
func gbConnect(t *testing.T, pool *pgxpool.Pool, label string) *pgx.Conn {
	t.Helper()
	cfg := pool.Config().ConnConfig.Copy()
	cfg.RuntimeParams["application_name"] = label
	c, err := pgx.ConnectConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("connect as %q: %v", label, err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

func gbNewEnv(t *testing.T, o gbOpts) *gbEnv {
	t.Helper()
	ctx := context.Background()
	if o.self == "" {
		o.self = gbSelfLabel
	}
	withSiteFeatureHooks(t, availableSiteFeatures(featureOrgRunnerDrives))
	e := &gbEnv{t: t, dsn: gbDatabase(t), now: time.Now().UTC().Truncate(24 * time.Hour).Add(9 * time.Hour)}
	// Sessions the test wants open across the migration are opened on the empty database, before it is migrated.
	boot := gbPool(t, e.dsn, "wardynd-migrate/0.11.0-rc.8")
	for _, label := range o.held {
		e.held = append(e.held, gbConnect(t, boot, label))
	}
	if err := db.Migrate(ctx, boot); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	boot.Close()
	e.pool = gbPool(t, e.dsn, o.self)
	// Close returns when the client has hung up, not when the server has retired the backend: wait until the only
	// sessions besides the server's own are the ones the test holds.
	gbWaitFor(t, "the migration's sessions to end", func() bool {
		var n int
		if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND pid <> pg_backend_pid() AND application_name <> $1`, o.self).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n == len(o.held)
	})
	e.st = store.NewPG(e.pool)
	e.srv, e.audit = e.newServer(e.st)
	e.runner = e.claimedRunner()
	e.a, e.b = e.keptDrive("gb-a"), e.keptDrive("gb-b")
	if !o.switchOff {
		e.switchOn()
	}
	return e
}

// newServer is a server over st whose clock is e's, with its own audit trail.
func (e *gbEnv) newServer(st store.PG) (*Server, *recRecorder) {
	h := newHarness(e.t)
	cfg := baseTestConfig(h, st)
	cfg.Now = func() time.Time { return e.now }
	return New(cfg), h.audit
}

// second is another server on the same database whose store pool carries label.
func (e *gbEnv) second(label string) *Server {
	srv, _ := e.newServer(store.NewPG(gbPool(e.t, e.dsn, label)))
	return srv
}

func (e *gbEnv) claimedRunner() uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	id := uuid.New()
	fp := "fp-" + id.String()
	if _, err := e.st.CreateRunner(ctx, types.Runner{ID: id, Name: "gb-runner", PublicKey: make([]byte, 32), KeyFingerprint: fp,
		OwnerKind: types.RunnerOwnerOrg, OrgURLSHA256: "org", Version: "0.9.0", Limits: roomyRunnerLimits()}); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.st.ClaimOrgRunner(ctx, id, fp, "org", "sec-a", time.Now()); err != nil {
		e.t.Fatal(err)
	}
	return id
}

func (e *gbEnv) keptDrive(name string) types.UserDrive {
	e.t.Helper()
	d, err := e.st.UpsertUserDrive(context.Background(), types.UserDrive{Name: name + "-" + uuid.NewString()[:8],
		Backend: types.DriveBackendK8sPVCStatic, HomeTemplate: types.HomeTemplateHash, Reclaim: types.DriveReclaimRetain,
		Writable: true, SizeMiB: 10240, CreatedBy: "admin@example.com"}, false)
	if err != nil {
		e.t.Fatalf("seed a kept drive: %v", err)
	}
	return d
}

func (e *gbEnv) switchOn() {
	e.t.Helper()
	ctx := context.Background()
	sc, err := e.st.GetSiteConfig(ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	on := true
	sc.FeatureSwitches = &types.SiteFeatureSwitches{OrgRunnerDrives: &types.OrgRunnerDrivesFeature{Enabled: &on}}
	if _, err := e.st.PutSiteConfig(ctx, sc); err != nil {
		e.t.Fatalf("turn the switch on: %v", err)
	}
}

// client opens another session on the database as the harness's own login, closed when the test ends.
func (e *gbEnv) client(label string) *pgx.Conn { return gbConnect(e.t, e.pool, label) }

// drop closes a session and waits until the database no longer lists it.
func (e *gbEnv) drop(c *pgx.Conn) {
	e.t.Helper()
	pid := int32(c.PgConn().PID())
	if err := c.Close(context.Background()); err != nil {
		e.t.Fatalf("close a session: %v", err)
	}
	gbWaitFor(e.t, "a closed session to leave pg_stat_activity", func() bool {
		var n int
		if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM pg_stat_activity WHERE pid = $1`, pid).Scan(&n); err != nil {
			e.t.Fatal(err)
		}
		return n == 0
	})
}

// sample takes one sample at the clock on each server, or on the harness's own server, as the monitors would.
func (e *gbEnv) sample(srvs ...*Server) {
	e.t.Helper()
	if len(srvs) == 0 {
		srvs = []*Server{e.srv}
	}
	for _, s := range srvs {
		if err := s.drivePlaceMonitorStep(context.Background(), e.now); err != nil {
			e.t.Fatalf("sample: %v", err)
		}
	}
}

// tick samples and moves the clock on one sample interval.
func (e *gbEnv) tick(srvs ...*Server) {
	e.t.Helper()
	e.sample(srvs...)
	e.now = e.now.Add(portalSampleEvery)
}

// warm samples every ten seconds for two minutes, so the window is full and holds every session open now, and
// holds none that closed before it began.
func (e *gbEnv) warm(srvs ...*Server) {
	e.t.Helper()
	for i := 0; i <= int(portalSampleWindow/portalSampleEvery); i++ {
		e.tick(srvs...)
	}
}

func (e *gbEnv) putOn(srv *Server, d types.UserDrive, ns, extra string) *httptest.ResponseRecorder {
	body := `{"runner_id":"` + e.runner.String() + `","runs_namespace":"` + ns + `"` + extra + `}`
	return driveCall(e.t, srv.handlePutDrivePlace, http.MethodPut, "/api/v1/drives/"+d.ID.String()+"/place", body, map[string]string{"id": d.ID.String()})
}

// put is a place write on the harness's server in namespace team-a, with extra body fields.
func (e *gbEnv) put(d types.UserDrive, extra string) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.putOn(e.srv, d, "team-a", extra)
}

func (e *gbEnv) del(d types.UserDrive) *httptest.ResponseRecorder {
	return driveCall(e.t, e.srv.handleDeleteDrivePlace, http.MethodDelete, "/api/v1/drives/"+d.ID.String()+"/place", "", map[string]string{"id": d.ID.String()})
}

func (e *gbEnv) wantPut(w *httptest.ResponseRecorder, code int, reason string) gaBody {
	e.t.Helper()
	if w.Code != code {
		e.t.Fatalf("place write = %d %s, want %d %s", w.Code, w.Body, code, reason)
	}
	b := gaDecode(e.t, w)
	if code != http.StatusOK && b.Reason != reason {
		e.t.Fatalf("place write = %d %s, want reason %q", w.Code, w.Body, reason)
	}
	return b
}

func (e *gbEnv) placed(d types.UserDrive) bool {
	e.t.Helper()
	got, err := e.st.DriveRunnerPlaces(context.Background(), []uuid.UUID{d.ID})
	if err != nil {
		e.t.Fatal(err)
	}
	_, ok := got[d.ID]
	return ok
}

func (e *gbEnv) placeRows() int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM drive_runner_places`).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *gbEnv) auditRows(action string) []map[string]any {
	e.t.Helper()
	var out []map[string]any
	for _, ev := range e.audit.snapshot() {
		if ev.Action != action {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			e.t.Fatalf("decode the %s row %s: %v", action, ev.Data, err)
		}
		out = append(out, m)
	}
	return out
}

// gbLabels is the labels of a 409's sessions, in its order.
func gbLabels(b gaBody) []string {
	var out []string
	for _, s := range b.Sessions {
		out = append(out, s.Label)
	}
	return out
}

// GP2: a replica that was serving when migration 0453 ran, and never booted again, is seen and refuses every write.
func TestDrivePlaceFence_PreMigrationPeerStillServing_PG(t *testing.T) {
	const oldLabel = "wardynd/0.11.0-rc.6/old-1"
	e := gbNewEnv(t, gbOpts{held: []string{oldLabel}, switchOff: true})
	var migrated int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM schema_migrations WHERE filename LIKE '0453_%'`).Scan(&migrated); err != nil || migrated != 1 {
		t.Fatalf("migration 0453 recorded %d times (err %v), want once, with the old session open since before it ran", migrated, err)
	}
	e.switchOn()
	e.warm()
	empty := placeSuspectsDigest(nil)
	for _, extra := range []string{gbStated, gbStated + `,"confirm_sessions_digest":"` + empty + `"`,
		gbStated + `,"confirm_sessions_digest":"` + placeSuspectsDigest([]placeSuspect{}) + `"`, gbStated + `,"confirm_sessions_digest":"not-a-digest"`} {
		b := e.wantPut(e.put(e.a, extra), http.StatusConflict, reasonDrivePlaceOldServer)
		if !slices.Equal(gbLabels(b), []string{oldLabel}) || !b.Sessions[0].Incompatible {
			t.Fatalf("the refusal lists %+v, want the one old session, incompatible", b.Sessions)
		}
		if n := e.placeRows(); n != 0 {
			t.Fatalf("%d place rows after a refused write, want 0", n)
		}
	}
	e.drop(e.held[0])
	e.warm()
	e.wantPut(e.put(e.a, gbStated), http.StatusOK, "")
	if !e.placed(e.a) {
		t.Fatal("the write that answered 200 left no place")
	}
}

// GP3: an older server that connects for one sample and leaves keeps vetoing for two minutes after its last sighting.
func TestDrivePlaceFence_MixedTrafficStillVetoed_PG(t *testing.T) {
	e := gbNewEnv(t, gbOpts{})
	e.warm()
	var seen time.Time
	for cycle := 0; cycle < 4; cycle++ {
		c := e.client(gbOldLabel)
		seen = e.now
		e.tick()
		e.drop(c)
		for i := 0; i < 3; i++ {
			e.tick()
		}
		e.wantPut(e.put(e.a, gbStated), http.StatusConflict, reasonDrivePlaceOldServer)
	}
	for {
		e.sample()
		if e.now.Sub(seen) > portalSampleWindow {
			e.wantPut(e.put(e.a, gbStated), http.StatusOK, "")
			break
		}
		e.wantPut(e.put(e.a, gbStated), http.StatusConflict, reasonDrivePlaceOldServer)
		e.now = e.now.Add(portalSampleEvery)
	}
	if !e.placed(e.a) {
		t.Fatal("the write after a full clean window left no place")
	}
}

// gbOtherLogin opens a session labelled label as a second login, one that is not the harness's own.
func gbOtherLogin(t *testing.T, e *gbEnv, label string) *pgx.Conn {
	t.Helper()
	ctx := context.Background()
	role := "wardyn_gb_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := e.pool.Exec(ctx, `CREATE ROLE `+role+` LOGIN PASSWORD 'pw'`); err != nil {
		t.Fatalf("create a second login: %v", err)
	}
	t.Cleanup(func() { _, _ = e.pool.Exec(context.Background(), `DROP ROLE IF EXISTS `+role) })
	cfg := e.pool.Config().ConnConfig.Copy()
	cfg.User, cfg.Password = role, "pw"
	cfg.RuntimeParams["application_name"] = label
	c, err := pgx.ConnectConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("connect as the second login: %v", err)
	}
	t.Cleanup(func() { _ = c.Close(context.Background()) })
	return c
}

// GP4: a session of the server's login that names no release is unknown, and an override is bound to exactly the set
// the operator reviewed.
func TestDrivePlaceFence_UnknownSessionOverrideIsBound_PG(t *testing.T) {
	e := gbNewEnv(t, gbOpts{})
	p1 := e.client("psql")
	e.warm()

	// (1) The write is refused and lists the session with the digest to confirm.
	b := e.wantPut(e.put(e.a, gbStated), http.StatusConflict, reasonDrivePlaceUnknownSessions)
	if !slices.Equal(gbLabels(b), []string{"psql"}) || b.Sessions[0].Incompatible || b.Digest == "" || b.Digest != placeSuspectsDigest(b.Sessions) {
		t.Fatalf("the first refusal = %+v, want the psql session, unknown, and its digest", b)
	}
	d1 := b.Digest
	if e.placeRows() != 0 {
		t.Fatal("a refused write left a place")
	}

	// (2) Resent with the digest it is written, and the row names what was overridden.
	e.wantPut(e.put(e.a, gbStated+`,"confirm_sessions_digest":"`+d1+`"`), http.StatusOK, "")
	rows := e.auditRows(auditDrivePlaceWrite)
	if len(rows) != 1 || rows[0]["sessions_digest"] != d1 {
		t.Fatalf("write rows = %v, want one carrying sessions_digest %s", rows, d1)
	}
	if over, _ := rows[0]["overridden_sessions"].([]any); len(over) != 1 {
		t.Fatalf("the write row's overridden_sessions = %v, want the one psql session", rows[0]["overridden_sessions"])
	}

	// (3) A known old server vetoes whatever the digest says.
	old := e.client(gbOldLabel)
	e.warm()
	b = e.wantPut(e.put(e.a, gbStated+`,"confirm_sessions_digest":"`+d1+`"`), http.StatusConflict, reasonDrivePlaceOldServer)
	if !slices.Equal(gbLabels(b), []string{gbOldLabel}) {
		t.Fatalf("the veto lists %v, want only the old server", gbLabels(b))
	}
	e.drop(old)
	e.warm()

	// (4a) A second session after the digest was issued changes the set.
	b = e.wantPut(e.put(e.a, gbStated), http.StatusConflict, reasonDrivePlaceUnknownSessions)
	if b.Digest != d1 {
		t.Fatalf("the same session gave digest %s, then %s", d1, b.Digest)
	}
	p2 := e.client("psql")
	e.tick()
	b = e.wantPut(e.put(e.a, gbStated+`,"confirm_sessions_digest":"`+d1+`"`), http.StatusConflict, reasonDrivePlaceSessionsChanged)
	d2 := b.Digest
	if len(b.Sessions) != 2 || d2 == "" || d2 == d1 || d2 != placeSuspectsDigest(b.Sessions) {
		t.Fatalf("the changed-set refusal = %+v, want both sessions and a new digest", b)
	}
	e.wantPut(e.put(e.a, gbStated+`,"confirm_sessions_digest":"`+d2+`"`), http.StatusOK, "")

	// (4b) A session that ends and one that starts under the same label is another backend: the digest changes.
	e.drop(p1)
	e.drop(p2)
	p3 := e.client("psql")
	e.warm()
	b = e.wantPut(e.put(e.a, gbStated+`,"confirm_sessions_digest":"`+d1+`"`), http.StatusConflict, reasonDrivePlaceSessionsChanged)
	if len(b.Sessions) != 1 || b.Digest == "" || b.Digest == d1 || b.Digest == d2 {
		t.Fatalf("after the backend changed the refusal = %+v, want one session and a digest unlike %s and %s", b, d1, d2)
	}

	// (5) A session of another login labelled psql is no suspect.
	e.drop(p3)
	gbOtherLogin(t, e, "psql")
	e.warm()
	w := e.put(e.a, gbStated)
	e.wantPut(w, http.StatusOK, "")
	if strings.Contains(w.Body.String(), "sessions_digest") {
		t.Fatalf("a write beside another login's session answered %s, want no digest", w.Body)
	}
	if last := e.auditRows(auditDrivePlaceWrite); len(last) == 0 || last[len(last)-1]["overridden_sessions"] != nil {
		t.Fatalf("the last write row = %v, want no overridden_sessions", last)
	}
}

// GP5: with a place stored, an older writer that comes back is recorded once a day, and blocks every place write.
func TestDrivePlaceFence_OlderWriterReturns_PG(t *testing.T) {
	e := gbNewEnv(t, gbOpts{})
	e.warm()
	e.wantPut(e.put(e.a, gbStated), http.StatusOK, "")
	seen := func() []map[string]any { return e.auditRows(auditDrivePlaceOldClientSeen) }

	c := e.client(gbOldLabel)
	e.tick()
	rows := seen()
	if len(rows) != 1 || rows[0]["application_name"] != gbOldLabel || rows[0]["incompatible"] != true {
		t.Fatalf("one sample beside the older writer wrote %v, want one row naming it, incompatible", rows)
	}
	e.drop(c)
	e.tick()
	c = e.client(gbOldLabel)
	e.tick()
	e.drop(c)
	c = e.client(gbOldLabel)
	e.tick()
	_ = c
	if n := len(seen()); n != 1 {
		t.Fatalf("%d rows after the writer reconnected twice the same day, want 1", n)
	}
	e.wantPut(e.putOn(e.srv, e.a, "team-b", gbStated), http.StatusConflict, reasonDrivePlaceOldServer)
	got, err := e.st.DriveRunnerPlaces(context.Background(), []uuid.UUID{e.a.ID})
	if err != nil || got[e.a.ID].RunsNamespace != "team-a" {
		t.Fatalf("the place after the refused move = %+v, %v, want it unmoved", got, err)
	}
}

// GP6: two servers of different releases judge every session alike, whatever their own release is.
func TestDrivePlaceFence_LaterReleasesJudgeAlike_PG(t *testing.T) {
	// Both servers' own labels are at or above the floor: each sees the other's sessions, and a label below it would
	// be an older server beside the later one.
	e := gbNewEnv(t, gbOpts{self: "wardynd/0.11.0-rc.9/gb-self"})
	later := e.second("wardynd/0.11.1/gb-self2")
	for _, label := range []string{"wardynd/0.11.0-rc.9/p1", "wardynd/0.11.0-rc.12/p2", "wardynd/0.11.1/p3", "wardynd-migrate/0.11.0-rc.6"} {
		e.client(label)
	}
	e.warm(e.srv, later)
	for name, srv := range map[string]*Server{"first": e.srv, "later": later} {
		if got, wait := srv.drivePlaceWindow().suspects(e.now); wait != 0 || len(got) != 0 {
			t.Fatalf("the %s server suspects %+v (wait %v) beside later releases and a tool, want none", name, got, wait)
		}
	}
	e.wantPut(e.putOn(e.srv, e.a, "team-a", gbStated), http.StatusOK, "")
	e.wantPut(e.putOn(later, e.a, "team-a", gbStated), http.StatusOK, "")

	e.client(gbOldLabel)
	e.warm(e.srv, later)
	first, waitFirst := e.srv.drivePlaceWindow().suspects(e.now)
	second, waitSecond := later.drivePlaceWindow().suspects(e.now)
	if waitFirst != 0 || waitSecond != 0 || len(first) != 1 || first[0].Label != gbOldLabel || !slices.Equal(first, second) {
		t.Fatalf("suspects: first server %+v (wait %v), later server %+v (wait %v), want the same one old session", first, waitFirst, second, waitSecond)
	}
	for _, srv := range []*Server{e.srv, later} {
		e.wantPut(e.putOn(srv, e.a, "team-a", gbStated), http.StatusConflict, reasonDrivePlaceOldServer)
	}
}

// GP7: every place write needs the statement, in every order of a concurrent removal of another drive's place.
func TestDrivePlaceFence_StatementOnEveryPut_PG(t *testing.T) {
	e := gbNewEnv(t, gbOpts{})
	e.warm()
	ctx := context.Background()
	reset := func() {
		t.Helper()
		if _, _, err := e.st.PutDriveRunnerPlace(ctx, types.DriveRunnerPlace{DriveID: e.a.ID, RunnerID: e.runner, RunsNamespace: "team-a"}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.st.DeleteDriveRunnerPlace(ctx, e.b.ID); err != nil {
			t.Fatal(err)
		}
	}
	round := func(order string, stated bool) {
		t.Helper()
		reset()
		extra := ""
		if stated {
			extra = gbStated
		}
		var put *httptest.ResponseRecorder
		switch order {
		case "delete first":
			e.del(e.a)
			put = e.put(e.b, extra)
		case "put first":
			put = e.put(e.b, extra)
			e.del(e.a)
		default:
			var wg sync.WaitGroup
			start := make(chan struct{})
			wg.Add(2)
			go func() { defer wg.Done(); <-start; e.del(e.a) }()
			go func() { defer wg.Done(); <-start; put = e.put(e.b, extra) }()
			close(start)
			wg.Wait()
		}
		if stated {
			e.wantPut(put, http.StatusOK, "")
			if !e.placed(e.b) {
				t.Fatalf("%s, with the statement: B has no place after a 200", order)
			}
			return
		}
		e.wantPut(put, http.StatusUnprocessableEntity, reasonDrivePlaceStatementRequired)
		if e.placed(e.b) {
			t.Fatalf("%s, without the statement: B has a place", order)
		}
	}
	for _, order := range []string{"delete first", "put first"} {
		round(order, false)
		round(order, true)
	}
	for i := 0; i < 16; i++ {
		round("concurrent", false)
		round("concurrent", true)
	}
	// B's place is written by a stated PUT only: one write row per stated round (A's place is set up in the store).
	if got, want := len(e.auditRows(auditDrivePlaceWrite)), 2+16; got != want {
		t.Fatalf("%d place write rows, want %d (one per write that carried the statement)", got, want)
	}
}
