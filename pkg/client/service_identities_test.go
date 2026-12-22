// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestInvitationAndServiceIdentityMethods_RequestShape pins each #1508 route's method, escaped path,
// query and body, and that the answer decodes into the SDK type.
func TestInvitationAndServiceIdentityMethods_RequestShape(t *testing.T) {
	id := uuid.MustParse("11111111-2222-3333-4444-555555555555")
	desc, sponsor, suspended := "nightly", "alice", true
	for _, tc := range []struct {
		name       string
		status     int
		answer     string
		call       func(c *client.Client) error
		wantMethod string
		wantPath   string
		wantQuery  string
		wantBody   string
	}{
		{"CreateInvitation", 201, `{"id":"` + id.String() + `","target":"a/b","state":"pending"}`,
			func(c *client.Client) error {
				_, err := c.CreateInvitation(context.Background(), "a/b", client.CreateInvitationRequest{ExpiresInSeconds: 60, TokenName: "ci", ReplacesTokenID: &id})
				return err
			}, "POST", "/api/v1/people/a%2Fb/invitations", "", `{"expires_in_seconds":60,"token_name":"ci","replaces_token_id":"` + id.String() + `"}`},
		{"ListInvitations", 200, `[{"id":"` + id.String() + `","state":"claimed"}]`,
			func(c *client.Client) error {
				got, err := c.ListInvitations(context.Background(), client.InvitationClaimed, client.ListOpts{Limit: 5})
				if err == nil && (len(got) != 1 || got[0].State != client.InvitationClaimed) {
					t.Errorf("ListInvitations = %+v", got)
				}
				return err
			}, "GET", "/api/v1/invitations", "state=claimed&limit=5", ""},
		{"ListPersonInvitations", 200, `[]`,
			func(c *client.Client) error {
				_, err := c.ListPersonInvitations(context.Background(), "a/b", "")
				return err
			}, "GET", "/api/v1/people/a%2Fb/invitations", "", ""},
		{"ListMyInvitations", 200, `[]`,
			func(c *client.Client) error { _, err := c.ListMyInvitations(context.Background()); return err },
			"GET", "/api/v1/me/invitations", "", ""},
		{"RevokeInvitation", 204, ``,
			func(c *client.Client) error { return c.RevokeInvitation(context.Background(), id) },
			"DELETE", "/api/v1/invitations/" + id.String(), "", ""},
		{"ClaimInvitation", 201, `{"id":"` + id.String() + `","token":"wdy_secret","name":"ci"}`,
			func(c *client.Client) error {
				got, err := c.ClaimInvitation(context.Background(), id, client.ClaimInvitationRequest{Name: "ci", TTLSeconds: 3600})
				if err == nil && got.Token != "wdy_secret" {
					t.Errorf("ClaimInvitation token = %q, want the plaintext", got.Token)
				}
				return err
			}, "POST", "/api/v1/me/invitations/" + id.String() + "/claim", "", `{"name":"ci","ttl_seconds":3600}`},
		{"CreateServiceIdentity", 201, `{"name":"ci-nightly","state":"active"}`,
			func(c *client.Client) error {
				_, err := c.CreateServiceIdentity(context.Background(), client.CreateServiceIdentityRequest{Name: "ci-nightly", Sponsor: "alice", UserType: "member"})
				return err
			}, "POST", "/api/v1/service-identities", "", `{"name":"ci-nightly","description":"","sponsor":"alice","user_type":"member"}`},
		{"ListServiceIdentities", 200, `[{"name":"ci-nightly","state":"sponsor_inactive"}]`,
			func(c *client.Client) error {
				got, err := c.ListServiceIdentities(context.Background(), client.ListOpts{Offset: 2})
				if err == nil && (len(got) != 1 || got[0].State != client.ServiceIdentitySponsorInactive) {
					t.Errorf("ListServiceIdentities = %+v", got)
				}
				return err
			}, "GET", "/api/v1/service-identities", "offset=2", ""},
		{"ListServiceIdentitiesSponsoredBy", 200, `[{"name":"ci-nightly","state":"active"}]`,
			func(c *client.Client) error {
				got, _, err := c.ListServiceIdentitiesSponsoredBy(context.Background(), "dana@corp.example", client.ListOpts{Limit: 5})
				if err == nil && (len(got) != 1 || got[0].Name != "ci-nightly") {
					t.Errorf("ListServiceIdentitiesSponsoredBy = %+v", got)
				}
				return err
			}, "GET", "/api/v1/service-identities", "sponsor=dana%40corp.example&limit=5", ""},
		{"GetServiceIdentity", 200, `{"name":"ci nightly"}`,
			func(c *client.Client) error {
				_, err := c.GetServiceIdentity(context.Background(), "ci nightly")
				return err
			},
			"GET", "/api/v1/service-identities/ci%20nightly", "", ""},
		{"UpdateServiceIdentity", 200, `{"name":"ci-nightly"}`,
			func(c *client.Client) error {
				_, err := c.UpdateServiceIdentity(context.Background(), "ci-nightly", client.UpdateServiceIdentityRequest{Description: &desc, Sponsor: &sponsor, Suspended: &suspended})
				return err
			}, "PATCH", "/api/v1/service-identities/ci-nightly", "", `{"description":"nightly","sponsor":"alice","suspended":true}`},
		{"RetireServiceIdentity", 200, `{"name":"ci-nightly","state":"retired"}`,
			func(c *client.Client) error {
				_, err := c.RetireServiceIdentity(context.Background(), "ci-nightly")
				return err
			},
			"DELETE", "/api/v1/service-identities/ci-nightly", "", ""},
		{"AddServiceIdentitySponsor", 200, `{"name":"ci-nightly","state":"active","co_sponsors":[{"sponsor":"bob@corp.example"}]}`,
			func(c *client.Client) error {
				got, err := c.AddServiceIdentitySponsor(context.Background(), "ci-nightly", "bob@corp.example")
				if err == nil && (len(got.CoSponsors) != 1 || got.CoSponsors[0].Sponsor != "bob@corp.example") {
					t.Errorf("AddServiceIdentitySponsor co-sponsors = %+v", got.CoSponsors)
				}
				return err
			}, "POST", "/api/v1/service-identities/ci-nightly/sponsors", "", `{"sponsor":"bob@corp.example"}`},
		{"RemoveServiceIdentitySponsor", 200, `{"name":"ci-nightly","state":"active"}`,
			func(c *client.Client) error {
				_, err := c.RemoveServiceIdentitySponsor(context.Background(), "ci-nightly", "bob@corp.example/x")
				return err
			}, "DELETE", "/api/v1/service-identities/ci-nightly/sponsors/bob@corp.example%2Fx", "", ""},
		{"ListMyServiceIdentities", 200, `[]`,
			func(c *client.Client) error { _, err := c.ListMyServiceIdentities(context.Background()); return err },
			"GET", "/api/v1/me/service-identities", "", ""},
		{"MintServiceToken", 201, `{"id":"` + id.String() + `","token":"wdy_secret","principal":"service:ci-nightly"}`,
			func(c *client.Client) error {
				got, err := c.MintServiceToken(context.Background(), "ci-nightly", client.MintServiceTokenRequest{Name: "deploy", TTLSeconds: 86400})
				if err == nil && got.Token != "wdy_secret" {
					t.Errorf("MintServiceToken token = %q, want the plaintext", got.Token)
				}
				return err
			}, "POST", "/api/v1/me/service-identities/ci-nightly/tokens", "", `{"name":"deploy","ttl_seconds":86400}`},
		{"CreateAPIToken", 201, `{"id":"` + id.String() + `","token":"wdy_secret","principal":"dana"}`,
			func(c *client.Client) error {
				got, err := c.CreateAPIToken(context.Background(), client.CreateAPITokenRequest{Name: "hook", TTLSeconds: 86400, Kind: "inbound"})
				if err == nil && got.Token != "wdy_secret" {
					t.Errorf("CreateAPIToken token = %q, want the plaintext", got.Token)
				}
				return err
			}, "POST", "/api/v1/me/tokens", "", `{"name":"hook","ttl_seconds":86400,"kind":"inbound"}`},
		{"RevokeAPIToken", 204, ``,
			func(c *client.Client) error { return c.RevokeAPIToken(context.Background(), id) },
			"DELETE", "/api/v1/me/tokens/" + id.String(), "", ""},
		{"RevokePersonAPITokens", 200, `{"principal":"dana/x","revoked":["` + id.String() + `"],"revoked_count":1,"already_revoked_count":2,"live_after":0}`,
			func(c *client.Client) error {
				got, err := c.RevokePersonAPITokens(context.Background(), "dana/x", "left the company")
				if err == nil && (got.Principal != "dana/x" || len(got.Revoked) != 1 || got.Revoked[0] != id || got.RevokedCount != 1 || got.AlreadyRevokedCount != 2 || got.LiveAfter == nil || *got.LiveAfter != 0) {
					t.Errorf("RevokePersonAPITokens = %+v", got)
				}
				return err
			}, "POST", "/api/v1/people/dana%2Fx/tokens/revoke", "", `{"reason":"left the company"}`},
		{"RevokePersonAPITokens without a reason", 200, `{"principal":"dana","revoked":[],"revoked_count":0,"already_revoked_count":0,"live_after":0}`,
			func(c *client.Client) error {
				_, err := c.RevokePersonAPITokens(context.Background(), "dana", "")
				return err
			}, "POST", "/api/v1/people/dana/tokens/revoke", "", ""},
		{"ListServiceTokens", 200, `[{"id":"` + id.String() + `","name":"deploy"}]`,
			func(c *client.Client) error {
				got, err := c.ListServiceTokens(context.Background(), "ci-nightly")
				if err == nil && (len(got) != 1 || got[0].Token != "") {
					t.Errorf("ListServiceTokens = %+v", got)
				}
				return err
			}, "GET", "/api/v1/me/service-identities/ci-nightly/tokens", "", ""},
		{"RevokeServiceToken", 204, ``,
			func(c *client.Client) error { return c.RevokeServiceToken(context.Background(), "ci-nightly", id) },
			"DELETE", "/api/v1/me/service-identities/ci-nightly/tokens/" + id.String(), "", ""},
		{"MoveToken", 200, `{"token_id":"` + id.String() + `","service_identity":"ci-nightly","disposition":"linked_to_service_identity"}`,
			func(c *client.Client) error {
				got, err := c.MoveToken(context.Background(), id, "ci-nightly")
				if err == nil && got.Disposition != client.TokenLinkedToService {
					t.Errorf("MoveToken disposition = %q", got.Disposition)
				}
				return err
			}, "POST", "/api/v1/tokens/" + id.String() + "/move", "", `{"service_identity":"ci-nightly"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotMethod, gotPath, gotQuery, gotBody string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				gotMethod, gotPath, gotQuery, gotBody = r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(b)
				checkAuth(t, r)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.answer)
			}))
			defer srv.Close()
			if err := tc.call(newTestClient(srv)); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if gotMethod != tc.wantMethod || gotPath != tc.wantPath || gotQuery != tc.wantQuery {
				t.Errorf("request = %s %s?%s, want %s %s?%s", gotMethod, gotPath, gotQuery, tc.wantMethod, tc.wantPath, tc.wantQuery)
			}
			if tc.wantBody == "" && gotBody != "" || tc.wantBody != "" && gotBody != tc.wantBody {
				t.Errorf("body = %q, want %q", gotBody, tc.wantBody)
			}
		})
	}
}

// A revoke of every token of one person that did not finish returns its partial result beside the
// *APIError: the ids and counts so far, and LiveAfter only when the server read the tokens again. The
// mid-loop body is larger than the error body cap, so the decode must read the whole body.
func TestRevokePersonAPITokensKeepsThePartialResult(t *testing.T) {
	many := make([]uuid.UUID, 60)
	for i := range many {
		many[i] = uuid.New()
	}
	ids, _ := json.Marshal(many)
	one, oneLive := uuid.New(), 1
	for _, tc := range []struct {
		name      string
		body      string
		revoked   int
		liveAfter *int
	}{
		{"read-back failed", `{"error":"x","reason":"token_revoke_unfinished","principal":"p","revoked":["` + one.String() + `"],"revoked_count":1,"already_revoked_count":0}`, 1, nil},
		{"a token still live", `{"error":"x","reason":"token_revoke_unfinished","principal":"p","revoked":[],"revoked_count":0,"already_revoked_count":2,"live_after":1}`, 0, &oneLive},
		{"failed part way", `{"error":"x","reason":"token_revoke_unfinished","principal":"p","revoked":` + string(ids) + `,"revoked_count":60,"already_revoked_count":0}`, 60, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			got, err := newTestClient(srv).RevokePersonAPITokens(context.Background(), "p", "")
			var ae *client.APIError
			if !errors.As(err, &ae) || ae.Reason != "token_revoke_unfinished" || ae.Status != http.StatusInternalServerError {
				t.Fatalf("err = %v, want an APIError with reason token_revoke_unfinished", err)
			}
			if got.Principal != "p" || len(got.Revoked) != tc.revoked || got.RevokedCount != tc.revoked {
				t.Errorf("partial result = %+v, want %d revoked ids", got, tc.revoked)
			}
			if (got.LiveAfter == nil) != (tc.liveAfter == nil) || (got.LiveAfter != nil && *got.LiveAfter != *tc.liveAfter) {
				t.Errorf("LiveAfter = %v, want %v", got.LiveAfter, tc.liveAfter)
			}
		})
	}
}

// An unfinished revoke whose body is past the SDK's 1 MiB error-body limit is cut, so the result stays empty
// and only the *APIError is returned.
func TestRevokePersonAPITokensPastTheErrorBodyLimit(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"reason":"token_revoke_unfinished","principal":"p","revoked_count":1,"error":"`+strings.Repeat("x", 1<<20)+`"}`)
	}))
	defer srv.Close()
	got, err := newTestClient(srv).RevokePersonAPITokens(context.Background(), "p", "")
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Status != http.StatusInternalServerError {
		t.Fatalf("err = %v, want a 500 APIError", err)
	}
	if got.Principal != "" || got.RevokedCount != 0 || got.Revoked != nil || got.LiveAfter != nil {
		t.Errorf("result past the limit = %+v, want it empty", got)
	}
}

