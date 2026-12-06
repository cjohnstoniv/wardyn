// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// noBuilderFixture is seedImageFixture with no image builder wired: the shape of a
// control plane that never started the builder (a Kubernetes install, or one
// built without -tags docker).
func noBuilderFixture(t *testing.T, ws types.Workspace) *Server {
	t.Helper()
	h := newHarness(t)
	seed := &seedImageStore{govEscapeStore: newGovEscapeStore(&capStore{enf: map[string]bool{capAgent: true}}), ws: ws}
	seed.workspaces = []types.Workspace{ws}
	st := &runImageStore{seedImageStore: seed, images: make(chan string, 1)}
	cfg := baseTestConfig(h, st)
	cfg.Audit = &recRecorder{}
	cfg.Broker = h.broker
	cfg.Runner = &fakeRunner{}
	cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	cfg.OIDC = &oidc.Authenticator{}
	cfg.DefaultPolicy = govDeployment()
	return New(cfg)
}

// runImageStore records the image a launch resolves for its run.
type runImageStore struct {
	*seedImageStore
	images chan string
}

func (s *runImageStore) SetRunImage(_ context.Context, _ uuid.UUID, image string) error {
	s.images <- image
	return nil
}

// A member's command on an admin's workspace whose base image is byo, with no
// image builder: the run is refused, and the refusal names what works instead,
// not only the daemon flags.
func TestWorkspaceByoBaseImageNoBuilderNamesWorkingPath(t *testing.T) {
	for _, kind := range []string{"byo", "registry"} {
		t.Run(kind, func(t *testing.T) {
			ws := baseImageWorkspace("", "example.test/tools:1")
			ws.BaseImage.Kind = kind
			srv := noBuilderFixture(t, ws)
			body := fmt.Sprintf(`{"task_mode":"exec","task":"echo hi","workspace_id":%q}`, ws.ID.String())
			w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", govSession(t, "sub-member", []string{"eng"}, false), body)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonImageBuilderUnavailable) {
				t.Fatalf("create = %d %s, want 400 %s", w.Code, w.Body.String(), reasonImageBuilderUnavailable)
			}
			if strings.Contains(w.Body.String(), "example.test/tools:1") {
				t.Errorf("body = %s, want the workspace's saved image reference withheld from a member", w.Body.String())
			}
			for _, want := range []string{"saved base image", "recommended", "stock agent image", "convention image where a builder is wired", "needs no model provider"} {
				if !strings.Contains(w.Body.String(), want) {
					t.Errorf("body = %s, want it to name %q", w.Body.String(), want)
				}
			}
		})
	}
}

// notRegisteredStore answers every prewrapped lookup with not found.
type notRegisteredStore struct{ *runImageStore }

func (notRegisteredStore) GetBaseImageByRef(context.Context, string, string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{}, store.ErrNotFound
}

// A member's command on an admin's workspace whose saved image no prewrapped row names, on a control plane that
// can check one: the refusal keeps its reason and status, leads with how to register the digest where the saved
// image is safe to judge, and never carries the saved reference, whatever its form or length.
func TestWorkspaceSavedImageRefusalWithholdsTheReference(t *testing.T) {
	for _, tc := range []struct {
		name, image string
		hint        bool
	}{
		{"a digest", "example.test/tools@sha256:" + strings.Repeat("ab", 32), true},
		{"a tag", "example.test/tools:1", true},
		{"an oversized reference", "example.test/tools:" + strings.Repeat("a", 600), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ws := baseImageWorkspace("", tc.image)
			srv := noBuilderFixture(t, ws)
			srv.cfg.Store = notRegisteredStore{srv.cfg.Store.(*runImageStore)}
			srv.cfg.Runner = &prewrapRunner{fakeRunner: &fakeRunner{}}
			body := fmt.Sprintf(`{"task_mode":"exec","task":"echo hi","workspace_id":%q}`, ws.ID.String())
			w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", govSession(t, "sub-member", []string{"eng"}, false), body)
			if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonImageBuilderUnavailable) {
				t.Fatalf("create = %d %s, want 400 %s", w.Code, w.Body.String(), reasonImageBuilderUnavailable)
			}
			if strings.Contains(w.Body.String(), tc.image) || strings.Contains(w.Body.String(), "example.test") {
				t.Errorf("body = %s, want the saved image reference withheld from a member", w.Body.String())
			}
			if got := strings.Contains(w.Body.String(), "is registered by its digest") || strings.Contains(w.Body.String(), "is pinned by digest but is not registered"); got != tc.hint {
				t.Errorf("body = %s, registration hint = %v, want %v", w.Body.String(), got, tc.hint)
			}
			if !strings.Contains(w.Body.String(), "The workspace's saved base image") {
				t.Errorf("body = %s, want it to name the saved base image", w.Body.String())
			}
		})
	}
}

