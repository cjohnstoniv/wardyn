// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// imageFloorRef is an image the profile below holds to its own-image floor.
const imageFloorRef = "ghcr.io/acme/agent@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

// foldImageFloor runs the three steps that decide the order the image refusal answers in, for a request that
// names imageFloorRef under a profile whose own-image floor is CC3, with the image check already refused (as
// stepSeedWorkspace leaves it for an image no prewrapped row names). It returns what the first step to answer wrote.
func foldImageFloor(t *testing.T, s *Server, mode foldMode, place runPlacement) *httptest.ResponseRecorder {
	t.Helper()
	req := createRunRequest{Image: imageFloorRef}
	w := httptest.NewRecorder()
	f := &runFold{
		mode: mode, w: w,
		r:       httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(capsCtx),
		req:     &req,
		ceiling: governanceCeiling{Limits: types.GovernanceLimits{ConfinementFloors: &types.ConfinementFloors{OwnImage: types.CC3}}},
		spec:    types.RunPolicySpec{MinConfinementClass: types.CC1}, place: place,
		imageBuildRefusal: runError(http.StatusBadRequest, reasonPrewrappedImageNotRegistered, "the image is not registered"),
	}
	rec := &foldRecorder{}
	for _, step := range []func(*runFold, *foldRecorder) bool{s.stepConfinement, s.stepPlacementCapability, s.stepImageBuild} {
		if !step(f, rec) {
			return w
		}
	}
	t.Fatal("no step answered: stepImageBuild must refuse an image whose check refused")
	return w
}

func reasonOfBody(w *httptest.ResponseRecorder) string {
	var b errorBody
	_ = json.Unmarshal(w.Body.Bytes(), &b)
	return b.Reason
}

// A preview for an unregistered image under an own-image floor of CC3, on a runner that offers CC3, is still
// the registration refusal, and it names the class the run would get and the trait that raised it.
func TestPreflightImageRefusalNamesFloor(t *testing.T) {
	s := capsServer(&fakeRunner{})
	w := foldImageFloor(t, s, foldPreflight, runPlacement{})
	if w.Code != http.StatusBadRequest || reasonOfBody(w) != reasonPrewrappedImageNotRegistered {
		t.Fatalf("preflight = %d %s, want 400 %s", w.Code, w.Body.String(), reasonPrewrappedImageNotRegistered)
	}
	var body preflightImageRefusal
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.EnforcedConfinementClass != types.CC3 || !slices.Equal(body.ConfinementRaisedBy, []string{"own_image"}) {
		t.Errorf("preflight body = %+v, want enforced CC3 raised by [own_image]", body)
	}
	if body.ConfinementClassOffered == nil || !*body.ConfinementClassOffered {
		t.Errorf("preflight body = %s, want confinement_class_offered true on a runner that offers CC3", w.Body.String())
	}
	for _, key := range []string{`"enforced_confinement_class":"CC3"`, `"confinement_raised_by":["own_image"]`, `"confinement_class_offered":true`} {
		if !strings.Contains(w.Body.String(), key) {
			t.Errorf("preflight body %s lacks %s", w.Body.String(), key)
		}
	}
}

// The floor and the placement answer before the image, at every door: a pool that allows no CC3 refuses the run
// for its class, and a runner that offers no CC3 refuses create for it, in place of the image refusal.
func TestPreflightFloorBeforeImage(t *testing.T) {
	pool := runPlacement{
		pooled: true, placement: types.PlacementLocal,
		row: types.RunnerPool{Scope: types.RunnerPoolOrganization, Limits: &types.RunnerPoolLimits{Barriers: []types.ConfinementClass{types.CC1, types.CC2}}},
	}
	for name, mode := range map[string]foldMode{"preflight": foldPreflight, "preview": foldPreview, "create": foldCreate} {
		w := foldImageFloor(t, capsServer(&fakeRunner{}), mode, pool)
		if w.Code < 400 || reasonOfBody(w) == "" || reasonOfBody(w) == reasonPrewrappedImageNotRegistered {
			t.Errorf("%s on a pool that allows no CC3 = %d %s, want the pool's refusal, not the image's", name, w.Code, w.Body.String())
		}
	}
	noVault := capsServer(&fakeRunner{capsClasses: []types.ConfinementClass{types.CC1, types.CC2}})
	if w := foldImageFloor(t, noVault, foldCreate, runPlacement{}); w.Code != http.StatusUnprocessableEntity || reasonOfBody(w) != reasonConfinementClassUnsupported {
		t.Errorf("create on a runner with no CC3 = %d %s, want 422 %s", w.Code, w.Body.String(), reasonConfinementClassUnsupported)
	}
}