// TestInvitationAndServiceIdentityMethods_DecodeReasons pins that a refusal surfaces the machine reason
// the design names, so a script branches on it and never on the sentence.
func TestInvitationAndServiceIdentityMethods_DecodeReasons(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "this service identity is suspended", "reason": "service_identity_inactive"})
	}))
	defer srv.Close()
	_, err := newTestClient(srv).MintServiceToken(context.Background(), "ci-nightly", client.MintServiceTokenRequest{Name: "x"})
	var ae *client.APIError
	if !errors.As(err, &ae) || ae.Reason != "service_identity_inactive" || ae.Status != http.StatusConflict {
		t.Fatalf("err = %v, want an APIError with reason service_identity_inactive", err)
	}
}

// TestListPersonInvitationsAndServiceListsSurfaceTruncation pins X-Wardyn-Truncated on the Page forms
// the CLI warns from.
func TestListPersonInvitationsAndServiceListsSurfaceTruncation(t *testing.T) {
	c := r3bTruncatedServer(t, true)
	ctx := context.Background()
	if _, tr, err := c.ListPersonInvitationsPage(ctx, "alice", ""); err != nil || !tr {
		t.Errorf("ListPersonInvitationsPage = truncated %v, err %v", tr, err)
	}
	if _, tr, err := c.ListServiceIdentitiesPage(ctx); err != nil || !tr {
		t.Errorf("ListServiceIdentitiesPage = truncated %v, err %v", tr, err)
	}
	if _, tr, err := c.ListServiceTokensPage(ctx, "ci"); err != nil || !tr {
		t.Errorf("ListServiceTokensPage = truncated %v, err %v", tr, err)
	}
}

