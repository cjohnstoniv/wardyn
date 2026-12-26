// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// The tier-1 library endpoints. The properties worth pinning at the API layer:
// POST is an upsert by CANONICAL identity (the library's whole point), a
// source contract refuses integration: keys (tier-3-only, owner decision),
// and delete-in-use is a loud 409 naming the attaching workspaces.

type sourcesEndpointFake struct {
	unsupportedRunStore
	lib      sourceLibraryFake
	attached []string // WorkspacesAttaching answer
	// lateAttach attaches after the handler's listing: a forced DeleteSource detaches these too.
	lateAttach []string
	workspaces []types.Workspace // ListWorkspaces answer
	listErr    error             // ListWorkspaces failure
	notFound   bool              // DeleteSource answer for a genuinely-absent id
	deleted    *uuid.UUID
	detached   bool
}

func (s *sourcesEndpointFake) UpsertSource(ctx context.Context, src types.Source) (types.Source, error) {
	return s.lib.UpsertSource(ctx, src)
}

// GetSiteConfig answers the EMPTY site config: no workspace-provider rows, which
// is legacy open mode — so provider admission (0.7.2) is a no-op at this door and
// every case below means exactly what it meant before it existed. The provider
// legs live in workspace_admission_test.go, which drives the same handler with a
// policy in place.
func (s *sourcesEndpointFake) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}
func (s *sourcesEndpointFake) GetSource(_ context.Context, id uuid.UUID) (types.Source, error) {
	for _, src := range s.lib.sources {
		if src.ID == id {
			return src, nil
		}
	}
	return types.Source{}, store.ErrNotFound
}
func (s *sourcesEndpointFake) WorkspacesAttaching(context.Context, uuid.UUID) ([]string, error) {
	return s.attached, nil
}
func (s *sourcesEndpointFake) ListWorkspaces(context.Context) ([]types.Workspace, error) {
	return s.workspaces, s.listErr
}
func (s *sourcesEndpointFake) UpdateSourceConfig(_ context.Context, id uuid.UUID, name string, reqs map[string]types.WorkspaceRequirement) (types.Source, error) {
	for key, src := range s.lib.sources {
		if src.ID == id {
			src.Name, src.Requirements = name, reqs
			s.lib.sources[key] = src
			return src, nil
		}
	}
	return types.Source{}, store.ErrNotFound
}
func (s *sourcesEndpointFake) DeleteSource(_ context.Context, id uuid.UUID, detach bool) ([]string, error) {
	if s.notFound {
		return nil, store.ErrNotFound
	}
	if !detach && len(s.attached) > 0 {
		// Mirrors the real store's atomic NOT EXISTS guard: a non-force
		// delete while something is attached never reaches the delete.
		return nil, store.ErrConflict
	}
	s.deleted, s.detached = &id, detach
	if !detach {
		return []string{}, nil
	}
	return append(append([]string{}, s.attached...), s.lateAttach...), nil
}

func TestSources_UpsertByCanonicalIdentity(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{}
	srv := New(baseTestConfig(h, fake))

	first := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"local_dir","locator":"/home/me/payments/"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("first POST: code = %d, want 201; body=%s", first.Code, first.Body.String())
	}
	var created types.Source
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	// Canonicalized: the trailing slash never reaches the library, and the
	// name derives from the last segment.
	if created.Locator != "/home/me/payments" || created.Name != "payments" {
		t.Errorf("created = %+v, want canonical locator + derived name", created)
	}

	// The same dir, differently spelled: the SAME entry back, 200 not 201.
	second := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"local_dir","locator":"/home/me/payments"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("re-POST: code = %d, want 200 (upsert hit); body=%s", second.Code, second.Body.String())
	}
	var again types.Source
	_ = json.Unmarshal(second.Body.Bytes(), &again)
	if again.ID != created.ID {
		t.Error("identity re-POST must return the existing library entry, not a new one")
	}
}

