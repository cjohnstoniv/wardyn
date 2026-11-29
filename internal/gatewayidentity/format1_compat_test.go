// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gatewayidentity

import (
	"bytes"
	"encoding/json"
	"reflect"
	"slices"
	"testing"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
)

// Format 1 is stable: within it claims are only added, never removed, renamed or re-typed, and a gateway
// ignores a claim it does not know. These tests hold that promise against a client written for the format
// 1 claim set as v0.10.0 shipped it. format1Client and format1GoldenBody are that client's view and a token
// body it was written against; they are frozen copies, so a change to Claims cannot change them. A claim
// added to Claims needs no change here. A claim removed, renamed or given a new JSON type fails here.

// format1Client is a gateway's decoder for the format 1 claims of v0.10.0.
type format1Client struct {
	Issuer    string           `json:"iss"`
	Audience  string           `json:"aud"`
	Subject   string           `json:"sub"`
	Run       string           `json:"wardyn_run"`
	Runner    string           `json:"wardyn_runner"`
	Provider  string           `json:"wardyn_provider"`
	MCP       string           `json:"wardyn_mcp"`
	Sponsor   string           `json:"sponsor"`
	Delegate  string           `json:"wardyn_delegate"`
	Workload  string           `json:"wardyn_workload"`
	ID        string           `json:"jti"`
	IssuedAt  int64            `json:"iat"`
	ExpiresAt int64            `json:"exp"`
	Format    string           `json:"wardyn_format"`
	Actor     format1ClientAct `json:"act"`
}

type format1ClientAct struct {
	Sub string            `json:"sub"`
	Iss string            `json:"iss"`
	Act *format1ClientAct `json:"act"`
}

// format1GoldenKinds is every format 1 claim of v0.10.0 with its JSON type; act's members are dotted.
var format1GoldenKinds = map[string]string{
	"iss": "string", "aud": "string", "sub": "string", "wardyn_run": "string", "wardyn_runner": "string",
	"wardyn_provider": "string", "wardyn_mcp": "string", "sponsor": "string", "wardyn_delegate": "string",
	"wardyn_workload": "string", "jti": "string", "iat": "number", "exp": "number", "wardyn_format": "string",
	"act": "object", "act.sub": "string", "act.act": "object", "act.act.sub": "string", "act.act.iss": "string",
}

// format1Required is the claims every format 1 token carries; the rest are present when they apply.
var format1Required = []string{"iss", "aud", "sub", "wardyn_run", "wardyn_runner", "jti", "iat", "exp", "wardyn_format", "act", "act.sub"}

// format1GoldenBody is a format 1 token body as v0.10.0 signed it for a delegated service identity's
// workload run, with the agent the portal named as the prior actor.
const format1GoldenBody = `{
	"iss": "spiffe://wardyn.local",
	"aud": "gw-audience",
	"sub": "service:ci-bot",
	"wardyn_run": "11111111-1111-1111-1111-111111111111",
	"wardyn_runner": "docker",
	"wardyn_provider": "corp-gateway",
	"sponsor": "owner@example.com",
	"wardyn_delegate": "22222222-2222-2222-2222-222222222222",
	"wardyn_workload": "service:ci-bot/nightly",
	"jti": "33333333-3333-3333-3333-333333333333",
	"iat": 1762084800,
	"exp": 1762085400,
	"wardyn_format": "1",
	"act": {
		"sub": "spiffe://wardyn.local/workload/service_3Aci-bot/nightly/run/11111111-1111-1111-1111-111111111111",
		"act": {"sub": "agent-sub", "iss": "https://idp.example"}
	}
}`

// format1Full is a token request that sets every optional claim: provider when mcp is false, else the MCP server.
func format1Full(mcp bool) Claims {
	c := testClaims()
	c.Subject = "service:ci-bot"
	c.Sponsor = "owner@example.com"
	c.Delegate = "22222222-2222-2222-2222-222222222222"
	c.Workload = "service:ci-bot/nightly"
	c.NamePriorActor("agent-sub", "https://idp.example")
	if mcp {
		c.Provider, c.MCP = "", "corp-mcp"
	}
	return c
}

// format1Kinds flattens a token body to its claims' JSON types, act's members dotted.
func format1Kinds(t *testing.T, m map[string]any, prefix string, out map[string]string) {
	t.Helper()
	for k, v := range m {
		name := prefix + k
		switch x := v.(type) {
		case string:
			out[name] = "string"
		case float64:
			out[name] = "number"
		case bool:
			out[name] = "bool"
		case []any:
			out[name] = "array"
		case map[string]any:
			out[name] = "object"
			format1Kinds(t, x, name+".", out)
		default:
			out[name] = "null"
		}
	}
}

