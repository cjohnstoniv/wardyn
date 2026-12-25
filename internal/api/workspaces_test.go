// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// These tests exercise the admin-gated workspace routes WITHOUT a Postgres
// pool, mirroring policies_test.go: only paths that fail closed BEFORE any
// store call (auth gating, body/source validation 400s, id parsing 400s) are
// covered here. A happy-path store round-trip needs a real Store and is out of
// scope for this pool-free harness.

func TestWorkspaceRoutesRequireAdminAuth(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/workspaces"},
		{http.MethodPost, "/api/v1/workspaces"},
		{http.MethodGet, "/api/v1/workspaces/" + uuid.New().String()},
		{http.MethodPut, "/api/v1/workspaces/" + uuid.New().String()},
		{http.MethodDelete, "/api/v1/workspaces/" + uuid.New().String()},
		{http.MethodPost, "/api/v1/workspaces/" + uuid.New().String() + "/scan"},
		{http.MethodGet, "/api/v1/workspaces/" + uuid.New().String() + "/env-as-code"},
	}
	for _, c := range cases {
		if w := do(t, h.srv, c.method, c.path, "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s no token: code = %d, want 401", c.method, c.path, w.Code)
		}
		if w := do(t, h.srv, c.method, c.path, "wrong", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s wrong token: code = %d, want 401", c.method, c.path, w.Code)
		}
	}
}

func TestCreateWorkspaceValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name string
		body string
	}{
		{"invalid json", `{not json`},
		{"missing name", `{"kind":"local_dir","source":"/home/u/repo"}`},
		{"blank name", `{"name":"  ","kind":"local_dir","source":"/home/u/repo"}`},
		{"missing source", `{"name":"w","kind":"local_dir"}`},
		{"unknown kind", `{"name":"w","kind":"weird","source":"/home/u/repo"}`},
		{"unknown field (typo)", `{"name":"w","kind":"local_dir","sourc":"/home/u/repo"}`},
		{"local_dir denied source", `{"name":"w","kind":"local_dir","source":"/etc"}`},
		{"local_dir non-absolute source", `{"name":"w","kind":"local_dir","source":"relative"}`},
		{"repo source with whitespace", `{"name":"w","kind":"repo","source":"org/name; rm -rf"}`},
		{"repo source not a recognized slug/URL", `{"name":"w","kind":"repo","source":"not a repo"}`},
		{"bad default_target", `{"name":"w","kind":"local_dir","source":"/home/u/repo","default_target":"/etc"}`},
	}
	for _, c := range cases {
		w := do(t, h.srv, http.MethodPost, "/api/v1/workspaces", adminToken, c.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("create %q: code = %d, want 400; body=%s", c.name, w.Code, w.Body.String())
		}
	}
}

// TestDecodeWorkspaceRequest_DuplicateExplicitTargetsRejected: two sources
// sharing an explicit target both resolve to the same in-sandbox mount/clone
// path — validatePolicyWorkspaces (policy.go) then 422s that composition on
// every subsequent run. Rejecting it here, at onboarding time, catches it
// before it's even possible to run — and before a wizard's own basename
// collision (handled client-side in wizard-types.ts's defaultTargetFor) could
// ever reach the server. Exercises decodeWorkspaceRequest directly (not the
// full handler) so it needs no store.
func TestDecodeWorkspaceRequest_DuplicateExplicitTargetsRejected(t *testing.T) {
	body := `{"name":"w","sources":[
		{"type":"repo","source":"acme/api","target":"/home/agent/work/api"},
		{"type":"repo","source":"other-org/api","target":"/home/agent/work/api"}
	]}`
	r := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", strings.NewReader(body))
	w := httptest.NewRecorder()
	_, msg := decodeWorkspaceRequest(w, r, nil)
	if msg == "" {
		t.Fatal("two sources with the same explicit target: got no rejection, want one")
	}
	if !strings.Contains(msg, "sources[1]") || !strings.Contains(msg, "duplicates") {
		t.Errorf("message = %q, want it to name sources[1] and the duplicate", msg)
	}
}

