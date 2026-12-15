// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A grant's client secret rotated with an overlap: the staged second secret beside the current one, its
// promotion and discard, the token request that never falls back to it, and the advisory end date shown by
// status and setup.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// storedRecord is the grant's record as the secret store holds it, decoded, and its raw JSON keys.
func (f *svcFix) storedRecord() (serviceGrantRecord, map[string]any) {
	f.t.Helper()
	raw, err := f.sec.Get(context.Background(), f.secretName())
	if err != nil {
		f.t.Fatalf("read the record: %v", err)
	}
	rec, ok := parseServiceGrantRecord(raw)
	if !ok {
		f.t.Fatalf("the stored record does not parse: %s", raw)
	}
	var keys map[string]any
	_ = json.Unmarshal(raw, &keys)
	return rec, keys
}

// secretMeta is the dates the store keeps beside the grant's record.
func (f *svcFix) secretMeta() store.ServiceGrantSecretMeta {
	f.t.Helper()
	doc, err := f.st.ServiceGrantDoc(context.Background())
	if err != nil {
		f.t.Fatalf("read the grant doc: %v", err)
	}
	return doc.SecretMeta[f.uid]
}

// grantStatus is the provider's GET /model-providers service_grants entry.
func (f *svcFix) grantStatus() types.ServiceGrantStatus {
	f.t.Helper()
	p := f.provider()
	grants, _, err := f.srv.serviceGrantReadFields(context.Background(), &types.ModelProviders{Providers: []types.ModelProvider{p}})
	if err != nil {
		f.t.Fatalf("read fields: %v", err)
	}
	return grants[p.ID]
}

// secretOps is the operation of every secret_write success row, in order.
func (f *svcFix) secretOps() []string {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	var ops []string
	for _, ev := range f.audit.rows {
		if ev.Action != "model_provider.service_grant.secret_write" || ev.Outcome != "success" {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		op, _ := d["operation"].(string)
		ops = append(ops, op)
	}
	return ops
}

// stageBody is the secret route's body staging value, with an end date when until is set.
func (f *svcFix) stageBody(value string, until *time.Time) putServiceGrantSecretRequest {
	b := f.putSecretBody(value)
	b.Stage, b.ClientSecretValidUntil = true, until
	return b
}

func (f *svcFix) mustServe(method, path string, body any, want int) {
	f.t.Helper()
	if w := f.serve(method, path, body); w.Code != want {
		f.t.Fatalf("%s %s = %d %s, want %d", method, path, w.Code, w.Body.String(), want)
	}
}

// sentSecret is the client secret the last token request carried.
func (f *svcFix) sentSecret() string {
	f.t.Helper()
	reqs := f.idp.requests()
	if len(reqs) == 0 {
		f.t.Fatal("no token request was sent")
	}
	_, secret := svcBasic(f.t, reqs[len(reqs)-1].Header.Get("Authorization"))
	return secret
}

func TestServiceGrant_V1RecordReadsAsCurrentOnly(t *testing.T) {
	f := newSvcFixWithSecret(t) // a record as a server before staging wrote it: no staged field
	rec, keys := f.storedRecord()
	if rec.StagedClientSecret != "" || keys["staged_client_secret"] != nil {
		t.Fatalf("a v1 record read with a staged secret: %+v", keys)
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentSecret(); got != svcClientSecret {
		t.Fatalf("a v1 record sent %q, want its current secret", got)
	}
	if st := f.grantStatus(); st.Staged != nil || st.ClientSecretValidUntil != nil || st.ClientSecretExpiry != "" {
		t.Fatalf("a v1 record's status: %+v", st)
	}
}

func TestServiceGrant_StagedRecordRoundTrip(t *testing.T) {
	f := newSvcFix(t)
	f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret), http.StatusNoContent)
	until := f.clock.Now().Add(90 * 24 * time.Hour)
	f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, &until), http.StatusNoContent)

	rec, keys := f.storedRecord()
	// An older server's reader: v stays 1 and client_secret stays the current secret.
	if keys["v"] != float64(1) || keys["client_secret"] != svcClientSecret || keys["staged_client_secret"] != svcSecretTwo {
		t.Fatalf("the staged record's keys: %+v", keys)
	}
	if rec.ClientSecret != svcClientSecret || rec.StagedClientSecret != svcSecretTwo || !rec.destinationMatches(f.provider()) {
		t.Fatalf("the staged record read back as %+v", rec)
	}
	st := f.grantStatus()
	if st.Staged == nil || !st.Staged.StagedAt.Equal(f.clock.Now()) || st.Staged.ClientSecretValidUntil == nil ||
		!st.Staged.ClientSecretValidUntil.Equal(until) {
		t.Fatalf("status after a stage: %+v", st.Staged)
	}
	if !f.masked(svcClientSecret) || !f.masked(svcSecretTwo) {
		t.Fatal("both stored secrets are not masked")
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentSecret(); got != svcClientSecret {
		t.Fatalf("a token request with a staged secret sent %q, want the current one", got)
	}
	if ops := f.secretOps(); strings.Join(ops, ",") != "write,stage" {
		t.Fatalf("secret_write operations = %v", ops)
	}
	if text := f.auditAll(); strings.Contains(text, svcSecretTwo) || strings.Contains(text, svcClientSecret) {
		t.Fatal("an audit row carries a secret value")
	}
}

