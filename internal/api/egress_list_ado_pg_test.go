// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	lsADORepo    = "https://dev.azure.com/contoso/proj/_git/app"
	lsADOItems   = "/contoso/proj/_apis/git/repositories/app/items"
	lsADORepoAPI = "/contoso/proj/_apis/git/repositories/app"
	lsTokenA     = "listsrc-marker-token-aaaa-0001"
	lsTokenB     = "listsrc-marker-token-bbbb-0002"
)

// lsADOFake is the Azure DevOps double: it records every request with its Authorization header and serves the
// repository's default branch and each path's content. status, when set, answers every request; folder answers an
// item as a folder; onItem runs before an item is answered; an item read whose header is deny, read after onItem,
// is answered 401.
type lsADOFake struct {
	mu     sync.Mutex
	files  map[string]string
	status int
	folder bool
	onItem func()
	deny   string
	reqs   []lsADOReq
}

type lsADOReq struct{ path, query, auth string }

func (f *lsADOFake) RoundTrip(r *http.Request) (*http.Response, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, lsADOReq{r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization")})
	status, folder, hook := f.status, f.folder, f.onItem
	content, ok := f.files[r.URL.Query().Get("path")]
	f.mu.Unlock()
	answer := func(code int, v any) (*http.Response, error) {
		raw, _ := json.Marshal(v)
		return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(string(raw))), Header: http.Header{}, Request: r}, nil
	}
	switch {
	case status != 0:
		return answer(status, map[string]any{})
	case r.URL.Path == lsADORepoAPI:
		return answer(http.StatusOK, map[string]any{"defaultBranch": "refs/heads/main"})
	case r.URL.Path != lsADOItems || !ok:
		return answer(http.StatusNotFound, map[string]any{})
	}
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	denied := f.deny != "" && f.deny == r.Header.Get("Authorization")
	f.mu.Unlock()
	if denied {
		return answer(http.StatusUnauthorized, map[string]any{})
	}
	if folder {
		return answer(http.StatusOK, map[string]any{"isFolder": true, "gitObjectType": "tree"})
	}
	return answer(http.StatusOK, map[string]any{"content": content, "gitObjectType": "blob"})
}

// hook sets onItem under the double's lock.
func (f *lsADOFake) hook(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onItem = fn
}

func (f *lsADOFake) requests() []lsADOReq {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.reqs)
}

func lsBasic(token string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(":"+token))
}

// lsReadRec keeps the purpose of every secret.read.
type lsReadRec struct {
	mu       sync.Mutex
	purposes []string
}

func (r *lsReadRec) Record(_ context.Context, ev types.AuditEvent) error {
	if ev.Action == "secret.read" {
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		r.mu.Lock()
		r.purposes = append(r.purposes, fmt.Sprint(d["purpose"]))
		r.mu.Unlock()
	}
	return nil
}

func (r *lsReadRec) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.purposes)
}

// lsFailPutSecrets fails every Put while *fail holds.
type lsFailPutSecrets struct {
	*memSecrets
	fail *bool
}

func (s lsFailPutSecrets) For(owner string) secretstore.Store {
	return lsFailPutSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), fail: s.fail}
}

func (s lsFailPutSecrets) Put(ctx context.Context, name string, v []byte) error {
	if *s.fail {
		return errors.New("secret store down")
	}
	return s.memSecrets.Put(ctx, name, v)
}

type lsADOEnv struct {
	*lsEnv
	ado     *lsADOFake
	mem     *memSecrets
	reads   *lsReadRec
	masks   *secretmask.Registry
	putFail *bool
}

