// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"
	"net/url"

	"github.com/google/uuid"
)

// CreateServiceIdentityRequest is the POST /api/v1/service-identities body. internal/api aliases it
// (serviceIdentityRequest), so the strict server decode and this struct are one type.
type CreateServiceIdentityRequest struct {
	// Name is "^[a-z][a-z0-9-]{2,62}$"; the identity's principal is "service:<name>".
	Name        string `json:"name"`
	Description string `json:"description"`
	// Sponsor is the signed-in person who mints the identity's tokens and sees its runs.
	Sponsor string `json:"sponsor"`
	// UserType is an existing user type; it sets the identity's ceiling.
	UserType string `json:"user_type"`
	// SponsorCap, when true, caps each of the identity's requests by what the same request would give its
	// sponsor. It needs single sign-on, and is off when omitted.
	SponsorCap bool `json:"sponsor_cap,omitempty"`
	// Controller, when true, makes an identity controller: its tokens may only suspend, resume and retire other
	// service identities. It is set only here, by the security tier, and never changes.
	Controller bool `json:"controller,omitempty"`
}

// UpdateServiceIdentityRequest is the PATCH /api/v1/service-identities/{name} body: the fields present
// change. internal/api aliases it (updateServiceIdentityRequest).
type UpdateServiceIdentityRequest struct {
	Description *string `json:"description,omitempty"`
	Sponsor     *string `json:"sponsor,omitempty"`
	Suspended   *bool   `json:"suspended,omitempty"`
	SponsorCap  *bool   `json:"sponsor_cap,omitempty"`
	// PrewrappedPrefix sets the one registry prefix ("<host>/<path>/*") under which the identity may register a
	// prewrapped image; "" removes it.
	PrewrappedPrefix *string `json:"prewrapped_prefix,omitempty"`
}

// AddServiceIdentitySponsorRequest is the POST /api/v1/service-identities/{name}/sponsors body: the person to add
// as a co-sponsor.
type AddServiceIdentitySponsorRequest struct {
	Sponsor string `json:"sponsor"`
}

// MintServiceTokenRequest is the POST /api/v1/me/service-identities/{name}/tokens body. internal/api
// aliases it (serviceTokenRequest).
type MintServiceTokenRequest struct {
	Name string `json:"name"`
	// TTLSeconds is at most 90 days, or the deployment's cap if lower; zero takes that longest lifetime.
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// Kind is "api" (the default when omitted) or "inbound", a token that calls the inbound ports naming the
	// identity and nothing on the API.
	Kind string `json:"kind,omitempty"`
}

// CreateAPITokenRequest is the POST /api/v1/me/tokens body: a token for the caller's own identity. It
// mirrors internal/api's createAPITokenRequest.
type CreateAPITokenRequest struct {
	Name string `json:"name"`
	// TTLSeconds is the requested lifetime; zero takes the deployment's cap, else no expiry (an inbound
	// token always expires).
	TTLSeconds int64 `json:"ttl_seconds,omitempty"`
	// Kind is "api" (the default when omitted) or "inbound", a token that calls the inbound ports naming its
	// owner and nothing on the API.
	Kind string `json:"kind,omitempty"`
}

// MoveTokenRequest is the POST /api/v1/tokens/{id}/move body. internal/api aliases it (moveTokenRequest).
type MoveTokenRequest struct {
	ServiceIdentity string `json:"service_identity"`
}

func serviceIdentityPath(name string) string {
	return "/api/v1/service-identities/" + url.PathEscape(name)
}

func myServiceTokensPath(name string) string {
	return "/api/v1/me/service-identities/" + url.PathEscape(name) + "/tokens"
}

// CreateServiceIdentity creates a named, sponsored non-human principal (security tier). With the
// second-human governance rule on, the create is held and the call returns a PendingApprovalError.
// POST /api/v1/service-identities.
func (c *Client) CreateServiceIdentity(ctx context.Context, req CreateServiceIdentityRequest) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodPost, "/api/v1/service-identities", req, &out)
	return out, err
}

// ListServiceIdentities lists every service identity with its derived state (security tier).
// GET /api/v1/service-identities.
func (c *Client) ListServiceIdentities(ctx context.Context, opts ...ListOpts) ([]ServiceIdentity, error) {
	out, _, err := c.ListServiceIdentitiesPage(ctx, opts...)
	return out, err
}

