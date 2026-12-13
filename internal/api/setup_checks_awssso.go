// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/awssso"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The AWS sign-in reach rows: can wardynd itself reach the two AWS IAM
// Identity Center hosts a sign-in in wardynd talks to? The renewal already
// needs oidc.<region>; the server sign-in also needs portal.sso.<region>. A
// probe is one GET over the sign-in's own client, so it follows
// WARDYN_DAEMON_PROXY_URL; any HTTP answer passes. Probed in the background
// and memoised per host, as hostProxyMemo is: a status poll never waits on one.
const (
	awsReachTTL     = 10 * time.Minute
	awsReachTimeout = 3 * time.Second
	// awsReachRecheck is the ?recheck= value that probes again before the TTL,
	// at most once per awsReachRecheckGap for a host.
	awsReachRecheck    = "aws_signin"
	awsReachRecheckGap = 10 * time.Second
)

// awsReachMemo holds the last probe of each host. The zero value is ready.
type awsReachMemo struct {
	mu    sync.Mutex
	hosts map[string]*awsReachResult
	// probe is the prober; nil means awsReachDefaultProbe. Tests set it.
	probe func(ctx context.Context, target string) error
}

// awsReachDefaultProbe is the prober a memo with none uses. The package's
// tests replace it, so no test dials AWS.
var awsReachDefaultProbe = awsReachProbe

type awsReachResult struct {
	at      time.Time
	err     error
	latency time.Duration
	known   bool
	probing bool
}

// awsReachProbe GETs target once with the sign-in's client.
func awsReachProbe(ctx context.Context, target string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := awssso.NewHTTPClient(awsReachTimeout).Do(req)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// awsReachOf returns target's last probe, starting a new one in the background
// when there is none or it is older than awsReachTTL, or, on a recheck, older
// than awsReachRecheckGap. done, set when it started one, closes once that
// probe's result is in.
func (s *Server) awsReachOf(target string, recheck bool) (last awsReachResult, done <-chan struct{}) {
	m := &s.awsReach
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.hosts == nil {
		m.hosts = map[string]*awsReachResult{}
	}
	res := m.hosts[target]
	if res == nil {
		res = &awsReachResult{}
		m.hosts[target] = res
	}
	age := s.cfg.Now().Sub(res.at)
	if !res.probing && (!res.known || age >= awsReachTTL || recheck && age >= awsReachRecheckGap) {
		res.probing = true
		probe := m.probe
		if probe == nil {
			probe = awsReachDefaultProbe
		}
		finished := make(chan struct{})
		done = finished
		s.goBackground(func() {
			defer close(finished)
			ctx, cancel := context.WithTimeout(context.Background(), awsReachTimeout)
			defer cancel()
			start := time.Now()
			err := probe(ctx, target)
			latency := time.Since(start)
			m.mu.Lock()
			defer m.mu.Unlock()
			*res = awsReachResult{at: s.cfg.Now(), err: err, latency: latency, known: true}
		})
	}
	return *res, done
}

// awsReachViaProxy reports whether wardynd's transport sends a request for
// target through a proxy.
func awsReachViaProxy(target string) bool {
	tr, ok := http.DefaultTransport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		return false
	}
	req, err := http.NewRequest(http.MethodGet, target, nil)
	if err != nil {
		return false
	}
	u, err := tr.Proxy(req)
	return err == nil && u != nil
}

// awsReachLast returns target's last probe, starting none.
func (s *Server) awsReachLast(target string) awsReachResult {
	m := &s.awsReach
	m.mu.Lock()
	defer m.mu.Unlock()
	if res := m.hosts[target]; res != nil {
		return *res
	}
	return awsReachResult{}
}

// awsReachErrorClass names what kind of failure err is, never its text.
func awsReachErrorClass(err error) string {
	var dnsErr *net.DNSError
	var netErr net.Error
	var certErr *tls.CertificateVerificationError
	var authErr x509.UnknownAuthorityError
	switch {
	case errors.As(err, &dnsErr):
		return "the name did not resolve"
	case errors.As(err, &certErr), errors.As(err, &authErr):
		return "its TLS certificate was not trusted"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "the connection timed out"
	}
	return "the connection failed"
}