func TestServiceGrant_StageNeedsACurrentSecret(t *testing.T) {
	f := newSvcFix(t)
	w := f.serve(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil))
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantSecretMissing || f.sec.has(f.secretName()) {
		t.Fatalf("a stage with no record: %d %s", w.Code, w.Body.String())
	}
}

func TestServiceGrant_PromoteStagedSecret(t *testing.T) {
	f := newSvcFix(t)
	old := f.clock.Now().Add(5 * 24 * time.Hour)
	next := f.clock.Now().Add(180 * 24 * time.Hour)
	body := f.putSecretBody(svcClientSecret)
	body.ClientSecretValidUntil = &old
	f.mustServe(http.MethodPut, f.secretPath(), body, http.StatusNoContent)
	f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, &next), http.StatusNoContent)
	f.mustToken(serviceGrantTriggerRefresh) // a token cached under the old secret
	f.mustServe(http.MethodPost, f.secretPath()+"/promote", nil, http.StatusNoContent)

	rec, _ := f.storedRecord()
	if rec.ClientSecret != svcSecretTwo || rec.StagedClientSecret != "" {
		t.Fatalf("after a promotion the record is %+v", rec)
	}
	m := f.secretMeta()
	if m.ValidUntil == nil || !m.ValidUntil.Equal(next) || m.StagedAt != nil || m.StagedValidUntil != nil {
		t.Fatalf("after a promotion the dates are %+v, want the staged secret's own end date", m)
	}
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentSecret(); got != svcSecretTwo {
		t.Fatalf("the token request after a promotion sent %q", got)
	}
	f.sweep()
	if f.masked(svcClientSecret) || !f.masked(svcSecretTwo) {
		t.Fatal("after a promotion and a sweep the old secret is masked or the new one is not")
	}
	if ops := f.secretOps(); strings.Join(ops, ",") != "write,stage,promote" {
		t.Fatalf("secret_write operations = %v", ops)
	}
	w := f.serve(http.MethodPost, f.secretPath()+"/promote", nil)
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantNothingStaged {
		t.Fatalf("a second promotion: %d %s", w.Code, w.Body.String())
	}
}

