// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// The egress_list_sources row: a warn naming each failing source with its class and since, a warn naming the
// sources whose token expires within seven days, a warn when the read fails, and no row while all are healthy.
func TestListSourcesCheck(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	since := now.Add(-time.Hour)
	soon, later := now.AddDate(0, 0, 6), now.AddDate(0, 0, 8)
	if _, ok := listSourcesCheck([]store.EgressListHealth{{Name: "ok", ExpiresOn: &later}}, nil, now); ok {
		t.Fatal("healthy sources gave a row")
	}
	chk, ok := listSourcesCheck([]store.EgressListHealth{{Name: "a", FailingSince: &since, LastError: "fetch_status"}, {Name: "b", ExpiresOn: &soon}}, nil, now)
	if !ok || chk.Status != "warn" || chk.Cause != causeListSourcesFailing || chk.Blocking ||
		!strings.Contains(chk.Detail, "1 list source(s) are failing. The last good list stays in force") ||
		!strings.Contains(chk.Detail, "`a` (fetch_status, since "+since.Format(time.RFC3339)+")") || !strings.Contains(chk.Detail, "`b`") ||
		!strings.Contains(chk.Fix, "GET /api/v1/governance/list-sources") || !strings.Contains(chk.Fix, "docs/operations/egress-list-sources.md") {
		t.Fatalf("failing and expiring = %+v", chk)
	}
	if chk, ok := listSourcesCheck([]store.EgressListHealth{{Name: "b", ExpiresOn: &soon}}, nil, now); !ok || chk.Cause != causeListSourcesExpiring {
		t.Fatalf("expiring = %+v, %v", chk, ok)
	}
	if chk, ok := listSourcesCheck(nil, errors.New("down"), now); !ok || chk.Status != "warn" || chk.Detail != "The list sources could not be checked." {
		t.Fatalf("unread = %+v, %v", chk, ok)
	}
}

type fleetListStore struct {
	fleetCapStore
	health []store.EgressListHealth
	err    error
}

func (f *fleetListStore) EgressListSourceHealth(context.Context) ([]store.EgressListHealth, error) {
	return f.health, f.err
}

// wardyn_egress_list_sources_failing comes from the fleet snapshot: the count of failing sources, and no sample
// (never 0) when the read fails.
func TestMetricsListSourcesFailingGauge(t *testing.T) {
	since := time.Now()
	cs := &fleetListStore{health: []store.EgressListHealth{{Name: "a", FailingSince: &since}, {Name: "b"}}}
	if body := scrapeBody(t, New(baseTestConfig(newHarness(t), cs))); !strings.Contains(body, "\nwardyn_egress_list_sources_failing 1\n") {
		t.Fatalf("gauge missing:\n%s", body)
	}
	cs = &fleetListStore{err: errors.New("down")}
	body := scrapeBody(t, New(baseTestConfig(newHarness(t), cs)))
	if strings.Contains(body, "wardyn_egress_list_sources_failing") || !strings.Contains(body, "wardyn_runs_active") {
		t.Fatalf("a failed read wrote the gauge, or lost the capacity families:\n%s", body)
	}
}