// A folder with no target mounts at the one default place, so two of them (or
// one beside a source that names that place) can never attach together.
func TestDecodeWorkspaceRequest_TwoFoldersOnTheDefaultTargetRejected(t *testing.T) {
	for _, body := range []string{
		`{"name":"w","sources":[
			{"type":"local_dir","path":"/srv/a"},
			{"type":"local_dir","path":"/srv/b"}
		]}`,
		`{"name":"w","sources":[
			{"type":"local_dir","path":"/srv/a","target":"/home/agent/work"},
			{"type":"local_dir","path":"/srv/b"}
		]}`,
		`{"name":"w","sources":[
			{"type":"repo","source":"acme/api","target":"/home/agent/work"},
			{"type":"local_dir","path":"/srv/b"}
		]}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", strings.NewReader(body))
		w := httptest.NewRecorder()
		_, msg := decodeWorkspaceRequest(w, r, nil)
		if !strings.Contains(msg, "sources[1]") || !strings.Contains(msg, `"/home/agent/work" duplicates sources[0]`) {
			t.Errorf("body=%s: message = %q, want sources[1] refused as a duplicate of sources[0] at the default target", body, msg)
		}
	}
}

// Distinct explicit targets, or an empty (default-derived) target repeated on
// several sources, must NOT be rejected here — the empty case isn't resolved
// until attach/clone time (buildRepoRecords), same as validatePolicyWorkspaces.
func TestDecodeWorkspaceRequest_DistinctOrEmptyTargetsAccepted(t *testing.T) {
	for _, body := range []string{
		`{"name":"w","sources":[
			{"type":"repo","source":"acme/api","target":"/home/agent/work/api"},
			{"type":"repo","source":"other-org/payments","target":"/home/agent/work/payments"}
		]}`,
		`{"name":"w","sources":[
			{"type":"repo","source":"acme/api"},
			{"type":"repo","source":"other-org/api"}
		]}`,
		`{"name":"w","sources":[
			{"type":"local_dir","path":"/srv/a"},
			{"type":"local_dir","path":"/srv/b","target":"/home/agent/b"}
		]}`,
		// A scratch directory is not a mount: a folder on the default path beside one launches.
		`{"name":"w","sources":[
			{"type":"ephemeral","target":"/home/agent/work"},
			{"type":"local_dir","path":"/srv/a"}
		]}`,
	} {
		r := httptest.NewRequest(http.MethodPost, "/api/v1/workspaces", strings.NewReader(body))
		w := httptest.NewRecorder()
		if _, msg := decodeWorkspaceRequest(w, r, nil); msg != "" {
			t.Errorf("body=%s: got rejection %q, want none", body, msg)
		}
	}
}

func TestUpdateWorkspaceValidation(t *testing.T) {
	h := newHarness(t)
	// The invalid-spec 400 needs a workspace that EXISTS. Since 0048 the update
	// handler AUTHORIZES BEFORE IT PARSES — a foreign or unknown id has to answer
	// the same 404 whatever the body says, or the response code becomes the
	// existence oracle ownership-404 exists to close (see
	// TestWorkspaceOwnership_ForeignOwned404Parity) — so a body error is only
	// reachable once the row is found and the caller may act on it.
	st := newOwnerStore()
	srv := New(baseTestConfig(h, st))
	id := st.put(types.Workspace{}).String() // operator-owned; the admin token is an operator
	if w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id,
		adminToken, `{"name":"w","kind":"weird","source":"/home/u/repo"}`); w.Code != http.StatusBadRequest {
		t.Errorf("update invalid spec: code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+uuid.New().String(),
		adminToken, `{"name":"w","kind":"weird","source":"/home/u/repo"}`); w.Code != http.StatusNotFound {
		t.Errorf("update unknown id (bad body too): code = %d, want 404 — authorize precedes parse; body=%s", w.Code, w.Body.String())
	}
	if w := do(t, h.srv, http.MethodPut, "/api/v1/workspaces/not-a-uuid",
		adminToken, `{"name":"w","kind":"local_dir","source":"/home/u/repo"}`); w.Code != http.StatusBadRequest {
		t.Errorf("update bad id: code = %d, want 400", w.Code)
	}
}

func TestGetDeleteScanWorkspaceBadID(t *testing.T) {
	h := newHarness(t)
	if w := do(t, h.srv, http.MethodGet, "/api/v1/workspaces/not-a-uuid", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("get bad id: code = %d, want 400", w.Code)
	}
	if w := do(t, h.srv, http.MethodDelete, "/api/v1/workspaces/not-a-uuid", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("delete bad id: code = %d, want 400", w.Code)
	}
	if w := do(t, h.srv, http.MethodPost, "/api/v1/workspaces/not-a-uuid/scan", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("scan bad id: code = %d, want 400", w.Code)
	}
}

// single-workspace store fake

// workspaceStoreFake serves one workspace and captures the row written back.
// GetSiteConfig must be implemented: the env-as-code generator folds in the
// operator's artifact-registry redirects, and the embedded nil store.Store
// would panic there.
// sourceLibraryFake is the in-memory tier-1/tier-2 mixin the workspace fakes
// embed: upsertAndAttach routes every dir/repo create/update through
// UpsertSource + UpsertBaseImage now, so any fake serving those handlers must
// answer them. Dedupe mirrors the store's identity rule.
type sourceLibraryFake struct {
	sources map[string]types.Source
	images  map[string]types.BaseImageEntry
}

func (f *sourceLibraryFake) UpsertSource(_ context.Context, src types.Source) (types.Source, error) {
	if f.sources == nil {
		f.sources = map[string]types.Source{}
	}
	key := string(src.Kind) + "|" + src.Locator + "|" + src.Ref
	if existing, ok := f.sources[key]; ok {
		return existing, nil
	}
	f.sources[key] = src
	return src, nil
}

func (f *sourceLibraryFake) UpsertBaseImage(_ context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error) {
	if f.images == nil {
		f.images = map[string]types.BaseImageEntry{}
	}
	key := b.Kind + "|" + b.Image + "|" + strings.Join(b.Steps, "\n")
	if existing, ok := f.images[key]; ok {
		return existing, nil
	}
	f.images[key] = b
	return b, nil
}

func (f *sourceLibraryFake) GetSourcesByIDs(_ context.Context, ids []uuid.UUID) (map[uuid.UUID]types.Source, error) {
	out := map[uuid.UUID]types.Source{}
	for _, src := range f.sources {
		for _, id := range ids {
			if src.ID == id {
				out[id] = src
			}
		}
	}
	return out, nil
}

type workspaceStoreFake struct {
	unsupportedRunStore
	lib     sourceLibraryFake // named, not embedded: embedding beside the interface makes every shared method ambiguous
	ws      types.Workspace
	updated types.Workspace
	// stampedEgressEdit is what the handler ASKED for: the clear's stamp is
	// written by the database now, not handed down from the handler's clock.
	stampedEgressEdit bool
}

func (s *workspaceStoreFake) UpsertSource(ctx context.Context, src types.Source) (types.Source, error) {
	return s.lib.UpsertSource(ctx, src)
}
func (s *workspaceStoreFake) UpsertBaseImage(ctx context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error) {
	return s.lib.UpsertBaseImage(ctx, b)
}
func (s *workspaceStoreFake) GetSourcesByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.Source, error) {
	return s.lib.GetSourcesByIDs(ctx, ids)
}

func (s *workspaceStoreFake) GetWorkspace(context.Context, uuid.UUID) (types.Workspace, error) {
	return hydratedFakeWorkspace(s.ws), nil
}
func (s *workspaceStoreFake) ListWorkspaces(context.Context) ([]types.Workspace, error) {
	return []types.Workspace{hydratedFakeWorkspace(s.ws)}, nil
}

// hydratedFakeWorkspace does the ONE thing store_sources.go's hydrateWorkspace
// does that a bare echo did not, and that a handler can actually observe: every
// source it serves back was read from a LIBRARY row, so its locator/ref carry
// the CANONICAL spelling upsertAndAttach wrote (canonicalSourceIdentity) —
// never the raw spelling a caller last typed. Without it, a test comparing a
// request body against "what the store serves" was comparing against a shape
// production never returns, which is how the data loss stayed invisible to
// this file's own update tests.
func hydratedFakeWorkspace(ws types.Workspace) types.Workspace {
	if ws.Sources == nil {
		return ws
	}
	hydrated := make([]types.WorkspaceSource, len(ws.Sources))
	for i, src := range ws.Sources {
		hydrated[i] = canonicalWorkspaceSource(src)
	}
	ws.Sources = hydrated
	return ws
}
func (s *workspaceStoreFake) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}
func (s *workspaceStoreFake) UpdateWorkspace(_ context.Context, _ uuid.UUID, ws types.Workspace, stampEgressEdit bool) (types.Workspace, error) {
	s.updated = ws
	s.stampedEgressEdit = stampEgressEdit
	// The real store writes now() when asked to stamp; the echo has to do the
	// same, or a handler test could not tell a carried stamp from a fresh one.
	if stampEgressEdit {
		now := time.Now().UTC()
		ws.EgressEditedAt = &now
		s.updated = ws
	}
	return ws, nil
}
func (s *workspaceStoreFake) DeleteWorkspace(_ context.Context, _ uuid.UUID, check func(types.Workspace) error) (types.Workspace, error) {
	if check == nil {
		return types.Workspace{}, store.ErrWorkspaceDeleteUnchecked
	}
	if err := check(s.ws); err != nil {
		return s.ws, err
	}
	return s.ws, nil
}

// TestUpdateWorkspace_ContentChangeClearsEveryReviewedField pins the reset a new
// field is easy to forget (this is exactly how the verified_* stamp survived it):
// everything reviewed against the OLD source — image, approvals, recorded
// evidence and the "PROVEN to install/build/test" stamp — must be gone when
// source/kind/ref changes, since the store UPDATE rewrites every column.
//
// Profile/Status are deliberately NOT asserted here (STORE-4): every workspace
// reaching this handler now has a non-empty Attachments (upsertAndAttach always
// attaches at least the composition floor), so the REAL store's hydrate pass
// unconditionally RE-DERIVES both from the fresh sources on every read — a
// handler-side reset is provably discarded before this request's own response
// leaves the store. workspaceStoreFake.UpdateWorkspace is a bare echo (no
// hydrate simulation), so asserting them here would pin the handler to writing
// bytes the real store never reads back, not any observable behavior; the fold
// itself (an attachment-backed, freshly-attached-and-unscanned source derives
// Profile=nil / Status=pending_scan) is store_sources.go's hydrateWorkspace,
// covered at the store layer.
func TestUpdateWorkspace_ContentChangeClearsEveryReviewedField(t *testing.T) {
	h := newHarness(t)
	id := uuid.New()
	fake := &workspaceStoreFake{ws: types.Workspace{
		ID: id, Name: "w",
		Sources: []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/old"}},
		Status:  types.WorkspaceScanned, Profile: mustJSON(workspacescan.WorkspaceProfile{Confidence: "high"}),
		ImageRef: "wardyn/ws:abc", BuiltProfileHash: "abc", ApprovedEgress: []string{"example.com"},
		Requirements:  map[string]types.WorkspaceRequirement{"secret:acme-key": {Level: "required", Provenance: "scan_seeded"}},
		RecordResults: mustJSON(map[string]any{"t": 1}),
	}}
	srv := New(baseTestConfig(h, fake))
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id.String(), adminToken,
		`{"name":"w","kind":"local_dir","source":"/home/u/new"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := fake.updated
	if got.ImageRef != "" || got.BuiltProfileHash != "" || got.ApprovedEgress != nil ||
		got.Requirements != nil || got.RecordResults != nil {
		t.Errorf("source change must clear every field reviewed against the old source; got %+v", got)
	}
	// The clear must be STAMPED, or the boot heal undoes it — see
	// TestUpdateWorkspace_ContentChangeStampsTheEgressEdit below.
	if got.EgressEditedAt == nil {
		t.Error("source change cleared ApprovedEgress without stamping EgressEditedAt")
	}
}

// TestUpdateWorkspace_ContentChangeStampsTheEgressEdit: migration 0055 names
// the two scoped setters as the stampers of egress_edited_at, but this handler
// is a third durable writer of approved_egress — it clears the list when the
// composition changes — so it must stamp too. egress_edited_at is
// ReconcileWorkspaceEgressDecisions's only newer-action guard: without the
// stamp, an `always` approval decided before the edit still reads
// APPROVED/always at the next boot and the heal puts the host straight back,
// with an audit event saying "success" — a durable, fail-open re-widening of a
// list the operator had just emptied by changing what the workspace is.
//
// Asserted as "newer than the pre-edit stamp", not merely non-nil: a workspace
// whose lists were last touched by an earlier approval PUT already carries one,
// and only a stamp that moves past the decision suppresses the heal.
func TestUpdateWorkspace_ContentChangeStampsTheEgressEdit(t *testing.T) {
	h := newHarness(t)
	id := uuid.New()
	before := time.Now().UTC().Add(-time.Hour)
	fake := &workspaceStoreFake{ws: types.Workspace{
		ID: id, Name: "w",
		Sources:        []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/old"}},
		Status:         types.WorkspaceScanned,
		ApprovedEgress: []string{"example.com"},
		EgressEditedAt: &before,
	}}
	srv := New(baseTestConfig(h, fake))
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id.String(), adminToken,
		`{"name":"w","kind":"local_dir","source":"/home/u/new"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	got := fake.updated
	if got.ApprovedEgress != nil {
		t.Fatalf("precondition: the source change must clear ApprovedEgress, got %v", got.ApprovedEgress)
	}
	if got.EgressEditedAt == nil || !got.EgressEditedAt.After(before) {
		t.Errorf("EgressEditedAt = %v, want a stamp newer than the pre-edit %v — without it the boot heal re-applies every `always` approval onto the list this edit just cleared", got.EgressEditedAt, before)
	}
	// And the stamp is the store's, not this handler's clock. The value
	// is compared against approvals.decided_at, which Postgres stamps, so a
	// handler-side time.Now() put the daemon/DB skew inside the boot heal's only
	// newer-action guard — fail-OPEN when wardynd runs behind. The handler asks;
	// UpdateWorkspace writes now().
	if !fake.stampedEgressEdit {
		t.Error("the handler did not ask the store to stamp egress_edited_at; a stamp it writes itself is on wardynd's clock, and the guard it feeds compares against a Postgres-stamped column")
	}
}

// TestUpdateWorkspace_SourceChangeReclaimsSupersededImage:
// handleUpdateWorkspace resets ws.ImageRef to "" on a content/image change,
// and must reclaim the docker tag it had just pointed at, or every
// rescan/edit leaks a full docker image forever. The stale ref is reclaimed
// via the wired Runner's ImageRemover capability before the row is written
// back with an empty ImageRef.
func TestUpdateWorkspace_SourceChangeReclaimsSupersededImage(t *testing.T) {
	h := newHarness(t)
	id := uuid.New()
	fake := &workspaceStoreFake{ws: types.Workspace{
		ID: id, Name: "w",
		Sources:  []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/old"}},
		Status:   types.WorkspaceScanned,
		ImageRef: "wardyn/ws:abc", BuiltProfileHash: "abc",
	}}
	cfg := baseTestConfig(h, fake)
	rr := &imageRemoverRunner{fakeRunner: &fakeRunner{}}
	cfg.Runner = rr
	srv := New(cfg)
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id.String(), adminToken,
		`{"name":"w","kind":"local_dir","source":"/home/u/new"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	rr.mu.Lock()
	removed := append([]string(nil), rr.removed...)
	rr.mu.Unlock()
	if len(removed) != 1 || removed[0] != "wardyn/ws:abc" {
		t.Errorf("ImageRemove calls = %v, want exactly [wardyn/ws:abc]", removed)
	}
}

// prewrappedRowStore is a workspaceStoreFake whose catalog also holds one ready prewrapped image.
type prewrappedRowStore struct {
	*workspaceStoreFake
	row types.BaseImageEntry
}

func (s *prewrappedRowStore) GetBaseImageByRef(_ context.Context, kind, ref string) (types.BaseImageEntry, error) {
	if kind == s.row.Kind && ref == s.row.Image {
		return s.row, nil
	}
	return types.BaseImageEntry{}, store.ErrNotFound
}

// TestUpdateWorkspace_SamePrewrappedRowIsNoImageChange: a base written as "registry" that names a ready
// prewrapped image is read back as "prewrapped". Saving it again is no image change; another image is one.
func TestUpdateWorkspace_SamePrewrappedRowIsNoImageChange(t *testing.T) {
	for name, tc := range map[string]struct{ image, wantRef string }{
		"the same image": {prewrapRef, "wardyn/ws:abc"},
		"another image":  {"registry.corp.example/base:1", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			row := types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Image: prewrapRef,
				Check: &types.BaseImageCheck{Status: types.BaseImageCheckReady}}
			id := uuid.New()
			fake := &prewrappedRowStore{row: row, workspaceStoreFake: &workspaceStoreFake{ws: types.Workspace{
				ID: id, Name: "w",
				Sources:     []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/src"}},
				BaseImage:   &types.WorkspaceBaseImage{Kind: row.Kind, Image: row.Image},
				BaseImageID: &row.ID,
				Status:      types.WorkspaceScanned, ImageRef: "wardyn/ws:abc", BuiltProfileHash: "abc",
			}}}
			srv := testServer(t, baseTestConfig(h, fake))
			w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id.String(), adminToken,
				`{"name":"w","kind":"local_dir","source":"/home/u/src","base_image":{"kind":"registry","image":"`+tc.image+`"}}`)
			if w.Code != http.StatusOK {
				t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
			}
			if got := fake.updated.ImageRef; got != tc.wantRef {
				t.Errorf("image ref after the save = %q, want %q", got, tc.wantRef)
			}
		})
	}
}

