// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestMetricsAdminGatedAndCounts covers the scrape surface: it must NOT be
// anonymous (the public API fails closed without a credential, so an open
// /metrics would contradict that posture), and a decision at the service
// chokepoint must land in the exposition.
func TestMetricsAdminGatedAndCounts(t *testing.T) {
	h := newHarness(t)

	if w := do(t, h.srv, http.MethodGet, "/metrics", "", ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous /metrics = %d, want 401", w.Code)
	}

	ap, _ := h.approvals.Request(context.Background(), types.ApprovalRequest{
		RunID: uuid.New(), Kind: types.ApprovalEgressDomain, RequestedScope: json.RawMessage(`{"host":"x"}`),
	})
	if w := do(t, h.srv, http.MethodPost, "/api/v1/approvals/"+ap.ID.String()+"/deny", adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("deny approval = %d, want 200; body=%s", w.Code, w.Body.String())
	}

	w := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		`wardyn_approval_decisions_total{decision="denied"} 1`,
		"# TYPE wardyn_egress_denies_total counter",
		"wardyn_credential_mints_total 0",
		"wardyn_sandbox_launch_seconds_count 0",
		// No Store and no spool configured: nothing to be down, nothing backed up.
		"wardyn_store_up 1",
		"wardyn_audit_spool_lines 0",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics body missing %q:\n%s", want, body)
		}
	}
}

// TestMetricsHealthGaugesSeeAnOutage covers what the two gauges exist for. Every
// counter above only moves on a SUCCESS path, so a control plane whose Postgres
// has gone away looks exactly like an idle one on a scrape. wardyn_store_up says
// which, and wardyn_audit_spool_lines says how much audit history is stranded on
// local disk waiting to drain back — the C1 fallback working, and visible.
func TestMetricsHealthGaugesSeeAnOutage(t *testing.T) {
	spoolPath := filepath.Join(t.TempDir(), "audit-spool.jsonl")
	spool, err := NewAuditSpool(spoolPath)
	if err != nil {
		t.Fatalf("NewAuditSpool: %v", err)
	}
	for i := 0; i < 2; i++ {
		if err := spool.Append(types.AuditEvent{ID: uuid.New()}); err != nil {
			t.Fatalf("Append: %v", err)
		}
	}
	size := spoolFileSize(spoolPath)
	if size == 0 {
		t.Fatal("two appended events left an empty spool file")
	}

	h := newHarness(t)
	cfg := baseTestConfig(h, &pingStore{err: errors.New("dial tcp: connection refused")})
	cfg.AuditSpool = spool
	srv := New(cfg)

	w := do(t, srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200 (a dead store must not take the scrape surface with it)", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE wardyn_store_up gauge",
		"wardyn_store_up 0",
		"# TYPE wardyn_audit_spool_lines gauge",
		"wardyn_audit_spool_lines 2",
		"# TYPE wardyn_audit_spool_bytes gauge",
		fmt.Sprintf("wardyn_audit_spool_bytes %d", size),
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics body missing %q:\n%s", want, body)
		}
	}
}

