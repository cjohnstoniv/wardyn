// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The key route of a service grant, and how the secret routes settle and refuse a key: generate, stage, promote,
// discard, the refusals of the other kind, and what each answer leaves in the record, the dates and the audit rows.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/clientassertion"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// svcKeyRouteFix is a fixture whose grant authenticates with a key and holds none yet, on a store that reports no
// older peer.
func svcKeyRouteFix(t *testing.T) *svcFix {
	t.Helper()
	f := newSvcFix(t)
	f.setRow(func(p *types.ModelProvider) {
		g := *p.OIDC.ServiceGrant
		g.ClientAuth, g.ClientAssertionAudience = types.ServiceGrantClientAuthPrivateKeyJWT, svcAssertionAudience
		o := *p.OIDC
		o.ServiceGrant = &g
		p.OIDC = &o
	})
	f.srv.cfg.Store = &svcPeerStore{svcStore: f.st}
	return f
}

func (f *svcFix) keyPath() string {
	return "/model-providers/" + f.provider().ID + "/service-grant/key"
}

// keyBody is the key route's body for the row's present destination.
func (f *svcFix) keyBody(alg string, stage bool, until *time.Time) postServiceGrantKeyRequest {
	p := f.provider()
	return postServiceGrantKeyRequest{TokenURL: p.OIDC.ServiceGrant.TokenURL, ClientID: p.OIDC.ServiceGrant.ClientID, BaseURL: p.BaseURL,
		Alg: alg, Stage: stage, ValidUntil: until}
}

// postKey posts a key and returns the public view the route answered with.
func (f *svcFix) postKey(alg string, stage bool, until *time.Time) types.ServiceGrantKey {
	f.t.Helper()
	w := f.serve(http.MethodPost, f.keyPath(), f.keyBody(alg, stage, until))
	if w.Code != http.StatusCreated {
		f.t.Fatalf("POST key = %d %s, want 201", w.Code, w.Body.String())
	}
	var k types.ServiceGrantKey
	if err := json.Unmarshal(w.Body.Bytes(), &k); err != nil {
		f.t.Fatalf("key body %q: %v", w.Body.String(), err)
	}
	return k
}

