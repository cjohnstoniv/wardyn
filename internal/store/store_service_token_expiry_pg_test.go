// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_WarnExpiringServiceTokens pins the expiry sweep's rule on the database clock: a service identity's API
// token that expires within the window gets one service_identity.token.expiring row, however many passes run; a
// revoked one, one past the window's edge, one already expired, a person's token, one of a suspended identity, one
// ended by a revocation cut of its sponsor and one whose whole lifetime is shorter than the window get none.
func TestPG_WarnExpiringServiceTokens(t *testing.T) {
	pool := runsPGPoolIsolated(t) // the sweep reads every token in the database
	ctx := context.Background()
	st := store.NewPG(pool)
	const sponsor = "sub-sponsor"
	const window = 14 * 24 * time.Hour
	sponsors := map[string]string{}
	// newIdentity creates a service identity whose sponsor, a bound login identity, has held it for 60 days, so the
	// tokens below, minted 30 days ago, are after its sponsor_since.
	newIdentity := func(name, sponsor string) {
		t.Helper()
		if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sponsor, Issuer: "https://issuer.test", Email: sponsor + "@corp.example"}, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: name, Sponsor: sponsor, UserType: types.UserTypeStandard, CreatedBy: "admin"}); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE service_identities SET sponsor_since = now() - interval '60 days' WHERE name = $1`, name); err != nil {
			t.Fatal(err)
		}
		sponsors[name] = sponsor
	}
	newIdentity("expiry-bot", sponsor)
	// mint makes a token of the principal, then dates its mint 30 days back and moves its expiry to the SQL
	// expression, on the database clock.
	mint := func(principal, expiresSQL string) uuid.UUID {
		t.Helper()
		exp := time.Now().UTC().Add(80 * 24 * time.Hour)
		tok := types.APIToken{ID: uuid.New(), Principal: principal, Role: "user", UserType: types.UserTypeStandard, Name: "ci", ExpiresAt: &exp}
		var err error
		if name, ok := strings.CutPrefix(principal, types.ServicePrincipalPrefix); ok {
			_, err = st.CreateServiceToken(ctx, name, sponsors[name], 20, tok, "wdn_"+uuid.NewString())
		} else {
			tok.GroupsTruncated = new(bool)
			_, err = st.CreateAPIToken(ctx, tok, "wdn_"+uuid.NewString())
		}
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at = now() - interval '30 days', expires_at = `+expiresSQL+` WHERE id = $1`, tok.ID); err != nil {
			t.Fatal(err)
		}
		return tok.ID
	}
	rows := func(id uuid.UUID) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_events WHERE action = 'service_identity.token.expiring' AND target = $1`, id.String()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	svc := types.ServicePrincipalPrefix + "expiry-bot"
	soon := mint(svc, `now() + interval '1 day'`)
	inside := mint(svc, `now() + interval '14 days' - interval '1 minute'`)
	outside := mint(svc, `now() + interval '14 days' + interval '1 minute'`)
	expired := mint(svc, `now() - interval '1 minute'`)
	revoked := mint(svc, `now() + interval '1 day'`)
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET revoked_at = now() WHERE id = $1`, revoked); err != nil {
		t.Fatal(err)
	}
	person := mint("person-"+uuid.NewString(), `now() + interval '1 day'`)
	// A token minted two days ago that expires tomorrow lives three days, less than the 14-day window.
	short := mint(svc, `now() + interval '1 day'`)
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at = now() - interval '2 days' WHERE id = $1`, short); err != nil {
		t.Fatal(err)
	}
	newIdentity("paused-bot", sponsor)
	suspended := mint(types.ServicePrincipalPrefix+"paused-bot", `now() + interval '1 day'`)
	if _, err := pool.Exec(ctx, `UPDATE service_identities SET suspended_at = now(), suspended_by = 'admin' WHERE name = 'paused-bot'`); err != nil {
		t.Fatal(err)
	}
	// A revocation cut of the sponsor after the mint ends the token, as authentication reads it, without revoked_at.
	newIdentity("cut-bot", "sub-cut-sponsor")
	cut := mint(types.ServicePrincipalPrefix+"cut-bot", `now() + interval '1 day'`)
	if _, err := pool.Exec(ctx, `INSERT INTO oidc_session_revocations (sub, revoked_at) VALUES ('sub-cut-sponsor', clock_timestamp())`); err != nil {
		t.Fatal(err)
	}

	for pass := range 2 {
		n, err := st.WarnExpiringServiceTokens(ctx, window, 100, nil)
		if err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
		if want := []int{2, 0}[pass]; n != want {
			t.Errorf("pass %d warned %d tokens, want %d", pass, n, want)
		}
	}
	for _, c := range []struct {
		name string
		id   uuid.UUID
		want int
	}{
		{"a day from expiry", soon, 1},
		{"a minute inside the window", inside, 1},
		{"a minute past the window", outside, 0},
		{"already expired", expired, 0},
		{"revoked", revoked, 0},
		{"a person's token", person, 0},
		{"a lifetime shorter than the window", short, 0},
		{"a suspended identity's token", suspended, 0},
		{"ended by a revocation cut of its sponsor", cut, 0},
	} {
		if got := rows(c.id); got != c.want {
			t.Errorf("%s: %d service_identity.token.expiring rows after two passes, want %d", c.name, got, c.want)
		}
	}

	var identity, rowSponsor, actor string
	var warnedAt *time.Time
	if err := pool.QueryRow(ctx, `SELECT e.data->>'service_identity', e.data->>'sponsor', e.actor, t.expiry_warned_at
		FROM audit_events e JOIN api_tokens t ON t.id::text = e.target
		WHERE e.action = 'service_identity.token.expiring' AND e.target = $1`, soon.String()).Scan(&identity, &rowSponsor, &actor, &warnedAt); err != nil {
		t.Fatal(err)
	}
	if identity != "expiry-bot" || rowSponsor != sponsor || actor != "wardyn/service-token-expiry" || warnedAt == nil {
		t.Errorf("row = identity %q sponsor %q actor %q, token warned at %v; want expiry-bot, %s, wardyn/service-token-expiry and a stamp",
			identity, rowSponsor, actor, warnedAt, sponsor)
	}

	// A token revoked before it enters the window is never warned once it does.
	later := mint(svc, `now() + interval '20 days'`)
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET revoked_at = now(), expires_at = now() + interval '1 day' WHERE id = $1`, later); err != nil {
		t.Fatal(err)
	}
	if _, err := st.WarnExpiringServiceTokens(ctx, window, 100, nil); err != nil {
		t.Fatal(err)
	}
	if got := rows(later); got != 0 {
		t.Errorf("a token revoked before it entered the window has %d rows, want 0", got)
	}
}