// TestUpdateWorkspace_AnImageThatBecamePrewrappedIsAnImageChange: a workspace attached to an ordinary row of an image
// that has since become a ready prewrapped one attaches the prewrapped row at its next save, the same payload or not.
// What was built on the ordinary row is dropped, as for any other image.
func TestUpdateWorkspace_AnImageThatBecamePrewrappedIsAnImageChange(t *testing.T) {
	h := newHarness(t)
	id, ordinary := uuid.New(), uuid.New()
	fake := &prewrappedRowStore{
		row: types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Image: prewrapRef,
			Check: &types.BaseImageCheck{Status: types.BaseImageCheckReady}},
		workspaceStoreFake: &workspaceStoreFake{ws: types.Workspace{
			ID: id, Name: "w",
			Sources:     []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeLocalDir, Path: "/home/u/src"}},
			BaseImage:   &types.WorkspaceBaseImage{Kind: "registry", Image: prewrapRef},
			BaseImageID: &ordinary,
			Status:      types.WorkspaceScanned, ImageRef: "wardyn/ws:abc", BuiltProfileHash: "abc",
		}}}
	srv := testServer(t, baseTestConfig(h, fake))
	w := do(t, srv, http.MethodPut, "/api/v1/workspaces/"+id.String(), adminToken,
		`{"name":"w","kind":"local_dir","source":"/home/u/src","base_image":{"kind":"registry","image":"`+prewrapRef+`"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	if got := fake.updated; got.ImageRef != "" || got.BuiltProfileHash != "" || got.BaseImageID == nil || *got.BaseImageID != fake.row.ID {
		t.Errorf("saved image %q, hash %q, row %v; want the prewrapped row and nothing built", got.ImageRef, got.BuiltProfileHash, got.BaseImageID)
	}
}

// TestDeleteWorkspace_ReclaimsBuiltImage is the other half: deleting a
// workspace drops the only store pointer to its built image tag, so it must be
// reclaimed at delete time or it leaks forever — nothing else will ever name
// it again.
func TestDeleteWorkspace_ReclaimsBuiltImage(t *testing.T) {
	h := newHarness(t)
	id := uuid.New()
	fake := &workspaceStoreFake{ws: types.Workspace{
		ID: id, Name: "w", ImageRef: "wardyn/ws:deleteme", BuiltProfileHash: "abc",
	}}
	cfg := baseTestConfig(h, fake)
	rr := &imageRemoverRunner{fakeRunner: &fakeRunner{}}
	cfg.Runner = rr
	srv := New(cfg)
	w := do(t, srv, http.MethodDelete, "/api/v1/workspaces/"+id.String(), adminToken, "")
	if w.Code != http.StatusNoContent {
		t.Fatalf("code = %d, want 204; body=%s", w.Code, w.Body.String())
	}
	rr.mu.Lock()
	removed := append([]string(nil), rr.removed...)
	rr.mu.Unlock()
	if len(removed) != 1 || removed[0] != "wardyn/ws:deleteme" {
		t.Errorf("ImageRemove calls = %v, want exactly [wardyn/ws:deleteme]", removed)
	}
}

// env-as-code re-fetch

// TestGetEnvAsCode_RegeneratesFromProfile pins the re-fetch path: finalize hands
// a repo workspace's committable files back exactly once and writes them
// nowhere, so the GET must reproduce them from stored state (422 while there is
// no profile to generate from).
func TestGetEnvAsCode_RegeneratesFromProfile(t *testing.T) {
	h := newHarness(t)
	wsID := uuid.New()
	fake := &workspaceStoreFake{ws: types.Workspace{ID: wsID, Kind: types.WorkspaceKindRepo, Source: "org/repo"}}
	srv := New(baseTestConfig(h, fake))
	path := "/api/v1/workspaces/" + wsID.String() + "/env-as-code"

	if w := do(t, srv, http.MethodGet, path, adminToken, ""); w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unscanned: code = %d, want 422; body=%s", w.Code, w.Body.String())
	}

	fake.ws.Profile = mustJSON(workspacescan.WorkspaceProfile{
		Languages: []string{"Go"}, PackageManagers: []string{"go"}, Confidence: "high",
	})
	w := do(t, srv, http.MethodGet, path, adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got struct {
		EmittedFiles map[string]string `json:"emitted_files"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.EmittedFiles[".devcontainer/devcontainer.json"] == "" {
		t.Errorf("no devcontainer.json regenerated; got %v", got.EmittedFiles)
	}
}