// TestMetricsSinkDrops covers the D2 wiring: when AuditSinkDrops is set (the
// cmd/wardynd audit Fanout), /metrics exposes wardyn_audit_sink_drops_total per
// sink, so a SIEM sink silently shedding events is visible on the scrape surface.
// Nil AuditSinkDrops (no SIEM configured) omits the series — asserted by the
// suites above, whose bodies never carry it.
func TestMetricsSinkDrops(t *testing.T) {
	h := newHarness(t)
	cfg := baseTestConfig(h, nil)
	cfg.AuditSinkDrops = func() map[string]int64 {
		return map[string]int64{"webhook": 7, "syslog": 0}
	}
	srv := New(cfg)

	w := do(t, srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE wardyn_audit_sink_drops_total counter",
		`wardyn_audit_sink_drops_total{sink="webhook"} 7`,
		`wardyn_audit_sink_drops_total{sink="syslog"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics body missing %q:\n%s", want, body)
		}
	}
}

// TestMetricsOTLPPushFailures: the push-failure counter is absent with the OTLP metrics push off
// (nil callback) and carries the callback's count with it on.
func TestMetricsOTLPPushFailures(t *testing.T) {
	h := newHarness(t)
	w := do(t, New(baseTestConfig(h, nil)), http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	if strings.Contains(w.Body.String(), "wardyn_otlp_metrics_push_failures_total") {
		t.Errorf("/metrics carries the push-failure counter with the push off:\n%s", w.Body)
	}
	cfg := baseTestConfig(h, nil)
	cfg.OTLPMetricsPushFailures = func() int64 { return 3 }
	w = do(t, New(cfg), http.MethodGet, "/metrics", adminToken, "")
	for _, want := range []string{
		"# TYPE wardyn_otlp_metrics_push_failures_total counter\n",
		"\nwardyn_otlp_metrics_push_failures_total 3\n",
	} {
		if !strings.Contains(w.Body.String(), want) {
			t.Errorf("/metrics body missing %q:\n%s", want, w.Body)
		}
	}
}

// TestMetricsAuditDelivery covers the acknowledged-delivery series (#1513):
// a nil AuditDelivery (the mode off) emits nothing, and a destination's
// checkpoint status becomes lag, age, last-ack, halted and resets series.
func TestMetricsAuditDelivery(t *testing.T) {
	h := newHarness(t)

	srv := New(baseTestConfig(h, nil))
	w := do(t, srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	if body := w.Body.String(); strings.Contains(body, "wardyn_audit_delivery_") {
		t.Errorf("/metrics carries delivery series with the mode off:\n%s", body)
	}

	oldest := time.Now().Add(-90 * time.Second)
	cfg := baseTestConfig(h, nil)
	cfg.AuditDelivery = func(context.Context) ([]store.AuditDeliveryStatus, error) {
		return []store.AuditDeliveryStatus{{
			Destination: "webhook", HeadSeq: 10, AckedSeq: 7, Resets: 2, Halted: true,
			OldestUndelivered: &oldest,
		}}, nil
	}
	w = do(t, New(cfg), http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{
		"# TYPE wardyn_audit_delivery_lag gauge",
		"# TYPE wardyn_audit_delivery_resets_total counter",
		`wardyn_audit_delivery_lag{destination="webhook"} 3`,
		`wardyn_audit_delivery_halted{destination="webhook"} 1`,
		`wardyn_audit_delivery_resets_total{destination="webhook"} 2`,
		`wardyn_audit_delivery_last_ack_timestamp_seconds{destination="webhook"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics body missing %q:\n%s", want, body)
		}
	}
	var age float64
	for _, line := range strings.Split(body, "\n") {
		if v, ok := strings.CutPrefix(line, `wardyn_audit_delivery_oldest_undelivered_age_seconds{destination="webhook"} `); ok {
			age, _ = strconv.ParseFloat(v, 64)
		}
	}
	if age < 90 {
		t.Errorf("oldest undelivered age = %v, want at least 90", age)
	}
}

// the auth lane's silent failures (group B)

// TestAuthFailedSuppressionIsCounted is the whole point of the rate limiter
// being safe to have. auditAuthFailed caps auth.fail audit rows at ~1/sec
// with a small burst, so past that burst the audit trail STOPS describing the
// volume it is bounding — a credential-stuffing run and a handful of typos
// leave the same handful of rows, and the attack reads QUIETER the harder it is
// pushed. The suppressed emits therefore have to be countable, not merely
// dropped: a flat auth.fail row count with this series climbing is the
// signal, and it is a series so it can be alerted on rather than grepped for.
//
// Counterfactual: `return` without the increment in auditAuthFailed and the
// suppressed count stays 0 while 200 failures produce ~5 audit rows — the
// 195-event blind spot this pins.
func TestAuthFailedSuppressionIsCounted(t *testing.T) {
	h := newHarness(t)

	// The clock does not advance, so the bucket never refills: exactly
	// authFailedBurst emits are admitted and every further one is dropped.
	// Each attempt comes from its own address, so every one is the wrong
	// token's 401 and none meets the admin-token limiter's per-address burst.
	const attempts = 200
	for i := 0; i < attempts; i++ {
		peer := fmt.Sprintf("10.1.%d.%d:4000", i/256, i%256)
		if w := doFrom(t, h.srv, peer, http.MethodGet, "/api/v1/runs", "wrong-token", ""); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d = %d, want 401", i, w.Code)
		}
	}

	rows := 0
	for _, ev := range h.audit.events {
		if ev.Action == "auth.fail" {
			rows++
		}
	}
	if rows == 0 || rows >= attempts {
		t.Fatalf("auth.fail rows = %d of %d attempts; the fixture must actually exercise SUPPRESSION "+
			"(some admitted, most dropped) or this test proves nothing", rows, attempts)
	}

	w := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "# TYPE wardyn_auth_failed_suppressed_total counter") {
		t.Errorf("/metrics carries no wardyn_auth_failed_suppressed_total series:\n%s", body)
	}
	// Every attempt is either an audit row or a counted suppression. A drop that
	// is neither is exactly the blind spot.
	wantSuppressed := attempts - rows
	if !strings.Contains(body, fmt.Sprintf("wardyn_auth_failed_suppressed_total %d", wantSuppressed)) {
		t.Errorf("want wardyn_auth_failed_suppressed_total %d (%d attempts - %d audited rows); body:\n%s",
			wantSuppressed, attempts, rows, body)
	}
}