// TestPG_WarnExpiringServiceTokens_EnqueuesTheNotice: the warn transaction writes one sponsor notice row per channel
// that sets service_token_expiring, none for a channel that does not, and no second row on a later pass.
func TestPG_WarnExpiringServiceTokens_EnqueuesTheNotice(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	cfg, err := notify.Parse(`{"channels":[
		{"id":"approvers","type":"webhook","url":"http://127.0.0.1:9/a"},
		{"id":"owners","type":"webhook","url":"http://127.0.0.1:9/b","service_token_expiring":true}]}`)
	if err != nil {
		t.Fatal(err)
	}
	notify.SetActive(cfg, nil)
	t.Cleanup(func() { notify.SetActive(nil, nil) })
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-sponsor", Issuer: "https://issuer.test", Email: "sponsor@corp.example"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "notice-bot", Sponsor: "sub-sponsor", UserType: types.UserTypeStandard, CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(24 * time.Hour)
	tok := types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + "notice-bot", Role: "user", UserType: types.UserTypeStandard, Name: "ci", ExpiresAt: &exp}
	if _, err := st.CreateServiceToken(ctx, "notice-bot", "sub-sponsor", 20, tok, "wdn_"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	// A token that has lived longer than the window: minted 30 days ago, under a sponsor of 60.
	if _, err := pool.Exec(ctx, `UPDATE service_identities SET sponsor_since = now() - interval '60 days' WHERE name = 'notice-bot'`); err != nil {
		t.Fatal(err)
	}
	// The token was minted under the sponsorship it names: it moves with it.
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET sponsor_since = (SELECT sponsor_since FROM service_identities WHERE name = 'notice-bot') WHERE principal = 'service:notice-bot'`); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE api_tokens SET created_at = now() - interval '30 days' WHERE id = $1`, tok.ID); err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		if _, err := st.WarnExpiringServiceTokens(ctx, 14*24*time.Hour, 100, nil); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}
	rows, err := pool.Query(ctx, `SELECT channel, identity, sponsor, state, expires_at FROM service_token_notifications WHERE token_id = $1`, tok.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	for rows.Next() {
		var channel, identity, sponsor, state string
		var expiresAt time.Time
		if err := rows.Scan(&channel, &identity, &sponsor, &state, &expiresAt); err != nil {
			t.Fatal(err)
		}
		n++
		if channel != "owners" || identity != "notice-bot" || sponsor != "sub-sponsor" || state != "pending" || expiresAt.Sub(exp).Abs() > time.Second {
			t.Errorf("notice row = %s %s %s %s %v; want owners notice-bot sub-sponsor pending %v", channel, identity, sponsor, state, expiresAt, exp)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("%d notice rows after two passes, want 1 (the opted-in channel's)", n)
	}
}