// TestSources_ReAddAppliesRenameOnIdentityHit: re-POSTing an existing
// source's identity with a NEW name is the library's only re-add/rename
// route (no PUT /sources/{id} — see mountLibraryRoutes' DEADCODE-1 comment),
// so the operator's explicitly-typed name must actually apply, not get
// silently discarded because the identity-hit branch only fires for a
// requirements edit.
func TestSources_ReAddAppliesRenameOnIdentityHit(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{}
	srv := New(baseTestConfig(h, fake))

	first := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"local_dir","locator":"/home/me/payments"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("first POST: code = %d, want 201; body=%s", first.Code, first.Body.String())
	}
	var created types.Source
	_ = json.Unmarshal(first.Body.Bytes(), &created)
	if created.Name != "payments" {
		t.Fatalf("derived name = %q, want payments", created.Name)
	}

	// Re-add the SAME identity with an explicit rename and no requirements.
	renamed := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"local_dir","locator":"/home/me/payments","name":"Payments Service"}`)
	if renamed.Code != http.StatusOK {
		t.Fatalf("re-POST with rename: code = %d, want 200; body=%s", renamed.Code, renamed.Body.String())
	}
	var again types.Source
	_ = json.Unmarshal(renamed.Body.Bytes(), &again)
	if again.ID != created.ID {
		t.Fatal("identity re-POST must return the existing library entry, not a new one")
	}
	if again.Name != "Payments Service" {
		t.Errorf("name = %q, want the operator's typed rename %q applied, not discarded", again.Name, "Payments Service")
	}

	// A subsequent GET must see the SAME persisted rename, not just the
	// one-shot response body.
	get := do(t, srv, http.MethodGet, "/api/v1/sources/"+created.ID.String(), adminToken, "")
	var fetched types.Source
	_ = json.Unmarshal(get.Body.Bytes(), &fetched)
	if fetched.Name != "Payments Service" {
		t.Errorf("stored name = %q, want the rename persisted", fetched.Name)
	}
}

// The SDK's source write against the handler, on an identity hit: no requirements keeps the stored
// contract, and an empty map clears it.
func TestSources_SDKKeepsOrClearsTheContractOnIdentityHit(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &sourcesEndpointFake{}))
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	c := &client.Client{BaseURL: ts.URL, Token: adminToken, HTTPClient: ts.Client()}
	ctx := context.Background()
	req := client.SourceRequest{Kind: types.SourceLocalDir, Locator: "/home/me/payments",
		Requirements: map[string]types.WorkspaceRequirement{"secret:deploy-key": {Level: "required", Provenance: "operator_set"}}}
	if _, err := c.CreateSource(ctx, req); err != nil {
		t.Fatal(err)
	}
	req.Requirements = nil
	if kept, err := c.CreateSource(ctx, req); err != nil || len(kept.Requirements) != 1 {
		t.Fatalf("re-add with no requirements = %v, %v; want the stored contract kept", kept.Requirements, err)
	}
	req.Requirements = map[string]types.WorkspaceRequirement{}
	if cleared, err := c.CreateSource(ctx, req); err != nil || len(cleared.Requirements) != 0 {
		t.Fatalf("re-add with an empty map = %v, %v; want the contract cleared", cleared.Requirements, err)
	}
}

// A missing --locator must report the locator error, not the
// derived-name symptom — Name is empty only because it derives from an empty
// locator, so the locator-specific message has to win.
func TestSources_MissingLocatorReportsLocatorError(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &sourcesEndpointFake{}))
	w := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken, `{"kind":"repo"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "name is required") {
		t.Errorf("body = %s, must not surface the misleading name error for a missing locator", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "locator") {
		t.Errorf("body = %s, want the locator-specific error", w.Body.String())
	}
}

// The library door builds an unbound source: its body has no runner_id, so validateSourceWrite only ever
// sees a folder on this host and its host check is the right one. If the door ever takes a runner_id, that
// check needs a bound branch.
func TestSources_LibraryDoorTakesNoRunnerBinding(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{}
	srv := New(baseTestConfig(h, fake))
	body := `{"kind":"local_dir","locator":"/home/me/payments","runner_id":"` + uuid.NewString() + `"}`
	w := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken, body)
	if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonInvalidRequestBody {
		t.Errorf("code = %d reason %q, want 400 %s; body=%s", w.Code, wireReason(t, w), reasonInvalidRequestBody, w.Body.String())
	}
	if len(fake.lib.sources) != 0 {
		t.Errorf("the library holds %d sources, want none", len(fake.lib.sources))
	}
}

func TestSources_ContractRefusesIntegrationKeys(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &sourcesEndpointFake{}))
	w := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"repo","locator":"acme/widgets","requirements":{"integration:corp-artifactory":{"level":"required","provenance":"operator_set"}}}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "integrations compose at the workspace") {
		t.Errorf("body = %s, want the tier-3-only explanation", w.Body.String())
	}
}

