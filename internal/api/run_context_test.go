// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestRunContextRefusal: the trimmed client and environment are each empty or a Kubernetes label value, 63
// characters at most; anything else is a 422 with one sentence.
func TestRunContextRefusal(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		refused     bool
	}{
		{"none", "", false},
		{"spaces only is none", "   ", false},
		{"a word", "acme", false},
		{"every allowed class", "prod-eu.1", false},
		{"underscore inside", "a_b", false},
		{"trimmed", "  prod\t", false},
		{"63 characters", strings.Repeat("a", 63), false},
		{"64 characters", strings.Repeat("a", 64), true},
		{"a space inside", "acme corp", true},
		{"a colon", "a:b", true},
		{"a slash", "a/b", true},
		{"a leading hyphen", "-x", true},
		{"a trailing hyphen", "x-", true},
		{"a control byte", "a\x00b", true},
		{"a newline inside", "a\nb", true},
	} {
		for field, req := range map[string]createRunRequest{
			"client":      {Client: tc.value},
			"environment": {Environment: tc.value},
		} {
			refusal := runContextRefusal(req)
			switch {
			case tc.refused && refusal == nil:
				t.Errorf("%s %s: %q was accepted", field, tc.name, tc.value)
			case !tc.refused && refusal != nil:
				t.Errorf("%s %s: %q was refused: %s", field, tc.name, tc.value, refusal.body.Error)
			case tc.refused && (refusal.status != http.StatusUnprocessableEntity || refusal.body.Reason != reasonRunContextInvalid || refusal.body.Error != runContextInvalidMsg):
				t.Errorf("%s %s: refusal = %d %q %q", field, tc.name, refusal.status, refusal.body.Reason, refusal.body.Error)
			}
		}
	}
	if got := runContextValue("  prod\t"); got != "prod" {
		t.Errorf("the run keeps %q, want prod", got)
	}
	if !strings.HasSuffix(runContextInvalidMsg, ".") || runContextInvalidMsg[0] < 'A' || runContextInvalidMsg[0] > 'Z' {
		t.Errorf("the sentence %q is not a capitalised sentence", runContextInvalidMsg)
	}
}
