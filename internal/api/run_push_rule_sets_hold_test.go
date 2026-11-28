// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// push_rules.hold_unattended (#3926) reaches each push rule set by the copy:
// a set is the policy's push_rules after the ceilings were met into it, plus
// the paths a request adds, and a request cannot name the knob.

func TestPushRuleSetsFor_CopiesHoldUnattended(t *testing.T) {
	s := &Server{}
	withKnob := func(v string) types.RunPolicySpec {
		spec := prSpec("https://github.com/acme/api.git")
		spec.PushRules.RequireReviewPaths = []string{"ci/"}
		spec.PushRules.HoldUnattended = v
		return spec
	}
	sets, _, err := s.pushRuleSetsFor(withKnob(types.HoldUnattendedHold), nil, types.SiteConfig{})
	if err != nil || len(sets) != 1 || sets[0].Rules.HoldUnattended != types.HoldUnattendedHold {
		t.Fatalf("sets = %+v err %v, want one set carrying hold", sets, err)
	}
	// A ceiling that refuses clamps the policy first, so every set carries the refusal.
	ceiling := types.RunPolicySpec{PushRules: &types.PushRulesSpec{HoldUnattended: types.HoldUnattendedRefuse}}
	clamped, _ := composer.Clamp(withKnob(types.HoldUnattendedHold), ceiling, types.GovernanceLimits{})
	sets, _, err = s.pushRuleSetsFor(clamped, nil, types.SiteConfig{})
	if err != nil || len(sets) != 1 || sets[0].Rules.HoldUnattended != types.HoldUnattendedRefuse {
		t.Fatalf("clamped: sets = %+v err %v, want one set carrying refuse", sets, err)
	}
	// A request's override adds paths only; the set keeps the policy's value.
	sets, _, err = s.pushRuleSetsFor(withKnob(types.HoldUnattendedHold),
		prReq(client.PushRuleOverride{Provider: "github", Org: "acme", RequireReviewPaths: []string{"docs/"}}), types.SiteConfig{})
	if err != nil || len(sets) != 1 || sets[0].Rules.HoldUnattended != types.HoldUnattendedHold ||
		!slices.Contains(sets[0].Rules.RequireReviewPaths, "docs/") {
		t.Fatalf("with an override: sets = %+v err %v, want hold kept and docs/ added", sets, err)
	}
}

func TestPushRuleOverride_CannotNameHoldUnattended(t *testing.T) {
	ty := reflect.TypeFor[client.PushRuleOverride]()
	var names []string
	for i := range ty.NumField() {
		names = append(names, strings.Split(ty.Field(i).Tag.Get("json"), ",")[0])
	}
	if want := []string{"provider", "host", "org", "deny_paths", "require_review_paths"}; !slices.Equal(names, want) {
		t.Errorf("client.PushRuleOverride json names = %v, want exactly %v: a request override must not name hold_unattended", names, want)
	}
}

func TestValidatePushRules_HoldUnattendedKeepsCap(t *testing.T) {
	for _, c := range []struct {
		name    string
		spec    types.PushRulesSpec
		wantErr string
	}{
		{"hold with the longest hold", types.PushRulesSpec{HoldSeconds: 600, HoldUnattended: types.HoldUnattendedHold}, ""},
		{"refuse", types.PushRulesSpec{HoldUnattended: types.HoldUnattendedRefuse}, ""},
		{"unset", types.PushRulesSpec{HoldSeconds: 600}, ""},
		{"hold past the cap", types.PushRulesSpec{HoldSeconds: 601, HoldUnattended: types.HoldUnattendedHold}, "push_rules.hold_seconds must be between 0 and 600"},
		{"an unknown value", types.PushRulesSpec{HoldUnattended: "maybe"}, "push_rules.hold_unattended: one of hold or refuse"},
	} {
		err := validatePushRules(&c.spec)
		switch {
		case c.wantErr == "" && err != nil:
			t.Errorf("%s: %v, want accepted", c.name, err)
		case c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)):
			t.Errorf("%s: %v, want an error containing %q", c.name, err, c.wantErr)
		}
	}
}

// macOSHoldRefusal reads the tool lane only: the push knob neither lifts its
// refusal nor adds one.
func TestMacOSHoldRefusal_UnchangedByHoldUnattended(t *testing.T) {
	for _, v := range []string{"", types.HoldUnattendedHold, types.HoldUnattendedRefuse} {
		req := macReq(uuid.New())
		req.Agent, req.Task, req.ToolApprovals = "claude-code", "build it", "hold"
		req.InlinePolicy = &types.RunPolicySpec{PushRules: &types.PushRulesSpec{RequireReviewPaths: []string{"ci/"}, HoldUnattended: v}}
		ref := macOSHoldRefusal(req)
		if ref == nil {
			t.Fatalf("hold_unattended %q: a macOS VM run whose tools hold was admitted", v)
		}
		w := httptest.NewRecorder()
		ref.write(capsServer(&fakeRunner{}), w, httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx))
		if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), macOSVMNoHold) {
			t.Errorf("hold_unattended %q: %d %s, want 422 saying %q", v, w.Code, w.Body, macOSVMNoHold)
		}
	}
}

// A push hold is the proxy holding one request, not the tool-hold lane, so an
// unattended macOS VM run that asks for it, with no tool rule that holds, is admitted.
func TestMacOSVMUnattendedPushHold_Admitted(t *testing.T) {
	req := macReq(uuid.New())
	req.Agent, req.Task = "claude-code", "build it"
	req.InlinePolicy = &types.RunPolicySpec{PushRules: &types.PushRulesSpec{
		RequireReviewPaths: []string{".github/workflows/**"}, HoldUnattended: types.HoldUnattendedHold}}
	if requestIsInteractive(req) {
		t.Fatal("the premise is an unattended run")
	}
	if ref := macOSHoldRefusal(req); ref != nil {
		t.Fatalf("an unattended macOS VM run with a push hold was refused: %+v", ref)
	}
	if err := validatePushRules(req.InlinePolicy.PushRules); err != nil {
		t.Fatalf("its push rules were refused: %v", err)
	}
	s := capsServer(&fakeRunner{})
	w := httptest.NewRecorder()
	f := &runFold{w: w, r: httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx), req: &req}
	if !s.stepMacOSHold(f, nil) {
		t.Fatalf("stepMacOSHold refused: %d %s", w.Code, w.Body)
	}
}