// The in-use hint does not offer force where force is refused: a workspace with no other source.
func TestSources_DeleteInUseHintNamesWorkspacesForceWouldEmpty(t *testing.T) {
	h := newHarness(t)
	id, other := uuid.New(), uuid.New()
	fake := &sourcesEndpointFake{attached: []string{"only-ws", "two-ws"}, workspaces: []types.Workspace{
		{Name: "only-ws", Attachments: []types.WorkspaceAttachment{{SourceID: &id}}},
		{Name: "two-ws", Attachments: []types.WorkspaceAttachment{{SourceID: &id}, {SourceID: &other}}},
		{Name: "scratch-ws", Attachments: []types.WorkspaceAttachment{{Ephemeral: true}}},
	}}
	w := do(t, New(baseTestConfig(h, fake)), http.MethodDelete, "/api/v1/sources/"+id.String(), adminToken, "")
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, "only source of: only-ws. Give") {
		t.Errorf("code = %d body=%s, want 409 naming only-ws as the one force would empty", w.Code, body)
	}
	fake.listErr = errors.New("database unavailable")
	w = do(t, New(baseTestConfig(h, fake)), http.MethodDelete, "/api/v1/sources/"+id.String(), adminToken, "")
	if body := w.Body.String(); w.Code != http.StatusConflict || !strings.Contains(body, "is refused while a workspace has no other source") {
		t.Errorf("workspaces unread: code = %d body=%s, want 409 saying when force is refused", w.Code, body)
	}
}