// writeEnvAsCode containment

// TestWriteEnvAsCode_RefusesSymlinkEscape pins the containment guarantee the
// finalize step's env-as-code emit depends on. The tree it writes into is
// exactly the tree an in-sandbox (prompt-injectable) agent can write to on a
// Writable local_dir — and a poisoned repo checked out into a local_dir needs no
// Writable at all, since git happily carries symlinks. A lexical
// filepath.Join/HasPrefix check passes for any path whose STRING stays under
// root, so an `AGENTS.md -> <outside>` symlink would be FOLLOWED and truncate an
// operator file (wardynd runs as the operator in host mode). The counterfactual:
// with os.WriteFile restored, this overwrites `outside` and the test fails.
func TestWriteEnvAsCode_RefusesSymlinkEscape(t *testing.T) {
	root := t.TempDir()
	outsideDir := t.TempDir()
	outside := filepath.Join(outsideDir, "bashrc")
	const sacred = "# the operator's real file"
	if err := os.WriteFile(outside, []byte(sacred), 0o644); err != nil {
		t.Fatal(err)
	}
	// The sandbox plants the symlink before finalize runs.
	if err := os.Symlink(outside, filepath.Join(root, "AGENTS.md")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}

	_, err := writeEnvAsCode(root, map[string]string{"AGENTS.md": "generated content"})

	if err == nil {
		t.Error("writeEnvAsCode must REFUSE to write through a symlink escaping the workspace")
	}
	got, rerr := os.ReadFile(outside)
	if rerr != nil {
		t.Fatal(rerr)
	}
	if string(got) != sacred {
		t.Errorf("host file outside the workspace was overwritten through a symlink: got %q, want %q", got, sacred)
	}
}

