// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// contactOf is the cp_contact and contact_age_s keys a row's data holds ("" and -1 when absent).
func contactOf(t *testing.T, ev types.AuditEvent) (string, int64) {
	t.Helper()
	var m map[string]json.RawMessage
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatal(err)
	}
	var label string
	age := int64(-1)
	if raw, ok := m["cp_contact"]; ok {
		_ = json.Unmarshal(raw, &label)
	}
	if raw, ok := m["contact_age_s"]; ok {
		_ = json.Unmarshal(raw, &age)
	}
	return label, age
}

// TestDecisionSingle_CarriesTheOutageMarker: a batch record posted alone with the proxy's outage marker stores the
// same cp_contact and contact_age_s a batch of that record stores. A record that carries no marker (a decision made
// with the control plane in reach, or an older proxy) stores none, and so does one whose label or age is not read.
func TestDecisionSingle_CarriesTheOutageMarker(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	cases := []struct {
		name      string
		hdr       map[string]string
		wantLabel string
		wantAge   int64
	}{
		{"lost with its age", map[string]string{proxy.DecisionContactHeader: "lost", proxy.DecisionContactAgeHeader: "42"}, "lost", 42},
		{"lost with no age", map[string]string{proxy.DecisionContactHeader: "lost"}, "lost", 0},
		{"a negative age reads as zero, as in a batch", map[string]string{proxy.DecisionContactHeader: "lost", proxy.DecisionContactAgeHeader: "-5"}, "lost", 0},
		{"no marker: decided with the control plane in reach", nil, "", -1},
		{"an age with no label", map[string]string{proxy.DecisionContactAgeHeader: "9"}, "", -1},
		{"another label", map[string]string{proxy.DecisionContactHeader: "ok", proxy.DecisionContactAgeHeader: "9"}, "", -1},
		{"an age that is not an integer", map[string]string{proxy.DecisionContactHeader: "lost", proxy.DecisionContactAgeHeader: "soon"}, "", -1},
	}
	for _, c := range cases {
		srv, rec := newBatchServer(h, &batchDoorStore{})
		raw, _ := json.Marshal(batchCases()[0])
		hdr := map[string]string{proxy.DecisionIDHeader: uuid.NewString(), proxy.DecisionTimeHeader: time.Now().UTC().Format(time.RFC3339Nano)}
		for k, v := range c.hdr {
			hdr[k] = v
		}
		if w := doWithHeaders(t, srv, http.MethodPost, decisionsDoor, tok, string(raw), hdr); w.Code != http.StatusAccepted {
			t.Fatalf("%s: single post = %d %s", c.name, w.Code, w.Body.String())
		}
		evs := rec.snapshot()
		if len(evs) != 1 {
			t.Fatalf("%s: %d rows, want 1", c.name, len(evs))
		}
		if label, age := contactOf(t, evs[0]); label != c.wantLabel || age != c.wantAge {
			t.Errorf("%s: row has cp_contact %q and contact_age_s %d, want %q and %d", c.name, label, age, c.wantLabel, c.wantAge)
		}
	}
}

// TestDecisionSingle_MarkerMatchesTheBatchRow: whichever delivery of a record comes first, the stored row is the
// same: the single post with the marker and the batch record with cp_contact write equal data, and a post without
// the identity headers (an older proxy) ignores the marker headers as it ignores the identity.
func TestDecisionSingle_MarkerMatchesTheBatchRow(t *testing.T) {
	h := newHarness(t)
	tok := h.mintRunToken(t, uuid.New())
	single, recS := newBatchServer(h, &batchDoorStore{})
	batched, recB := newBatchServer(h, &batchDoorStore{})
	dl := batchCases()[0]
	raw, _ := json.Marshal(dl)
	hdr := map[string]string{
		proxy.DecisionIDHeader: uuid.NewString(), proxy.DecisionTimeHeader: time.Now().UTC().Format(time.RFC3339Nano),
		proxy.DecisionContactHeader: "lost", proxy.DecisionContactAgeHeader: strconv.Itoa(7),
	}
	if w := doWithHeaders(t, single, http.MethodPost, decisionsDoor, tok, string(raw), hdr); w.Code != http.StatusAccepted {
		t.Fatalf("single post = %d", w.Code)
	}
	body, _ := json.Marshal(proxy.DecisionBatch{Records: []proxy.DecisionRecord{{ID: uuid.New(), Time: time.Now().UTC(), Decision: dl, CPContact: "lost", ContactAgeS: 7}}})
	if w := doWithHeaders(t, batched, http.MethodPost, decisionsDoor, tok, string(body), batchHeaders(false)); w.Code != http.StatusAccepted {
		t.Fatalf("batch post = %d", w.Code)
	}
	a, b := comparableRows(recS.snapshot()), comparableRows(recB.snapshot())
	if len(a) != 1 || len(b) != 1 || string(a[0].Data) != string(b[0].Data) {
		t.Fatalf("single row data %s, batch row data %s; want equal", a[0].Data, b[0].Data)
	}

	// No identity headers: the marker headers alone change nothing.
	plain, recP := newBatchServer(h, &batchDoorStore{})
	hdr = map[string]string{proxy.DecisionContactHeader: "lost", proxy.DecisionContactAgeHeader: "7"}
	if w := doWithHeaders(t, plain, http.MethodPost, decisionsDoor, tok, string(raw), hdr); w.Code != http.StatusAccepted {
		t.Fatalf("plain single post = %d", w.Code)
	}
	if label, _ := contactOf(t, recP.snapshot()[0]); label != "" {
		t.Fatalf("a post with no identity stored cp_contact %q, want none", label)
	}
}