// newLSADOEnv is newLSEnv with an Azure DevOps provider row, the Azure DevOps double as the transport, an audited
// in-memory secret store and a mask registry.
func newLSADOEnv(t *testing.T, secondHuman bool) *lsADOEnv {
	t.Helper()
	fake := &lsADOFake{files: map[string]string{"/allow.txt": "a.example\nb.example\n"}}
	prev := listADOTransport
	listADOTransport = fake
	t.Cleanup(func() { listADOTransport = prev })
	mem := &memSecrets{m: map[string][]byte{}}
	reads := &lsReadRec{}
	masks := secretmask.NewRegistry()
	fail := false
	files := &lsFiles{bodies: map[string]string{}, fail: map[string]error{}}
	sink := &egcSink{}
	e := newGovEnv(t, func(c *Config) {
		pg := store.NewPG(c.Store.(store.PG).Pool)
		pg.SIEM = sink
		c.Store = pg
		c.RunnerAuditPrepare = egcIdentityPrepare
		c.ListSourceFetch = files.fetch
		c.Secrets = secretstore.Audited(lsFailPutSecrets{memSecrets: mem, fail: &fail}, reads)
		c.MaskRegistry = masks
	})
	t.Setenv(envGovernanceSecondHuman, fmt.Sprint(secondHuman))
	if _, err := e.pg.PutSiteConfig(context.Background(), adoSite(ownPATTestRow())); err != nil {
		t.Fatal(err)
	}
	ls := &lsEnv{govEnv: e, served: e.srv.cfg.Store.(store.PG), files: files, sink: sink, unit: e.seedProfile("ls-unit", "pypi.org")}
	return &lsADOEnv{lsEnv: ls, ado: fake, mem: mem, reads: reads, masks: masks, putFail: &fail}
}

func lsStageBody(token, path string) string {
	b, _ := json.Marshal(map[string]any{"provider_row": ownPATRowID, "repo": lsADORepo, "ref": "main", "path": path,
		"token": token, "expires_on": time.Now().UTC().AddDate(0, 0, 30).Format(time.DateOnly)})
	return string(b)
}

func lsADOBody(cred uuid.UUID, targets ...any) string {
	b, _ := json.Marshal(map[string]any{"kind": "azure_devops", "knob": "allowed_domains", "provider_row": ownPATRowID,
		"repo": lsADORepo, "ref": "main", "path": "allow.txt", "credential_id": cred, "bindings": targets})
	return string(b)
}

// stage stages a version as c and returns its id.
func (e *lsADOEnv) stage(c *http.Cookie, token string) uuid.UUID {
	e.t.Helper()
	w := e.call(c, http.MethodPost, lsPath+"/credentials", lsStageBody(token, "allow.txt"))
	var v listCredView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &v) != nil || v.State != types.ListCredentialStaged {
		e.t.Fatalf("stage = %d %s, want 201 staged", w.Code, w.Body)
	}
	if strings.Contains(w.Body.String(), token) {
		e.t.Fatal("the stage answer carries the token")
	}
	return v.CredentialID
}

