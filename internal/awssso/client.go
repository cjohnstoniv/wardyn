// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package awssso is wardynd's own AWS IAM Identity Center client for the
// server sign-in: the device authorization on the OIDC service and the account
// and role listing on the access portal. Every call is unsigned (the services
// model them so), goes once with no SDK retry (a portal page AWS throttled or
// failed on its side is read again, bounded: portalRead), and dials through
// http.DefaultTransport, so it follows WARDYN_DAEMON_PROXY_URL as the session
// renewal does.
package awssso

import (
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/service/sso"
	"github.com/aws/aws-sdk-go-v2/service/ssooidc"
	oidctypes "github.com/aws/aws-sdk-go-v2/service/ssooidc/types"
	"github.com/aws/smithy-go"
)

// Client talks to one region's OIDC service and access portal.
type Client struct {
	oidc   *ssooidc.Client
	portal *sso.Client
}

// New builds the two service clients directly, never from the shared AWS
// configuration loader: that reads the host's AWS files, environment and
// instance metadata, and this client needs none of them. endpoint, when set,
// replaces both services' base URL (the test endpoint override).
func New(region, endpoint string, timeout time.Duration) *Client {
	var base *string
	if endpoint != "" {
		base = aws.String(endpoint)
	}
	hc := NewHTTPClient(timeout)
	return &Client{
		oidc: ssooidc.New(ssooidc.Options{
			Region: region, Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{},
			BaseEndpoint: base, HTTPClient: hc,
		}),
		portal: sso.New(sso.Options{
			Region: region, Credentials: aws.AnonymousCredentials{}, Retryer: aws.NopRetryer{},
			BaseEndpoint: base, HTTPClient: hc,
		}),
	}
}

// NewHTTPClient is the transport every call here uses. It follows no
// redirect: the OIDC bodies carry the client secret and device code, which
// net/http would replay to whatever host a 307 named.
func NewHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     http.DefaultTransport,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Kind is how a failed call is to be answered.
type Kind int

// The kinds of failure a call can end in.
const (
	// KindPending: the person has not approved the device code yet.
	KindPending Kind = iota + 1
	// KindSlowDown: polled faster than AWS allows.
	KindSlowDown
	// KindExpired: the device code expired.
	KindExpired
	// KindDenied: the person declined the device code.
	KindDenied
	// KindInvalidGrant: the device code is spent or unknown.
	KindInvalidGrant
	// KindRefused: AWS refused the request itself; trying again will not help.
	KindRefused
	// KindUnreachable: no usable answer came back (a transport error, a time
	// out, a server error or throttling); trying again later may.
	KindUnreachable
)

// Error is a failed call. Its text names the operation and AWS's error code,
// never a request field, so it is safe to log.
type Error struct {
	Kind Kind
	Op   string
	Code string
	err  error
}

func (e *Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("aws sso %s: %s", e.Op, e.Code)
	}
	return fmt.Sprintf("aws sso %s: no usable answer", e.Op)
}

func (e *Error) Unwrap() error { return e.err }

// KindOf is err's Kind, or 0 for an error this package did not return.
func KindOf(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

// classify turns an SDK error into an *Error. A 4xx AWS did not model as one
// of the device-flow answers is a refusal, except throttling.
func classify(op string, err error) error {
	var (
		pending  *oidctypes.AuthorizationPendingException
		slowDown *oidctypes.SlowDownException
		expired  *oidctypes.ExpiredTokenException
		denied   *oidctypes.AccessDeniedException
		grant    *oidctypes.InvalidGrantException
		internal *oidctypes.InternalServerException
		apiErr   smithy.APIError
		resp     *awshttp.ResponseError
	)
	e := &Error{Op: op, err: err}
	if errors.As(err, &apiErr) {
		e.Code = apiErr.ErrorCode()
	}
	switch {
	case errors.As(err, &pending):
		e.Kind = KindPending
	case errors.As(err, &slowDown):
		e.Kind = KindSlowDown
	case errors.As(err, &expired):
		e.Kind = KindExpired
	case errors.As(err, &denied):
		e.Kind = KindDenied
	case errors.As(err, &grant):
		e.Kind = KindInvalidGrant
	case errors.As(err, &internal):
		e.Kind = KindUnreachable
	case errors.As(err, &resp) && refusalStatus(resp.HTTPStatusCode()):
		e.Kind = KindRefused
		if e.Code == "" {
			e.Code = fmt.Sprintf("status %d", resp.HTTPStatusCode())
		}
	default:
		e.Kind = KindUnreachable
	}
	return e
}

// refusalStatus: a 4xx other than throttling. A transport failure carries
// status 0.
func refusalStatus(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusTooManyRequests
}
