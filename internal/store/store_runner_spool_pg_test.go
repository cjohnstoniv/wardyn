// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func spoolPGFixture(t *testing.T) (*pgxpool.Pool, store.PG, types.Runner, types.AgentRun, runnerspool.Record) {
	t.Helper()
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	rn, err := st.CreateRunner(ctx, newRunner("spool-owner"))
	if err != nil {
		t.Fatal(err)
	}
	rn, err = st.ClaimRunner(ctx, rn.ID, rn.Owner, rn.KeyFingerprint, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	run := newRun(types.RunRunning)
	run.CreatedBy = rn.Owner
	run.Placement = types.PlacementLocal
	run.RunnerID = &rn.ID
	run.EvidenceSource = types.RunEvidenceRunnerAsserted
	run, err = st.CreateRun(ctx, run)
	if err != nil {
		t.Fatal(err)
	}
	spool, err := runnerspool.Open(filepath.Join(t.TempDir(), "spool"), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer spool.Close()
	if err := spool.Append(ctx, egress.DecisionLog{Request: egress.Request{RunID: run.ID, Host: "allowed.test", Time: time.Now().Add(-100 * 365 * 24 * time.Hour).UTC().Truncate(time.Microsecond)}, Decision: egress.Allow, RuleSource: "policy:allowed"}); err != nil {
		t.Fatal(err)
	}
	rows, err := spool.After(ctx, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	return pool, st, rn, run, rows[0]
}
func prepareSpoolTest(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
	return ev, nil
}
func spoolCounts(t *testing.T, pool *pgxpool.Pool, runID uuid.UUID) (int, int) {
	t.Helper()
	var receipts, events int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM runner_spool_cursors WHERE run_id=$1`, runID).Scan(&receipts); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE run_id=$1 AND data->>'spooled'='true'`, runID).Scan(&events); err != nil {
		t.Fatal(err)
	}
	return receipts, events
}
func TestPG_RunnerSpoolAtomicRollbackAndConcurrentDedup(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	failure := errors.New("seal unavailable")
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, func(context.Context, types.AuditEvent) (types.AuditEvent, error) { return types.AuditEvent{}, failure }); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 0 {
		t.Fatalf("failed transaction advanced %d cursor/%d audit", c, a)
	}
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for range 12 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest)
			if err != nil {
				t.Error(err)
			}
			if ok {
				accepted.Add(1)
			}
		}()
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatalf("duplicate acceptance %d", accepted.Load())
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 1 {
		t.Fatalf("unexpected %d cursor/%d audit", c, a)
	}
}
func TestPG_RunnerSpoolKilledHistoryHasNoLifecycleEffects(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET state='KILLED',token_renewed_at=clock_timestamp()-interval '2 hours' WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	before, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
		t.Fatalf("historical killed replay: %v %v", ok, err)
	}
	after, err := st.GetRun(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := json.Marshal(before)
	b, _ := json.Marshal(after)
	if string(a) != string(b) {
		t.Fatalf("audit changed killed run:\nbefore%s\nafter%s", a, b)
	}
	var at time.Time
	var data []byte
	if err := pool.QueryRow(ctx, `SELECT time,data FROM audit_events WHERE run_id=$1 AND data->>'spooled'='true'`, run.ID).Scan(&at, &data); err != nil {
		t.Fatal(err)
	}
	if at.Before(time.Now().Add(-time.Minute)) || at.After(time.Now().Add(time.Minute)) {
		t.Fatalf("runner backdated arrival clock: %v", at)
	}
	var fields map[string]any
	if err := json.Unmarshal(data, &fields); err != nil {
		t.Fatal(err)
	}
	if fields["observed_at"] != row.Decision.Request.Time.Format(time.RFC3339Nano) || fields["evidence_source"] != "runner_asserted" {
		t.Fatalf("provenance lost: %s", data)
	}
	if _, err := pool.Exec(ctx, `UPDATE runners SET state='revoked',revoked_at=clock_timestamp() WHERE id=$1`, rn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
		t.Fatalf("revoked duplicate acknowledged: %v", err)
	}
}
func TestPG_RunnerSpoolOwnershipIdentityAndErasure(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	other, err := st.CreateRunner(ctx, newRunner(rn.Owner))
	if err != nil {
		t.Fatal(err)
	}
	other, err = st.ClaimRunner(ctx, other.ID, other.Owner, other.KeyFingerprint, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestRunnerDecision(ctx, other.ID, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
		t.Fatalf("foreign runner accepted: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE runners SET owner='other' WHERE id=$1`, rn.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
		t.Fatalf("foreign owner accepted: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE runners SET owner=$2 WHERE id=$1`, rn.ID, run.CreatedBy); err != nil {
		t.Fatal(err)
	}
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM runners WHERE id=$1`, rn.ID); err != nil {
		t.Fatal(err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 1 {
		t.Fatalf("runner erasure removed history or kept cursor: %d %d", c, a)
	}
	got, err := st.GetRun(ctx, run.ID)
	if err != nil || got.RunnerID != nil {
		t.Fatalf("run should survive runner erasure: %+v %v", got, err)
	}
}
func TestPG_RunnerSpoolReceiptSurvivesMissingAuditBody(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	// Isolated database only: remove the physical audit body to model retention
	// independently of the existing attested partition-drop tests. The receipt
	// must not rely on finding that body. Restore trigger mode before any replay.
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SET session_replication_role=replica`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `DELETE FROM audit_events WHERE run_id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, `SET session_replication_role=origin`); err != nil {
		t.Fatal(err)
	}
	conn.Release()
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || ok {
		t.Fatalf("retention replay duplicated audit: %v %v", ok, err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 0 {
		t.Fatalf("receipt/body counts %d %d", c, a)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM agent_runs WHERE id=$1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if c, _ := spoolCounts(t, pool, run.ID); c != 0 {
		t.Fatal("run erasure retained cursor")
	}
}

func rehashSpoolRow(t *testing.T, row runnerspool.Record) runnerspool.Record {
	t.Helper()
	row.Hash = ""
	b, err := json.Marshal(row)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(b)
	row.Hash = hex.EncodeToString(hash[:])
	return row
}
func TestPG_RunnerSpoolIdentityCursorAndOverflowCollisions(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*runnerspool.Record){
		func(r *runnerspool.Record) { r.Decision.Request.Host = "substituted.test" },
		func(r *runnerspool.Record) { r.SpoolID = uuid.New() },
		func(r *runnerspool.Record) { r.Seq = 3 },
	} {
		changed := row
		mutate(&changed)
		changed = rehashSpoolRow(t, changed)
		if _, err := st.IngestRunnerDecision(ctx, rn.ID, changed, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
			t.Fatalf("collision accepted: %+v %v", changed, err)
		}
	}
	overflow := row
	overflow.Seq = 0
	overflow.Count = 3
	overflow.DropEnd = 3
	overflow.Decision.Decision = egress.Deny
	overflow.Decision.RuleSource = "builtin:spool-full"
	overflow = rehashSpoolRow(t, overflow)
	for i := 0; i < 2; i++ {
		ok, err := st.IngestRunnerDecision(ctx, rn.ID, overflow, prepareSpoolTest)
		if err != nil || ok != (i == 0) {
			t.Fatalf("overflow dedup: %v %v", ok, err)
		}
	}
	changed := overflow
	changed.Count = 2
	changed = rehashSpoolRow(t, changed)
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, changed, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
		t.Fatalf("overflow collision accepted: %v", err)
	}
	row.Seq = 2
	row = rehashSpoolRow(t, row)
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
		t.Fatalf("sequential record refused: %v %v", ok, err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 3 {
		t.Fatalf("failed records changed receipt/history: %d %d", c, a)
	}
}
func TestPG_RunnerSpoolScanPairCommitsAtomically(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	row.Decision.Scan = &egress.ScanSummary{Action: "alert", Channel: "model", FindingsTotal: 101}
	row = rehashSpoolRow(t, row)
	calls := 0
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		calls++
		if calls == 2 {
			return ev, errors.New("second row sealing failed")
		}
		return ev, nil
	}); err == nil {
		t.Fatal("partial scan pair accepted")
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 0 {
		t.Fatalf("partial scan committed: %d %d", c, a)
	}
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 2 {
		t.Fatalf("scan pair missing: %d %d", c, a)
	}
	row.Seq = 2
	row.Decision.Scan.Action = "bypass"
	row = rehashSpoolRow(t, row)
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	var bypass, allows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER(WHERE action='llm.scan.bypass'),count(*) FILTER(WHERE action='egress.allow') FROM audit_events WHERE run_id=$1`, run.ID).Scan(&bypass, &allows); err != nil {
		t.Fatal(err)
	}
	if bypass != 1 || allows != 1 {
		t.Fatalf("bypass fabricated egress: %d %d", bypass, allows)
	}
}

// A spooled deny carries its refusal onto the audit row exactly as the live door writes it.
func TestPG_RunnerSpoolDenyCarriesTheRefusal(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	row.Decision.Decision = egress.Deny
	row.Decision.RuleSource = "builtin:dial-failed"
	row.Decision.Refusal = &egress.Refusal{By: egress.RefusedByOutside, Reason: "connection_reset"}
	row = rehashSpoolRow(t, row)
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	var by, reason string
	if err := pool.QueryRow(ctx, `SELECT data->>'by', data->>'refusal_reason' FROM audit_events WHERE run_id=$1 AND action='egress.deny'`, run.ID).Scan(&by, &reason); err != nil {
		t.Fatal(err)
	}
	if by != "outside" || reason != "connection_reset" {
		t.Fatalf("spooled deny data by=%q refusal_reason=%q", by, reason)
	}
}

// A spooled allow checked against a unit's candidate allowlist carries candidate_rev and candidate_verdict onto the
// audit row as the live door writes them (decisionEvents), and an allow with none carries neither key.
func TestPG_RunnerSpoolAllowCarriesTheCandidateVerdict(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	rev := egress.ListRevision([]string{"a.example"})
	row.Decision.Decision = egress.Allow
	row.Decision.RuleSource = egress.RuleSourcePolicyAllowed
	row.Decision.Candidate = &egress.CandidateVerdict{Rev: rev, Verdict: egress.CandidateWouldDeny}
	row = rehashSpoolRow(t, row)
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	row.Seq++
	row.Decision.Candidate = nil
	row = rehashSpoolRow(t, row)
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
		t.Fatal(err)
	}
	var checked, bare int
	if err := pool.QueryRow(ctx, `SELECT
		count(*) FILTER (WHERE data->>'candidate_rev' = $2 AND data->>'candidate_verdict' = 'would_deny'),
		count(*) FILTER (WHERE NOT data ? 'candidate_rev' AND NOT data ? 'candidate_verdict')
		FROM audit_events WHERE run_id = $1 AND action = 'egress.allow'`, run.ID, rev).Scan(&checked, &bare); err != nil {
		t.Fatal(err)
	}
	if checked != 1 || bare != 1 {
		t.Fatalf("spooled allows: %d carry the verdict and %d carry neither key, want 1 and 1", checked, bare)
	}
}

// A transient failure of the runners-row read is an error the replay survives, not a refusal: a refusal is
// acknowledged and moves the run's cursor past the record, which would lose the original decision for good.
// The fault is real: another transaction holds the runner row, so runnerSpoolRun's FOR SHARE meets lock_timeout.
func TestPG_RunnerSpoolTransientRunnerReadIsNotARefusal(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 400 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })

	// The holder has its own connection, so the ingest below takes no second one from a goroutine already
	// holding one.
	conn, err := pgx.Connect(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(ctx) //nolint:errcheck // test teardown
	holder, err := conn.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback(ctx) //nolint:errcheck // a second rollback after the release below is harmless
	if _, err := holder.Exec(ctx, `SELECT 1 FROM runners WHERE id=$1 FOR UPDATE`, rn.ID); err != nil {
		t.Fatal(err)
	}
	_, err = st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest)
	if err == nil || errors.Is(err, store.ErrRunnerSpoolRefused) || sqlStateOf(err) != "55P03" {
		t.Fatalf("a transient runner-row read failure must surface as itself, not a refusal: %v (sqlstate %q)", err, sqlStateOf(err))
	}
	var refusals int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action='runner.event.refuse' AND actor=$1`, "runner:"+rn.ID.String()).Scan(&refusals); err != nil {
		t.Fatal(err)
	}
	if c, a := spoolCounts(t, pool, run.ID); refusals != 0 || c != 0 || a != 0 {
		t.Fatalf("the failed attempt left %d refusal/%d cursor/%d audit", refusals, c, a)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
		t.Fatalf("retry ingested=%v: %v", ok, err)
	}
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || ok {
		t.Fatalf("second replay ingested=%v: %v", ok, err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 1 {
		t.Fatalf("the original decision was not ingested exactly once: %d cursor/%d audit", c, a)
	}

	// Controls: a missing, an unclaimed and a revoked runner stay permanent refusals.
	unclaimed, err := st.CreateRunner(ctx, newRunner(rn.Owner))
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := st.CreateRunner(ctx, newRunner(rn.Owner))
	if err != nil {
		t.Fatal(err)
	}
	if revoked, err = st.ClaimRunner(ctx, revoked.ID, revoked.Owner, revoked.KeyFingerprint, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RevokeRunner(ctx, revoked.ID, time.Now(), "security-admin", ""); err != nil {
		t.Fatal(err)
	}
	for name, id := range map[string]uuid.UUID{"unknown": uuid.New(), "unclaimed": unclaimed.ID, "revoked": revoked.ID} {
		if _, err := st.IngestRunnerDecision(ctx, id, row, prepareSpoolTest); !errors.Is(err, store.ErrRunnerSpoolRefused) {
			t.Fatalf("%s runner not refused: %v", name, err)
		}
	}
}

// The prepare callback runs before the audit chain lock is taken: a second connection can still take the lock
// inside every call.
func TestPG_RunnerSpoolPreparesEveryEventBeforeTheChainLock(t *testing.T) {
	pool, st, rn, _, row := spoolPGFixture(t)
	ctx := context.Background()
	// A scan pair is two audit rows: the second prepare runs after the first insert unless every event is prepared first.
	row.Decision.Scan = &egress.ScanSummary{Action: "alert", Channel: "model", FindingsTotal: 101}
	row = rehashSpoolRow(t, row)
	// The probe is on a pool of its own: the ingest holds a connection from pool on this goroutine
	// (WARDYN_TEST_POOL_GUARD).
	prober, err := pgxpool.New(ctx, pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	defer prober.Close()
	var calls, free atomic.Int32
	prepare := func(ctx context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		calls.Add(1)
		conn, err := prober.Acquire(ctx)
		if err != nil {
			return ev, err
		}
		defer conn.Release()
		tx, err := conn.Begin(ctx)
		if err != nil {
			return ev, err
		}
		defer tx.Rollback(ctx) //nolint:errcheck // best-effort
		var got bool
		if err := tx.QueryRow(ctx, `SELECT pg_try_advisory_xact_lock($1)`, db.AuditChainLockKey).Scan(&got); err != nil {
			return ev, err
		}
		if got {
			free.Add(1)
		}
		return ev, nil
	}
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepare); err != nil || !ok {
		t.Fatalf("IngestRunnerDecision: %v %v", ok, err)
	}
	if calls.Load() != 2 || free.Load() != 2 {
		t.Fatalf("the chain lock was free in %d of %d prepare calls, want 2 of 2", free.Load(), calls.Load())
	}
}

// A prepare that fails writes nothing: no audit row, and the cursor and the receipt stay where they were.
func TestPG_RunnerSpoolAPrepareFailureWritesNothing(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	ctx := context.Background()
	failure := errors.New("seal unavailable")
	if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, func(context.Context, types.AuditEvent) (types.AuditEvent, error) { return types.AuditEvent{}, failure }); !errors.Is(err, failure) {
		t.Fatalf("IngestRunnerDecision = %v, want the prepare failure", err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 0 {
		t.Fatalf("a failed prepare left %d cursor and %d audit rows", c, a)
	}
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
		t.Fatalf("the row was not accepted on its retry: %v %v", ok, err)
	}
}

// A macOS VM run's spooled refusal of one of Apple's service hosts (deploy/macos-guest/boot-hosts.json and system-service-hosts.json) carries
// dest_category as the live door writes it (decisionEvents), and so does a vmnet relay drop that refuses a flow to a
// listed name for what it is. The tag is by destination and refusal class even for a covered name: an explicit deny
// of a listed host the operator also allows (policy:denied) and a default-deny on a port the allow does not cover
// are tagged. A vmnet drop naming only an address, an SNI mismatch on a listed name and a host off the list carry
// none, and neither does any refusal of a run of another kind.
func TestPG_RunnerSpoolMacOSRefusalCarriesTheDestCategory(t *testing.T) {
	for _, macOS := range []bool{true, false} {
		pool, st, rn, run, row := spoolPGFixture(t)
		ctx := context.Background()
		if macOS {
			if _, err := pool.Exec(ctx, `UPDATE agent_runs SET machine_kind = $2 WHERE id = $1`, run.ID, string(types.MachineMacOSVM)); err != nil {
				t.Fatal(err)
			}
		}
		cases := []struct {
			host, rule string
			port       int
			tagged     bool
		}{
			{"gdmf.apple.com", egress.RuleSourcePolicyDenied, 443, true}, // allow plus explicit deny of the same name
			{"gdmf.apple.com", egress.RuleSourceDefaultDeny, 8443, true}, // a port the allow "gdmf.apple.com:443" misses
			{"mesu.apple.com", egress.RuleSourceDefaultDeny, 443, true},
			{"bag.itunes.apple.com", egress.RuleSourceDefaultDeny, 443, true}, // system-service-hosts.json, tag only
			{"gspe35-ssl.ls.apple.com", egress.RuleSourceDefaultDeny, 443, true},
			{"developer.apple.com", egress.RuleSourceDefaultDeny, 443, false},
			{"gdmf.apple.com", "vmnet:first-flight-timeout", 443, true},
			{"gdmf.apple.com", "vmnet:sni-mismatch", 443, false},
			{"17.253.144.10", "vmnet:udp", 443, false},
			{"example.com", egress.RuleSourceDefaultDeny, 443, false},
		}
		for i, c := range cases {
			if i > 0 {
				row.Seq++
			}
			row.Decision.Decision, row.Decision.RuleSource = egress.Deny, c.rule
			row.Decision.Request.Host, row.Decision.Request.Port = c.host, c.port
			row = rehashSpoolRow(t, row)
			if _, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil {
				t.Fatalf("macOS %v, row %d: %v", macOS, i, err)
			}
		}
		rows, err := pool.Query(ctx, `SELECT COALESCE(data->>'dest_category', '') FROM audit_events
			WHERE run_id = $1 AND action = 'egress.deny' ORDER BY seq`, run.ID)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for rows.Next() {
			var c string
			if err := rows.Scan(&c); err != nil {
				t.Fatal(err)
			}
			got = append(got, c)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		if len(got) != len(cases) {
			t.Fatalf("macOS %v: %d deny rows, want %d", macOS, len(got), len(cases))
		}
		for i, c := range cases {
			want := ""
			if macOS && c.tagged {
				want = egress.DestCategoryAppleSystemService
			}
			if got[i] != want {
				t.Errorf("macOS %v, %q:%d (%s): dest_category %q, want %q", macOS, c.host, c.port, c.rule, got[i], want)
			}
		}
	}
}

// A replay that spent half its bound waiting for an append slot has the other half for the chain lock, not a full
// bound again: with the slots taken for half the bound and the chain lock held throughout, it fails within the bound.
func TestPG_RunnerSpoolSlotWaitAndChainLockWaitShareOneBound(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 2 * time.Second
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })
	ctx := context.Background()

	releaseChain := holdChainLock(t, pool.Config().ConnString())
	defer releaseChain()
	releaseSlots := store.HoldAuditAppendSlots(pool)
	var freed sync.Once
	free := func() { freed.Do(releaseSlots) }
	defer free()
	time.AfterFunc(db.AuditChainLockTimeout/2, free)

	start := time.Now()
	_, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest)
	took := time.Since(start)
	if errors.Is(err, store.ErrAuditAppendBusy) || !isLockRefusal(err) {
		t.Fatalf("replay with the chain lock held: err %v, want a lock wait failure", err)
	}
	// A full bound for the lock after the half spent on the slot would end at 1.5 bounds.
	if limit := db.AuditChainLockTimeout + 500*time.Millisecond; took > limit {
		t.Fatalf("replay took %s, over the %s bound plus 500ms: the lock wait was not shortened by the slot wait", took, db.AuditChainLockTimeout)
	}
	// The lock had the rest of the bound, not a moment of it.
	if took < db.AuditChainLockTimeout-100*time.Millisecond {
		t.Fatalf("replay failed after %s, short of the %s bound", took, db.AuditChainLockTimeout)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 0 {
		t.Fatalf("a failed replay advanced %d cursor/%d audit", c, a)
	}
}

// A runner's replay waits for an append slot as every request-path append does: with every slot taken it answers
// ErrAuditAppendBusy within the chain lock's bound and writes nothing, and the same record lands once a slot is free.
func TestPG_RunnerSpoolWaitsForAnAppendSlot(t *testing.T) {
	pool, st, rn, run, row := spoolPGFixture(t)
	restore := db.AuditChainLockTimeout
	db.AuditChainLockTimeout = 300 * time.Millisecond
	t.Cleanup(func() { db.AuditChainLockTimeout = restore })
	ctx := context.Background()

	release := store.HoldAuditAppendSlots(pool)
	start := time.Now()
	_, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest)
	took := time.Since(start)
	release()
	if !errors.Is(err, store.ErrAuditAppendBusy) {
		t.Fatalf("replay with every slot taken: err %v, want ErrAuditAppendBusy", err)
	}
	if took > db.AuditChainLockTimeout+500*time.Millisecond {
		t.Fatalf("replay with every slot taken took %s, over the %s bound plus 500ms", took, db.AuditChainLockTimeout)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 0 || a != 0 {
		t.Fatalf("a busy replay advanced %d cursor/%d audit", c, a)
	}
	if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
		t.Fatalf("replay after the slots were freed: first %v err %v", ok, err)
	}
	if c, a := spoolCounts(t, pool, run.ID); c != 1 || a != 1 {
		t.Fatalf("after the replay: %d cursor/%d audit, want 1/1", c, a)
	}
}