func (e *lsADOEnv) cred(id uuid.UUID) types.EgressListCredential {
	e.t.Helper()
	tx, err := e.pool.Begin(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	c, err := store.GetEgressListCredentialForUpdateQ(context.Background(), tx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func (e *lsADOEnv) masked(v string) bool {
	m := e.masks.JSONVariantMasker(uuid.Nil)
	return !strings.Contains(string(m.Mask([]byte("x "+v+" y"))), v)
}

// The allowed reads (p2) and the read's answers (p), on the double with no store: with a ref, exactly the item GET;
// without one, the repository then the item on its default branch; every request carries the token's header and
// stays inside the repository's two URLs. A 401 is ado_refused, a folder ado_refused, a redirect is not followed
// (fetch_status), a file over the cap fetch_too_large. A Services and a Server row each resolve; a disabled row is
// ado_row_missing and a repository the row does not serve ado_refused.
func TestListSourceADOReads(t *testing.T) {
	fake := &lsADOFake{files: map[string]string{"/allow.txt": "a.example\n"}}
	prev := listADOTransport
	listADOTransport = fake
	t.Cleanup(func() { listADOTransport = prev })
	sc := adoSite(ownPATTestRow())
	fp, class := resolveListADO(sc, ownPATRowID, lsADORepo)
	if class != "" || fp.Base != adoOwnPATAPIBase+"/contoso" || fp.Project != "proj" || fp.Repository != "app" {
		t.Fatalf("resolve = %+v %q", fp, class)
	}
	s := &Server{}
	ctx := context.Background()
	if body, err := s.adoListRead(ctx, fp, "main", "allow.txt", lsTokenA); err != nil || string(body) != "a.example\n" {
		t.Fatalf("read with a ref = %q, %v", body, err)
	}
	if reqs := fake.requests(); len(reqs) != 1 || reqs[0].path != lsADOItems || reqs[0].auth != lsBasic(lsTokenA) ||
		!strings.Contains(reqs[0].query, "versionDescriptor.version=main") || strings.Contains(reqs[0].query, "scopePath") {
		t.Fatalf("requests with a ref = %+v, want the one item GET", reqs)
	}
	fake.reqs = nil
	if _, err := s.adoListRead(ctx, fp, "", "allow.txt", lsTokenA); err != nil {
		t.Fatal(err)
	}
	if reqs := fake.requests(); len(reqs) != 2 || reqs[0].path != lsADORepoAPI || reqs[1].path != lsADOItems || reqs[1].auth != lsBasic(lsTokenA) {
		t.Fatalf("requests with no ref = %+v, want the repository then the item", reqs)
	}
	class = func(status int, folder bool, content string) string {
		fake.status, fake.folder, fake.files["/allow.txt"] = status, folder, content
		_, err := s.adoListRead(ctx, fp, "main", "allow.txt", lsTokenA)
		var fe *egresslist.Error
		if !errors.As(err, &fe) {
			return fmt.Sprint(err)
		}
		return fe.Class
	}(http.StatusUnauthorized, false, "a.example\n")
	if class != egresslist.ClassADORefused {
		t.Errorf("401 = %s, want ado_refused", class)
	}
	for _, tc := range []struct {
		status  int
		folder  bool
		content string
		want    string
	}{
		{http.StatusFound, false, "a.example\n", egresslist.ClassFetchStatus},
		{http.StatusServiceUnavailable, false, "a.example\n", egresslist.ClassFetchFailed},
		{0, true, "a.example\n", egresslist.ClassADORefused},
		{0, false, strings.Repeat("a", egresslist.MaxBodyBytes+1), egresslist.ClassFetchTooLarge},
	} {
		fake.status, fake.folder, fake.files["/allow.txt"] = tc.status, tc.folder, tc.content
		_, err := s.adoListRead(ctx, fp, "main", "allow.txt", lsTokenA)
		var fe *egresslist.Error
		if !errors.As(err, &fe) || fe.Class != tc.want {
			t.Errorf("status %d folder %v = %v, want %s", tc.status, tc.folder, err, tc.want)
		}
	}
	for _, r := range fake.requests() {
		if r.path != lsADOItems && r.path != lsADORepoAPI {
			t.Errorf("a request left the repository: %+v", r)
		}
	}
	server := types.GitProvider{ID: "ado-srv-1", Kind: types.GitProviderAzureDevOps, BaseURLs: []string{"https://tfs.corp.example/tfs/Coll"},
		Lanes: []types.GitLane{types.GitLanePAT}, CredentialSource: types.CredentialSourcePerUser}
	srv := adoSite(ownPATTestRow(), server)
	if fp, class := resolveListADO(srv, "ado-srv-1", "https://tfs.corp.example/tfs/Coll/proj/_git/app"); class != "" ||
		fp.Base != "https://tfs.corp.example/tfs/Coll" || fp.Repository != "app" {
		t.Errorf("Server row = %+v %q", fp, class)
	}
	off := ownPATTestRow()
	off.Disabled = true
	if _, class := resolveListADO(adoSite(off), ownPATRowID, lsADORepo); class != egresslist.ClassADORowMissing {
		t.Errorf("disabled row = %q, want ado_row_missing", class)
	}
	if _, class := resolveListADO(sc, ownPATRowID, "https://dev.azure.com/fabrikam/proj/_git/app"); class != egresslist.ClassADORefused {
		t.Errorf("a repository the row does not serve = %q, want ado_refused", class)
	}
	if n := types.EgressListCredentialSecretName(uuid.New()); !reservedSecret(n) || !sinkReservedSecret(n) {
		t.Error("a credential version's secret name is not reserved")
	}
}

// The life of a version: stage A, write the source naming it (A active), rotate to B (A retired first, B active,
// generation bumped), repeat the rotation (no change, no row). A refresh that read the source with A is dropped; the
// next reads with B. Retiring B leaves no version: the next refresh is credential_missing with no request. The
// tokens appear in no audit row and no GET body; every read names the refresh purpose; A stays masked through the
// grace and B is masked.
func TestListSourceADOCredentialLifecycle(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	if reqs := e.ado.requests(); len(reqs) != 1 || reqs[0].auth != lsBasic(lsTokenA) {
		t.Fatalf("stage requests = %+v, want the one item GET a refresh makes", reqs)
	}
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("source put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	if src.CredentialID == nil || *src.CredentialID != a || e.cred(a).State != types.ListCredentialActive {
		t.Fatalf("source = %+v, want A active", src)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("unit = %q", u.Ceiling.AllowedDomains)
	}
	b := e.stage(e.alice, lsTokenB)
	if w := e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+b.String()+`"}`); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	rotated, _ := e.source()
	if e.cred(a).State != types.ListCredentialRetired || e.cred(b).State != types.ListCredentialActive ||
		rotated.Generation != src.Generation+1 || *rotated.CredentialID != b {
		t.Fatalf("after rotation: A %s, B %s, source %+v", e.cred(a).State, e.cred(b).State, rotated)
	}
	retires, activates := e.rows(listCredRetireAction), e.rows(listCredActivateAction)
	if len(retires) != 1 || retires[0].Data["credential_id"] != a.String() || len(activates) != 2 || activates[1].Data["was_credential_id"] != a.String() {
		t.Fatalf("rows: retire %+v, activate %+v", retires, activates)
	}
	if w := e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+b.String()+`"}`); w.Code != http.StatusOK || len(e.rows(listCredActivateAction)) != 2 {
		t.Fatalf("repeat activation = %d, %d activate rows; want 200 and no new row", w.Code, len(e.rows(listCredActivateAction)))
	}
	before := len(e.ado.requests())
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.Generation != rotated.Generation || got.FailingSince != nil || len(e.rows(listSourceRefreshAction)) != 0 {
		t.Fatalf("a refresh read with A changed the source: %+v", got)
	}
	if len(e.ado.requests()) != before {
		t.Fatal("a refresh with the retired version sent a request")
	}
	e.ado.files["/allow.txt"] = "c.example\n"
	if err := e.srv.refreshListSource(ctx, rotated); err != nil {
		t.Fatal(err)
	}
	if reqs := e.ado.requests(); reqs[len(reqs)-1].auth != lsBasic(lsTokenB) {
		t.Fatal("the next refresh did not read with B")
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"c.example"}) {
		t.Fatalf("unit after B's refresh = %q", u.Ceiling.AllowedDomains)
	}
	w := e.call(e.alice, http.MethodGet, "/api/v1/governance/list-sources", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), b.String()) || strings.Contains(w.Body.String(), a.String()) {
		t.Fatalf("GET = %d %s, want B listed and A (retired) not", w.Code, w.Body)
	}
	if !e.masked(lsTokenA) || !e.masked(lsTokenB) {
		t.Fatal("a token is not masked")
	}
	if w := e.call(e.alice, http.MethodDelete, lsPath+"/credentials/"+b.String(), ""); w.Code != http.StatusNoContent {
		t.Fatalf("retire = %d %s", w.Code, w.Body)
	}
	bare, _ := e.source()
	if bare.CredentialID != nil || bare.Generation != rotated.Generation+1 {
		t.Fatalf("after retiring the active version: %+v, want none and the generation bumped", bare)
	}
	before = len(e.ado.requests())
	if err := e.srv.refreshListSource(ctx, bare); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassCredentialMissing || len(e.ado.requests()) != before {
		t.Fatalf("refresh with no version = %q, %d requests; want credential_missing and none", got.LastError, len(e.ado.requests())-before)
	}
	if w := e.call(e.alice, http.MethodDelete, lsPath+"/credentials/"+b.String(), ""); w.Code != http.StatusNoContent || len(e.rows(listCredRetireAction)) != 2 {
		t.Fatalf("repeat retire = %d, %d retire rows; want 204 and no new row", w.Code, len(e.rows(listCredRetireAction)))
	}
	var leaked int
	if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE data::text LIKE '%listsrc-marker-token%' OR target LIKE '%listsrc-marker-token%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("audit rows carrying a token = %d, %v", leaked, err)
	}
	for _, p := range e.reads.all() {
		if p != string(secretstore.PurposeEgressListRefresh) {
			t.Errorf("a version read named purpose %q", p)
		}
	}
	if len(e.reads.all()) == 0 {
		t.Error("no secret read was recorded")
	}
}

