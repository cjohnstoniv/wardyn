// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package awssso

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/sso"
)

// MaxEntries caps each listing. A person with more accounts, or roles in one
// account, sees the first MaxEntries.
const MaxEntries = 1000

// Account is one account the session reaches.
type Account struct {
	ID   string
	Name string
}

// Accounts lists the accounts accessToken reaches, page by page.
func (c *Client) Accounts(ctx context.Context, accessToken string) ([]Account, error) {
	var out []Account
	var next *string
	for pages := 0; pages < MaxEntries; pages++ {
		page, err := c.portal.ListAccounts(ctx, &sso.ListAccountsInput{AccessToken: aws.String(accessToken), NextToken: next})
		if err != nil {
			return nil, classify("list-accounts", err)
		}
		for _, a := range page.AccountList {
			out = append(out, Account{ID: aws.ToString(a.AccountId), Name: aws.ToString(a.AccountName)})
		}
		if next = page.NextToken; aws.ToString(next) == "" || len(out) >= MaxEntries {
			break
		}
	}
	return out[:min(len(out), MaxEntries)], nil
}

// Roles lists the roles accessToken may take in accountID, page by page. An
// account the session does not reach is a KindRefused *Error.
func (c *Client) Roles(ctx context.Context, accessToken, accountID string) ([]string, error) {
	var out []string
	var next *string
	for pages := 0; pages < MaxEntries; pages++ {
		page, err := c.portal.ListAccountRoles(ctx, &sso.ListAccountRolesInput{
			AccessToken: aws.String(accessToken), AccountId: aws.String(accountID), NextToken: next,
		})
		if err != nil {
			return nil, classify("list-account-roles", err)
		}
		for _, r := range page.RoleList {
			out = append(out, aws.ToString(r.RoleName))
		}
		if next = page.NextToken; aws.ToString(next) == "" || len(out) >= MaxEntries {
			break
		}
	}
	return out[:min(len(out), MaxEntries)], nil
}