func TestSources_DeleteInUseIsLoud(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{attached: []string{"payments-ws", "review-ws"}}
	srv := New(baseTestConfig(h, fake))
	id := uuid.New()

	w := do(t, srv, http.MethodDelete, "/api/v1/sources/"+id.String(), adminToken, "")
	if w.Code != http.StatusConflict {
		t.Fatalf("in-use delete: code = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "payments-ws") || !strings.Contains(w.Body.String(), "review-ws") {
		t.Errorf("409 body must NAME the attaching workspaces: %s", w.Body.String())
	}
	if fake.deleted != nil {
		t.Error("a refused delete must not delete")
	}

	// A forced delete's response body names the workspaces it just
	// detached — the operator's only visibility, since nothing 422s downstream
	// (force silently narrows those workspaces to their remaining sources).
	forced := do(t, srv, http.MethodDelete, "/api/v1/sources/"+id.String()+"?force=1", adminToken, "")
	if forced.Code != http.StatusOK {
		t.Fatalf("forced: code = %d, want 200; body=%s", forced.Code, forced.Body.String())
	}
	if !strings.Contains(forced.Body.String(), "payments-ws") || !strings.Contains(forced.Body.String(), "review-ws") {
		t.Errorf("forced delete body must NAME the detached workspaces: %s", forced.Body.String())
	}
	if fake.deleted == nil || !fake.detached {
		t.Error("force=1 must detach-and-delete")
	}
}

// TestSources_ForcedDeleteNamesWhatTheDetachChanged: a workspace that attaches between the
// handler's listing and the forced detach is detached too, so the response and the audit row name
// it, from the store's detach, not from the listing.
func TestSources_ForcedDeleteNamesWhatTheDetachChanged(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{attached: []string{"payments-ws"}, lateAttach: []string{"late-ws"}}
	srv := New(baseTestConfig(h, fake))
	id := uuid.New()

	w := do(t, srv, http.MethodDelete, "/api/v1/sources/"+id.String()+"?force=1", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("forced: code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var body struct {
		DetachedFrom []string `json:"detached_from"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if strings.Join(body.DetachedFrom, ",") != "payments-ws,late-ws" {
		t.Errorf("detached_from = %v, want [payments-ws late-ws]", body.DetachedFrom)
	}
	evs := auditActions(h, "source.delete")
	if len(evs) != 1 || !strings.Contains(string(evs[0].Data), "late-ws") {
		t.Errorf("source.delete audit = %+v, want one row naming late-ws", evs)
	}
}

// A genuinely-absent id must 404, not read as "in use" (409) — the atomic
// delete-in-use store predicate can't tell "no such row" from "still
// attached" from RowsAffected() alone, so the store's ErrNotFound must reach
// the handler as a 404 on BOTH the plain and ?force=1 paths.
func TestSources_DeleteUnknownIDIs404(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{notFound: true}
	srv := New(baseTestConfig(h, fake))
	id := uuid.New()

	w := do(t, srv, http.MethodDelete, "/api/v1/sources/"+id.String(), adminToken, "")
	if w.Code != http.StatusNotFound {
		t.Fatalf("unknown id: code = %d, want 404; body=%s", w.Code, w.Body.String())
	}

	forced := do(t, srv, http.MethodDelete, "/api/v1/sources/"+id.String()+"?force=1", adminToken, "")
	if forced.Code != http.StatusNotFound {
		t.Fatalf("unknown id force=1: code = %d, want 404; body=%s", forced.Code, forced.Body.String())
	}
}

// A repo locator's identity dedupes case-INsensitively on scheme+host, but
// hydrate must serve the operator's clone path back EXACTLY as authored —
// self-hosted GitLab/Gitea/Bitbucket paths are case-sensitive, so lowercasing
// the whole locator clones the wrong URL or 404s.
func TestSources_RepoLocatorCanonicalizesHostOnly(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &sourcesEndpointFake{}))
	w := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"repo","locator":"https://Git.Corp.Example/MyGroup/MyRepo.git"}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("code = %d, want 201; body=%s", w.Code, w.Body.String())
	}
	var created types.Source
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	const want = "https://git.corp.example/MyGroup/MyRepo.git"
	if created.Locator != want {
		t.Errorf("Locator = %q, want %q (scheme+host lowercased, path preserved as authored)", created.Locator, want)
	}
}

// A bare GitHub slug's case and a trailing ".git" are aliases of the
// same repo (repoCloneURL/gitBrokerKeyFromSlug already treat them as one
// clone target) — the library must dedupe them to one entry, not mint a
// second row per spelling.
func TestSources_RepoLocatorDedupesBareSlugAliases(t *testing.T) {
	h := newHarness(t)
	fake := &sourcesEndpointFake{}
	srv := New(baseTestConfig(h, fake))

	first := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"repo","locator":"octocat/Hello-World"}`)
	if first.Code != http.StatusCreated {
		t.Fatalf("first POST: code = %d, want 201; body=%s", first.Code, first.Body.String())
	}
	var created types.Source
	if err := json.Unmarshal(first.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	second := do(t, srv, http.MethodPost, "/api/v1/sources", adminToken,
		`{"kind":"repo","locator":"OctoCat/hello-world.git"}`)
	if second.Code != http.StatusOK {
		t.Fatalf("aliased re-POST: code = %d, want 200 (upsert hit); body=%s", second.Code, second.Body.String())
	}
	var again types.Source
	_ = json.Unmarshal(second.Body.Bytes(), &again)
	if again.ID != created.ID {
		t.Error("a differently-cased slug with/without a trailing .git must dedupe to the SAME library entry")
	}
}

func TestCanonicalRepoLocator_HostOnlyLowercased(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"https URL, mixed-case host and path", "https://Git.Corp.Example/MyGroup/MyRepo.git", "https://git.corp.example/MyGroup/MyRepo.git"},
		{"scp-form, mixed-case host, path untouched", "git@GitHub.com:MyOrg/MyRepo.git", "git@github.com:MyOrg/MyRepo.git"},
		{"bare org/name slug: lowercased like the git-broker's own key", "MyOrg/MyRepo", "myorg/myrepo"},
		{"bare org/name slug with .git suffix: suffix stripped too", "MyOrg/MyRepo.git", "myorg/myrepo"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := canonicalRepoLocator(c.in); got != c.want {
				t.Errorf("canonicalRepoLocator(%q) = %q, want %q", c.in, got, c.want)
			}
		})
	}
}

// The create path routes embedded sources through the library now: two
// workspaces naming the same dir share ONE library entry.
func TestCreateWorkspace_EmbeddedSourcesUpsertIntoLibrary(t *testing.T) {
	h := newHarness(t)
	fake := &createCaptureStore{}
	srv := New(baseTestConfig(h, fake))

	for _, name := range []string{"a", "b"} {
		w := do(t, srv, http.MethodPost, "/api/v1/workspaces", adminToken,
			`{"name":"`+name+`","sources":[{"type":"local_dir","path":"/home/me/payments"}]}`)
		if w.Code != http.StatusCreated {
			t.Fatalf("create %s: code = %d; body=%s", name, w.Code, w.Body.String())
		}
	}
	if got := len(fake.lib.sources); got != 1 {
		t.Errorf("library entries = %d, want 1 (same dir, one source)", got)
	}
	// And the persisted workspace carries the attachment.
	if len(fake.created.Attachments) != 1 || fake.created.Attachments[0].SourceID == nil {
		t.Errorf("captured attachments = %+v, want one source ref", fake.created.Attachments)
	}
}
