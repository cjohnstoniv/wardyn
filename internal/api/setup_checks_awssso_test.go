// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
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
			rows := srv.awsSignInReachRows(site, false)
			if len(rows) != 2 || rows[0].ID != "aws_signin_reach:oidc:us-east-1" || rows[1].ID != "aws_signin_reach:portal:us-east-1" {
				t.Fatalf("rows = %+v, want the oidc and portal rows for us-east-1", rows)
			}
			for _, r := range rows {
				if r.Status != "info" {
					t.Fatalf("before the probe: %s = %s, want info", r.ID, r.Status)
				}
			}
			srv.WaitBackground()
			rows = srv.awsSignInReachRows(site, false)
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

// No bedrock_sso provider, no rows; a disabled one's region is listed and
// never probed; a failed OIDC probe warns in either mode.
func TestAWSSignInReachRows_ScopeAndOIDC(t *testing.T) {
	h := newHarness(t)
	srv := h.srv
	if rows := srv.awsSignInReachRows(credentialSite(openAIProvider()), false); len(rows) != 0 {
		t.Fatalf("rows without a bedrock_sso provider = %+v", rows)
	}
	// A region only a disabled provider names gets its rows, not in use, and
	// is never probed, recheck or not.
	off := ssoProvider()
	off.Disabled = true
	srv.awsReach.probe = func(context.Context, string) error { t.Error("a disabled provider's region was probed"); return nil }
	rows := srv.awsSignInReachRows(credentialSite(off), true)
	srv.WaitBackground()
	if len(rows) != 2 || rows[0].ID != "aws_signin_reach:oidc:us-east-1" {
		t.Fatalf("rows for a disabled provider = %+v, want its region's two", rows)
	}
	for _, r := range rows {
		if r.InUse == nil || *r.InUse || r.Status != "info" || r.Fix != "" || !strings.Contains(r.Detail, "does not check") {
			t.Fatalf("disabled-only row = %+v, want info, not in use, not checked", r)
		}
	}
	srv.awsReach.probe = func(context.Context, string) error { return errors.New("refused") }
	srv.awsSignInReachRows(credentialSite(ssoProvider()), false)
	srv.WaitBackground()
	if rows := srv.awsSignInReachRows(credentialSite(ssoProvider()), false); rows[0].Status != "warn" {
		t.Fatalf("oidc row after a failed probe = %+v, want warn", rows[0])
	}
}

// A reach row names whether the probe went through a proxy, the probe's
// latency once the host answered, and that its region is in use; a recheck
// probes again before the TTL, but not twice within awsReachRecheckGap.
func TestAWSSignInReachRows_FieldsAndRecheck(t *testing.T) {
	h := newHarness(t)
	srv := h.srv
	var probes atomic.Int32
	srv.awsReach.probe = func(context.Context, string) error { probes.Add(1); return nil }
	now := time.Now()
	srv.cfg.Now = func() time.Time { return now }
	site := credentialSite(ssoProvider())
	srv.awsSignInReachRows(site, false)
	srv.WaitBackground()
	rows := srv.awsSignInReachRows(site, true)
	if n := probes.Load(); n != 2 {
		t.Fatalf("probes after a recheck inside the gap = %d, want 2", n)
	}
	for _, r := range rows {
		if r.InUse == nil || !*r.InUse || r.ViaProxy == nil || *r.ViaProxy != awsReachViaProxy("https://"+strings.TrimPrefix(r.Label, "AWS sign-in reach: ")+"/") ||
			r.Status != "ok" || r.LatencyMS < 1 {
			t.Fatalf("row = %+v, want ok, in use, with a latency", r)
		}
	}
	now = now.Add(awsReachRecheckGap)
	srv.awsSignInReachRows(site, false)
	srv.WaitBackground()
	if n := probes.Load(); n != 2 {
		t.Fatalf("probes without a recheck inside the TTL = %d, want 2", n)
	}
	srv.awsSignInReachRows(site, true)
	srv.WaitBackground()
	if n := probes.Load(); n != 4 {
		t.Fatalf("probes after a recheck past the gap = %d, want 4", n)
	}
	b, err := json.Marshal(rows[0])
	if err != nil || !strings.Contains(string(b), `"in_use":true`) || !strings.Contains(string(b), `"via_proxy":`) ||
		!strings.Contains(string(b), `"latency_ms":`) {
		t.Fatalf("row JSON = %s, want via_proxy, latency_ms and in_use inline", b)
	}
	if b, _ := json.Marshal(SetupCheck{ID: "x"}); strings.Contains(string(b), "in_use") {
		t.Fatalf("another row's JSON = %s carries the reach fields", b)
	}
}

// A recheck answers with the result of the probe it started, not the memo
// it replaces.
func TestAWSSignInReachRows_RecheckAnswersTheNewProbe(t *testing.T) {
	h := newHarness(t)
	srv := h.srv
	var fail atomic.Bool
	fail.Store(true)
	srv.awsReach.probe = func(context.Context, string) error {
		if fail.Load() {
			return errors.New("refused")
		}
		return nil
	}
	now := time.Now()
	srv.cfg.Now = func() time.Time { return now }
	site := credentialSite(ssoProvider())
	srv.awsSignInReachRows(site, false)
	srv.WaitBackground()
	if rows := srv.awsSignInReachRows(site, false); rows[0].Status != "warn" {
		t.Fatalf("oidc row after a failed probe = %+v, want warn", rows[0])
	}
	fail.Store(false)
	now = now.Add(awsReachRecheckGap)
	rows := srv.awsSignInReachRows(site, true)
	if rows[0].Status != "ok" || rows[1].Status != "ok" {
		t.Fatalf("rows on the recheck = %+v, want the new probe's ok", rows)
	}
}