// A stage whose verification read fails stores nothing and masks nothing (422 with the class). A stage whose secret
// write fails answers 503, retires the version and keeps the value masked.
func TestListSourceADOStageFailures(t *testing.T) {
	e := newLSADOEnv(t, false)
	e.ado.status = http.StatusUnauthorized
	lsWantReason(t, "verification read", e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenA, "allow.txt")),
		http.StatusUnprocessableEntity, reasonListSourceFetchFailed)
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM egress_list_credentials`).Scan(&n); err != nil || n != 0 || len(e.mem.m) != 0 || e.masked(lsTokenA) {
		t.Fatalf("a failed verification left %d versions, %d secrets, masked %v", n, len(e.mem.m), e.masked(lsTokenA))
	}
	e.ado.status = 0
	*e.putFail = true
	lsWantReason(t, "secret write", e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenB, "allow.txt")),
		http.StatusServiceUnavailable, reasonAuditUnavailable)
	var state string
	if err := e.pool.QueryRow(context.Background(), `SELECT state FROM egress_list_credentials`).Scan(&state); err != nil || state != types.ListCredentialRetired {
		t.Fatalf("version after a failed write = %q, %v; want retired", state, err)
	}
	if !e.masked(lsTokenB) {
		t.Fatal("a value whose write failed is not masked")
	}
}

// The version rule: an activation naming a version staged for another destination is 409
// list_source_credential_mismatch; a delete retires every version; a re-created source naming a retired version is
// 400 list_source_invalid and one naming a newly staged version succeeds.
func TestListSourceADOVersionRules(t *testing.T) {
	e := newLSADOEnv(t, false)
	a := e.stage(e.alice, lsTokenA)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("source put = %d %s", w.Code, w.Body)
	}
	e.ado.files["/other.txt"] = "z.example\n"
	w := e.call(e.alice, http.MethodPost, lsPath+"/credentials", lsStageBody(lsTokenB, "other.txt"))
	var other listCredView
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &other) != nil {
		t.Fatalf("stage other = %d %s", w.Code, w.Body)
	}
	lsWantReason(t, "another destination", e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+other.CredentialID.String()+`"}`),
		http.StatusConflict, reasonListSourceCredentialBad)
	if w := e.call(e.alice, http.MethodDelete, lsPath, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	if e.cred(a).State != types.ListCredentialRetired || e.cred(other.CredentialID).State != types.ListCredentialRetired {
		t.Fatal("a delete left a version live")
	}
	lsWantReason(t, "a retired version", e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID))),
		http.StatusBadRequest, reasonListSourceInvalid)
	c := e.stage(e.alice, lsTokenA+"-c")
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(c, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("re-create with C = %d %s", w.Code, w.Body)
	}
}