// An unpooled runner that offers no CC3, a CC3 floor and an unregistered image: create refuses the class the
// runner lacks, as it always did. The dry doors only read it, so Review's image 400 says so itself, and the
// preview, which reads no runner, answers the plain image 400.
func TestPreflightImageRefusalSaysTheClassIsNotOffered(t *testing.T) {
	s := capsServer(&fakeRunner{capsClasses: []types.ConfinementClass{types.CC1, types.CC2}})
	if w := foldImageFloor(t, s, foldCreate, runPlacement{}); w.Code != http.StatusUnprocessableEntity || reasonOfBody(w) != reasonConfinementClassUnsupported {
		t.Errorf("create = %d %s, want 422 %s", w.Code, w.Body.String(), reasonConfinementClassUnsupported)
	}
	w := foldImageFloor(t, s, foldPreflight, runPlacement{})
	if w.Code != http.StatusBadRequest || reasonOfBody(w) != reasonPrewrappedImageNotRegistered {
		t.Fatalf("preflight = %d %s, want 400 %s", w.Code, w.Body.String(), reasonPrewrappedImageNotRegistered)
	}
	var body preflightImageRefusal
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.EnforcedConfinementClass != types.CC3 || body.ConfinementClassOffered == nil || *body.ConfinementClassOffered {
		t.Errorf("preflight body = %s, want enforced CC3 with confinement_class_offered false", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"confinement_class_offered":false`) {
		t.Errorf("preflight body %s lacks the key a caller reads", w.Body.String())
	}
	if w := foldImageFloor(t, s, foldPreview, runPlacement{}); strings.Contains(w.Body.String(), "confinement_class_offered") {
		t.Errorf("preview body %s carries Review's keys", w.Body.String())
	}
}

// The three doors, end to end through the real fold: an image no prewrapped row names, with no builder wired,
// is 400 image_builder_unavailable at create, at Review and at the policy preview, which carries the refusal
// out of its seed step (the preview seeds through seedAuthorizedWorkspace directly).
func TestImageBuildRefusalAnswersAtEveryDoor(t *testing.T) {
	h := newHarness(t)
	body := `{"agent":"codex-cli","repo":"ephemeral","image":"` + imageFloorRef + `"}`
	for _, path := range []string{policyPreviewPath, "/api/v1/runs/preflight", "/api/v1/runs"} {
		w := do(t, h.srv, http.MethodPost, path, adminToken, body)
		if w.Code != http.StatusBadRequest || errorReason(w) != reasonImageBuilderUnavailable {
			t.Errorf("%s = %d %s, want 400 %s", path, w.Code, w.Body.String(), reasonImageBuilderUnavailable)
		}
	}
	if w := do(t, h.srv, http.MethodPost, "/api/v1/runs/preflight", adminToken, body); !strings.Contains(w.Body.String(), `"enforced_confinement_class"`) {
		t.Errorf("Review's refusal %s does not name the class", w.Body.String())
	}
}

// Create and the policy preview answer the image refusal Review does, with the plain body: the status and the
// reason are the same at every door, and only Review's body adds the class.
func TestCreateAnswersAsPreflightForImageAndFloor(t *testing.T) {
	s := capsServer(&fakeRunner{})
	var want *httptest.ResponseRecorder
	for _, mode := range []foldMode{foldPreflight, foldPreview, foldCreate} {
		w := foldImageFloor(t, s, mode, runPlacement{})
		if want == nil {
			want = w
		}
		if w.Code != want.Code || reasonOfBody(w) != reasonOfBody(want) {
			t.Errorf("mode %03b = %d %s, preflight answered %d %s", mode, w.Code, w.Body.String(), want.Code, want.Body.String())
		}
		if mode != foldPreflight && strings.Contains(w.Body.String(), "enforced_confinement_class") {
			t.Errorf("mode %03b body %s carries Review's class keys", mode, w.Body.String())
		}
	}
	noVault := capsServer(&fakeRunner{capsClasses: []types.ConfinementClass{types.CC1, types.CC2}})
	pool := runPlacement{pooled: true, placement: types.PlacementLocal, row: types.RunnerPool{Limits: &types.RunnerPoolLimits{Barriers: []types.ConfinementClass{types.CC1}}}}
	for _, mode := range []foldMode{foldPreflight, foldPreview, foldCreate} {
		if w := foldImageFloor(t, noVault, mode, pool); reasonOfBody(w) == reasonPrewrappedImageNotRegistered {
			t.Errorf("mode %03b answered the image refusal on a pool that allows no CC3: %s", mode, w.Body.String())
		}
	}
}