// notReadyStore answers every prewrapped lookup with a row whose check is still running.
type notReadyStore struct{ *runImageStore }

func (notReadyStore) GetBaseImageByRef(_ context.Context, _, ref string) (types.BaseImageEntry, error) {
	return types.BaseImageEntry{Kind: types.BaseImageKindPrewrapped, Image: ref,
		Check: &types.BaseImageCheck{Status: types.BaseImageCheckChecking}}, nil
}

// A member's command on an admin's workspace whose saved digest names a prewrapped row that has not passed its
// check: the refusal keeps its reason and status and its action, and names the saved base image, not its reference.
func TestWorkspaceSavedImageNotReadyWithholdsTheReference(t *testing.T) {
	image := "example.test/tools@sha256:" + strings.Repeat("ab", 32)
	ws := baseImageWorkspace("", image)
	srv := noBuilderFixture(t, ws)
	srv.cfg.Store = notReadyStore{srv.cfg.Store.(*runImageStore)}
	body := fmt.Sprintf(`{"task_mode":"exec","task":"echo hi","workspace_id":%q}`, ws.ID.String())
	w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", govSession(t, "sub-member", []string{"eng"}, false), body)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), reasonPrewrappedImageNotRegistered) {
		t.Fatalf("create = %d %s, want 400 %s", w.Code, w.Body.String(), reasonPrewrappedImageNotRegistered)
	}
	if strings.Contains(w.Body.String(), "example.test") || !strings.Contains(w.Body.String(), prewrappedNotReadyMsg(workspaceSavedImage)) {
		t.Errorf("body = %s, want the saved base image named and its reference withheld", w.Body.String())
	}
}

// A member's background command that includes no harness, on a workspace with no
// base image of its own, starts from the stock agent image: the image the same
// command gets with no workspace attached. Before, it was refused "pass --image or
// --agent", neither of which a run-mode command can carry.
func TestRunModeCommandOnRecommendedWorkspaceUsesAgentBaseImage(t *testing.T) {
	ws := baseImageWorkspace("", "")
	ws.BaseImage = nil
	srv := noBuilderFixture(t, ws)
	body := fmt.Sprintf(`{"title":"t","experience":"background","workload":{"kind":"command","command":"echo hi"},"workspace_id":%q}`, ws.ID.String())
	w := doSSO(t, srv, http.MethodPost, "/api/v1/runs", govSession(t, "sub-member", []string{"eng"}, false), body)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d, want 201: %s", w.Code, w.Body.String())
	}
	st := srv.cfg.Store.(*runImageStore)
	select {
	case got := <-st.images:
		if want := agentImage("base", srv.cfg.AgentImages); got != want {
			t.Errorf("run image = %q, want the agent base image %q", got, want)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the launch never resolved the run's image")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, r := range st.runs {
		if r.Agent != "" || r.ModelProviderID != "" {
			t.Errorf("run agent=%q provider=%q, want neither: the command includes no harness", r.Agent, r.ModelProviderID)
		}
	}
}

// The no-model proof for a command that includes no harness: at dispatch it gets
// no model provider's env, no key injection and no provider host on its egress,
// even with a provider on the run whose credential nobody holds (evaluated, it
// would be refused).
func TestCommandWithoutHarnessGetsNoModelCredential(t *testing.T) {
	s := noBuilderFixture(t, baseImageWorkspace("", "unused"))
	rec := s.cfg.Audit.(*recRecorder)
	sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
		ID: "corp-gw", UID: "uid-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://llm.corp.test",
		Harnesses: []types.ProviderHarness{{Harness: "claude-code"}},
	}}}}
	for _, agent := range []string{"", "claude-code"} {
		run := types.AgentRun{ID: uuid.New(), Agent: agent, Task: "echo hi", ModelProviderID: "corp-gw"}
		policy := &types.RunPolicySpec{}
		env := map[string]string{}
		llms, _, grants, _, ok := s.resolveProviderLane(context.Background(), run, dispatchParams{TaskMode: "exec"}, policy, env, nil, "http://wardyn-proxy:3128", sc, true)
		if !ok || len(llms) != 0 || len(grants) != 0 || len(env) != 0 || len(policy.AllowedDomains) != 0 {
			t.Errorf("agent %q: ok=%v llms=%d grants=%v env=%v domains=%v, want ok and nothing model-shaped", agent, ok, len(llms), grants, env, policy.AllowedDomains)
		}
	}
	if len(rec.events) != 0 {
		t.Errorf("audit rows = %+v, want none: no provider was evaluated", rec.events)
	}
}
