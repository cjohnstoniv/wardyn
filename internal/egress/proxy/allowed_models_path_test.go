// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A model named in the path is held to the run's allowed_models list too: a
// listed body model does not carry an unlisted deployment or engine through.
func TestAllowedModels_PathModelHeld(t *testing.T) {
	for _, tc := range []struct {
		name, route string
		status      int
	}{
		{"deployment listed", llmOpenAIPrefix + "deployments/gpt-5/chat/completions", http.StatusOK},
		{"deployment not listed", llmOpenAIPrefix + "deployments/other/chat/completions", http.StatusForbidden},
		{"engine not listed", llmOpenAIPrefix + "engines/other/completions", http.StatusForbidden},
		{"deployment not listed, upper case", llmOpenAIPrefix + "DEPLOYMENTS/other/chat/completions", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, up, buf := modelGateProxy(t, []string{"gpt-5"})
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, tc.route, strings.NewReader(`{"model":"gpt-5"}`)))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d (%q)", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusOK {
				if !up.reached {
					t.Fatal("a listed path model must be forwarded")
				}
				return
			}
			d := lastDecision(t, buf)
			if up.reached || d.Decision != egress.Deny || d.RuleSource != ruleSourceAllowedModels || !strings.Contains(d.Cause, `"other"`) {
				t.Fatalf("reached = %v decision = %+v, want a %s refusal naming the path's model", up.reached, d, ruleSourceAllowedModels)
			}
		})
	}
}

// A registered secret value that crosses the display limit of a refused model name
// leaves no part of itself in the refusal's recorded cause.
func TestAllowedModels_RefusedModelNameMasksSecretsBeforeClipping(t *testing.T) {
	const secret = "sk-zq7Wm3Rt9LpXe5Vn2Ba8Hd4Gc6Jf1Ku0Yt"
	key := uuid.New()
	procMaskFor(key, []byte(secret))
	t.Cleanup(func() { procRegistry.Evict(key) })
	model := strings.Repeat("a", maxModelNameShown-len(secret)/2) + secret

	p, up, buf := modelGateProxy(t, []string{"gpt-5"})
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, llmOpenAIPrefix+"chat/completions", strings.NewReader(`{"model":"`+model+`"}`)))
	d := lastDecision(t, buf)
	if rec.Code != http.StatusForbidden || up.reached || d.RuleSource != ruleSourceAllowedModels {
		t.Fatalf("status %d reached %v decision %+v, want a refusal by %s", rec.Code, up.reached, d, ruleSourceAllowedModels)
	}
	for n := 8; n <= len(secret); n++ {
		for i := 0; i+n <= len(secret); i += n {
			if frag := secret[i : i+n]; strings.Contains(d.Cause, frag) || strings.Contains(rec.Body.String(), frag) {
				t.Fatalf("a %d-byte part of the secret %q is in the refusal: cause %q", n, frag, d.Cause)
			}
		}
	}
}
