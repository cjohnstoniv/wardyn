// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"
	"net/url"
	"time"
)

// The ProviderSignIn.State values.
const (
	ProviderSignInWaiting = "waiting"
	ProviderSignInChoose  = "choose"
	ProviderSignInDone    = "done"
	ProviderSignInExpired = "expired"
	ProviderSignInDenied  = "denied"
	ProviderSignInFailed  = "failed"
	ProviderSignInNone    = "none"
)

// ProviderSignInAccount is one AWS account a sign-in's session reaches, with
// the roles AWS lists for the person in it.
type ProviderSignInAccount struct {
	AccountID   string   `json:"account_id"`
	AccountName string   `json:"account_name"`
	Roles       []string `json:"roles"`
}

// ProviderSignIn is an AWS sign-in wardynd runs itself for a bedrock_sso
// model provider (WARDYN_AWS_SIGNIN=server).
type ProviderSignIn struct {
	// Flow is "server". A sign-in that runs in a sign-in sandbox answers
	// StartProviderSignIn with RunID instead.
	Flow string `json:"flow,omitempty"`
	// RunID is the sign-in sandbox's run, when the server runs the sign-in
	// in one.
	RunID    string `json:"run_id,omitempty"`
	SignInID string `json:"sign_in_id,omitempty"`
	// State is one of the ProviderSignIn* values.
	State string `json:"state"`
	// VerificationURL and UserCode are AWS's device-code page and code, set
	// while waiting. Approve the code in your own browser; whoever approves it
	// signs the session in.
	VerificationURL string     `json:"verification_url,omitempty"`
	UserCode        string     `json:"user_code,omitempty"`
	ExpiresAt       *time.Time `json:"expires_at,omitempty"`
	// IntervalSeconds is how often to ask again while waiting.
	IntervalSeconds int `json:"interval_seconds,omitempty"`
	// Accounts is set while choosing: the pairs ChooseProviderSignIn takes.
	Accounts []ProviderSignInAccount `json:"accounts,omitempty"`
	// Reason says why a sign-in ended failed, expired or denied.
	Reason string `json:"reason,omitempty"`
	// AWSCode is AWS's error code on a failed sign-in, when AWS gave one.
	AWSCode string `json:"aws_code,omitempty"`
	// On done: the account and role the stored session is for, the account's
	// name when AWS listed it, and the last time the session can be used or
	// renewed (unset when that is unknown).
	AccountID   string     `json:"account_id,omitempty"`
	RoleName    string     `json:"role_name,omitempty"`
	AccountName string     `json:"account_name,omitempty"`
	RenewsUntil *time.Time `json:"renews_until,omitempty"`
}

func providerSignInPath(providerID string) string {
	return "/api/v1/model-providers/" + url.PathEscape(providerID) + "/sign-in"
}

func componentSignInPath(componentID string) string {
	return "/api/v1/components/" + url.PathEscape(componentID) + "/sign-in"
}

// StartProviderSignIn starts the caller's own sign-in for a model provider
// (POST /api/v1/model-providers/{id}/sign-in). An AWS sign-in wardynd runs
// itself answers its link and code; any other answers RunID.
func (c *Client) StartProviderSignIn(ctx context.Context, providerID string) (ProviderSignIn, error) {
	return c.startSignIn(ctx, providerSignInPath(providerID))
}

// StartComponentSignIn starts the caller's own AWS sign-in for an AWS CLI
// component (POST /api/v1/components/{id}/sign-in), as StartProviderSignIn
// does for a model provider.
func (c *Client) StartComponentSignIn(ctx context.Context, componentID string) (ProviderSignIn, error) {
	return c.startSignIn(ctx, componentSignInPath(componentID))
}

func (c *Client) startSignIn(ctx context.Context, path string) (ProviderSignIn, error) {
	var out ProviderSignIn
	err := c.do(ctx, http.MethodPost, path, nil, &out)
	return out, err
}

// ProviderSignIn reads, and advances, the caller's own sign-in signInID for a
// model provider (GET /api/v1/model-providers/{id}/sign-in?sign_in=…). Ask no
// faster than IntervalSeconds. 503 aws_signin_unreachable keeps the sign-in.
func (c *Client) ProviderSignIn(ctx context.Context, providerID, signInID string) (ProviderSignIn, error) {
	return c.pollSignIn(ctx, providerSignInPath(providerID), signInID)
}

// ComponentSignIn reads, and advances, the caller's own sign-in signInID for
// an AWS CLI component (GET /api/v1/components/{id}/sign-in?sign_in=…).
func (c *Client) ComponentSignIn(ctx context.Context, componentID, signInID string) (ProviderSignIn, error) {
	return c.pollSignIn(ctx, componentSignInPath(componentID), signInID)
}

func (c *Client) pollSignIn(ctx context.Context, path, signInID string) (ProviderSignIn, error) {
	var out ProviderSignIn
	err := c.do(ctx, http.MethodGet, path+"?sign_in="+url.QueryEscape(signInID), nil, &out)
	return out, err
}

// ChooseProviderSignIn stores a sign-in waiting in ProviderSignInChoose for
// one listed account and role (POST /api/v1/model-providers/{id}/sign-in/choice).
// Stored, State is ProviderSignInDone. 409 signin_not_choosing, 422
// signin_choice_not_listed.
func (c *Client) ChooseProviderSignIn(ctx context.Context, providerID, signInID, accountID, roleName string) (ProviderSignIn, error) {
	return c.chooseSignIn(ctx, providerSignInPath(providerID), signInID, accountID, roleName)
}

// ChooseComponentSignIn is ChooseProviderSignIn for an AWS CLI component
// (POST /api/v1/components/{id}/sign-in/choice).
func (c *Client) ChooseComponentSignIn(ctx context.Context, componentID, signInID, accountID, roleName string) (ProviderSignIn, error) {
	return c.chooseSignIn(ctx, componentSignInPath(componentID), signInID, accountID, roleName)
}

func (c *Client) chooseSignIn(ctx context.Context, path, signInID, accountID, roleName string) (ProviderSignIn, error) {
	var out ProviderSignIn
	body := map[string]string{"sign_in_id": signInID, "account_id": accountID, "role_name": roleName}
	err := c.do(ctx, http.MethodPost, path+"/choice", body, &out)
	if err == nil && out.State == "" {
		out.State = ProviderSignInDone
	}
	return out, err
}