func TestServiceGrant_DiscardStagedSecret(t *testing.T) {
	f := newSvcFix(t)
	until := f.clock.Now().Add(60 * 24 * time.Hour)
	body := f.putSecretBody(svcClientSecret)
	body.ClientSecretValidUntil = &until
	f.mustServe(http.MethodPut, f.secretPath(), body, http.StatusNoContent)
	f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil), http.StatusNoContent)
	f.mustServe(http.MethodDelete, f.secretPath()+"/staged", nil, http.StatusNoContent)

	rec, _ := f.storedRecord()
	if rec.ClientSecret != svcClientSecret || rec.StagedClientSecret != "" {
		t.Fatalf("after a discard the record is %+v", rec)
	}
	m := f.secretMeta()
	if m.ValidUntil == nil || !m.ValidUntil.Equal(until) || m.StagedAt != nil {
		t.Fatalf("after a discard the dates are %+v, want the current secret's kept", m)
	}
	f.sweep()
	if !f.masked(svcClientSecret) || f.masked(svcSecretTwo) {
		t.Fatal("after a discard and a sweep the discarded secret is masked or the current one is not")
	}
	if ops := f.secretOps(); strings.Join(ops, ",") != "write,stage,discard" {
		t.Fatalf("secret_write operations = %v", ops)
	}
	w := f.serve(http.MethodDelete, f.secretPath()+"/staged", nil)
	if w.Code != http.StatusConflict || svcBody(t, w)["reason"] != reasonServiceGrantNothingStaged {
		t.Fatalf("a second discard: %d %s", w.Code, w.Body.String())
	}
}

func TestServiceGrant_RefreshNeverFallsBackToStaged(t *testing.T) {
	f := newSvcFix(t)
	f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret), http.StatusNoContent)
	f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil), http.StatusNoContent)
	staged := "Basic " + base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(svcClientID)+":"+url.QueryEscape(svcSecretTwo)))
	f.idp.respond = func(_ int, r svcReq) svcAnswer {
		if r.Header.Get("Authorization") == staged {
			return svcAnswer{} // the staged secret would have been accepted
		}
		return svcOAuthError(401, "invalid_client")
	}
	if _, err := f.token(serviceGrantTriggerRefresh); err == nil {
		t.Fatal("a refused current secret still gave a token")
	}
	for _, r := range f.idp.requests() {
		if _, secret := svcBasic(t, r.Header.Get("Authorization")); secret != svcClientSecret {
			t.Fatalf("a token request sent %q; only the current secret may be sent", secret)
		}
	}
}

func TestServiceGrant_SecretExpiryWarningAndError(t *testing.T) {
	f := newSvcFix(t)
	now := f.clock.Now()
	setup := func() []SetupCheck {
		p := f.provider()
		sc := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{p}}}
		return f.srv.serviceGrantSecretExpiryChecks(context.Background(), sc, []SetupModelProvider{{ID: p.ID}})
	}
	for _, tc := range []struct {
		name   string
		until  time.Time
		expiry string
		check  string
	}{
		{"far", now.Add(30 * 24 * time.Hour), "", ""},
		{"within 14 days", now.Add(10 * 24 * time.Hour), serviceGrantSecretExpiring, "warn"},
		{"passed", now.Add(-time.Hour), serviceGrantSecretExpired, "fail"},
	} {
		body := f.putSecretBody(svcClientSecret)
		body.ClientSecretValidUntil = &tc.until
		f.mustServe(http.MethodPut, f.secretPath(), body, http.StatusNoContent)
		st := f.grantStatus()
		if st.ClientSecretValidUntil == nil || !st.ClientSecretValidUntil.Equal(tc.until) || st.ClientSecretExpiry != tc.expiry {
			t.Fatalf("%s: status %v %q, want %q", tc.name, st.ClientSecretValidUntil, st.ClientSecretExpiry, tc.expiry)
		}
		checks := setup()
		switch {
		case tc.check == "" && len(checks) != 0:
			t.Fatalf("%s: setup rows %+v, want none", tc.name, checks)
		case tc.check != "" && (len(checks) != 1 || checks[0].Status != tc.check || checks[0].Blocking):
			t.Fatalf("%s: setup rows %+v, want one non-blocking %s", tc.name, checks, tc.check)
		}
	}
	// The date is advisory: a passed one refuses nothing.
	f.mustToken(serviceGrantTriggerRefresh)
	if got := f.sentSecret(); got != svcClientSecret {
		t.Fatalf("a secret past its end date sent %q", got)
	}
}