// ListServiceIdentitiesPage is ListServiceIdentities plus the server's X-Wardyn-Truncated signal.
func (c *Client) ListServiceIdentitiesPage(ctx context.Context, opts ...ListOpts) (identities []ServiceIdentity, truncated bool, err error) {
	var hdr http.Header
	err = c.do(ctx, http.MethodGet, appendListOpts("/api/v1/service-identities", opts), nil, &identities, &hdr)
	return identities, hdr.Get("X-Wardyn-Truncated") == "true", err
}

// ListServiceIdentitiesSponsoredBy is ListServiceIdentitiesPage narrowed to the identities sponsor sponsors
// (security tier). GET /api/v1/service-identities?sponsor=.
func (c *Client) ListServiceIdentitiesSponsoredBy(ctx context.Context, sponsor string, opts ...ListOpts) (identities []ServiceIdentity, truncated bool, err error) {
	var hdr http.Header
	path := appendListOpts("/api/v1/service-identities?"+url.Values{"sponsor": {sponsor}}.Encode(), opts)
	err = c.do(ctx, http.MethodGet, path, nil, &identities, &hdr)
	return identities, hdr.Get("X-Wardyn-Truncated") == "true", err
}

// GetServiceIdentity reads one service identity (security tier). GET /api/v1/service-identities/{name}.
func (c *Client) GetServiceIdentity(ctx context.Context, name string) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodGet, serviceIdentityPath(name), nil, &out)
	return out, err
}

// UpdateServiceIdentity changes an identity's description, sponsor or suspended state (security tier).
// A sponsor change revokes every token of the identity. PATCH /api/v1/service-identities/{name}.
func (c *Client) UpdateServiceIdentity(ctx context.Context, name string, req UpdateServiceIdentityRequest) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodPatch, serviceIdentityPath(name), req, &out)
	return out, err
}

// RetireServiceIdentity retires an identity for good, revoking its tokens (security tier); calling it
// again finishes an erase that failed. DELETE /api/v1/service-identities/{name}.
func (c *Client) RetireServiceIdentity(ctx context.Context, name string) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodDelete, serviceIdentityPath(name), nil, &out)
	return out, err
}

// AddServiceIdentitySponsor adds sponsor as a co-sponsor of the identity (security tier): up to ten people besides
// its sponsor, any of whom can mint and revoke its tokens. With the second-human governance rule on, the add is held
// and the call returns a PendingApprovalError. POST /api/v1/service-identities/{name}/sponsors.
func (c *Client) AddServiceIdentitySponsor(ctx context.Context, name, sponsor string) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodPost, serviceIdentityPath(name)+"/sponsors", AddServiceIdentitySponsorRequest{Sponsor: sponsor}, &out)
	return out, err
}

// RemoveServiceIdentitySponsor removes principal as a sponsor of the identity (security tier), ending the tokens
// they minted. Removing the sponsor makes the longest-standing eligible co-sponsor the sponsor. With the second-human
// governance rule on, a removal from an identity with sponsor_cap is held and the call returns a
// PendingApprovalError. DELETE /api/v1/service-identities/{name}/sponsors/{principal}.
func (c *Client) RemoveServiceIdentitySponsor(ctx context.Context, name, principal string) (ServiceIdentity, error) {
	var out ServiceIdentity
	err := c.do(ctx, http.MethodDelete, serviceIdentityPath(name)+"/sponsors/"+url.PathEscape(principal), nil, &out)
	return out, err
}

// ListMyServiceIdentities lists the identities the caller sponsors (a signed-in person).
// GET /api/v1/me/service-identities.
func (c *Client) ListMyServiceIdentities(ctx context.Context, opts ...ListOpts) ([]ServiceIdentity, error) {
	var out []ServiceIdentity
	err := c.do(ctx, http.MethodGet, appendListOpts("/api/v1/me/service-identities", opts), nil, &out)
	return out, err
}

// MintServiceToken mints a token of a service identity the caller sponsors; Token holds the plaintext,
// which the server shows once. It needs the sponsor's signed-in browser session, so a bearer token
// cannot mint: the CLI has no verb for it. POST /api/v1/me/service-identities/{name}/tokens.
func (c *Client) MintServiceToken(ctx context.Context, name string, req MintServiceTokenRequest) (APIToken, error) {
	var out APIToken
	err := c.do(ctx, http.MethodPost, myServiceTokensPath(name), req, &out)
	return out, err
}