// (i6) A refresh whose read is held open while the provider row is disabled is dropped (no target, entries, status
// or row changes); the next refresh is an ordinary ado_row_missing failure. A direct write whose row is disabled
// between its fetch and its commit is refused 422 naming ado_row_missing.
func TestListSourceADOProviderWithdrawal(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("source put = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	off := ownPATTestRow()
	off.Disabled = true
	disable := func() {
		e.ado.onItem = nil
		if _, err := e.pg.PutSiteConfig(ctx, adoSite(off)); err != nil {
			t.Error(err)
		}
	}
	e.ado.files["/allow.txt"] = "c.example\n"
	e.ado.onItem = disable
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.Revision != src.Revision || got.FailingSince != nil || len(e.rows(listSourceRefreshAction)) != 0 {
		t.Fatalf("a withdrawn refresh changed the source: %+v", got)
	}
	if u := e.profile(e.unit.ID); !slices.Equal(u.Ceiling.AllowedDomains, []string{"a.example", "b.example"}) {
		t.Fatalf("unit = %q, want it unchanged", u.Ceiling.AllowedDomains)
	}
	if err := e.srv.refreshListSource(ctx, src); err != nil {
		t.Fatal(err)
	}
	if got, _ := e.source(); got.LastError != egresslist.ClassADORowMissing {
		t.Fatalf("next refresh = %q, want ado_row_missing", got.LastError)
	}
	if _, err := e.pg.PutSiteConfig(ctx, adoSite(ownPATTestRow())); err != nil {
		t.Fatal(err)
	}
	e.ado.onItem = disable
	w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID), lsUnit(e.seedProfile("ls-two", "pypi.org").ID)))
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), egresslist.ClassADORowMissing) {
		t.Fatalf("direct write across a withdrawal = %d %s, want 422 naming ado_row_missing", w.Code, w.Body)
	}
}

