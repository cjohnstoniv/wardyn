// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// dateSecrets is a memSecrets that keeps the advisory date a Put's context carries, as the pg store does on the
// row, and answers it from Metadata. Only the shared (operator) namespace is tracked.
type dateSecrets struct {
	secretstore.Store
	owner string
	mu    *sync.Mutex
	dates map[string]time.Time
}

func newDateSecrets() *dateSecrets {
	return &dateSecrets{
		Store: &memSecrets{m: map[string][]byte{}, owned: map[string]map[string][]byte{}},
		mu:    &sync.Mutex{}, dates: map[string]time.Time{},
	}
}

func (d *dateSecrets) For(owner string) secretstore.Store {
	return &dateSecrets{Store: d.Store.For(owner), owner: owner, mu: d.mu, dates: d.dates}
}

func (d *dateSecrets) Put(ctx context.Context, name string, v []byte) error {
	if err := d.Store.Put(ctx, name, v); err != nil {
		return err
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if at, ok := secretstore.ValidUntilFrom(ctx); ok && d.owner == "" {
		d.dates[name] = at
	} else {
		delete(d.dates, name)
	}
	return nil
}

func (d *dateSecrets) MarkUsed(context.Context, string) error { return nil }

func (d *dateSecrets) Metadata(_ context.Context, names []string) ([]secretstore.Meta, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []secretstore.Meta
	for _, n := range names {
		m := secretstore.Meta{Owner: d.owner, Name: n, Store: "pg"}
		if at, ok := d.dates[n]; ok {
			m.ValidUntil = &at
		}
		out = append(out, m)
	}
	return out, nil
}

func (d *dateSecrets) MetadataEverywhere(ctx context.Context, names []string, _, _ int) ([]secretstore.Meta, error) {
	return d.Metadata(ctx, names)
}

func (d *dateSecrets) MetadataTotals(context.Context, []string) (secretstore.MetaTotals, error) {
	return secretstore.MetaTotals{}, nil
}

func listSharedBody(t *testing.T, srv *Server, who *http.Cookie) (names []string, items []secretListItem) {
	t.Helper()
	w := doSSO(t, srv, http.MethodGet, "/api/v1/shared-secrets", who, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /shared-secrets = %d %s", w.Code, w.Body)
	}
	var out struct {
		Names []string         `json:"names"`
		Items []secretListItem `json:"items"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Names, out.Items
}

// PUT /shared-secrets/{name} stores the advisory date, the list shows it in items beside the unchanged names, a
// PUT without it clears it, and the secret is served either way.
func TestSharedSecretValidUntil_PutListAndClear(t *testing.T) {
	sec := newDateSecrets()
	_, srv := secretsRBACServer(t, &memSecrets{})
	srv.cfg.Secrets = sec
	admin := ssoSession(t, "admin-1", "admin@corp.example", oidc.RoleAdmin)

	put := func(body string) int {
		return doSSO(t, srv, http.MethodPut, "/api/v1/shared-secrets/svc-token", admin, body).Code
	}
	if code := put(`{"value":"explicit-route-secret-value","valid_until":"2027-03-01T10:00:00+02:00"}`); code != http.StatusNoContent {
		t.Fatalf("PUT with valid_until = %d", code)
	}
	want := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
	names, items := listSharedBody(t, srv, admin)
	if len(names) != 1 || names[0] != "svc-token" || len(items) != 1 || items[0].Name != "svc-token" ||
		items[0].ValidUntil == nil || !items[0].ValidUntil.Equal(want) {
		t.Fatalf("list = names %v items %+v, want svc-token with valid_until %v", names, items, want)
	}
	if v, err := sec.For("").Get(context.Background(), "svc-token"); err != nil || string(v) != "explicit-route-secret-value" {
		t.Fatalf("the secret is not served: %q, %v", v, err)
	}
	if code := put(explicitValue); code != http.StatusNoContent {
		t.Fatalf("PUT without valid_until = %d", code)
	}
	if _, items = listSharedBody(t, srv, admin); len(items) != 1 || items[0].ValidUntil != nil {
		t.Fatalf("items after a PUT without a date = %+v, want none", items)
	}
	if code := put(`{"value":"explicit-route-secret-value","valid_until":null}`); code != http.StatusNoContent {
		t.Fatalf("PUT with a null valid_until = %d", code)
	}
}

// A malformed date is refused with nothing stored, and the personal and legacy routes refuse a date outright
// instead of dropping it unseen.
func TestSharedSecretValidUntil_Refusals(t *testing.T) {
	sec := newDateSecrets()
	_, srv := secretsRBACServer(t, &memSecrets{})
	srv.cfg.Secrets = sec
	admin := ssoSession(t, "admin-1", "admin@corp.example", oidc.RoleAdmin)
	dated := func(until string) string {
		return `{"value":"explicit-route-secret-value","valid_until":"` + until + `"}`
	}
	for _, c := range []struct{ path, body string }{
		{"/api/v1/shared-secrets/svc-token", dated("next spring")},
		{"/api/v1/shared-secrets/svc-token", dated("")},
		{"/api/v1/shared-secrets/svc-token", dated("2027-03-01")},
		{"/api/v1/me/secrets/own-token", dated("2027-03-01T00:00:00Z")},
		{"/api/v1/secrets/legacy-token", dated("2027-03-01T00:00:00Z")},
	} {
		if w := doSSO(t, srv, http.MethodPut, c.path, admin, c.body); w.Code != http.StatusBadRequest {
			t.Errorf("PUT %s %s = %d %s, want 400", c.path, c.body, w.Code, w.Body)
		}
	}
	if names, _ := sec.For("").List(context.Background()); len(names) != 0 {
		t.Errorf("a refused write stored %v", names)
	}
}

// A store that keeps no row metadata still lists the names, with no dates.
func TestSharedSecretValidUntil_ListWithoutMetadata(t *testing.T) {
	sec := &memSecrets{m: map[string][]byte{"svc-token": []byte("explicit-route-secret-value")}, owned: map[string]map[string][]byte{}}
	_, srv := secretsRBACServer(t, sec)
	admin := ssoSession(t, "admin-1", "admin@corp.example", oidc.RoleAdmin)
	names, items := listSharedBody(t, srv, admin)
	if len(names) != 1 || len(items) != 1 || items[0].Name != "svc-token" || items[0].ValidUntil != nil {
		t.Fatalf("list = %v %+v", names, items)
	}
}

// The setup rows: nothing before the window, a warning from 14 days out to the date, a failure once it has
// passed, and nothing for a secret with no date.
func TestSharedSecretValidUntilChecks_Grading(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }
	day := 24 * time.Hour
	for _, c := range []struct {
		name         string
		until        *time.Time
		wantStatus   string
		wantCauseKey string
	}{
		{"no-date", nil, "", ""},
		{"far", at(14*day + time.Second), "", ""},
		{"at-window", at(14 * day), "warn", causeSharedSecretValidUntilSoon},
		{"tomorrow", at(day), "warn", causeSharedSecretValidUntilSoon},
		{"this-instant", at(0), "fail", causeSharedSecretValidUntilPassed},
		{"passed", at(-day), "fail", causeSharedSecretValidUntilPassed},
	} {
		rows := sharedSecretValidUntilChecks([]secretstore.Meta{{Name: c.name, ValidUntil: c.until}}, now)
		if c.wantStatus == "" {
			if len(rows) != 0 {
				t.Errorf("%s: rows = %+v, want none", c.name, rows)
			}
			continue
		}
		if len(rows) != 1 || rows[0].Status != c.wantStatus || rows[0].Cause != c.wantCauseKey || rows[0].Blocking ||
			rows[0].ID != "shared_secret_valid_until:"+c.name {
			t.Errorf("%s: rows = %+v, want one %s row (%s), never blocking", c.name, rows, c.wantStatus, c.wantCauseKey)
		}
	}
}

// GET /setup/status carries the rows for an operator, built from what PUT stored, and the secret is still listed.
func TestSharedSecretValidUntil_SetupStatusRows(t *testing.T) {
	sec := newDateSecrets()
	_, srv := secretsRBACServer(t, &memSecrets{})
	srv.cfg.Secrets = sec
	admin := ssoSession(t, "admin-1", "admin@corp.example", oidc.RoleAdmin)
	now := time.Now()
	for name, until := range map[string]time.Time{"soon-token": now.Add(3 * 24 * time.Hour), "lapsed-token": now.Add(-24 * time.Hour), "later-token": now.Add(365 * 24 * time.Hour)} {
		body := `{"value":"explicit-route-secret-value","valid_until":"` + until.UTC().Format(time.RFC3339) + `"}`
		if w := doSSO(t, srv, http.MethodPut, "/api/v1/shared-secrets/"+name, admin, body); w.Code != http.StatusNoContent {
			t.Fatalf("PUT %s = %d %s", name, w.Code, w.Body)
		}
	}
	w := doSSO(t, srv, http.MethodGet, "/api/v1/setup/status", admin, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /setup/status = %d %s", w.Code, w.Body)
	}
	var out struct {
		Checks []SetupCheck `json:"checks"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, c := range out.Checks {
		if len(c.ID) > len("shared_secret_valid_until:") && c.ID[:len("shared_secret_valid_until:")] == "shared_secret_valid_until:" {
			got[c.ID] = c.Status
		}
	}
	want := map[string]string{"shared_secret_valid_until:soon-token": "warn", "shared_secret_valid_until:lapsed-token": "fail"}
	if len(got) != len(want) || got["shared_secret_valid_until:soon-token"] != "warn" || got["shared_secret_valid_until:lapsed-token"] != "fail" {
		t.Fatalf("shared secret rows = %v, want %v", got, want)
	}
}

// The two dates travel on separate context keys, so a write that names one never sets the other.
func TestSharedSecretValidUntil_NotTheDeleteDate(t *testing.T) {
	ctx := secretstore.WithValidUntil(context.Background(), time.Now())
	if _, ok := secretstore.ExpiryFrom(ctx); ok {
		t.Error("a valid-until date reads back as an expiry")
	}
	ctx = secretstore.WithExpiry(context.Background(), time.Now())
	if _, ok := secretstore.ValidUntilFrom(ctx); ok {
		t.Error("an expiry reads back as a valid-until date")
	}
}