// format1SignBody signs a raw JSON body with s's key, as an earlier wardynd or a later one with more claims
// would have.
func format1SignBody(t *testing.T, s *Signer, body string) string {
	t.Helper()
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(body)); err != nil {
		t.Fatalf("golden body: %v", err)
	}
	jws, err := s.signer.Sign(compact.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	token, err := jws.CompactSerialize()
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// format1ClientVerify is format1Client's gateway: ES256 by kid against the published set.
func format1ClientVerify(t *testing.T, token string, set jose.JSONWebKeySet) format1Client {
	t.Helper()
	parsed, err := jwt.ParseSigned(token, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		t.Fatalf("parse token: %v", err)
	}
	var got format1Client
	if err := parsed.Claims(set, &got); err != nil {
		t.Fatalf("a format 1 client could not read the token: %v", err)
	}
	return got
}

// The token the signer issues today carries every format 1 claim with the type v0.10.0 gave it: none is
// removed, renamed or re-typed. Claims added since are allowed.
func TestFormat1WireShapeKeepsEveryGoldenClaim(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	seen := map[string]bool{}
	for _, mcp := range []bool{false, true} {
		token, _, err := s.Sign(format1Full(mcp), 0)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		kinds := map[string]string{}
		format1Kinds(t, claimsOf(t, token), "", kinds)
		for _, k := range format1Required {
			if _, ok := kinds[k]; !ok {
				t.Errorf("mcp=%v: required format 1 claim %q is missing from %v", mcp, k, kinds)
			}
		}
		for k, kind := range kinds {
			seen[k] = true
			if want, ok := format1GoldenKinds[k]; ok && kind != want {
				t.Errorf("mcp=%v: claim %q is a %s, format 1 gives it as a %s", mcp, k, kind, want)
			}
		}
		if got := claimsOf(t, token)["wardyn_format"]; got != "1" {
			t.Errorf("mcp=%v: wardyn_format = %v, want \"1\"", mcp, got)
		}
	}
	for k := range format1GoldenKinds {
		if !seen[k] {
			t.Errorf("format 1 claim %q is no longer signed", k)
		}
	}
}

// A client written for format 1 reads the token the signer issues today, every field it knows filled from
// the claims as signed.
func TestFormat1OldClientReadsNewToken(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	for _, mcp := range []bool{false, true} {
		token, signed, err := s.Sign(format1Full(mcp), 0)
		if err != nil {
			t.Fatalf("Sign: %v", err)
		}
		got := format1ClientVerify(t, token, testKeySet(t, s))
		want := format1Client{
			Issuer: signed.Issuer, Audience: signed.Audience, Subject: signed.Subject, Run: signed.Run,
			Runner: signed.Runner, Provider: signed.Provider, MCP: signed.MCP, Sponsor: signed.Sponsor,
			Delegate: signed.Delegate, Workload: signed.Workload, ID: signed.ID, IssuedAt: signed.IssuedAt,
			ExpiresAt: signed.ExpiresAt, Format: "1",
			Actor: format1ClientAct{Sub: signed.Actor.Sub, Act: &format1ClientAct{Sub: "agent-sub", Iss: "https://idp.example"}},
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("mcp=%v: a format 1 client read %+v, want %+v", mcp, got, want)
		}
	}
}

// The golden format 1 body decodes into today's Claims with every field set: a renamed claim would leave
// its field empty.
func TestFormat1GoldenBodyDecodesIntoClaims(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	got, err := testVerify(t, format1SignBody(t, s, format1GoldenBody), testKeySet(t, s))
	if err != nil {
		t.Fatalf("verify the golden token: %v", err)
	}
	want := Claims{
		Issuer: "spiffe://wardyn.local", Audience: "gw-audience", Subject: "service:ci-bot",
		Run: "11111111-1111-1111-1111-111111111111", Runner: "docker", Provider: "corp-gateway",
		Sponsor: "owner@example.com", Delegate: "22222222-2222-2222-2222-222222222222",
		Workload: "service:ci-bot/nightly", ID: "33333333-3333-3333-3333-333333333333",
		IssuedAt: 1762084800, ExpiresAt: 1762085400, Format: "1",
		Actor: actClaim{Sub: "spiffe://wardyn.local/workload/service_3Aci-bot/nightly/run/11111111-1111-1111-1111-111111111111",
			Act: &actClaim{Sub: "agent-sub", Iss: "https://idp.example"}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the golden format 1 body decoded as %+v, want %+v", got, want)
	}
	kinds := map[string]string{}
	var m map[string]any
	if err := json.Unmarshal([]byte(format1GoldenBody), &m); err != nil {
		t.Fatal(err)
	}
	format1Kinds(t, m, "", kinds)
	for k, kind := range kinds {
		if format1GoldenKinds[k] != kind {
			t.Errorf("the golden body's %q is a %s, the golden kinds say %q", k, kind, format1GoldenKinds[k])
		}
	}
}

// A token that carries claims a client does not know still parses, for today's Claims and for a format 1
// client: a later release may add claims within format 1.
func TestFormat1UnknownClaimStillParses(t *testing.T) {
	s := testSigner(t, testRotate(t, nil, false), testRotatedAt)
	extended := format1GoldenBody[:len(format1GoldenBody)-1] +
		`, "wardyn_future": {"nested": [1, "two"]}, "x_extra": 7, "act_hint": true}`
	token := format1SignBody(t, s, extended)
	set := testKeySet(t, s)
	got, err := testVerify(t, token, set)
	if err != nil {
		t.Fatalf("today's Claims refused a token with unknown claims: %v", err)
	}
	if got.Run != "11111111-1111-1111-1111-111111111111" || got.Format != "1" || got.Actor.Act == nil || got.Actor.Act.Sub != "agent-sub" {
		t.Errorf("known claims beside unknown ones = %+v", got)
	}
	client := format1ClientVerify(t, token, set)
	if client.Subject != "service:ci-bot" || client.Workload != "service:ci-bot/nightly" || client.ExpiresAt != 1762085400 {
		t.Errorf("a format 1 client read %+v beside unknown claims", client)
	}
	for _, k := range []string{"wardyn_future", "x_extra", "act_hint"} {
		if !slices.Contains(keysOf(claimsOf(t, token)), k) {
			t.Errorf("the test token lost its unknown claim %q", k)
		}
	}
}

func keysOf(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
