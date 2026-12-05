// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// TestScanSummaryCarriesAnIncompleteRulePass pins that a detector rule cut short by its bounds rides
// the wire and the audit row on its own flag and rule ids, behind any earlier skip reason, and that
// an ordinary scan's row has neither field.
func TestScanSummaryCarriesAnIncompleteRulePass(t *testing.T) {
	eng := scanEngine(t, "alert", scanTestSecret)
	res := contentscan.Result{
		Scanned: true, Skipped: true, SkipReason: "span_oversize", // an earlier reason holds the field
		ScanIncomplete: true, IncompleteRules: []string{"gitlab-pat"},
	}
	s := scanSummaryFrom(res, nil, eng, "", contentscan.ChannelGeneric)
	if !s.ScanIncomplete || len(s.IncompleteRules) != 1 || s.IncompleteRules[0] != "gitlab-pat" {
		t.Fatalf("summary lost the incomplete rule pass: %+v", s)
	}
	_, _, data := egress.ScanAudit(s, "api.example.com")
	var row map[string]any
	if err := json.Unmarshal(data, &row); err != nil {
		t.Fatal(err)
	}
	if row["scan_incomplete"] != true || row["incomplete_rules"] == nil {
		t.Errorf("audit row does not say the scan was incomplete: %s", data)
	}

	withFinding := res
	withFinding.Findings = []contentscan.Finding{{Detector: "regex:aws-access-key-id", Severity: contentscan.SevCritical}}
	withFinding.SkipReason = "rule_scan_incomplete"
	if got := scanSummaryFrom(withFinding, nil, eng, "", contentscan.ChannelGeneric).Action; got != "alert" {
		t.Errorf("a finding beside an incomplete rule pass: action %q, want alert", got)
	}

	clean := scanSummaryFrom(contentscan.Result{Scanned: true}, nil, eng, "", contentscan.ChannelGeneric)
	_, _, cdata := egress.ScanAudit(clean, "api.example.com")
	for _, unwanted := range []string{"scan_incomplete", "incomplete_rules"} {
		if strings.Contains(string(cdata), unwanted) {
			t.Errorf("an ordinary scan row carries %q: %s", unwanted, cdata)
		}
	}
}