// TestWriteEnvAsCode_RefusesARootThatResolvesToADeniedPath: the workspace's stored source path was
// vetted when it was written; one that is now a symlink into a denied host path is refused, checked on
// the directory actually opened, and nothing is written there. The denied path is a temp directory
// named docker.sock (denied by basename), so a regression can never write a real system path.
func TestWriteEnvAsCode_RefusesARootThatResolvesToADeniedPath(t *testing.T) {
	tmp := t.TempDir()
	denied := filepath.Join(tmp, "docker.sock")
	if err := os.Mkdir(denied, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(tmp, "src")
	if err := os.Symlink(denied, link); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	skipped, err := writeEnvAsCode(link, map[string]string{"AGENTS.md": "generated content"})
	if !errors.Is(err, errEnvRootDenied) || !strings.Contains(err.Error(), "container-runtime socket") {
		t.Fatalf("writeEnvAsCode through a link to a denied path = (%v, %v), want a denied-root refusal", skipped, err)
	}
	if _, serr := os.Stat(filepath.Join(denied, "AGENTS.md")); serr == nil {
		t.Error("a file was written under the denied path")
	}
}

// TestWriteEnvAsCode_WritesNestedFiles keeps the fix honest: the containment
// guard must not break the normal emit (a nested .devcontainer/ path), and a
// FRESH directory (nothing pre-existing) gets the full emit including the
// generated Dockerfile — the O_EXCL guard below must not turn into a
// never-write.
func TestWriteEnvAsCode_WritesNestedFiles(t *testing.T) {
	root := t.TempDir()
	files := map[string]string{
		".devcontainer/devcontainer.json": `{"name":"x"}`,
		".devcontainer/Dockerfile":        "FROM mcr.microsoft.com/devcontainers/base:ubuntu\n",
		"AGENTS.md":                       "# agents",
	}
	skipped, err := writeEnvAsCode(root, files)
	if err != nil {
		t.Fatalf("writeEnvAsCode: %v", err)
	}
	if len(skipped) != 0 {
		t.Errorf("skipped = %v, want none — nothing pre-existed", skipped)
	}
	for rel, want := range files {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
}

// TestWriteEnvAsCode_PreservesExistingDockerfile: EmitEnvAsCode's output
// includes a generated .devcontainer/Dockerfile, so writeEnvAsCode must not
// O_TRUNC every emitted key unconditionally — that would silently destroy an
// operator's own hand-authored Dockerfile the first time they click "Write
// into the directory". A pre-existing Dockerfile is left alone and reported in
// the skipped list; every other emitted key (Wardyn's own regenerate-on-demand
// output) still refreshes, so the feature does not turn into a
// first-write-only no-op.
func TestWriteEnvAsCode_PreservesExistingDockerfile(t *testing.T) {
	root := t.TempDir()
	const operatorDockerfile = "FROM my-own-base:latest\n# hand-authored, do not touch\n"
	if err := os.MkdirAll(filepath.Join(root, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".devcontainer", "Dockerfile"), []byte(operatorDockerfile), 0o644); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		".devcontainer/devcontainer.json": `{"build":{"dockerfile":"Dockerfile"}}`,
		".devcontainer/Dockerfile":        "FROM mcr.microsoft.com/devcontainers/base:ubuntu\n# wardyn generated\n",
		"AGENTS.md":                       "# agents",
	}
	skipped, err := writeEnvAsCode(root, files)
	if err != nil {
		t.Fatalf("writeEnvAsCode: %v", err)
	}
	if len(skipped) != 1 || skipped[0] != ".devcontainer/Dockerfile" {
		t.Fatalf("skipped = %v, want exactly [.devcontainer/Dockerfile]", skipped)
	}
	got, err := os.ReadFile(filepath.Join(root, ".devcontainer", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != operatorDockerfile {
		t.Errorf("operator's Dockerfile was overwritten: got %q, want preserved %q", got, operatorDockerfile)
	}
	// Every other key still refreshes — the guard is Dockerfile-specific, not
	// a blanket "never overwrite" that would defeat the card's own documented
	// "regenerate after a rescan" contract.
	for _, rel := range []string{".devcontainer/devcontainer.json", "AGENTS.md"} {
		got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		if string(got) != files[rel] {
			t.Errorf("%s = %q, want %q (still regenerated)", rel, got, files[rel])
		}
	}
}

// TestWriteEnvAsCode_RefreshesOwnStub pins the R6 fix: the O_EXCL guard used
// to key on existence alone, so the SECOND "Write into the directory"
// click — the card's own "regenerate after a rescan" contract invites exactly
// this — always found the FIRST click's own Dockerfile in the way and
// reported it skipped, permanently closing the regenerate path for this one
// file and making the card's "won't include the agent CLI unless you add
// that yourself" copy false about a file that DOES bake it. A pre-existing
// Dockerfile whose content is byte-identical to what Wardyn would write right
// now (genAgentToolDockerfile is a pure function of tools, so identical
// content can only be Wardyn's own previous stub, never an operator's
// coincidence) now refreshes silently and is never reported skipped.
func TestWriteEnvAsCode_RefreshesOwnStub(t *testing.T) {
	root := t.TempDir()
	const wardynStub = "FROM mcr.microsoft.com/devcontainers/base:ubuntu\n\nRUN set -eu; \\\n    echo installing\n"
	if err := os.MkdirAll(filepath.Join(root, ".devcontainer"), 0o755); err != nil {
		t.Fatal(err)
	}
	// Simulates an earlier "Write into the directory" click that already
	// planted Wardyn's own stub.
	if err := os.WriteFile(filepath.Join(root, ".devcontainer", "Dockerfile"), []byte(wardynStub), 0o644); err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		".devcontainer/devcontainer.json": `{"build":{"dockerfile":"Dockerfile"}}`,
		".devcontainer/Dockerfile":        wardynStub, // same tools -> byte-identical regeneration
		"AGENTS.md":                       "# agents",
	}
	skipped, err := writeEnvAsCode(root, files)
	if err != nil {
		t.Fatalf("writeEnvAsCode: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("skipped = %v, want none — this is Wardyn's own stub, not the operator's", skipped)
	}
	got, err := os.ReadFile(filepath.Join(root, ".devcontainer", "Dockerfile"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wardynStub {
		t.Errorf("Dockerfile = %q, want refreshed %q", got, wardynStub)
	}
}