// The sweep: a writing version past its deadline and a staged one an hour old that no pending change names are
// retired by the system actor; a staged one a pending change names is kept; a retired version's secret goes an hour
// past its retirement and deadline, and the row records it. A new process over the same store masks every live
// version again with the mask purpose.
func TestListSourceADOSweep(t *testing.T) {
	e := newLSADOEnv(t, true)
	ctx := context.Background()
	insert := func(deadline time.Time) types.EgressListCredential {
		c, err := store.InsertEgressListCredentialQ(ctx, e.pool, types.EgressListCredential{
			SourceName: "corp-allow", ProviderRow: ownPATRowID, Base: adoOwnPATAPIBase + "/contoso", Project: "proj", Repository: "app",
			Ref: "main", Path: "allow.txt", ExpiresOn: time.Now().UTC().AddDate(0, 1, 0).Truncate(24 * time.Hour), CreatedBy: "seed",
			PutDeadline: deadline,
		})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	stuck := insert(time.Now().Add(-time.Minute))
	old := e.stage(e.alice, lsTokenA)
	kept := e.stage(e.alice, lsTokenB)
	e.pending(e.call(e.alice, http.MethodPut, lsPath, lsADOBody(kept, lsUnit(e.unit.ID))))
	for _, sql := range []string{
		`ALTER TABLE egress_list_credentials DISABLE TRIGGER USER`,
		`UPDATE egress_list_credentials SET created_at = now() - interval '2 hours' WHERE id = ANY($1)`,
		`ALTER TABLE egress_list_credentials ENABLE TRIGGER USER`,
	} {
		var args []any
		if strings.Contains(sql, "$1") {
			args = append(args, []uuid.UUID{old, kept})
		}
		if _, err := e.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if e.cred(stuck.ID).State != types.ListCredentialRetired || e.cred(old).State != types.ListCredentialRetired || e.cred(kept).State != types.ListCredentialStaged {
		t.Fatalf("after the sweep: stuck %s, old %s, kept %s", e.cred(stuck.ID).State, e.cred(old).State, e.cred(kept).State)
	}
	for _, r := range e.rows(listCredRetireAction) {
		if r.ActorType != string(types.ActorSystem) || r.Data["cause"] != "sweep" {
			t.Errorf("sweep row = %+v, want the system actor", r)
		}
	}
	gone := e.cred(old)
	for _, sql := range []string{
		`ALTER TABLE egress_list_credentials DISABLE TRIGGER USER`,
		`UPDATE egress_list_credentials SET retired_at = now() - interval '2 hours', put_deadline = now() - interval '2 hours' WHERE id = $1`,
		`ALTER TABLE egress_list_credentials ENABLE TRIGGER USER`,
	} {
		var args []any
		if strings.Contains(sql, "$1") {
			args = append(args, old)
		}
		if _, err := e.pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	if err := e.srv.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok := e.mem.m[gone.SecretName]; ok {
		t.Fatal("a retired version's secret survived the cleanup")
	}
	if !e.masked(lsTokenA) {
		t.Fatal("the cleanup ended a value's mask before the registry's grace")
	}
	var deleted *time.Time
	if err := e.pool.QueryRow(ctx, `SELECT secret_deleted_at FROM egress_list_credentials WHERE id = $1`, old).Scan(&deleted); err != nil || deleted == nil {
		t.Fatalf("secret_deleted_at = %v, %v", deleted, err)
	}
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Audit = e.reads // the mask pass records its own secret.read
	})
	if err := restarted.reconcileListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if m := reg.JSONVariantMasker(uuid.Nil); strings.Contains(string(m.Mask([]byte(lsTokenB))), lsTokenB) {
		t.Fatal("a new process did not mask the staged version")
	}
	if !slices.Contains(e.reads.all(), string(secretstore.PurposeEgressListMask)) {
		t.Fatalf("reads = %q, want a mask read", e.reads.all())
	}
}

// (w) A held write names version A; A rotates to A' before the approval. The approval uses the active A' for the
// same destination and applies.
func TestListSourceADOHeldAcrossRotation(t *testing.T) {
	e := newLSADOEnv(t, false)
	a := e.stage(e.alice, lsTokenA)
	if w := e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID))); w.Code != http.StatusOK {
		t.Fatalf("source put = %d %s", w.Code, w.Body)
	}
	t.Setenv(envGovernanceSecondHuman, "true")
	two := e.seedProfile("ls-two", "pypi.org")
	ch := e.pending(e.call(e.alice, http.MethodPut, lsPath, lsADOBody(a, lsUnit(e.unit.ID), lsUnit(two.ID))))
	next := e.stage(e.alice, lsTokenB)
	if w := e.call(e.alice, http.MethodPut, lsPath+"/credential", `{"credential_id":"`+next.String()+`"}`); w.Code != http.StatusOK {
		t.Fatalf("rotation = %d %s", w.Code, w.Body)
	}
	if w := e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", ""); w.Code != http.StatusOK {
		t.Fatalf("approve across a rotation = %d %s", w.Code, w.Body)
	}
	src, _ := e.source()
	if src.CredentialID == nil || *src.CredentialID != next || len(src.Bindings) != 2 {
		t.Fatalf("source = %+v, want A' and both bindings", src)
	}
	if reqs := e.ado.requests(); reqs[len(reqs)-1].auth != lsBasic(lsTokenB) {
		t.Fatal("the approval did not fetch with A'")
	}
}

