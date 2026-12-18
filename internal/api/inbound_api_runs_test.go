// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestAPIRunsAllowedIsSubsetOfServiceAllowed: an api_runs token is a service token held to fewer routes, so every
// route it reaches is one a service token reaches, and the set is the nine the exchange documents.
func TestAPIRunsAllowedIsSubsetOfServiceAllowed(t *testing.T) {
	for route := range apiRunsAllowed {
		if !serviceAllowed[route] {
			t.Errorf("%s is in apiRunsAllowed and not in serviceAllowed", route)
		}
	}
	if len(apiRunsAllowed) != 9 {
		t.Errorf("apiRunsAllowed holds %d routes, want 9", len(apiRunsAllowed))
	}
	for _, off := range []string{"POST /api/v1/runs/{id}/kill", "PATCH /api/v1/runs/{id}", "GET /api/v1/runs", "GET /api/v1/workloads"} {
		if apiRunsAllowed[off] {
			t.Errorf("apiRunsAllowed reaches %s", off)
		}
	}
}

// TestCanonicalSubjectPayload: only the one spelling of a token has a key, and the key's input is its claims segment.
func TestCanonicalSubjectPayload(t *testing.T) {
	enc := base64.RawURLEncoding.EncodeToString
	claims := []byte(`{"iss":"i","sub":"s"}`)
	tok := enc([]byte(`{"alg":"RS256"}`)) + "." + enc(claims) + "." + enc([]byte{1, 2, 3, 4})
	got, ok := canonicalSubjectPayload(tok)
	if !ok || string(got) != string(claims) {
		t.Fatalf("canonical token: %q %v, want its claims and true", got, ok)
	}
	// {1,2,3,4,5} is five bytes: its last character carries two bits that no byte uses, so another character spells it.
	fiveBytes := enc([]byte{1, 2, 3, 4, 5})
	padFlipped := fiveBytes[:len(fiveBytes)-1] + flipLow(fiveBytes[len(fiveBytes)-1])
	head, body := enc([]byte(`{"alg":"RS256"}`)), enc(claims)
	for name, bad := range map[string]string{
		"line break":     head + ".\n" + body + "." + fiveBytes,
		"trailing break": tok + "\n",
		"pad bits":       head + "." + body + "." + padFlipped,
		"padded":         head + "." + body + "." + fiveBytes + "=",
		"two segments":   head + "." + body,
		"four segments":  tok + "." + enc([]byte{9}),
		"empty segment":  head + ".." + fiveBytes,
		"standard b64":   strings.ReplaceAll(tok, "-", "+") + "+",
		"empty":          "",
	} {
		if got, ok := canonicalSubjectPayload(bad); ok {
			t.Errorf("%s: accepted, payload %q", name, got)
		}
	}
	if _, ok := canonicalSubjectPayload(head + "." + body + "." + fiveBytes); !ok {
		t.Error("the unflipped five-byte signature was refused")
	}
}

// flipLow is c with its lowest base64url bit flipped: for a segment whose last character holds unused bits, another
// spelling of the same bytes.
func flipLow(c byte) string {
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	return string(alphabet[strings.IndexByte(alphabet, c)^1])
}

// TestInboundExchangeLifetimeAPIRunsCap: an api_runs trust's token lives at most 15 minutes whatever the trust says
// and whatever is asked; an inbound trust's keeps the trust's lifetime.
func TestInboundExchangeLifetimeAPIRunsCap(t *testing.T) {
	s := &Server{}
	now := time.Now()
	exp := now.Add(2 * time.Hour)
	runs := types.InboundTrust{Scope: types.InboundTrustScopeAPIRuns, TokenTTLSeconds: 3600}
	if life, from := s.inboundExchangeLifetime(runs, 0, exp, now); life != 900*time.Second || from != 0 {
		t.Errorf("api_runs trust of 3600 s: %v clamped from %d, want 900 s and 0", life, from)
	}
	if life, from := s.inboundExchangeLifetime(runs, 2000, exp, now); life != 900*time.Second || from != 2000 {
		t.Errorf("api_runs trust of 3600 s asked 2000 s: %v clamped from %d, want 900 s and 2000", life, from)
	}
	if life, _ := s.inboundExchangeLifetime(runs, 120, exp, now); life != 120*time.Second {
		t.Errorf("api_runs trust asked 120 s: %v, want 120 s", life)
	}
	short := types.InboundTrust{Scope: types.InboundTrustScopeAPIRuns, TokenTTLSeconds: 300}
	if life, _ := s.inboundExchangeLifetime(short, 0, exp, now); life != 300*time.Second {
		t.Errorf("api_runs trust of 300 s: %v, want 300 s", life)
	}
	inbound := types.InboundTrust{Scope: types.InboundTrustScopeInbound, TokenTTLSeconds: 3600}
	if life, from := s.inboundExchangeLifetime(inbound, 2000, exp, now); life != 2000*time.Second || from != 0 {
		t.Errorf("inbound trust of 3600 s asked 2000 s: %v clamped from %d, want 2000 s and 0", life, from)
	}
	if life, _ := s.inboundExchangeLifetime(inbound, 0, exp, now); life != time.Hour {
		t.Errorf("inbound trust of 3600 s: %v, want an hour", life)
	}
}

// TestStalePeerBelowFloors: the assistant wrapper and the api_runs floor read the same sessions against their own
// floors.
func TestStalePeerBelowFloors(t *testing.T) {
	between := []store.DBClientSession{peerSession("wardynd/0.11.2/wardyn-1-aaaa1111")}
	if _, stale := assistantStalePeer(between); stale {
		t.Error("a 0.11.2 server is below the assistant floor")
	}
	if detail, stale := stalePeerBelow(between, apiRunsScopeFloor); !stale || !strings.Contains(detail, "0.11.2") {
		t.Errorf("a 0.11.2 server against the api_runs floor: %q %v, want stale", detail, stale)
	}
	if _, stale := stalePeerBelow([]store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-1-aaaa1111")}, apiRunsScopeFloor); stale {
		t.Error("a server at the floor is stale")
	}
}
