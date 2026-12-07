// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestClassCanaryCheck_OneRowPerClassFromItsWorstPlace(t *testing.T) {
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	enforced := runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: at}
	if _, ok := classCanaryCheck(types.CC3, nil); ok {
		t.Fatal("a row with no place")
	}
	for _, tc := range []struct {
		name       string
		places     []classCanaryPlace
		status     string
		wantDetail []string
		notDetail  string
	}{
		{"enforced everywhere", []classCanaryPlace{{thisCluster, enforced}, {"runner r1", enforced}}, "ok",
			[]string{"Enforcing", "CC3 nodes", "2026-12-07 10:00 UTC"}, "Where"},
		{"withdrawn on one runner", []classCanaryPlace{{thisCluster, enforced}, {"runner r1", runner.NetPolCheck{Verdict: runner.NetPolRefused, At: at}}}, "fail",
			[]string{"Withdrawn", "CC3 is not offered", "Other classes keep starting", "Where: runner r1."}, thisCluster},
		{"not proven", []classCanaryPlace{{thisCluster, runner.NetPolCheck{Verdict: runner.NetPolNotProven, At: at}}}, "fail",
			[]string{"Withdrawn", "not_proven"}, ""},
		{"unenforced under the override", []classCanaryPlace{{thisCluster, runner.NetPolCheck{Verdict: runner.NetPolUnenforced, At: at}}}, "fail",
			[]string{"WARDYN_K8S_ALLOW_UNENFORCED_NETPOL=1", "unconfined"}, ""},
		{"acknowledged", []classCanaryPlace{{thisCluster, runner.NetPolCheck{Verdict: runner.NetPolAcknowledged, At: at}}}, "warn",
			[]string{"Acknowledged, not proven"}, ""},
		{"first check pending beside proof", []classCanaryPlace{{thisCluster, enforced}, {"runner r1", runner.NetPolCheck{}}}, "warn",
			[]string{"Not checked yet", "Where: runner r1."}, thisCluster},
		{"a failure outranks a pending check", []classCanaryPlace{{thisCluster, runner.NetPolCheck{}}, {"runner r1", runner.NetPolCheck{Verdict: runner.NetPolRefused, At: at}}}, "fail",
			[]string{"Withdrawn", "Where: runner r1."}, thisCluster},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := classCanaryCheck(types.CC3, tc.places)
			if !ok {
				t.Fatal("no row")
			}
			if chk.ID != "k8s_class_egress_containment:CC3" || chk.Status != tc.status || chk.Blocking {
				t.Errorf("row = %s %s blocking=%v, want k8s_class_egress_containment:CC3 %s, never blocking", chk.ID, chk.Status, chk.Blocking, tc.status)
			}
			for _, want := range tc.wantDetail {
				if !strings.Contains(chk.Detail, want) {
					t.Errorf("Detail %q lacks %q", chk.Detail, want)
				}
			}
			if tc.notDetail != "" && strings.Contains(chk.Detail, tc.notDetail) {
				t.Errorf("Detail %q names %q", chk.Detail, tc.notDetail)
			}
			assertSetupCheckBlocking(t, chk)
		})
	}
}

func TestClassWithdrawnNote_NamesTheClassAndTheCanary(t *testing.T) {
	at := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	checks := []runner.ClassNetPolCheck{
		{Class: types.CC2, NetPolCheck: runner.NetPolCheck{Verdict: runner.NetPolEnforced, At: at}},
		{Class: types.CC3, NetPolCheck: runner.NetPolCheck{Verdict: runner.NetPolNotProven, At: at}},
	}
	got := classWithdrawnNote(checks, types.CC3)
	for _, want := range []string{"CC3 is withdrawn", "canary on its own nodes", "not_proven", "2026-12-07T10:00:00Z", "other classes keep starting"} {
		if !strings.Contains(got, want) {
			t.Errorf("note %q lacks %q", got, want)
		}
	}
	if got := classWithdrawnNote(checks, types.CC2); got != "" {
		t.Errorf("an enforced class's note = %q, want none", got)
	}
	if got := classWithdrawnNote(nil, types.CC3); got != "" {
		t.Errorf("an older runner's note = %q, want none", got)
	}
}