// Under full sealing a source write that activates a staged version prepares the activation row, a person's, before
// the locks: on a pool of one connection it finishes. The row's seal reads that pool, so a preparation moved inside
// the transaction would wait on the connection the transaction holds and miss the deadline.
func TestListSourceADOSealedOnOneConnection(t *testing.T) {
	e := newLSADOEnv(t, false)
	priv := ssoSession(t, "ls.person@corp.example", "ls.person@corp.example", oidc.RoleSecurityAdmin)
	a := e.stage(priv, lsTokenA)
	lsOneConnection(t, e.lsEnv)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	w := doSSOCtx(t, e.srv, ctx, http.MethodPut, lsPath, priv, lsADOBody(a, lsUnit(e.unit.ID)))
	if ctx.Err() != nil || w.Result().StatusCode != http.StatusOK {
		t.Fatalf("on one connection = %d (deadline: %v), want 200 before the deadline", w.Result().StatusCode, ctx.Err())
	}
	if rows := e.rows(listCredActivateAction); len(rows) != 1 || rows[0].ActorType == string(types.ActorSystem) {
		t.Fatalf("activate rows = %+v, want one, a person's", rows)
	}
}

// lsAfterRequest runs after runs once each request has been answered.
type lsAfterRequest struct {
	inner http.RoundTripper
	after func()
}