func TestServiceGrant_RewriteClearsValidUntilAndStaged(t *testing.T) {
	f := newSvcFix(t)
	until := f.clock.Now().Add(10 * 24 * time.Hour)
	body := f.putSecretBody(svcClientSecret)
	body.ClientSecretValidUntil = &until
	f.mustServe(http.MethodPut, f.secretPath(), body, http.StatusNoContent)
	f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, &until), http.StatusNoContent)
	f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcSecretThree), http.StatusNoContent)

	if m := f.secretMeta(); m != (store.ServiceGrantSecretMeta{}) {
		t.Fatalf("a write without an end date kept %+v", m)
	}
	rec, _ := f.storedRecord()
	if rec.ClientSecret != svcSecretThree || rec.StagedClientSecret != "" {
		t.Fatalf("a plain write left %+v", rec)
	}
	if st := f.grantStatus(); st.ClientSecretValidUntil != nil || st.ClientSecretExpiry != "" || st.Staged != nil {
		t.Fatalf("status after a plain write: %+v", st)
	}
	if !strings.Contains(f.auditText(), `"staged_dropped":true`) {
		t.Fatal("the plain write that dropped a staged secret does not say so")
	}
	f.mustServe(http.MethodDelete, f.secretPath(), nil, http.StatusNoContent)
	if m := f.secretMeta(); m != (store.ServiceGrantSecretMeta{}) {
		t.Fatalf("a deleted record left its dates %+v", m)
	}
}

// secretWriteRows is the data of every secret_write row for op, whatever its outcome, with its outcome under "outcome".
func (f *svcFix) secretWriteRows(op string) []map[string]any {
	f.audit.mu.Lock()
	defer f.audit.mu.Unlock()
	var rows []map[string]any
	for _, ev := range f.audit.rows {
		if ev.Action != "model_provider.service_grant.secret_write" {
			continue
		}
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		if d["operation"] == op {
			d["outcome"] = ev.Outcome
			rows = append(rows, d)
		}
	}
	return rows
}

func TestServiceGrant_DatesWriteFailureStillAudits(t *testing.T) {
	errDates := errors.New("dates store down")
	cases := []struct {
		op      string
		prep    func(f *svcFix)
		act     func(f *svcFix) *httptest.ResponseRecorder
		outcome string
		dates   string
	}{
		{"write", func(f *svcFix) {}, func(f *svcFix) *httptest.ResponseRecorder {
			return f.serve(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret))
		}, "success", "failed"},
		{"stage", func(f *svcFix) {
			f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret), http.StatusNoContent)
		}, func(f *svcFix) *httptest.ResponseRecorder {
			return f.serve(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil))
		}, "success", "failed"},
		{"discard", func(f *svcFix) {
			f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret), http.StatusNoContent)
			f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil), http.StatusNoContent)
		}, func(f *svcFix) *httptest.ResponseRecorder {
			return f.serve(http.MethodDelete, f.secretPath()+"/staged", nil)
		}, "success", "failed"},
		// The dates are stored once the record has changed, so a promotion's dates failure is a success row too.
		{"promote", func(f *svcFix) {
			f.mustServe(http.MethodPut, f.secretPath(), f.putSecretBody(svcClientSecret), http.StatusNoContent)
			f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, nil), http.StatusNoContent)
		}, func(f *svcFix) *httptest.ResponseRecorder {
			return f.serve(http.MethodPost, f.secretPath()+"/promote", nil)
		}, "success", "failed"},
	}
	for _, c := range cases {
		t.Run(c.op, func(t *testing.T) {
			f := newSvcFix(t)
			c.prep(f)
			f.st.metaErr = func() error { return errDates }
			before := len(f.secretWriteRows(c.op))
			w := c.act(f)
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("%s with a failing dates write = %d %s, want 500", c.op, w.Code, w.Body.String())
			}
			rows := f.secretWriteRows(c.op)
			if len(rows) != before+1 {
				t.Fatalf("%s left %d rows, want exactly one more than %d", c.op, len(rows), before)
			}
			got := rows[len(rows)-1]
			if got["outcome"] != c.outcome || got["dates"] != c.dates {
				t.Fatalf("%s row = %+v, want outcome %s and dates %s", c.op, got, c.outcome, c.dates)
			}
			for _, secret := range []string{svcClientSecret, svcSecretTwo} {
				if strings.Contains(f.auditAll(), secret) {
					t.Fatalf("an audit row carries a secret value")
				}
			}
		})
	}
}

