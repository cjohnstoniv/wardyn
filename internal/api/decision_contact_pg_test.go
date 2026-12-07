// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The outage marker of a decision (cp_contact, contact_age_s) is on the stored row whichever delivery of the
// decision lands first: the batch, or the single post it falls back to. Guarded by WARDYN_TEST_PG; first run at
// the train's PG shards.

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// postLostBatch posts a batch of dl, queued while the control plane could not be reached when lost is set.
func postLostBatch(t *testing.T, d *dedupeDoor, dl egress.DecisionLog, id uuid.UUID, at time.Time, lost bool, ageS int64) {
	t.Helper()
	rec := proxy.DecisionRecord{ID: id, Time: at, Decision: dl}
	if lost {
		rec.CPContact, rec.ContactAgeS = proxy.DecisionContactLost, ageS
	}
	body, err := json.Marshal(proxy.DecisionBatch{Records: []proxy.DecisionRecord{rec}})
	if err != nil {
		t.Fatal(err)
	}
	if code := postBatchTo(t, d.srvs[0], d.tok, string(body)); code != http.StatusAccepted {
		t.Fatalf("batch = %d", code)
	}
}

// postLostSingle posts dl the way the proxy does after a batch whose answer it did not read, with the record's
// outage marker in headers when lost is set.
func postLostSingle(t *testing.T, d *dedupeDoor, dl egress.DecisionLog, id uuid.UUID, at time.Time, lost bool, ageS int64) {
	t.Helper()
	b, _ := json.Marshal(dl)
	hdr := map[string]string{
		"Content-Type":           "application/json",
		proxy.DecisionIDHeader:   id.String(),
		proxy.DecisionTimeHeader: at.UTC().Format(time.RFC3339Nano),
	}
	if lost {
		hdr[proxy.DecisionContactHeader] = proxy.DecisionContactLost
		hdr[proxy.DecisionContactAgeHeader] = strconv.FormatInt(ageS, 10)
	}
	if code := serveDecision(t, d.srvs[0], d.tok, string(b), hdr); code != http.StatusAccepted {
		t.Fatalf("single fallback = %d", code)
	}
}

// storedContact is the cp_contact and contact_age_s of the one row stored for id ("" and -1 when absent).
func (d *dedupeDoor) storedContact(t *testing.T, id uuid.UUID) (string, int64) {
	t.Helper()
	var data json.RawMessage
	if err := d.pool.QueryRow(t.Context(), `SELECT data FROM audit_events WHERE id = $1 AND run_id = $2`, id, d.run).Scan(&data); err != nil {
		t.Fatal(err)
	}
	var m struct {
		Contact string `json:"cp_contact"`
		AgeS    *int64 `json:"contact_age_s"`
	}
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	// The typed accessor the Walls read uses agrees with the stored keys.
	row, err := store.DecodeDecisionRow(types.AuditEvent{ID: id, Action: "egress.allow", Data: data}, time.Time{}, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantAge := time.Duration(0)
	if m.AgeS != nil {
		wantAge = time.Duration(max(0, *m.AgeS)) * time.Second
	}
	if row.ContactLost != (m.Contact == proxy.DecisionContactLost) || row.ContactAge != wantAge {
		t.Fatalf("DecodeDecisionRow: ContactLost %v ContactAge %v for stored cp_contact %q, want %v and %v",
			row.ContactLost, row.ContactAge, m.Contact, m.Contact == proxy.DecisionContactLost, wantAge)
	}
	if m.AgeS == nil {
		return m.Contact, -1
	}
	return m.Contact, *m.AgeS
}

// TestDecisionContact_SingleThenBatchKeepsTheMarker_PG: the single post lands first with the marker, and the batch
// retry of the same record, which finds the row held, leaves the marker as it was. A decision that was not queued in
// an outage is stored with no marker whichever comes first, and a later delivery that claims one adds nothing.
func TestDecisionContact_SingleThenBatchKeepsTheMarker_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	at := time.Now().UTC().Truncate(time.Microsecond)
	dl := retryCases()[0]

	lostID := uuid.New()
	postLostSingle(t, d, dl, lostID, at, true, 31)
	postLostBatch(t, d, dl, lostID, at, true, 31)
	if label, age := d.storedContact(t, lostID); label != "lost" || age != 31 {
		t.Fatalf("single then batch: cp_contact %q contact_age_s %d, want lost and 31", label, age)
	}

	reachedID := uuid.New()
	postLostSingle(t, d, dl, reachedID, at, false, 0)
	postLostBatch(t, d, dl, reachedID, at, false, 0)
	if label, age := d.storedContact(t, reachedID); label != "" || age != -1 {
		t.Fatalf("a decision made with the control plane in reach: cp_contact %q contact_age_s %d, want none", label, age)
	}
	// A later delivery that claims an outage for the row stored without one is held, and adds no marker.
	postLostBatch(t, d, dl, reachedID, at, true, 99)
	postLostSingle(t, d, dl, reachedID, at, true, 99)
	if label, age := d.storedContact(t, reachedID); label != "" || age != -1 {
		t.Fatalf("a later delivery claiming an outage: cp_contact %q contact_age_s %d, want the row unchanged", label, age)
	}
	d.wantOnce(t, "single then batch", lostID, reachedID)
}

// TestDecisionContact_BatchThenSingleKeepsTheMarker_PG: the batch lands first with the marker, and the single post
// that follows a lost answer finds the row held.
func TestDecisionContact_BatchThenSingleKeepsTheMarker_PG(t *testing.T) {
	d := newDedupeDoor(t, 1)
	at := time.Now().UTC().Truncate(time.Microsecond)
	dl := retryCases()[0]

	lostID := uuid.New()
	postLostBatch(t, d, dl, lostID, at, true, 12)
	postLostSingle(t, d, dl, lostID, at, true, 12)
	if label, age := d.storedContact(t, lostID); label != "lost" || age != 12 {
		t.Fatalf("batch then single: cp_contact %q contact_age_s %d, want lost and 12", label, age)
	}

	reachedID := uuid.New()
	postLostBatch(t, d, dl, reachedID, at, false, 0)
	postLostSingle(t, d, dl, reachedID, at, false, 0)
	if label, age := d.storedContact(t, reachedID); label != "" || age != -1 {
		t.Fatalf("a decision made with the control plane in reach: cp_contact %q contact_age_s %d, want none", label, age)
	}
	d.wantOnce(t, "batch then single", lostID, reachedID)
}
