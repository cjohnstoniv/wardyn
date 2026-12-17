// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tokenNoticeFixture is an isolated database with notifications configured from channelsJSON, and one service
// identity, sponsored by sponsor (a bound login identity with no email in people), holding an API token minted 30
// days ago that expires in a day, warned once.
func tokenNoticeFixture(t *testing.T, channelsJSON, sponsor string) (*pgxpool.Pool, *notify.Config, uuid.UUID) {
	t.Helper()
	pool := isolatedPool(t)
	ctx := context.Background()
	cfg, err := notify.Parse(`{"channels":[` + channelsJSON + `]}`)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	notify.SetActive(cfg, &recorder{})
	t.Cleanup(func() { notify.SetActive(nil, nil) })
	st := store.NewPG(pool)
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: sponsor, Issuer: "https://issuer.example.com"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "notice-bot", Sponsor: sponsor, UserType: types.UserTypeStandard, CreatedBy: "admin"}); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(24 * time.Hour)
	tok := types.APIToken{ID: uuid.New(), Principal: types.ServicePrincipalPrefix + "notice-bot", Role: "user", UserType: types.UserTypeStandard, Name: "ci", ExpiresAt: &exp}
	if _, err := st.CreateServiceToken(ctx, "notice-bot", sponsor, 20, tok, "wdn_"+uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	// The sweep warns only a token that has lived longer than its window: date the mint 30 days back, under a
	// sponsor of 60.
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
	if n, err := st.WarnExpiringServiceTokens(ctx, 14*24*time.Hour, 100, nil); err != nil || n != 1 {
		t.Fatalf("WarnExpiringServiceTokens = %d, %v; want 1 token warned", n, err)
	}
	return pool, cfg, tok.ID
}

// noticeRow is one service_token_notifications row's state and error class.
func noticeRow(t *testing.T, pool *pgxpool.Pool, tokenID uuid.UUID, channel string) (state, lastError string) {
	t.Helper()
	if err := pool.QueryRow(context.Background(), `SELECT state, last_error FROM service_token_notifications WHERE token_id = $1 AND channel = $2`,
		tokenID, channel).Scan(&state, &lastError); err != nil {
		t.Fatalf("read the %s notice row: %v", channel, err)
	}
	return state, lastError
}

// TestServiceTokenWorker_DeliversTheEnqueuedNotice: the warn transaction's outbox row is claimed and delivered through
// a webhook channel as wardyn.service_token.v1, once, and the row ends sent.
func TestServiceTokenWorker_DeliversTheEnqueuedNotice(t *testing.T) {
	var mu sync.Mutex
	var bodies [][]byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		bodies = append(bodies, b)
		mu.Unlock()
	}))
	defer srv.Close()
	pool, cfg, tokenID := tokenNoticeFixture(t, `{"id":"owners","type":"webhook","url":`+strconv.Quote(srv.URL)+`,"service_token_expiring":true}`, "sub-sponsor")
	w := notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg})
	for pass := range 2 {
		if _, err := w.Tick(context.Background()); err != nil {
			t.Fatalf("tick %d: %v", pass, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(bodies) != 1 {
		t.Fatalf("%d deliveries, want 1", len(bodies))
	}
	var got map[string]any
	if err := json.Unmarshal(bodies[0], &got); err != nil {
		t.Fatal(err)
	}
	if got["schema"] != notify.ServiceTokenSchemaV1 || got["event"] != "service_token.expiring" || got["service_identity"] != "notice-bot" ||
		got["sponsor"] != "sub-sponsor" || got["token_id_prefix"] != tokenID.String()[:8] {
		t.Errorf("body = %s", bodies[0])
	}
	if state, _ := noticeRow(t, pool, tokenID, "owners"); state != "sent" {
		t.Errorf("row state = %q, want sent", state)
	}
}

// TestServiceTokenWorker_SponsorWithNoEmailIsSkipped: an smtp channel whose sponsor has no email in people is skipped
// on the first claim and recorded as no_recipient, never retried and never dead.
func TestServiceTokenWorker_SponsorWithNoEmailIsSkipped(t *testing.T) {
	pool, cfg, tokenID := tokenNoticeFixture(t,
		`{"id":"mail","type":"smtp","host":"127.0.0.1","port":1,"from":"wardyn@example.com","to":["ops@example.com"],"service_token_expiring":true}`,
		"sub-no-email")
	w := notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg})
	if n, err := w.Tick(context.Background()); err != nil || n != 1 {
		t.Fatalf("tick = %d, %v; want 1 row claimed", n, err)
	}
	if state, class := noticeRow(t, pool, tokenID, "mail"); state != "cancelled" || class != "no_recipient" {
		t.Errorf("row = %q %q, want cancelled no_recipient", state, class)
	}
	if n, err := w.Tick(context.Background()); err != nil || n != 0 {
		t.Errorf("second tick = %d, %v; want nothing claimed", n, err)
	}
}