// A promotion whose record write fails leaves both secrets with their own end dates, so the promotion retries
// with the staged date and a discard keeps the current secret's date.
func TestServiceGrant_FailedPromotionKeepsEachSecretsDate(t *testing.T) {
	for _, retry := range []string{"promote", "discard"} {
		t.Run(retry, func(t *testing.T) {
			f := newSvcFix(t)
			current := f.clock.Now().Add(20 * 24 * time.Hour)
			staged := f.clock.Now().Add(90 * 24 * time.Hour)
			body := f.putSecretBody(svcClientSecret)
			body.ClientSecretValidUntil = &current
			f.mustServe(http.MethodPut, f.secretPath(), body, http.StatusNoContent)
			f.mustServe(http.MethodPut, f.secretPath(), f.stageBody(svcSecretTwo, &staged), http.StatusNoContent)

			f.sec.putErr = errors.New("secret store down")
			if w := f.serve(http.MethodPost, f.secretPath()+"/promote", nil); w.Code != http.StatusInternalServerError {
				t.Fatalf("a promotion with a failing record write = %d %s, want 500", w.Code, w.Body.String())
			}
			m := f.secretMeta()
			if m.ValidUntil == nil || !m.ValidUntil.Equal(current) || m.StagedAt == nil || m.StagedValidUntil == nil || !m.StagedValidUntil.Equal(staged) {
				t.Fatalf("after a failed record write the dates are %+v, want each secret's own", m)
			}
			rec, _ := f.storedRecord()
			if rec.ClientSecret != svcClientSecret || rec.StagedClientSecret != svcSecretTwo {
				t.Fatalf("after a failed record write the record is %+v", rec)
			}
			if rows := f.secretWriteRows("promote"); len(rows) != 0 {
				t.Fatalf("a promotion that changed nothing wrote rows: %+v", rows)
			}

			f.sec.putErr = nil
			if retry == "promote" {
				f.mustServe(http.MethodPost, f.secretPath()+"/promote", nil, http.StatusNoContent)
			} else {
				f.mustServe(http.MethodDelete, f.secretPath()+"/staged", nil, http.StatusNoContent)
			}
			want, wantSecret := current, svcClientSecret
			if retry == "promote" {
				want, wantSecret = staged, svcSecretTwo
			}
			m = f.secretMeta()
			if m.ValidUntil == nil || !m.ValidUntil.Equal(want) || m.StagedAt != nil || m.StagedValidUntil != nil {
				t.Fatalf("after the %s the dates are %+v, want %v and no stage", retry, m, want)
			}
			if st := f.grantStatus(); st.Staged != nil || st.ClientSecretValidUntil == nil || !st.ClientSecretValidUntil.Equal(want) {
				t.Fatalf("after the %s the status shows %+v", retry, st)
			}
			rec, _ = f.storedRecord()
			if rec.ClientSecret != wantSecret || rec.StagedClientSecret != "" {
				t.Fatalf("after the %s the record is %+v", retry, rec)
			}
		})
	}
}
