// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// pingNodeSensors is nodeSensorStore with the Ping /metrics makes for wardyn_store_up.
type pingNodeSensors struct{ *nodeSensorStore }

func (pingNodeSensors) Ping(context.Context) error { return nil }

// groundtruthScrape is what the ground-truth writer puts on /metrics for st at now.
func groundtruthScrape(t *testing.T, h *harness, st *nodeSensorStore, now time.Time) string {
	t.Helper()
	srv := nodeSensorServer(h, st, now)
	var m strings.Builder
	srv.writeEbpfGroundtruthCounters(context.Background(), &m)
	return m.String()
}

func wantLines(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w+"\n") {
			t.Errorf("scrape lacks %q:\n%s", w, body)
		}
	}
}

func wantNoLines(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Errorf("scrape has %q:\n%s", b, body)
		}
	}
}

// Every counter is one series per listed node, and the _live gauge sums only the nodes that beat in the last
// 24 hours. A node past 24 hours keeps its counter series, unchanged, while it leaves the gauge; a node past 7
// days leaves the scrape. The counter a node reports never falls while it is listed, so rate() holds.
func TestGroundtruthCounters_OneSeriesPerNodeAndALiveGauge(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	kinds := func(exec, connect uint64) map[string]uint64 {
		return map[string]uint64{groundtruth.ActionProcessExec: exec, groundtruth.ActionNetworkConnect: connect}
	}
	st := &nodeSensorStore{sensors: []store.GroundtruthSensor{
		{Node: "node-b", LastBeat: now.Add(-time.Minute), ObservedTotal: 50, DroppedTotal: 3, DroppedUnmapped: 2, ObservedByKind: kinds(30, 20)},
		{Node: "node-a", LastBeat: now.Add(-time.Minute), ObservedTotal: 100, DroppedTotal: 1, DroppedUnmapped: 1, ObservedByKind: kinds(60, 40)},
	}}

	first := groundtruthScrape(t, h, st, now)
	wantLines(t, first,
		`wardyn_groundtruth_observed_total{node="node-a"} 100`,
		`wardyn_groundtruth_observed_total{node="node-b"} 50`,
		`wardyn_groundtruth_dropped_total{node="node-b"} 3`,
		`wardyn_groundtruth_dropped_unmapped_total{node="node-a"} 1`,
		`wardyn_groundtruth_observed_by_kind_total{node="node-a",kind="`+groundtruth.ActionProcessExec+`"} 60`,
		`wardyn_groundtruth_observed_live 150`,
		`wardyn_groundtruth_dropped_live 4`,
		`wardyn_groundtruth_dropped_unmapped_live 3`,
		`wardyn_groundtruth_observed_by_kind_live{kind="`+groundtruth.ActionProcessExec+`"} 90`,
		`wardyn_groundtruth_observed_by_kind_live{kind="`+groundtruth.ActionNetworkConnect+`"} 60`,
		"# TYPE wardyn_groundtruth_observed_total counter",
		"# TYPE wardyn_groundtruth_observed_live gauge",
	)
	// No counter sample is written without its node label, so a rate() reads one series per node.
	wantNoLines(t, first, "\nwardyn_groundtruth_observed_total ", "\nwardyn_groundtruth_observed_by_kind_total{kind")

	// node-b is silent for 25 hours: gone from the live sum, still listed, counter unchanged.
	st.sensors[0].LastBeat = now.Add(-25 * time.Hour)
	second := groundtruthScrape(t, h, st, now)
	wantLines(t, second,
		`wardyn_groundtruth_observed_total{node="node-a"} 100`,
		`wardyn_groundtruth_observed_total{node="node-b"} 50`,
		`wardyn_groundtruth_observed_live 100`,
		`wardyn_groundtruth_dropped_live 1`,
		`wardyn_groundtruth_observed_by_kind_live{kind="`+groundtruth.ActionProcessExec+`"} 60`,
	)

	// Past the 7-day listing window the node is not read, so it leaves the counters too.
	st.sensors[0].LastBeat = now.Add(-8 * 24 * time.Hour)
	third := groundtruthScrape(t, h, st, now)
	wantLines(t, third, `wardyn_groundtruth_observed_total{node="node-a"} 100`, `wardyn_groundtruth_observed_live 100`)
	wantNoLines(t, third, `node="node-b"`)
}

// With every node past 24 hours the counters stay and the gauges read 0, rather than the families vanishing.
func TestGroundtruthCounters_LiveGaugeIsZeroWhenNoNodeIsLive(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	st := &nodeSensorStore{sensors: []store.GroundtruthSensor{
		{Node: "node-a", LastBeat: now.Add(-30 * time.Hour), ObservedTotal: 100},
	}}
	body := groundtruthScrape(t, h, st, now)
	wantLines(t, body, `wardyn_groundtruth_observed_total{node="node-a"} 100`, `wardyn_groundtruth_observed_live 0`)
}

// A node name is sensor-supplied text: a backslash, a quote and a newline are escaped the way the Prometheus text
// format reads them, so one odd name cannot fail the whole scrape.
func TestGroundtruthCounters_NodeLabelIsEscaped(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	st := &nodeSensorStore{sensors: []store.GroundtruthSensor{
		{Node: "a\"b\\c\nd", LastBeat: now, ObservedTotal: 7},
	}}
	body := groundtruthScrape(t, h, st, now)
	wantLines(t, body, `wardyn_groundtruth_observed_total{node="a\"b\\c\nd"} 7`)
	for _, line := range strings.Split(strings.TrimSpace(body), "\n") {
		if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "wardyn_groundtruth_") {
			t.Errorf("line %q is not a sample or a comment: the node name broke a line", line)
		}
	}
}

// A scrape that cannot read the nodes shows a gap, never a smaller number from the newest beat alone.
func TestGroundtruthCounters_UnreadableNodesWriteNothing(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	st := &nodeSensorStore{listErr: context.DeadlineExceeded, sensors: []store.GroundtruthSensor{
		{Node: "node-a", LastBeat: now, ObservedTotal: 100},
	}}
	if body := groundtruthScrape(t, h, st, now); body != "" {
		t.Errorf("scrape = %q, want nothing while the node rows cannot be read", body)
	}
}

// The node label rides the operator gate /metrics already has: no credential reads no node name, and the
// operator's scrape carries it.
func TestGroundtruthCounters_NodeNameIsOperatorGated(t *testing.T) {
	h := newHarness(t)
	now := time.Now().UTC()
	st := &nodeSensorStore{sensors: []store.GroundtruthSensor{{Node: "node-secret-a", LastBeat: now, ObservedTotal: 9}}}
	h.srv.cfg.Store = pingNodeSensors{st}
	h.srv.cfg.Now = func() time.Time { return now }

	anon := do(t, h.srv, http.MethodGet, "/metrics", "", "")
	if anon.Code != http.StatusUnauthorized && anon.Code != http.StatusForbidden {
		t.Errorf("anonymous /metrics = %d, want it refused", anon.Code)
	}
	if strings.Contains(anon.Body.String(), "node-secret-a") {
		t.Errorf("anonymous /metrics names a node:\n%s", anon.Body.String())
	}
	if body := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "").Body.String(); !strings.Contains(body, `wardyn_groundtruth_observed_total{node="node-secret-a"} 9`) {
		t.Errorf("operator /metrics lacks the node series:\n%s", body)
	}
	if body := do(t, h.srv, http.MethodGet, "/healthz", "", "").Body.String(); strings.Contains(body, "node-secret-a") {
		t.Errorf("anonymous /healthz names a node:\n%s", body)
	}
}