// keyWriteRows is every secret_write row the recorder holds, as its outcome and datum.
func (f *svcFix) keyWriteRows() []map[string]any {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	var out []map[string]any
	for _, ev := range f.audit.rows {
		if ev.Action != "model_provider.service_grant.secret_write" {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		d["outcome"] = ev.Outcome
		out = append(out, d)
	}
	return out
}

// lastSecretWriteRow is the newest secret_write row.
func (f *svcFix) lastSecretWriteRow() map[string]any {
	f.t.Helper()
	rows := f.keyWriteRows()
	if len(rows) == 0 {
		f.t.Fatal("no secret_write row was written")
	}
	return rows[len(rows)-1]
}

// sentKeyID is the kid of the assertion the last token request carried.
func (f *svcFix) sentKeyID() string {
	f.t.Helper()
	reqs := f.idp.requests()
	if len(reqs) == 0 {
		f.t.Fatal("no token request was sent")
	}
	kid, _ := svcAssertionHeader(f.t, reqs[len(reqs)-1].Form.Get("client_assertion"))["kid"].(string)
	return kid
}

func TestServiceGrantKeyRoute_WriteStoresARecordAndItsPublicHalf(t *testing.T) {
	f := svcKeyRouteFix(t)
	k := f.postKey(clientassertion.AlgPS256, false, nil)
	rec, keys := f.storedRecord()
	if !rec.isKey() || rec.KeyID != k.KeyID || rec.CertificatePEM != k.CertificatePEM || rec.Alg != clientassertion.AlgPS256 ||
		rec.PrivateKey == "" || rec.StagedPrivateKey != "" || keys["certificate_pem"] == nil || !rec.destinationMatches(f.provider()) {
		t.Fatalf("the stored record = %+v", keys)
	}
	cert, err := clientassertion.ParseCertificate(k.CertificatePEM)
	if err != nil {
		t.Fatalf("the answer's certificate: %v", err)
	}
	if want := f.clock.Now().Add(365 * 24 * time.Hour).Truncate(time.Second); !cert.NotAfter.Equal(want) {
		t.Errorf("default end = %v, want one year from now (%v)", cert.NotAfter, want)
	}
	meta := f.secretMeta()
	if meta.Key == nil || meta.Key.KeyID != k.KeyID || meta.Key.X5TS256 != k.X5TS256 || meta.ValidUntil == nil ||
		!meta.ValidUntil.Equal(cert.NotAfter) || meta.StagedKey != nil || meta.StagedAt != nil {
		t.Fatalf("meta = %+v, want the key and its end date", meta)
	}
	row := f.lastSecretWriteRow()
	if row["outcome"] != "success" || row["operation"] != "write" || row["credential"] != "private_key" || row["key_id"] != k.KeyID ||
		row["alg"] != clientassertion.AlgPS256 || row["x5t_s256"] != k.X5TS256 ||
		row["key_not_after"] != cert.NotAfter.UTC().Format(time.RFC3339) {
		t.Errorf("success row = %v", row)
	}
	if strings.Contains(f.auditAll(), "PRIVATE KEY") {
		t.Error("an audit row carries the private key")
	}
	st := f.grantStatus()
	if st.Key == nil || st.Key.KeyID != k.KeyID || len(st.Key.JWKS) == 0 || st.Key.NotBefore.IsZero() {
		t.Errorf("status key = %+v, want the key with jwks and not_before", st.Key)
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentKeyID(); got != k.KeyID {
		t.Errorf("the mint signed with %q, want the generated key %q", got, k.KeyID)
	}
}

func TestServiceGrantKeyRoute_StageThenPromote(t *testing.T) {
	f := svcKeyRouteFix(t)
	first := f.postKey(clientassertion.AlgRS256, false, nil)
	until := f.clock.Now().Add(400 * 24 * time.Hour)
	second := f.postKey(clientassertion.AlgPS256, true, &until)
	rec, _ := f.storedRecord()
	if rec.KeyID != first.KeyID || rec.StagedKeyID != second.KeyID || rec.StagedPrivateKey == "" || rec.StagedAlg != clientassertion.AlgPS256 {
		t.Fatalf("after a stage the record = %+v", rec)
	}
	meta := f.secretMeta()
	if meta.Key == nil || meta.Key.KeyID != first.KeyID || meta.StagedKey == nil || meta.StagedKey.KeyID != second.KeyID ||
		meta.StagedAt == nil || meta.StagedValidUntil == nil || !meta.StagedValidUntil.Equal(until.Truncate(time.Second)) {
		t.Fatalf("meta after a stage = %+v", meta)
	}
	if row := f.lastSecretWriteRow(); row["operation"] != "stage" || row["key_id"] != second.KeyID {
		t.Errorf("stage row = %v", row)
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentKeyID(); got != first.KeyID {
		t.Fatalf("a staged key was used before promotion: kid %q", got)
	}

	f.mustServe(http.MethodPost, f.secretPath()+"/promote", nil, http.StatusNoContent)
	rec, _ = f.storedRecord()
	if rec.KeyID != second.KeyID || rec.Alg != clientassertion.AlgPS256 || rec.StagedPrivateKey != "" || rec.StagedKeyID != "" {
		t.Errorf("after a promote the record = %+v", rec)
	}
	meta = f.secretMeta()
	if meta.Key == nil || meta.Key.KeyID != second.KeyID || meta.StagedKey != nil || meta.StagedAt != nil ||
		meta.ValidUntil == nil || !meta.ValidUntil.Equal(until.Truncate(time.Second)) {
		t.Errorf("meta after a promote = %+v, want the staged key and its end date", meta)
	}
	if row := f.lastSecretWriteRow(); row["operation"] != "promote" || row["credential"] != "private_key" || row["key_id"] != second.KeyID {
		t.Errorf("promote row = %v", row)
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentKeyID(); got != second.KeyID {
		t.Errorf("after a promote the mint signed with %q, want %q", got, second.KeyID)
	}
}

func TestServiceGrantKeyRoute_PromoteRebuildsTheMetaFromTheRecord(t *testing.T) {
	f := svcKeyRouteFix(t)
	f.postKey(clientassertion.AlgRS256, false, nil)
	second := f.postKey(clientassertion.AlgRS256, true, nil)
	staged := f.clock.Now()
	// The meta lost its key halves, as a failed write or an older server's rewrite could leave it.
	if err := f.st.PutServiceGrantSecretMeta(context.Background(), f.uid, store.ServiceGrantSecretMeta{StagedAt: &staged}); err != nil {
		t.Fatalf("write the meta: %v", err)
	}
	f.mustServe(http.MethodPost, f.secretPath()+"/promote", nil, http.StatusNoContent)
	rec, _ := f.storedRecord()
	meta := f.secretMeta()
	if meta.Key == nil || meta.Key.KeyID != rec.KeyID || rec.KeyID != second.KeyID || meta.Key.CertificatePEM != rec.CertificatePEM ||
		meta.ValidUntil == nil || meta.StagedAt != nil {
		t.Errorf("meta = %+v, want it rebuilt from the promoted record (%s)", meta, rec.KeyID)
	}
}

func TestServiceGrantKeyRoute_Discard(t *testing.T) {
	f := svcKeyRouteFix(t)
	first := f.postKey(clientassertion.AlgRS256, false, nil)
	second := f.postKey(clientassertion.AlgRS256, true, nil)
	f.mustServe(http.MethodDelete, f.secretPath()+"/staged", nil, http.StatusNoContent)
	rec, keys := f.storedRecord()
	if rec.KeyID != first.KeyID || rec.StagedPrivateKey != "" || keys["staged_private_key"] != nil || keys["staged_key_id"] != nil {
		t.Errorf("after a discard the record = %v", keys)
	}
	meta := f.secretMeta()
	if meta.Key == nil || meta.Key.KeyID != first.KeyID || meta.StagedKey != nil || meta.StagedAt != nil || meta.ValidUntil == nil {
		t.Errorf("meta after a discard = %+v, want the current key kept", meta)
	}
	if row := f.lastSecretWriteRow(); row["operation"] != "discard" || row["credential"] != "private_key" || row["key_id"] != second.KeyID {
		t.Errorf("discard row = %v, want the discarded key's id %q", row, second.KeyID)
	}
}

func TestServiceGrantKeyRoute_NothingStagedKeepsTheKeyMeta(t *testing.T) {
	f := svcKeyRouteFix(t)
	first := f.postKey(clientassertion.AlgRS256, false, nil)
	staged := f.clock.Now()
	meta := f.secretMeta()
	meta.StagedAt, meta.StagedValidUntil = &staged, &staged // stale dates outliving a staged key
	if err := f.st.PutServiceGrantSecretMeta(context.Background(), f.uid, meta); err != nil {
		t.Fatalf("write the meta: %v", err)
	}
	for _, c := range []struct{ method, path string }{{http.MethodPost, "/promote"}, {http.MethodDelete, "/staged"}} {
		w := f.serve(c.method, f.secretPath()+c.path, nil)
		if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantNothingStaged {
			t.Fatalf("%s %s = %d %s, want 409 %s", c.method, c.path, w.Code, w.Body.String(), reasonServiceGrantNothingStaged)
		}
		got := f.secretMeta()
		if got.Key == nil || got.Key.KeyID != first.KeyID || got.ValidUntil == nil || got.StagedAt != nil {
			t.Errorf("%s: meta = %+v, want the key kept and the stale staged dates cleared", c.path, got)
		}
		_ = f.st.PutServiceGrantSecretMeta(context.Background(), f.uid, meta)
	}
}

func TestServiceGrantKeyRoute_RefusesTheOtherKind(t *testing.T) {
	f := svcKeyRouteFix(t)
	f.postKey(clientassertion.AlgRS256, false, nil)
	before, _ := f.storedRecord()
	w := f.serve(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret))
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantClientAuthMismatch {
		t.Fatalf("PUT secret on a key grant = %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceGrantClientAuthMismatch)
	}
	if after, _ := f.storedRecord(); after != before {
		t.Errorf("the refused secret write changed the record: %+v", after)
	}
	if len(f.keyWriteRows()) != 1 {
		t.Errorf("the refused secret write wrote a row: %v", f.keyWriteRows())
	}

	s := newSvcFixWithSecret(t) // a client secret grant
	s.srv.cfg.Store = &svcPeerStore{svcStore: s.st}
	w = s.serve(http.MethodPost, s.keyPath(), s.keyBody(clientassertion.AlgRS256, false, nil))
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantClientAuthMismatch {
		t.Fatalf("POST key on a secret grant = %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceGrantClientAuthMismatch)
	}
	if rec, _ := s.storedRecord(); rec.isKey() || rec.ClientSecret != svcClientSecret {
		t.Errorf("the refused key write changed the record: %+v", rec)
	}
}

func TestServiceGrantKeyRoute_StageSecretBesideAKeyRecordIsRefused(t *testing.T) {
	f := newSvcFix(t) // a secret grant whose stored record is still a key (switched back, no secret written yet)
	k := svcTestKey(t)
	f.sec.set(f.secretName(), svcRecordJSON2(f, serviceGrantRecord{V: 2, PrivateKey: k.PrivatePEM, CertificatePEM: k.CertificatePEM,
		KeyID: k.KeyID, Alg: k.Alg, X5TS256: k.X5TS256}))
	before, _ := f.storedRecord()
	w := f.serve(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil))
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantSecretMissing {
		t.Fatalf("stage a secret beside a key = %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceGrantSecretMissing)
	}
	if after, _ := f.storedRecord(); after != before {
		t.Errorf("the refused stage changed the record: %+v", after)
	}
}

func TestServiceGrantKeyRoute_StageNeedsACurrentKey(t *testing.T) {
	f := svcKeyRouteFix(t)
	w := f.serve(http.MethodPost, f.keyPath(), f.keyBody(clientassertion.AlgRS256, true, nil))
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantSecretMissing ||
		!strings.HasPrefix(svcBody(t, w)["error"].(string), "This provider has no key stored") {
		t.Fatalf("stage with no key = %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceGrantSecretMissing)
	}
	if f.sec.has(f.secretName()) {
		t.Error("a refused stage wrote a record")
	}
}

func TestServiceGrantKeyRoute_DestinationChangedWritesAFailureRow(t *testing.T) {
	f := svcKeyRouteFix(t)
	body := f.keyBody(clientassertion.AlgRS256, false, nil)
	body.ClientID = "another-client"
	w := f.serve(http.MethodPost, f.keyPath(), body)
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantDestinationChanged {
		t.Fatalf("POST key = %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceGrantDestinationChanged)
	}
	row := f.lastSecretWriteRow()
	if row["outcome"] != "failure" || row["reason"] != reasonServiceGrantDestinationChanged || row["credential"] != "private_key" {
		t.Errorf("failure row = %v", row)
	}
	if f.sec.has(f.secretName()) {
		t.Error("a refused key write wrote a record")
	}
}

func TestServiceGrantKeyRoute_RefusesABadAlgOrEndDate(t *testing.T) {
	f := svcKeyRouteFix(t)
	soon, far := f.clock.Now().Add(time.Hour), f.clock.Now().Add(4*365*24*time.Hour)
	for name, body := range map[string]postServiceGrantKeyRequest{
		"ES256":    f.keyBody("ES256", false, nil),
		"HS256":    f.keyBody("HS256", false, nil),
		"no alg":   f.keyBody("", false, nil),
		"one hour": f.keyBody(clientassertion.AlgRS256, false, &soon),
		"four yrs": f.keyBody(clientassertion.AlgRS256, false, &far),
	} {
		w := f.serve(http.MethodPost, f.keyPath(), body)
		got := svcBody(t, w)
		if msg, _ := got["error"].(string); w.Code != http.StatusBadRequest || got["reason"] != reasonServiceGrantKeyInvalid || !strings.HasPrefix(msg, "The alg") {
			t.Errorf("%s: %d %s, want 400 %s with a body starting \"The alg\"", name, w.Code, w.Body.String(), reasonServiceGrantKeyInvalid)
		}
	}
	if f.sec.has(f.secretName()) {
		t.Error("a refused key request wrote a record")
	}
}

func TestServiceGrantKeyRoute_AnOlderPeerRefusesTheWrite(t *testing.T) {
	f := svcKeyRouteFix(t)
	f.srv.cfg.Store = &svcPeerStore{svcStore: f.st, sessions: []store.DBClientSession{{Label: "wardynd/0.11.2/abc", SameRole: true}}}
	w := f.serve(http.MethodPost, f.keyPath(), f.keyBody(clientassertion.AlgRS256, false, nil))
	if w.Code != http.StatusServiceUnavailable || svcBody(t, w)["reason"] != reasonServiceGrantKeyPeerTooOld {
		t.Fatalf("POST key = %d %s, want 503 %s", w.Code, w.Body.String(), reasonServiceGrantKeyPeerTooOld)
	}
	if got := w.Header().Get("Retry-After"); got != "60" {
		t.Errorf("Retry-After = %q, want 60", got)
	}
	if f.sec.has(f.secretName()) {
		t.Error("a refused key write wrote a record")
	}
}

func TestServiceGrantKeyRoute_DeleteAndRemovalDropAKeyRecord(t *testing.T) {
	f := svcKeyRouteFix(t)
	f.postKey(clientassertion.AlgRS256, false, nil)
	f.mustServe(http.MethodDelete, f.secretPath(), nil, http.StatusNoContent)
	if f.sec.has(f.secretName()) {
		t.Error("the key record survived DELETE secret")
	}
	if meta := f.secretMeta(); meta.Key != nil || meta.ValidUntil != nil || meta.StagedKey != nil {
		t.Errorf("meta after a delete = %+v, want none", meta)
	}
	f.audit.mu.Lock()
	deletes := 0
	for _, ev := range f.audit.rows {
		if ev.Action == "model_provider.service_grant.secret_delete" && ev.Outcome == "success" {
			deletes++
		}
	}
	f.audit.mu.Unlock()
	if deletes != 1 {
		t.Errorf("secret_delete rows = %d, want 1", deletes)
	}

	g := svcKeyRouteFix(t)
	g.postKey(clientassertion.AlgRS256, false, nil)
	g.mustServe(http.MethodDelete, "/model-providers/"+g.provider().ID+"/service-grant", nil, http.StatusNoContent)
	if g.sec.has(g.secretName()) {
		t.Error("the key record survived the grant's removal")
	}
}

// The 201 answer is the key's public half: no private key in the body, for a current or a staged key.
func TestServiceGrantKeyRoute_AnswerHoldsNoPrivateKey(t *testing.T) {
	f := svcKeyRouteFix(t)
	for _, stage := range []bool{false, true} {
		w := f.serve(http.MethodPost, f.keyPath(), f.keyBody(clientassertion.AlgRS256, stage, nil))
		if w.Code != http.StatusCreated {
			t.Fatalf("POST key (stage %v) = %d %s, want 201", stage, w.Code, w.Body.String())
		}
		if strings.Contains(w.Body.String(), "PRIVATE KEY") {
			t.Errorf("the 201 answer (stage %v) carries the private key", stage)
		}
	}
}

// Only a super admin reaches the key route: a member and a security admin are refused before the handler, and the
// same request from an admin is served. The route is checked on the group mountServiceGrantRoutes is handed and on
// the production mount (mountModelProviderRoutes), so moving the mount off the operator-only group fails here.
func TestServiceGrantKeyRoute_OperatorOnly(t *testing.T) {
	mounts := map[string]func(s *Server, open, operatorOnly chi.Router){
		"service grant routes":  func(s *Server, _, operatorOnly chi.Router) { s.mountServiceGrantRoutes(operatorOnly) },
		"model provider routes": func(s *Server, open, operatorOnly chi.Router) { s.mountModelProviderRoutes(open, operatorOnly) },
	}
	for name, mount := range mounts {
		t.Run(name, func(t *testing.T) {
			f := svcKeyRouteFix(t)
			r := chi.NewRouter()
			mount(f.srv, r, r.With(f.srv.requireOperator))
			post := func(role string) int {
				b, _ := json.Marshal(f.keyBody(clientassertion.AlgRS256, false, nil))
				req := httptest.NewRequest(http.MethodPost, f.keyPath(), strings.NewReader(string(b)))
				req = req.WithContext(withHumanIdentity(req.Context(), "sub-"+role, role+"@corp.example", role, types.UserTypeStandard, nil, false))
				w := httptest.NewRecorder()
				r.ServeHTTP(w, req)
				return w.Code
			}
			for _, role := range []string{oidc.RoleUser, oidc.RoleSecurityAdmin} {
				if code := post(role); code != http.StatusForbidden {
					t.Errorf("POST key as %s = %d, want 403", role, code)
				}
			}
			if f.sec.has(f.secretName()) {
				t.Fatal("a refused caller stored a key")
			}
			if code := post(oidc.RoleAdmin); code != http.StatusCreated {
				t.Errorf("POST key as an admin = %d, want 201", code)
			}
		})
	}
}

// Once the grant no longer authenticates with a key, promoting or discarding a staged key is refused and leaves the
// record as it was; with private_key_jwt back, the same call goes through.
func TestServiceGrantKeyRoute_SettleRefusedAfterClientAuthChanged(t *testing.T) {
	setAuth := func(f *svcFix, auth string) {
		f.setRow(func(p *types.ModelProvider) {
			g := *p.OIDC.ServiceGrant
			g.ClientAuth = auth
			o := *p.OIDC
			o.ServiceGrant = &g
			p.OIDC = &o
		})
	}
	for _, c := range []struct{ name, method, path string }{{"promote", http.MethodPost, "/promote"}, {"discard", http.MethodDelete, "/staged"}} {
		f := svcKeyRouteFix(t)
		f.postKey(clientassertion.AlgRS256, false, nil)
		second := f.postKey(clientassertion.AlgRS256, true, nil)
		before, _ := f.storedRecord()
		setAuth(f, types.ServiceGrantClientAuthBasic)
		w := f.serve(c.method, f.secretPath()+c.path, nil)
		if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantClientAuthMismatch {
			t.Fatalf("%s with client_secret_basic = %d %s, want 409 %s", c.name, w.Code, w.Body.String(), reasonServiceGrantClientAuthMismatch)
		}
		if after, _ := f.storedRecord(); after != before || after.StagedKeyID != second.KeyID {
			t.Errorf("%s: the refused call changed the record (differs from before: %v): staged key id %q, want %q", c.name, after != before, after.StagedKeyID, second.KeyID)
		}
		setAuth(f, types.ServiceGrantClientAuthPrivateKeyJWT)
		f.mustServe(c.method, f.secretPath()+c.path, nil, http.StatusNoContent)
	}
}