// awsSignInRegions is every region a bedrock_sso provider signs in through,
// sorted, and which of them an enabled one uses.
func awsSignInRegions(sc types.SiteConfig) (regions []string, inUse map[string]bool) {
	if sc.ModelProviders == nil {
		return nil, nil
	}
	inUse = map[string]bool{}
	for _, p := range sc.ModelProviders.Providers {
		r := providerBedrockSettings(p).Region
		if p.Kind != types.ModelProviderBedrockSSO || !awsSSORegionPattern.MatchString(r) {
			continue
		}
		if !slices.Contains(regions, r) {
			regions = append(regions, r)
		}
		inUse[r] = inUse[r] || !p.Disabled
	}
	slices.Sort(regions)
	return regions, inUse
}

// awsSignInReachRows are the aws_signin_reach rows: per region, the OIDC host
// and the access portal host (the endpoint override's when set). Never
// Blocking; a failed portal row is only info while sign-ins run in a sandbox,
// whose own route reaches it.
func (s *Server) awsSignInReachRows(sc types.SiteConfig, recheck bool) []SetupCheck {
	portalFail := "info"
	if s.cfg.AWSSignInServer {
		portalFail = "warn"
	}
	type reachHost struct{ region, kind, host, failStatus, target string }
	var hosts []reachHost
	regions, inUse := awsSignInRegions(sc)
	for _, region := range regions {
		for _, h := range []reachHost{
			{region, "oidc", "oidc." + region + ".amazonaws.com", "warn", ""},
			{region, "portal", "portal.sso." + region + ".amazonaws.com", portalFail, ""},
		} {
			h.target = "https://" + h.host + "/"
			if s.cfg.AWSSSOEndpointOverride != "" {
				h.target = s.cfg.AWSSSOEndpointOverride + "/"
				if u, err := url.Parse(s.cfg.AWSSSOEndpointOverride); err == nil {
					h.host = u.Host
				}
			}
			hosts = append(hosts, h)
		}
	}
	// A recheck answers with the probes it started, waiting for them up to
	// awsReachTimeout.
	if recheck {
		var started []<-chan struct{}
		for _, h := range hosts {
			if !inUse[h.region] {
				continue
			}
			if _, done := s.awsReachOf(h.target, true); done != nil {
				started = append(started, done)
			}
		}
		awsReachWait(started, awsReachTimeout)
	}
	var rows []SetupCheck
	for _, h := range hosts {
		// A region only disabled providers name is never probed: its row
		// reports the last probe, if any.
		var res awsReachResult
		if inUse[h.region] {
			res, _ = s.awsReachOf(h.target, false)
		} else {
			res = s.awsReachLast(h.target)
		}
		row := awsReachRow(h.kind, h.region, h.host, h.failStatus, res, inUse[h.region])
		viaProxy := awsReachViaProxy(h.target)
		row.ViaProxy = &viaProxy
		rows = append(rows, row)
	}
	return rows
}

// awsReachWait waits for every probe in started to finish, or for limit.
func awsReachWait(started []<-chan struct{}, limit time.Duration) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for _, done := range started {
		select {
		case <-done:
		case <-timer.C:
			return
		}
	}
}

func awsReachRow(kind, region, host, failStatus string, res awsReachResult, inUse bool) SetupCheck {
	chk := SetupCheck{ID: "aws_signin_reach:" + kind + ":" + region, Label: "AWS sign-in reach: " + host, InUse: &inUse}
	switch {
	case !inUse:
		chk.Status, chk.Detail = "info", "Only disabled providers sign in through "+region+", so wardynd does not check "+host+"."
		if res.known && res.err == nil {
			chk.Detail = "Only disabled providers sign in through " + region + "; wardynd reached " + host + " when it last checked."
			chk.LatencyMS = max(int(res.latency.Milliseconds()), 1)
		} else if res.known {
			chk.Detail = "Only disabled providers sign in through " + region + "; wardynd could not reach " + host +
				" when it last checked: " + awsReachErrorClass(res.err) + "."
		}
	case !res.known:
		chk.Status, chk.Detail = "info", "wardynd has not reached "+host+" yet; the check is running."
	case res.err == nil:
		chk.Status, chk.Detail = "ok", "wardynd reaches "+host+"."
		chk.LatencyMS = max(int(res.latency.Milliseconds()), 1)
	default:
		chk.Status = failStatus
		chk.Detail = "wardynd could not reach " + host + ": " + awsReachErrorClass(res.err) + "."
		chk.Fix = "Let wardynd reach " + host + " on 443, through WARDYN_DAEMON_PROXY_URL where its egress needs a proxy."
	}
	return chk
}