// ListServiceTokens lists the tokens of an identity the caller sponsors; no row carries the plaintext.
// GET /api/v1/me/service-identities/{name}/tokens.
func (c *Client) ListServiceTokens(ctx context.Context, name string, opts ...ListOpts) ([]APIToken, error) {
	out, _, err := c.ListServiceTokensPage(ctx, name, opts...)
	return out, err
}

// ListServiceTokensPage is ListServiceTokens plus the server's X-Wardyn-Truncated signal.
func (c *Client) ListServiceTokensPage(ctx context.Context, name string, opts ...ListOpts) (tokens []APIToken, truncated bool, err error) {
	var hdr http.Header
	err = c.do(ctx, http.MethodGet, appendListOpts(myServiceTokensPath(name), opts), nil, &tokens, &hdr)
	return tokens, hdr.Get("X-Wardyn-Truncated") == "true", err
}

// RevokeServiceToken revokes one token of an identity the caller sponsors.
// DELETE /api/v1/me/service-identities/{name}/tokens/{id}.
func (c *Client) RevokeServiceToken(ctx context.Context, name string, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, myServiceTokensPath(name)+"/"+id.String(), nil, nil)
}

// CreateAPIToken mints a token for the caller's own identity; Token holds the plaintext, which the server
// shows once. It needs a signed-in browser session, so a bearer token cannot mint: the CLI has no verb for
// it. POST /api/v1/me/tokens.
func (c *Client) CreateAPIToken(ctx context.Context, req CreateAPITokenRequest) (APIToken, error) {
	var out APIToken
	err := c.do(ctx, http.MethodPost, "/api/v1/me/tokens", req, &out)
	return out, err
}

// RevokeAPIToken revokes one of the caller's own tokens. DELETE /api/v1/me/tokens/{id}.
func (c *Client) RevokeAPIToken(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/tokens/"+id.String(), nil, nil)
}

// RevokePersonAPITokensResult is what POST /api/v1/people/{principal}/tokens/revoke answers.
type RevokePersonAPITokensResult struct {
	Principal string `json:"principal"`
	// Revoked are the ids of the tokens this call revoked; empty on a second call.
	Revoked      []uuid.UUID `json:"revoked"`
	RevokedCount int         `json:"revoked_count"`
	// AlreadyRevokedCount counts the tokens revoked before the call, or by someone else during it.
	AlreadyRevokedCount int `json:"already_revoked_count"`
	// LiveAfter is how many of the person's tokens were still unrevoked when the server read them again: 0 on
	// success. nil when the server could not read them again, which only a 500 answers.
	LiveAfter *int `json:"live_after,omitempty"`
}

// RevokePersonAPITokens revokes every API token one person owns, for offboarding or account deletion
// (security tier). principal is percent-encoded here; reason, when not empty, goes in the audit row. A
// token that could not be revoked, or one still unrevoked afterwards, is a 500 whose reason is
// token_revoke_unfinished: when that error body arrives whole within the SDK's 1 MiB error-body limit, the
// result is still filled with what the call did (the ids revoked so far, the counts, and LiveAfter when the
// server read the tokens again), returned beside the *APIError. Past that limit the result stays empty and
// only the *APIError is returned. Run it again.
// POST /api/v1/people/{principal}/tokens/revoke.
func (c *Client) RevokePersonAPITokens(ctx context.Context, principal string, reason string) (RevokePersonAPITokensResult, error) {
	var body any
	if reason != "" {
		body = map[string]string{"reason": reason}
	}
	var out RevokePersonAPITokensResult
	err := c.do(ctx, http.MethodPost, "/api/v1/people/"+url.PathEscape(principal)+"/tokens/revoke", body, &out)
	return out, err
}

// MoveToken links a live admin-minted token to the service identity that replaces it (security tier).
// It never revokes: the old token keeps working until an admin revokes it. POST /api/v1/tokens/{id}/move.
func (c *Client) MoveToken(ctx context.Context, id uuid.UUID, serviceIdentity string) (TokenMoved, error) {
	var out TokenMoved
	err := c.do(ctx, http.MethodPost, "/api/v1/tokens/"+id.String()+"/move", MoveTokenRequest{ServiceIdentity: serviceIdentity}, &out)
	return out, err
}
