// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package awssso

import (
	"context"
	"errors"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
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
		page, err := portalRead(ctx, func() (*sso.ListAccountsOutput, error) {
			return c.portal.ListAccounts(ctx, &sso.ListAccountsInput{AccessToken: aws.String(accessToken), NextToken: next})
		})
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
		page, err := portalRead(ctx, func() (*sso.ListAccountRolesOutput, error) {
			return c.portal.ListAccountRoles(ctx, &sso.ListAccountRolesInput{
				AccessToken: aws.String(accessToken), AccountId: aws.String(accountID), NextToken: next,
			})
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

// AccountRoles is one account the session reaches and the roles it may take there.
type AccountRoles struct {
	Account
	Roles []string
}

// roleListers is how many accounts' roles RolesByAccount reads at once.
const roleListers = 4

// RolesByAccount lists the roles accessToken may take in each of accts,
// roleListers accounts at a time, in accts' order. An account the session does
// not reach (KindRefused) or that lists no role is left out; any other failure
// ends the listing with that error.
func (c *Client) RolesByAccount(ctx context.Context, accessToken string, accts []Account) ([]AccountRoles, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	roles := make([][]string, len(accts))
	var (
		mu    sync.Mutex
		first error // the first read that failed, other than a refused account
		wg    sync.WaitGroup
	)
	sem := make(chan struct{}, roleListers)
	for i, a := range accts {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			r, err := c.Roles(ctx, accessToken, a.ID)
			switch {
			case err == nil:
				roles[i] = r
			case KindOf(err) != KindRefused:
				mu.Lock()
				if first == nil {
					first = err
					cancel() // the listing has failed: the reads still running or to start are not wanted
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if first == nil && ctx.Err() != nil {
		first = classify("list-account-roles", ctx.Err()) // the caller went away before every account was read
	}
	if first != nil {
		return nil, first
	}
	var out []AccountRoles
	for i, a := range accts {
		if len(roles[i]) > 0 {
			out = append(out, AccountRoles{Account: a, Roles: roles[i]})
		}
	}
	return out, nil
}

// portalTries bounds the reads of one portal page: one that AWS throttled or
// failed on its side (429 or 5xx) is read again after a pause that doubles,
// from portalPause, with jitter; any other answer is final at once. A
// transport error is not tried again: its time out has already been spent.
const portalTries = 4

// portalPause is the first pause between portal reads (a var so tests need not wait).
var portalPause = 200 * time.Millisecond

func portalRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	for try := 1; ; try++ {
		out, err := read()
		if err == nil || try == portalTries || !portalRetryable(err) {
			return out, err
		}
		pause := portalPause << (try - 1)
		pause = pause/2 + rand.N(pause/2+1)
		select {
		case <-ctx.Done():
			return out, err
		case <-time.After(pause):
		}
	}
}

// portalRetryable: AWS answered 429 (throttling) or a 5xx.
func portalRetryable(err error) bool {
	var resp *awshttp.ResponseError
	if !errors.As(err, &resp) {
		return false
	}
	code := resp.HTTPStatusCode()
	return code == http.StatusTooManyRequests || code >= http.StatusInternalServerError
}