func (a lsAfterRequest) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := a.inner.RoundTrip(r)
	a.after()
	return resp, err
}

// lsRawAnswer answers every request 200 with the one body.
type lsRawAnswer string

func (b lsRawAnswer) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(b))), Header: http.Header{}, Request: r}, nil
}

func lsClass(err error) string {
	var fe *egresslist.Error
	if !errors.As(err, &fe) {
		return fmt.Sprint(err)
	}
	return fe.Class
}

// A read with the version's expiry sends no request once the clock is past it: not the first, and not the item read
// after a repository read that ended on the expiry. A read inside it is unchanged.
func TestListSourceADOReadStopsAtExpiry(t *testing.T) {
	fake := &lsADOFake{files: map[string]string{"/allow.txt": "a.example\n"}}
	prev := listADOTransport
	t.Cleanup(func() { listADOTransport = prev })
	fp, class := resolveListADO(adoSite(ownPATTestRow()), ownPATRowID, lsADORepo)
	if class != "" {
		t.Fatalf("resolve = %q", class)
	}
	now := time.Now()
	expires := now.Add(time.Hour)
	s := &Server{cfg: Config{Now: func() time.Time { return now }}}
	ctx := context.Background()
	listADOTransport = lsAfterRequest{inner: fake, after: func() { now = expires }}
	_, err := s.adoListReadUntil(ctx, fp, "", "allow.txt", lsTokenA, expires)
	if got := lsClass(err); got != egresslist.ClassCredentialExpired || len(fake.requests()) != 1 {
		t.Fatalf("expiry between the two reads = %q after %d requests, want credential_expired after 1", got, len(fake.requests()))
	}
	fake.reqs = nil
	_, err = s.adoListReadUntil(ctx, fp, "main", "allow.txt", lsTokenA, expires)
	if got := lsClass(err); got != egresslist.ClassCredentialExpired || len(fake.requests()) != 0 {
		t.Fatalf("expiry before the first read = %q after %d requests, want credential_expired after none", got, len(fake.requests()))
	}
	now = expires.Add(-time.Minute)
	listADOTransport = fake
	if body, err := s.adoListReadUntil(ctx, fp, "main", "allow.txt", lsTokenA, expires); err != nil || string(body) != "a.example\n" {
		t.Fatalf("read inside the expiry = %q, %v", body, err)
	}
}

// An item answer that carries no content, or a null one, is not a file: the read fails and stages nothing. A file
// that is present and empty is read as the empty file.
func TestListSourceADOReadNeedsFileContent(t *testing.T) {
	prev := listADOTransport
	t.Cleanup(func() { listADOTransport = prev })
	fp, _ := resolveListADO(adoSite(ownPATTestRow()), ownPATRowID, lsADORepo)
	s := &Server{}
	for _, tc := range []struct{ answer, want string }{
		{`{}`, egresslist.ClassFetchFailed},
		{`{"gitObjectType":"blob"}`, egresslist.ClassFetchFailed},
		{`{"content":null,"gitObjectType":"blob"}`, egresslist.ClassFetchFailed},
		{`{"content":"","gitObjectType":"blob"}`, ""},
	} {
		listADOTransport = lsRawAnswer(tc.answer)
		body, err := s.adoListRead(context.Background(), fp, "main", "allow.txt", lsTokenA)
		if tc.want == "" && (err != nil || len(body) != 0) || tc.want != "" && lsClass(err) != tc.want {
			t.Errorf("answer %s = %q, %v; want class %q", tc.answer, body, err, tc.want)
		}
	}
}
