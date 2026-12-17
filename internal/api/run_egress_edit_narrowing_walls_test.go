// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"reflect"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const wallsProviderUID = "66666666-6666-4666-8666-666666666666"

// wallCase is one admission wall the owner's profile can raise after a run was created: set makes the profile
// deny the run, and reason is what a plain revive of it answers.
type wallCase struct {
	name, reason string
	set          func(f *readbackFixture)
}

func narrowingWallCases() []wallCase {
	return []wallCase{
		{"a model provider the profile now denies", reasonModelProviderDenied, func(f *readbackFixture) {
			f.st.site = types.SiteConfig{ModelProviders: providerBlock(mpKeyProvider("walls-anthropic", wallsProviderUID, types.ModelProviderAnthropicAPIKey,
				types.ProviderHarness{Harness: "claude-code"}))}
			f.st.run.ModelProviderID = "walls-anthropic"
			f.rs.profiles[0].Limits.DenyModelProviders = []string{wallsProviderUID}
		}},
		{"a placement the profile now denies", string(placement.ReasonPlacementDenied), func(f *readbackFixture) {
			f.rs.profiles[0].Limits.DenyPlacements = []types.Placement{types.PlacementRemote} // the fixture run's placement is "" = remote
		}},
	}
}

// A live egress edit only narrows, so its fallback revive (a runner that cannot narrow in place) is not refused by the
// walls it cannot widen: the run's placement and model provider the owner's profile denied after create. The same
// profile still refuses a plain revive of the run, and the ceiling's re-assertion still narrows the edit's config.
func TestEgressEdit_NarrowsUnderAWallOnlyARevivePasses(t *testing.T) {
	for _, tc := range narrowingWallCases() {
		t.Run(tc.name, func(t *testing.T) {
			plain := newEgressEditFixture(t)
			tc.set(plain)
			if code := plain.revive(t); code == http.StatusOK {
				t.Fatalf("plain revive under %s: %d, want a refusal", tc.name, code)
			}
			ev := plain.audit.eventsFor(plain.run.ID, "run.revive")
			if len(ev) == 0 || ev[0].Outcome != "denied" || leaseAuditData(t, ev[0])["reason"] != tc.reason {
				t.Fatalf("plain revive rows = %+v, want a denied row naming %s", ev, tc.reason)
			}

			f := newEgressEditFixture(t)
			tc.set(f)
			f.confirmEachReplace(t)
			w := f.editEgress(t, `{"remove_hosts":["api.anthropic.com"]}`)
			if w.Code != http.StatusOK {
				t.Fatalf("edit under %s: %d %s, want 200", tc.name, w.Code, w.Body.String())
			}
			cfg := f.newConfig(t)
			if slices.Contains(cfg.Policy.AllowedDomains, "api.anthropic.com") || !slices.Contains(cfg.Policy.DeniedDomains, "api.anthropic.com") {
				t.Errorf("allowed %v, denied %v: the removed host must be off the allowlist and denied", cfg.Policy.AllowedDomains, cfg.Policy.DeniedDomains)
			}
			// The ceiling still binds: the profile's own denies are re-asserted over the edited config.
			for _, h := range []string{"api.openai.com", "pat.example"} {
				if !slices.Contains(cfg.Policy.DeniedDomains, h) {
					t.Errorf("denied_domains = %v, want the ceiling's %s re-asserted", cfg.Policy.DeniedDomains, h)
				}
			}
			ev = f.audit.eventsFor(f.run.ID, "run.revive")
			if len(ev) != 1 || ev[0].Outcome != "success" {
				t.Fatalf("run.revive rows = %+v, want one success", ev)
			}
			got, _ := leaseAuditData(t, ev[0])["admission_walls_skipped"].([]any)
			if len(got) != len(narrowingAdmissionWalls) {
				t.Errorf("admission_walls_skipped = %v, want %v", got, narrowingAdmissionWalls)
			}
		})
	}
}

// A request that would widen is refused where it was, wall or no wall: an add field is a 400 at the body, and a
// remove of a host that is not listed is a 422 from the edit itself, with the proxy untouched.
func TestEgressEdit_UnderAWallWideningIsStillRefused(t *testing.T) {
	for _, tc := range narrowingWallCases() {
		t.Run(tc.name, func(t *testing.T) {
			f := newEgressEditFixture(t)
			tc.set(f)
			if w := f.editEgress(t, `{"add_hosts":["new.example"]}`); w.Code != http.StatusBadRequest || errorReason(w) != reasonInvalidRequestBody {
				t.Errorf("an add field: %d %s, want 400 %s", w.Code, w.Body.String(), reasonInvalidRequestBody)
			}
			if w := f.editEgress(t, `{"remove_hosts":["other.example"]}`); w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonEgressEditHostNotListed {
				t.Errorf("a remove not listed: %d %s, want 422 %s", w.Code, w.Body.String(), reasonEgressEditHostNotListed)
			}
			if n := len(f.rr.replaced); n != 0 {
				t.Errorf("ReplaceProxy calls = %d, want 0", n)
			}
		})
	}
}

// Only an edit's own fallback skips the walls: a revive with no edit, and an edit that was not marked, keep every one.
// The edit's fields are pinned so a field that adds a host cannot be added without deciding narrowsOnly again.
func TestNarrowingFallbackIsOnlyAMarkedNarrowingEdit(t *testing.T) {
	marked := liveEgressEdit{deny: []string{"evil.example"}, narrowingFallback: true}
	if !narrowingFallbackOf([]liveEgressEdit{marked}) || narrowingFallbackOf(nil) || narrowingFallbackOf([]liveEgressEdit{{deny: marked.deny}}) ||
		narrowingFallbackOf([]liveEgressEdit{marked, {remove: []string{"a.example"}}}) {
		t.Error("narrowingFallbackOf must hold only for edits that are all marked, and never for none")
	}
	if (liveEgressEdit{}).narrowsOnly() || !marked.narrowsOnly() {
		t.Error("narrowsOnly must hold for an edit that names a host and for none other")
	}
	var fields []string
	typ := reflect.TypeOf(liveEgressEdit{})
	for i := range typ.NumField() {
		fields = append(fields, typ.Field(i).Name)
	}
	if want := []string{"remove", "deny", "keepStoredScrub", "narrowingFallback"}; !slices.Equal(fields, want) {
		t.Errorf("liveEgressEdit fields = %v, want %v: decide narrowsOnly for a new field", fields, want)
	}
}
