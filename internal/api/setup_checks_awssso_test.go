// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

// No test in this package dials AWS: a reach row a test does not probe itself
// reads as a failed probe.
func init() {
	awsReachDefaultProbe = func(context.Context, string) error { return errors.New("tests do not reach AWS") }
}

// The AWS sign-in reach rows: one per region for the OIDC host and the portal
// host, info while the background probe runs, then ok or a failure whose
// status follows WARDYN_AWS_SIGNIN for the portal.
func TestAWSSignInReachRows(t *testing.T) {
	for _, tc := range []struct {
		name       string
		server     bool
		portalFail string
	}{
		{"sandbox", false, "info"},
		{"server", true, "warn"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			srv := h.srv
			srv.cfg.AWSSignInServer = tc.server
			srv.awsReach.probe = func(_ context.Context, target string) error {
				if strings.Contains(target, "portal.sso.") {
					return &net.DNSError{Err: "no such host", Name: "portal.sso.us-east-1.amazonaws.com"}
				}
				return nil
			}
			site := credentialSite(ssoProvider())
			rows := srv.awsSignInReachRows(site)
			if len(rows) != 2 || rows[0].ID != "aws_signin_reach:oidc:us-east-1" || rows[1].ID != "aws_signin_reach:portal:us-east-1" {
				t.Fatalf("rows = %+v, want the oidc and portal rows for us-east-1", rows)
			}
			for _, r := range rows {
				if r.Status != "info" {
					t.Fatalf("before the probe: %s = %s, want info", r.ID, r.Status)
				}
			}
			srv.WaitBackground()
			rows = srv.awsSignInReachRows(site)
			if rows[0].Status != "ok" || rows[0].Label != "AWS sign-in reach: oidc.us-east-1.amazonaws.com" {
				t.Errorf("oidc row = %+v, want ok", rows[0])
			}
			if rows[1].Status != tc.portalFail || !strings.Contains(rows[1].Detail, "did not resolve") ||
				!strings.Contains(rows[1].Fix, "WARDYN_DAEMON_PROXY_URL") {
				t.Errorf("portal row = %+v, want %s naming the DNS failure and WARDYN_DAEMON_PROXY_URL", rows[1], tc.portalFail)
			}
		})
	}
}

// No enabled bedrock_sso provider, no rows; a failed OIDC probe warns in
// either mode.
func TestAWSSignInReachRows_ScopeAndOIDC(t *testing.T) {
	h := newHarness(t)
	srv := h.srv
	if rows := srv.awsSignInReachRows(credentialSite(openAIProvider())); len(rows) != 0 {
		t.Fatalf("rows without a bedrock_sso provider = %+v", rows)
	}
	off := ssoProvider()
	off.Disabled = true
	if rows := srv.awsSignInReachRows(credentialSite(off)); len(rows) != 0 {
		t.Fatalf("rows for a disabled provider = %+v", rows)
	}
	srv.awsReach.probe = func(context.Context, string) error { return errors.New("refused") }
	srv.awsSignInReachRows(credentialSite(ssoProvider()))
	srv.WaitBackground()
	if rows := srv.awsSignInReachRows(credentialSite(ssoProvider())); rows[0].Status != "warn" {
		t.Fatalf("oidc row after a failed probe = %+v, want warn", rows[0])
	}
}