// TestAPITokenStoreErrorIsCounted covers the other half: a failure that 500s an
// entire authentication lane while leaving no audit row (there is no
// authenticated principal to attribute one to), no log line from writeError, and
// — the part worth leading with — wardyn_store_up still scraping 1.
//
// That gauge is not lying. It answers a PING, and a pool that pings can still
// fail an individual query: one table denying a read, one statement timing out.
// A health signal that stays green through an outage it appears to cover argues
// AGAINST the operator's own evidence, so the fix is to say what the gauge
// asserts and give the lane its own series.
//
// Counterfactual: drop the authStoreErrorInc call and this lane 500s with every
// metric flat and wardyn_store_up green — observable only from the client side.
func TestAPITokenStoreErrorIsCounted(t *testing.T) {
	h := newHarness(t)
	boom := errors.New("pg: permission denied for table api_tokens")
	h.srv.cfg.Store = &apiTokenErrStore{err: boom}

	w := do(t, h.srv, http.MethodGet, "/api/v1/runs", "wdn_deadbeefdeadbeefdeadbeefdeadbeef", "")
	// 503 (was 500): the STATUS word changed, the fail-closed
	// behaviour this test pins did not. The token may be perfectly good; this
	// deployment simply cannot decide, which is retry-later and not the client's
	// fault — and it is the same answer the SSO lane now gives the same cause.
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("token lookup failure = %d, want 503; body=%s", w.Code, w.Body.String())
	}

	m := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "")
	body := m.Body.String()
	if !strings.Contains(body, "wardyn_auth_store_errors_total 1") {
		t.Errorf("want wardyn_auth_store_errors_total 1 after a lookup failure; body:\n%s", body)
	}
	// The gauge's own claim, now stated rather than implied: it pings.
	if !strings.Contains(body, "wardyn_store_up") {
		t.Fatalf("/metrics lost wardyn_store_up:\n%s", body)
	}
	if !strings.Contains(body, "Reachability only") {
		t.Errorf("wardyn_store_up's HELP does not say what it actually asserts — an operator reading it as " +
			"'the store works' is why this failure looked invisible")
	}
}

// apiTokenErrStore fails ONLY the api-token lookup, which is the shape that
// makes the point: the pool is fine, the ping passes, one query does not.
type apiTokenErrStore struct {
	unsupportedRunStore
	err error
}

func (s *apiTokenErrStore) GetAPITokenByRaw(context.Context, string) (types.APIToken, error) {
	return types.APIToken{}, s.err
}
func (s *apiTokenErrStore) Ping(context.Context) error { return nil }

// …and the scrape's OTHER read answers too, for the same reason the ping does:
// this double is scraped, and the sensor heartbeat is read immediately after
// wardyn_store_up. ErrNotFound is the no-sensor deployment (#323).
func (s *apiTokenErrStore) LatestOrganisationAuditEvent(context.Context, string, types.ActorType, string) (types.AuditEvent, error) {
	return types.AuditEvent{}, store.ErrNotFound
}

// scrapePanicStore answers everything the /metrics route needs to REACH the
// handler and then panics at the first live store read the exposition makes. It
// is the reintroduction fixture for #323: the nil-embedded-interface double that
// dereferences a nil store.Store panics in exactly this position.
type scrapePanicStore struct{ noGovernanceStore }

func (scrapePanicStore) Ping(context.Context) error {
	panic("store read from a scrape")
}

// TestMetricsScrapeIsAllOrNothing pins that a panic on the scrape path cannot
// hide: a panic past the counter block must not leave a committed 200 whose body
// stops mid-file, recovered into a 500 that can no longer be written. `go test`
// would still exit 0, every other /metrics assertion would still match (they
// read series the truncated prefix still carries), and the only trace would be a
// recovered stack in `-v` output nobody reads.
//
// So the assertion is not "wardyn_store_up is present" — that holds for a
// truncated body too. It is that a half-built exposition never reaches the wire
// at all: an operator gets a failed scrape, which `up` shows, instead of a
// healthy one that has quietly shed half its series.
func TestMetricsScrapeIsAllOrNothing(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, scrapePanicStore{}))

	// The panic below is this test's fixture, so this one call site inverts
	// panicFails' check (#338) instead of carrying it.
	w := doVia(t, panicIsTheFixture, srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("a scrape that panicked half-way = %d, want 500. A 200 here is the defect: Prometheus records "+
			"the truncated body as the whole truth and `up` stays 1, so nothing anywhere reports the failure",
			w.Code)
	}
	if body := w.Body.String(); strings.Contains(body, "wardyn_runs_total") {
		t.Errorf("the failed scrape still shipped the counter block it had already built:\n%s\n"+
			"Half an exposition is not a smaller exposition — it is a set of series that read as DELETED.", body)
	}

	// THE CONTROL: the ordinary double — the one TestPreviewUnmountableDrive-
	// CountsNoRefusal scrapes — answers both live reads and its scrape arrives
	// whole, health gauges and all. Take Ping off noGovernanceStore and this
	// half goes 500 while the half above goes green.
	ok := New(baseTestConfig(h, noGovernanceStore{}))
	c := do(t, ok, http.MethodGet, "/metrics", adminToken, "")
	if c.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200: %s", c.Code, c.Body.String())
	}
	if body := c.Body.String(); !strings.Contains(body, "wardyn_store_up 1") ||
		!strings.Contains(body, "wardyn_audit_spool_lines") {
		t.Errorf("the scrape stopped before the health gauges, which is the truncation this test exists for:\n%s", body)
	}
}
