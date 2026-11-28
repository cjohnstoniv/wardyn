// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A detector service's finding type is kept in the detector name only when it has the shape of an entity
// label; matched text of another shape never reaches an audit row or a log line.
func TestSidecarFindingTypeIsBounded(t *testing.T) {
	long64 := strings.Repeat("A", 64)
	long65 := strings.Repeat("A", 65)
	types3 := []string{"EMAIL_ADDRESS", long64, "John Smith 4111 1111 1111 1111", long65, "a\nb"}
	want := []string{"sidecar:EMAIL_ADDRESS", "sidecar:" + long64, "sidecar:finding", "sidecar:finding", "sidecar:finding"}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var fs []sidecarFinding
		for i, typ := range types3 {
			fs = append(fs, sidecarFinding{Type: typ, Category: "pii", Start: i * 3, End: i*3 + 2, Severity: "high"})
		}
		_ = json.NewEncoder(w).Encode(sidecarResponse{Findings: fs})
	}))
	t.Cleanup(srv.Close)
	eng, err := NewEngine(types.LLMInspectionSpec{Mode: "alert", DetectorSidecarURL: srv.URL}, nil)
	if err != nil || eng == nil {
		t.Fatalf("NewEngine: %v", err)
	}
	res, _, err := eng.ScanRequest(ChannelGeneric, []byte(`{"q":"some prompt text here"}`))
	if err != nil {
		t.Fatal(err)
	}
	got := map[int]string{}
	for _, f := range res.Findings {
		got[f.Offset] = f.Detector
	}
	if len(res.Findings) != len(want) {
		t.Fatalf("findings = %+v, want %d", res.Findings, len(want))
	}
	for i, w := range want {
		if got[i*3] != w {
			t.Errorf("type %q: detector %q, want %q", types3[i], got[i*3], w)
		}
	}
	t.Run("presidio", presidioEntityTypeIsBounded)
}

// presidioEntityTypeIsBounded checks the Presidio reply's entity type is bounded the same way.
func presidioEntityTypeIsBounded(t *testing.T) {
	srv, _, _ := presidioServer(t, `[{"entity_type":"jane@example.com","start":0,"end":4,"score":0.9}]`)
	_, res := scanPresidio(t, presidioSpec(t, srv.URL, "alert", "", ""), "jane@example.com")
	if len(res.Findings) != 1 || res.Findings[0].Detector != "sidecar:finding" {
		t.Fatalf("findings = %+v, want one sidecar:finding", res.Findings)
	}
}
