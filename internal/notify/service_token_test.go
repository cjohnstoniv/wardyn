// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

func tokenFacts() serviceTokenFacts {
	return serviceTokenFacts{
		TokenID:      uuid.MustParse("0a1b2c3d-0000-4000-8000-000000000001"),
		Identity:     "ci-bot",
		Sponsor:      "alice",
		SponsorEmail: "alice@example.com",
		ExpiresAt:    time.Date(2026, 12, 20, 9, 30, 0, 0, time.UTC),
	}
}

// TestBuildServiceTokenPayload_Golden pins the wardyn.service_token.v1 body, byte for byte: the token id appears only
// as its first group, and days_left counts whole days to the expiry.
func TestBuildServiceTokenPayload_Golden(t *testing.T) {
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	got, err := buildServiceTokenPayload(uuid.MustParse("00000000-0000-4000-8000-0000000000dd"), tokenFacts(), now, secretmask.Masker{})
	if err != nil {
		t.Fatal(err)
	}
	const want = `{"schema":"wardyn.service_token.v1","delivery_id":"00000000-0000-4000-8000-0000000000dd",` +
		`"event":"service_token.expiring","service_identity":"ci-bot","token_id_prefix":"0a1b2c3d",` +
		`"expires_at":"2026-12-20T09:30:00Z","days_left":12,"sponsor":"alice"}`
	if string(got) != want {
		t.Fatalf("payload\n got %s\nwant %s", got, want)
	}
	if past, _ := buildServiceTokenPayload(uuid.New(), tokenFacts(), now.AddDate(0, 1, 0), secretmask.Masker{}); !strings.Contains(string(past), `"days_left":0`) {
		t.Errorf("a body built after the expiry = %s, want days_left 0", past)
	}
}

// TestServiceTokenChannels_OptInOnly: only a channel that sets service_token_expiring is listed; with none set, or
// with notifications off, the sweep is given no channel and so enqueues nothing.
func TestServiceTokenChannels_OptInOnly(t *testing.T) {
	t.Cleanup(func() { SetActive(nil, nil) })
	for _, c := range []struct {
		name, raw string
		want      []string
	}{
		{"off", "", nil},
		{"no channel opts in", `{"channels":[{"id":"hook","type":"webhook","url":"https://hooks.example.com/a"}]}`, nil},
		{"one of two opts in", `{"channels":[{"id":"hook","type":"webhook","url":"https://hooks.example.com/a"},` +
			`{"id":"owners","type":"webhook","url":"https://hooks.example.com/b","service_token_expiring":true}]}`, []string{"owners"}},
	} {
		cfg, err := Parse(c.raw)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		SetActive(cfg, nil)
		if got := ServiceTokenChannels(); !slices.Equal(got, c.want) {
			t.Errorf("%s: ServiceTokenChannels() = %q, want %q", c.name, got, c.want)
		}
	}
}

// TestRenderServiceToken_MailGoesToTheSponsorOnly: an smtp channel's fixed to list never receives the notice.
func TestRenderServiceToken_MailGoesToTheSponsorOnly(t *testing.T) {
	ch := Channel{ID: "mail", Type: TypeSMTP, Host: "smtp.example.com", Port: 587, From: "wardyn@example.com", To: []string{"approvers@example.com"}}
	body, err := ch.renderServiceToken(uuid.New(), tokenFacts(), time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC), secretmask.Masker{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "To: alice@example.com\r\n") || strings.Contains(string(body), "approvers@example.com") {
		t.Errorf("mail headers do not address the sponsor alone:\n%s", body)
	}
}
