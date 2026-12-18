// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/entra"
)

const (
	defaultEntraAuthority = "https://login.microsoftonline.com"
	defaultEntraAudience  = "https://service.flow.microsoft.com/"
	// entraRetryEvery bounds the token requests a failing identity costs.
	entraRetryEvery = 30 * time.Second
	// entraMaxMargin is how long before a token's expiry it is replaced.
	entraMaxMargin = 5 * time.Minute
)

// validateEntra checks a channel's entra object and builds its token source. Errors name the channel id and
// the field, never a value.
func (ch *Channel) validateEntra() error {
	e := ch.Entra
	if e == nil {
		return nil
	}
	bad := func(rule string) error {
		return fmt.Errorf("approval notify config: channel %q: entra %s", ch.ID, rule)
	}
	if ch.Type != TypeTeams {
		return bad("is only for a teams channel")
	}
	if ch.BearerToken != "" {
		return bad("and bearer_token are both set; both would set Authorization")
	}
	tenant, err := uuid.Parse(e.TenantID)
	if err != nil {
		return bad("tenant_id must be a UUID (value withheld)")
	}
	client, err := uuid.Parse(e.ClientID)
	if err != nil {
		return bad("client_id must be a UUID (value withheld)")
	}
	if e.ClientSecret == "" || strings.IndexFunc(e.ClientSecret, unicode.IsControl) >= 0 {
		return bad("client_secret must be non-empty with no control character (value withheld)")
	}
	au, _ := url.Parse(defaultEntraAuthority)
	if e.Authority != "" {
		u, ok := httpsURL(e.Authority)
		if !ok || (u.Path != "" && u.Path != "/") {
			return bad("authority must be an https URL with a host and no userinfo, path, query or fragment (value withheld)")
		}
		u.Path, u.RawPath = "", "" // the root path is dropped; the parsed URL is kept, so no host is re-parsed
		au = u
		e.Authority = u.String()
	}
	audience := defaultEntraAudience
	if e.Audience != "" {
		if _, ok := httpsURL(e.Audience); !ok {
			return bad("audience must be an https URL with a host and no userinfo, query or fragment (value withheld)")
		}
		audience = e.Audience
	}
	e.TenantID, e.ClientID = tenant.String(), client.String()
	ch.entra = &entraSource{clock: time.Now, fetching: make(chan struct{}, 1), authority: au, tenant: e.TenantID, clientID: e.ClientID, secret: e.ClientSecret, scope: audience + "/.default"}
	return nil
}

// httpsURL parses s as an https URL with a host and no userinfo, query or fragment.
func httpsURL(s string) (*url.URL, bool) {
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		strings.ContainsAny(s, "?#") {
		return nil, false
	}
	return u, true
}

// entraSource gets, caches and replaces the app-only token of one channel. A channel's copies all share it.
type entraSource struct {
	authority *url.URL
	tenant    string
	clientID  string
	secret    string
	scope     string
	clock     func() time.Time // time.Now; a test replaces it

	fetching    chan struct{} // holds one value while a fetch runs, so concurrent sends make one request
	mu          sync.Mutex    // guards what follows, and is never held across a request
	tok         string
	refreshAt   time.Time
	failedUntil time.Time
	failed      result
}

// token returns the cached token while it is fresh, and otherwise fetches one. now is the caller's clock; the
// time spent waiting and fetching is added to it, so every decision is made against the time it is made at. A
// failed fetch is remembered for entraRetryEvery from its completion, so a failing identity does not cost a
// request per send. A caller's own cancellation is never remembered, and stops its wait; a deadline that ends a fetch is a provider timeout and is.
func (s *entraSource) token(ctx context.Context, client *http.Client, now time.Time) (string, result) {
	start := s.clock()
	if tok, r, ok := s.cached(now); ok {
		return tok, r
	}
	select {
	case s.fetching <- struct{}{}:
		defer func() { <-s.fetching }()
	case <-ctx.Done():
		return "", classifyToken(ctx.Err())
	}
	if tok, r, ok := s.cached(now.Add(s.clock().Sub(start))); ok {
		return tok, r // another caller fetched, or failed, while this one waited
	}
	if ctx.Err() != nil { // the caller ended while it waited for the slot: nothing was asked of the provider
		return "", classifyToken(ctx.Err())
	}
	fetchCtx, cancel := context.WithTimeout(ctx, sendTimeout) // a caller with no deadline cannot hold the fetch slot
	defer cancel()
	tok, ttl, err := entra.ExchangeSecret(fetchCtx, client, s.authority, s.tenant, s.clientID, s.scope, s.secret)
	done := now.Add(s.clock().Sub(start))
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		if errors.Is(err, entra.ErrNoUsableToken) && fetchCtx.Err() != nil {
			err = fetchCtx.Err() // the deadline cut the 200's body short: a timeout, not a bad answer
		}
		r := classifyToken(err)
		if !errors.Is(ctx.Err(), context.Canceled) { // a caller's own cancellation says nothing about the provider; a deadline does
			s.tok, s.failed, s.failedUntil = "", r, done.Add(entraRetryEvery)
		}
		return "", r
	}
	s.failed, s.failedUntil = result{}, time.Time{}
	s.tok = tok
	s.refreshAt = done.Add(ttl - min(entraMaxMargin, ttl/2))
	return tok, result{}
}

// cached answers from the cache or the failure memo as of at; ok is false when a fetch is due.
func (s *entraSource) cached(at time.Time) (string, result, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok != "" && at.Before(s.refreshAt) {
		return s.tok, result{}, true
	}
	if at.Before(s.failedUntil) {
		return "", s.failed, true
	}
	return "", result{}, false
}

// drop forgets the token a trigger refused, unless a newer one has replaced it.
func (s *entraSource) drop(used string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tok == used {
		s.tok = ""
	}
}

// classifyToken reduces a token exchange error to a class without ever formatting it.
func classifyToken(err error) result {
	var te *entra.TokenError
	if errors.As(err, &te) {
		retry := te.Status == http.StatusRequestTimeout || te.Status == http.StatusTooManyRequests || te.Status >= 500
		switch {
		case te.Status >= 300 && te.Status < 400:
			return result{class: "token_redirect_refused"}
		case te.Status >= 200 && te.Status < 300:
			return result{class: "token_malformed", retryable: true}
		case te.Code != "" && te.Code != "unrecognised":
			return result{class: "token_error:" + te.Code, retryable: retry}
		}
		return result{class: "token_http_status:" + strconv.Itoa(te.Status), retryable: retry}
	}
	if errors.Is(err, entra.ErrNoUsableToken) {
		return result{class: "token_malformed", retryable: true}
	}
	r := classify(err)
	r.class = "token_" + r.class
	return r
}
