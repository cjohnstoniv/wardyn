// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
)

// A batch lands and its answer is lost; the proxy posts each record alone with its identity and the control
// plane, outside the batch window, stamps it with another time. The retry is held: one stored row per record
// and per derived scan row, one event to the sinks for each, whose time and hash are the stored row's, and one
// count of the denial. Guarded by WARDYN_TEST_PG; first run at the train's PG shards.
func TestDecisionDedupe_RestampedFallbackSinkAndCountOnce_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	chain := d.srvs[0].cfg.Audit.(dualChain)
	cases := retryCases()[1:3] // a policy denial, and an allow with a scan summary
	decided := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Microsecond)
	body, ids := batchBody(t, decided, cases...)
	if code := postBatchTo(t, d.srvs[0], d.tok, body); code != http.StatusAccepted {
		t.Fatalf("batch = %d", code)
	}
	time.Sleep(5 * time.Millisecond) // the fallback's arrival time is not the batch's
	for i, dl := range cases {
		if code := postSingleFallback(t, d.srvs[0], d.tok, dl, ids[i], decided); code != http.StatusAccepted {
			t.Fatalf("single fallback of record %d = %d", i, code)
		}
	}
	all := append(append([]uuid.UUID(nil), ids...), scanRowID(ids[1]))
	d.wantOnce(t, "restamped fallback", all...)

	if len(chain.sunk) != len(all) {
		t.Fatalf("the sink got %d events, want one for each of the %d rows", len(chain.sunk), len(all))
	}
	for _, ev := range chain.sunk {
		var at time.Time
		var hash string
		if err := d.pool.QueryRow(t.Context(), `SELECT time, row_hash FROM audit_events WHERE id = $1`, ev.ID).Scan(&at, &hash); err != nil {
			t.Fatal(err)
		}
		if gap := ev.Time.Sub(at); gap < -time.Microsecond || gap > time.Microsecond || ev.RowHash != hash {
			t.Fatalf("sink event %s: time %v hash %q, stored row has %v and %q", ev.ID, ev.Time, ev.RowHash, at, hash)
		}
	}
	if denies, _ := decisionCounters(d.srvs[0]); denies != 1 {
		t.Fatalf("deny counter = %d after the batch and its fallback, want 1", denies)
	}
}