// TestServiceTokenNotice_OptInOffEnqueuesNothing: with no channel setting service_token_expiring the sweep still warns
// the token, but writes no outbox row, and the worker has nothing to send.
func TestServiceTokenNotice_OptInOffEnqueuesNothing(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer srv.Close()
	pool, cfg, _ := tokenNoticeFixture(t, `{"id":"hook","type":"webhook","url":`+strconv.Quote(srv.URL)+`}`, "sub-sponsor")
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM service_token_notifications`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d outbox rows with the notice off, want 0", n)
	}
	if claimed, err := notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg}).Tick(context.Background()); err != nil || claimed != 0 || hits != 0 {
		t.Errorf("tick = %d, %v with %d sends; want nothing", claimed, err, hits)
	}
}

// optedOutWorker is a notice worker whose config no longer sets service_token_expiring on the channel the fixture
// enqueued for (channelsJSON), or no longer has that channel.
func optedOutWorker(t *testing.T, pool *pgxpool.Pool, channelsJSON string) *notify.ServiceTokenWorker {
	t.Helper()
	cfg, err := notify.Parse(`{"channels":[` + channelsJSON + `]}`)
	if err != nil {
		t.Fatalf("parse config: %v", err)
	}
	return notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg})
}

// TestServiceTokenWorker_OptedOutChannelRowIsCancelledNotSent: a pending row whose channel stopped setting
// service_token_expiring, or was removed from the config, is cancelled with channel_opted_out and never sent.
func TestServiceTokenWorker_OptedOutChannelRowIsCancelledNotSent(t *testing.T) {
	for name, channels := range map[string]func(url string) string{
		"opt-in removed": func(url string) string { return `{"id":"owners","type":"webhook","url":` + strconv.Quote(url) + `}` },
		"channel removed": func(url string) string {
			return `{"id":"other","type":"webhook","url":` + strconv.Quote(url) + `,"service_token_expiring":true}`
		},
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				mu.Lock()
				hits++
				mu.Unlock()
			}))
			defer srv.Close()
			pool, _, tokenID := tokenNoticeFixture(t, `{"id":"owners","type":"webhook","url":`+strconv.Quote(srv.URL)+`,"service_token_expiring":true}`, "sub-sponsor")
			if state, _ := noticeRow(t, pool, tokenID, "owners"); state != "pending" {
				t.Fatalf("row state before the opt-out = %q, want pending", state)
			}
			w := optedOutWorker(t, pool, channels(srv.URL))
			if n, err := w.Tick(context.Background()); err != nil || n != 0 {
				t.Fatalf("tick = %d, %v; want nothing claimed", n, err)
			}
			if state, class := noticeRow(t, pool, tokenID, "owners"); state != "cancelled" || class != "channel_opted_out" {
				t.Errorf("row = %q %q, want cancelled channel_opted_out", state, class)
			}
			mu.Lock()
			defer mu.Unlock()
			if hits != 0 {
				t.Errorf("%d sends for an opted-out channel, want 0", hits)
			}
		})
	}
}

// TestServiceTokenWorker_PurgesWithNoChannelOptedIn: the worker's tick deletes terminal rows past the retention
// even when no channel sets service_token_expiring.
func TestServiceTokenWorker_PurgesWithNoChannelOptedIn(t *testing.T) {
	pool, _, tokenID := tokenNoticeFixture(t, `{"id":"owners","type":"webhook","url":"https://hooks.example.com/x","service_token_expiring":true}`, "sub-sponsor")
	if _, err := pool.Exec(context.Background(),
		`UPDATE service_token_notifications SET state = 'sent', last_attempt_at = now() - interval '90 days' WHERE token_id = $1`, tokenID); err != nil {
		t.Fatal(err)
	}
	w := optedOutWorker(t, pool, `{"id":"owners","type":"webhook","url":"https://hooks.example.com/x"}`)
	if _, err := w.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM service_token_notifications WHERE token_id = $1`, tokenID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d old rows left with no channel opted in, want 0", n)
	}
}

// TestServiceTokenWorker_NoLongerWarnableIsCancelled: a notice whose identity was suspended, retired or handed to
// another sponsor since the sweep is cancelled with not_warnable at send time, never sent.
func TestServiceTokenWorker_NoLongerWarnableIsCancelled(t *testing.T) {
	for name, stmt := range map[string]string{
		"suspended":           `UPDATE service_identities SET suspended_at = clock_timestamp(), suspended_by = 'admin' WHERE name = 'notice-bot'`,
		"retired":             `UPDATE service_identities SET retired_at = clock_timestamp(), retired_by = 'admin' WHERE name = 'notice-bot'`,
		"sponsor differs":     `UPDATE service_identities SET sponsor = 'sub-other' WHERE name = 'notice-bot'`,
		"sponsor handed over": `UPDATE service_identities SET sponsor = 'sub-other', sponsor_since = clock_timestamp() WHERE name = 'notice-bot'`,
		"sponsor deactivated": `UPDATE principal_identities SET deactivated_at = now() WHERE principal = 'sub-sponsor'`,
	} {
		t.Run(name, func(t *testing.T) {
			var mu sync.Mutex
			hits := 0
			srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
				mu.Lock()
				hits++
				mu.Unlock()
			}))
			defer srv.Close()
			pool, cfg, tokenID := tokenNoticeFixture(t, `{"id":"owners","type":"webhook","url":`+strconv.Quote(srv.URL)+`,"service_token_expiring":true}`, "sub-sponsor")
			if _, err := pool.Exec(context.Background(), stmt); err != nil {
				t.Fatal(err)
			}
			if n, err := notify.NewServiceTokenWorker(notify.Deps{Pool: pool, Config: cfg}).Tick(context.Background()); err != nil || n != 1 {
				t.Fatalf("tick = %d, %v; want 1 row claimed", n, err)
			}
			if state, class := noticeRow(t, pool, tokenID, "owners"); state != "cancelled" || class != "not_warnable" {
				t.Errorf("row = %q %q, want cancelled not_warnable", state, class)
			}
			mu.Lock()
			defer mu.Unlock()
			if hits != 0 {
				t.Errorf("%d sends for a token that is no longer warnable, want 0", hits)
			}
		})
	}
}