// TestListWorkloadsSurfaceTruncation pins X-Wardyn-Truncated on the workload Page forms, the history's
// included, and its absence as false.
func TestListWorkloadsSurfaceTruncation(t *testing.T) {
	ctx := context.Background()
	for _, truncated := range []bool{true, false} {
		c := r3bTruncatedServer(t, truncated)
		if rows, tr, err := c.ListWorkloadsPage(ctx, "service:ci"); err != nil || tr != truncated || len(rows) != 1 {
			t.Errorf("ListWorkloadsPage = %d rows, truncated %v, err %v; want 1, %v", len(rows), tr, err, truncated)
		}
		if rows, tr, err := c.ListWorkloadBindingsPage(ctx); err != nil || tr != truncated || len(rows) != 1 {
			t.Errorf("ListWorkloadBindingsPage = %d rows, truncated %v, err %v; want 1, %v", len(rows), tr, err, truncated)
		}
		if rows, tr, err := c.WorkloadHistoryPage(ctx, "w", "service:ci"); err != nil || tr != truncated || len(rows) != 1 {
			t.Errorf("WorkloadHistoryPage = %d rows, truncated %v, err %v; want 1, %v", len(rows), tr, err, truncated)
		}
	}
}

// TestCreateServiceIdentityRequest_SponsorCapOmittedWhenOff pins that an uncapped create sends no sponsor_cap
// key, so a server from before the cap accepts it, and that a capped one sends it.
func TestCreateServiceIdentityRequest_SponsorCapOmittedWhenOff(t *testing.T) {
	for _, tc := range []struct {
		capped bool
		want   string
	}{
		{false, `{"name":"ci","description":"","sponsor":"alice","user_type":"member"}`},
		{true, `{"name":"ci","description":"","sponsor":"alice","user_type":"member","sponsor_cap":true}`},
	} {
		b, err := json.Marshal(client.CreateServiceIdentityRequest{Name: "ci", Sponsor: "alice", UserType: "member", SponsorCap: tc.capped})
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != tc.want {
			t.Errorf("capped=%v: body %s, want %s", tc.capped, b, tc.want)
		}
	}
}
