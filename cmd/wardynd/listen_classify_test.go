// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
)

// stubListenLookup replaces the boot classifier's resolver for one test, so
// these assertions never depend on the test host's DNS or /etc/hosts.
func stubListenLookup(t *testing.T, byHost map[string][]string) {
	t.Helper()
	prev := lookupListenIPs
	t.Cleanup(func() { lookupListenIPs = prev })
	lookupListenIPs = func(_ context.Context, host string) ([]net.IPAddr, error) {
		addrs, ok := byHost[host]
		if !ok {
			return nil, errors.New("no such host")
		}
		out := make([]net.IPAddr, 0, len(addrs))
		for _, a := range addrs {
			out = append(out, net.IPAddr{IP: net.ParseIP(a)})
		}
		return out, nil
	}
}

// TestListenClassifiersResolveHostnames pins the boot classifier that two
// refusals depend on: -local-trust-forwarder (which DISABLES the unspoofable
// loopback-peer gate on the unauthenticated local surface) and the
// plaintext-listen refusal (which stops cookies travelling in cleartext to LAN
// interface a LAN peer can reach — and both must answer it for a hostname too,
// not wave it through as "a hostname we can't classify — don't refuse".
// Otherwise naming the LAN interface instead of numbering it skips the refusal:
// WARDYN_LISTEN=lan-host.corp:8080 would boot with the peer gate off.
//
// The table is the whole rule, and the SILENT rows matter as much as the loud
// one: a boot guard that fires on a merely unusual configuration gets filtered
// out of the logs within a week, and is then missing for the deployment that
// needed it. Each address goes through the boot pin first, as every listener
// flag does (pinListenFlags).
func TestListenClassifiersResolveHostnames(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"lan-host.corp":   {"192.168.1.50"},
		"loop-alias.corp": {"127.0.0.1"},
		"dual.corp":       {"::1", "10.0.0.7"}, // loopback AND a LAN address
	})

	for _, c := range []struct {
		name         string
		listen       string
		wantRoutable bool
		wantLoopback bool
		why          string
	}{
		// The defect: a hostname naming the very interface the refusal exists for.
		{"hostname resolving to a LAN address", "lan-host.corp:8080", true, false,
			"binds the specific LAN interface the -local-trust-forwarder refusal exists to catch"},
		// Same answer as the literal it resolves to — the point of the fix.
		{"the literal it resolves to", "192.168.1.50:8080", true, false, "unchanged"},
		// Quiet: safe, merely unusual.
		{"hostname resolving only to loopback", "loop-alias.corp:8080", false, true,
			"an /etc/hosts alias for 127.0.0.1 is exactly as safe as the literal"},
		// Pinned to its IPv4 address, the one the listener binds: a LAN address.
		{"dual-stack: one loopback, one LAN", "dual.corp:8080", true, false,
			"the listener binds the IPv4 LAN address, which re-opens the surface"},
		// Unknown is not permitted: a name with no known address may be the LAN interface.
		{"hostname that does not resolve", "nope.invalid:8080", true, false,
			"an unresolved name must not clear the refusals that rest on this answer"},
		// The pre-existing rows, unchanged.
		{"loopback literal", "127.0.0.1:8080", false, true, "unchanged"},
		{"unspecified bind", "0.0.0.0:8080", false, false, "indistinguishable from the safe compose publish"},
		{"localhost", "localhost:8080", false, true, "unchanged"},
		{"empty", "", false, false, "unchanged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			listen := pinListenHost(c.listen, map[string]string{})
			if got := listenBindsSpecificRoutable(listen); got != c.wantRoutable {
				t.Errorf("listenBindsSpecificRoutable(%q pinned to %q) = %v, want %v — %s", c.listen, listen, got, c.wantRoutable, c.why)
			}
			if got := listenIsLoopback(listen); got != c.wantLoopback {
				t.Errorf("listenIsLoopback(%q pinned to %q) = %v, want %v — %s", c.listen, listen, got, c.wantLoopback, c.why)
			}
		})
	}
}

// TestLocalTrustForwarderRefusesAHostnameBind is the refusal itself, driven
// through resolveLocalMode rather than the classifier — the classifier is the
// mechanism, this is the boot outcome an operator actually gets.
func TestLocalTrustForwarderRefusesAHostnameBind(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"lan-host.corp":   {"192.168.1.50"},
		"loop-alias.corp": {"127.0.0.1"},
	})

	for _, c := range []struct {
		name       string
		listen     string
		wantRefuse bool
	}{
		{"hostname on a LAN interface refuses", "lan-host.corp:8080", true},
		{"hostname on loopback boots", "loop-alias.corp:8080", false},
		{"unresolvable hostname refuses", "nope.invalid:8080", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := testLocalModeFlags(pinListenHost(c.listen, map[string]string{}), true)
			_, err := resolveLocalMode(f)
			if c.wantRefuse && err == nil {
				t.Fatalf("-local-trust-forwarder with listen %q booted; want a refusal — the loopback-peer gate is "+
					"disabled and this binds a LAN interface", c.listen)
			}
			if !c.wantRefuse && err != nil {
				t.Fatalf("-local-trust-forwarder with listen %q refused: %v; want boot", c.listen, err)
			}
		})
	}
}

// testLocalModeFlags builds the minimal bootFlags resolveLocalMode reads: local
// mode ON with no other auth configured, so the -local-trust-forwarder branch is
// the only thing the assertions above vary.
func testLocalModeFlags(listen string, trustFwd bool) *bootFlags {
	l, tf, lmOn := listen, trustFwd, true
	return &bootFlags{
		listen:        &l,
		adminToken:    new(string),
		localMode:     &lmOn,
		localOperator: new(string),
		oidcIssuer:    new(string),
		localTrustFwd: &tf,
	}
}

// TestSecondHumanBootWarningFiresOnlyForTheBrokenCombination pins the boot
// warning R1 owes from the four-eyes fix: WARDYN_EGRESS_SECOND_HUMAN cannot be
// enforced in local mode (that mode authenticates nobody, so requireSecondHuman
// refuses outright with a 503 per decision), and an operator who set both would
// otherwise discover it when their first approval hangs.
//
// The silent rows are the test. A boot warning that fires on a merely unusual
// configuration gets filtered out of the logs within a week, and is then missing
// for the deployment that needed it — so this asserts the two half-configurations
// stay quiet as hard as it asserts the broken one speaks.
func TestSecondHumanBootWarningFiresOnlyForTheBrokenCombination(t *testing.T) {
	stubListenLookup(t, map[string][]string{})

	for _, c := range []struct {
		name      string
		localMode bool
		switchOn  bool
		wantWarn  bool
		env       string // the switch under test; "" means the egress one
	}{
		{"local mode + capability switch on: the same broken combination", true, true, true, "WARDYN_CAPABILITY_SECOND_HUMAN"},
		{"capability switch on, NOT local mode: works normally", false, true, false, "WARDYN_CAPABILITY_SECOND_HUMAN"},
		{"local mode + governance switch on: the same broken combination", true, true, true, "WARDYN_GOVERNANCE_SECOND_HUMAN"},
		{"governance switch on, NOT local mode: works normally", false, true, false, "WARDYN_GOVERNANCE_SECOND_HUMAN"},
		{"local mode + switch on: the broken combination", true, true, true, ""},
		{"local mode, switch off: nothing to say", true, false, false, ""},
		{"switch on, NOT local mode: the switch works normally", false, true, false, ""},
		{"neither", false, false, false, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			env := c.env
			if env == "" {
				env = "WARDYN_EGRESS_SECOND_HUMAN"
			}
			if c.switchOn {
				t.Setenv(env, "1")
			} else {
				t.Setenv(env, "")
			}
			var buf bytes.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			f := testLocalModeFlags("127.0.0.1:8080", false)
			*f.localMode = c.localMode
			if !c.localMode {
				// A configured admin token is what keeps local mode OFF (and off
				// the auto-enable heuristic) without changing anything else.
				*f.adminToken = "tok"
			}
			if _, err := resolveLocalMode(f); err != nil {
				t.Fatalf("resolveLocalMode: %v", err)
			}
			got := strings.Contains(buf.String(), "four-eyes gate cannot be enforced")
			if got != c.wantWarn {
				t.Errorf("boot warning fired = %v, want %v\nlog:\n%s", got, c.wantWarn, buf.String())
			}
			if c.wantWarn && !strings.Contains(buf.String(), "Configure SSO") {
				t.Errorf("the warning must name the remedy; log:\n%s", buf.String())
			}
		})
	}
}

// TestListenIsRoutablePublicResolvesHostnames closes the third classifier's
// hole. listenIsLoopback and listenBindsSpecificRoutable both resolve a
// hostname through listenHostIPs; listenIsRoutablePublic alone still did
// net.ParseIP and returned false for anything that was not a literal. It is the
// fail-closed gate for -local-mode — "a no-auth public API must never be served
// on a public IP" — so naming the public interface instead of numbering it
// booted an UNAUTHENTICATED admin API on the internet with only a warning.
//
// A name is judged at the address the boot pin gives it, the one the listener
// binds: its first IPv4 address.
func TestListenIsRoutablePublicResolvesHostnames(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"public-host.example.com": {"203.0.113.10"},
		"lan-host.corp":           {"192.168.1.50"},
		"loop-alias.corp":         {"127.0.0.1"},
		"split.example.com":       {"10.0.0.7", "198.51.100.9"}, // private AND public
		"split-public.example":    {"198.51.100.9", "10.0.0.7"},
	})

	for _, c := range []struct {
		name   string
		listen string
		want   bool
		why    string
	}{
		{"hostname resolving to a public IP", "public-host.example.com:8080", true,
			"the -local-mode refusal exists for exactly this bind"},
		{"the literal it resolves to", "203.0.113.10:8080", true, "unchanged"},
		{"hostname resolving to a private IP", "lan-host.corp:8080", false,
			"private is the -local-trust-forwarder classifier's business, not this one"},
		{"hostname resolving only to loopback", "loop-alias.corp:8080", false, "safe"},
		{"split, private first", "split.example.com:8080", false,
			"the listener binds the first IPv4 address, the private one; the public one is never served"},
		{"split, public first", "split-public.example:8080", true,
			"the listener binds the first IPv4 address, the public one"},
		{"hostname that does not resolve", "nope.invalid:8080", true,
			"an unresolved name may be the public interface; the refusal applies"},
		{"loopback literal", "127.0.0.1:8080", false, "unchanged"},
		{"private literal", "10.0.0.5:8080", false, "unchanged"},
		{"unspecified bind", "0.0.0.0:8080", false, "warned, never refused"},
		{"empty host", ":8080", false, "unchanged"},
		{"localhost", "localhost:8080", false, "unchanged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			listen := pinListenHost(c.listen, map[string]string{})
			if got := listenIsRoutablePublic(listen); got != c.want {
				t.Errorf("listenIsRoutablePublic(%q pinned to %q) = %v, want %v — %s", c.listen, listen, got, c.want, c.why)
			}
		})
	}
}

// TestEmptyListenNeverReachesTheClassifiers: WARDYN_LISTEN="" (a `docker run
// -e WARDYN_LISTEN` with no value, a compose `WARDYN_LISTEN=` passthrough,
// or `-listen=`) must not survive to net/http, whose Server.Addr == "" means
// ":http" — 0.0.0.0:80 — and every classifier reads "" as "cannot classify",
// which would skip all three listen-based boot refusals on the way there. An
// empty bind states no intent, so it falls back to the same default the
// -listen usage string advertises.
func TestEmptyListenNeverReachesTheClassifiers(t *testing.T) {
	stubListenLookup(t, map[string][]string{})
	for _, raw := range []string{"", "   ", "\t"} {
		got := normalizeListenAddr(raw)
		if got != defaultListenAddr {
			t.Errorf("normalizeListenAddr(%q) = %q, want the documented default %q",
				raw, got, defaultListenAddr)
		}
	}
	for _, raw := range []string{":8080", "127.0.0.1:9000", "0.0.0.0:80", "lan-host.corp:8080"} {
		if got := normalizeListenAddr(raw); got != raw {
			t.Errorf("normalizeListenAddr(%q) = %q, want it left alone", raw, got)
		}
	}
}

// TestListenNameIsPinnedToTheAddressItWasJudgedOn: a resolver whose answer
// changes on every call. Boot looks each host name up once for all its
// listener flags; every flag, classifier, guard and bind then reads that one
// answer, so the address judged is the address bound. A name whose one lookup
// failed is judged unresolved and is not bound, though the next answer would
// have been an address.
func TestListenNameIsPinnedToTheAddressItWasJudgedOn(t *testing.T) {
	for _, c := range []struct {
		name               string
		answers            []string // one per call; "" fails that call
		wantHost           string   // the pinned host; "" keeps the name
		wantPublic, wantLo bool
	}{
		{"public first, loopback next", []string{"203.0.113.7", "127.0.0.1"}, "203.0.113.7", true, false},
		{"loopback first, public next", []string{"127.0.0.1", "203.0.113.7"}, "127.0.0.1", false, true},
		{"no answer first, public next", []string{"", "203.0.113.7"}, "", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			calls := 0
			prev := lookupListenIPs
			t.Cleanup(func() { lookupListenIPs = prev })
			lookupListenIPs = func(_ context.Context, _ string) ([]net.IPAddr, error) {
				a := c.answers[min(calls, len(c.answers)-1)]
				calls++
				if a == "" {
					return nil, errors.New("no such host")
				}
				return []net.IPAddr{{IP: net.ParseIP(a)}}, nil
			}
			listen, ui, metrics, ssh, internal, controlURL := "rot.corp:0", "rot.corp:0", "ROT.corp:9464", "rot.corp:2222", "rot.corp:8443", "https://wardynd:8443"
			f := &bootFlags{listen: &listen, uiListen: &ui, metricsListen: &metrics, sshListen: &ssh, internalListen: &internal, controlURL: &controlURL}
			pinListenFlags(f)

			wantListen := "rot.corp:0"
			if c.wantHost != "" {
				wantListen = net.JoinHostPort(c.wantHost, "0")
			}
			if *f.listen != wantListen || *f.uiListen != wantListen {
				t.Fatalf("pinned -listen %q and -ui-sandbox-listen %q, want both %q", *f.listen, *f.uiListen, wantListen)
			}
			for _, other := range []string{*f.metricsListen, *f.sshListen, *f.internalListen} {
				if !strings.EqualFold(listenHost(other), listenHost(wantListen)) {
					t.Fatalf("pinned %q, want host %q as -listen has", other, listenHost(wantListen))
				}
			}
			if !sameListenAddress(*f.listen, *f.uiListen) {
				t.Errorf("-listen %q and -ui-sandbox-listen %q are not the same address", *f.listen, *f.uiListen)
			}
			if got := listenIsRoutablePublic(*f.listen); got != c.wantPublic {
				t.Errorf("listenIsRoutablePublic(%q) = %v, want %v", *f.listen, got, c.wantPublic)
			}
			if got := listenIsLoopback(*f.listen); got != c.wantLo {
				t.Errorf("listenIsLoopback(%q) = %v, want %v", *f.listen, got, c.wantLo)
			}
			if got := listenNameUnresolved(*f.listen); got != (c.wantHost == "") {
				t.Errorf("listenNameUnresolved(%q) = %v, want %v", *f.listen, got, c.wantHost == "")
			}
			bindErr := unresolvedListenBindRefusal(f)
			if (bindErr != nil) != (c.wantHost == "") {
				t.Errorf("unresolvedListenBindRefusal = %v; want a refusal only for the name that did not resolve", bindErr)
			}
			if c.wantLo {
				// The bind reads the pinned address, so the socket served is the loopback one judged.
				ln, err := net.Listen("tcp", *f.listen)
				if err != nil {
					t.Fatalf("bind %q: %v", *f.listen, err)
				}
				defer ln.Close()
				if ip := ln.Addr().(*net.TCPAddr).IP; !ip.Equal(net.ParseIP(c.wantHost)) {
					t.Errorf("bound %v, judged %s", ip, c.wantHost)
				}
			}
			if calls != 1 {
				t.Errorf("resolver called %d times, want 1: one lookup per host name, every later reader uses its answer", calls)
			}
		})
	}
}

// TestListenPinPicksTheAddressTheListenerBinds: a name with both families is
// pinned to its first IPv4 address, as net.Listen would pick it, and localhost
// to the 127.0.0.1 it is judged at; a name that does not resolve and a literal
// (a zoned one included) are left as they were.
func TestListenPinPicksTheAddressTheListenerBinds(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"dual.corp": {"2001:db8::1", "10.0.0.7"},
		"v6.corp":   {"2001:db8::2"},
	})
	for in, want := range map[string]string{
		"dual.corp:8080":      "10.0.0.7:8080",
		"v6.corp:8080":        "[2001:db8::2]:8080",
		"nope.invalid:8080":   "nope.invalid:8080",
		"10.1.2.3:8080":       "10.1.2.3:8080",
		"localhost:8080":      "127.0.0.1:8080",
		"LocalHost:8080":      "127.0.0.1:8080",
		":8080":               ":8080",
		"[::1]:8080":          "[::1]:8080",
		"[fe80::1%eth0]:8080": "[fe80::1%eth0]:8080",
		"no-port-given.corp":  "no-port-given.corp",
	} {
		if got := pinListenHost(in, map[string]string{}); got != want {
			t.Errorf("pinListenHost(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestUnresolvedSpecificBindCannotClearThePlaintextRefusal: a console name that
// does not resolve is refused as plaintext on a specific interface would be, and
// boots when the operator has configured TLS, a TLS terminator or the override.
func TestUnresolvedSpecificBindCannotClearThePlaintextRefusal(t *testing.T) {
	stubListenLookup(t, map[string][]string{})
	const listen = "wardyn.corp:8080"
	if err := refusePlaintextListen("-listen", listen, tlsPosture{}, false); err == nil {
		t.Error("plaintext on an unresolved name was not refused")
	}
	if err := refusePlaintextListen("-listen", listen, tlsPosture{secureCookies: true}, false); err != nil {
		t.Errorf("secure-cookie posture refused: %v", err)
	}
	if err := refusePlaintextListen("-listen", listen, tlsPosture{}, true); err != nil {
		t.Errorf("explicit plaintext override refused: %v", err)
	}
	// The wildcard stays its own policy: it is not an unknown address.
	if err := refusePlaintextListen("-listen", ":8080", tlsPosture{}, false); err != nil {
		t.Errorf("the unspecified bind was refused: %v", err)
	}
}

// TestPinnedListenFlagsStillCollide: every listener flag goes through the same pin, so two listeners
// that name one host and port are the same address to the same-address guards, whether the name
// resolved or not, and two names that resolve to one address collide too.
func TestPinnedListenFlagsStillCollide(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"myhost.corp": {"10.0.0.9"},
		"alias.corp":  {"10.0.0.9"},
	})
	for _, c := range []struct{ name, listen, other string }{
		{"one resolvable name", "myhost.corp:8080", "myhost.corp:8080"},
		{"two names for one address", "myhost.corp:8080", "alias.corp:8080"},
		{"a name and its address", "myhost.corp:8080", "10.0.0.9:8080"},
		{"one unresolved name", "nope.invalid:8080", "nope.invalid:8080"},
	} {
		t.Run(c.name, func(t *testing.T) {
			listen, ui, metrics, ssh, internal := c.listen, c.other, c.other, c.other, c.other
			f := &bootFlags{listen: &listen, uiListen: &ui, metricsListen: &metrics, sshListen: &ssh, internalListen: &internal}
			pinListenFlags(f)
			if !sameListenAddress(*f.listen, *f.uiListen) {
				t.Errorf("-listen %q and -ui-sandbox-listen %q are no longer the same address", *f.listen, *f.uiListen)
			}
			if err := validateMetricsListenConfig(*f.metricsListen, *f.listen, "", "", ""); err == nil {
				t.Errorf("-metrics-listen %q passed the same-address guard against -listen %q", *f.metricsListen, *f.listen)
			}
		})
	}
	listen, other, empty := "myhost.corp:8080", "alias.corp:9090", ""
	f := &bootFlags{listen: &listen, uiListen: &other, metricsListen: &empty, sshListen: &empty, internalListen: &empty}
	pinListenFlags(f)
	if sameListenAddress(*f.listen, *f.uiListen) || *f.metricsListen != "" {
		t.Errorf("different ports collided, or an off listener was given an address: %q %q %q", *f.listen, *f.uiListen, *f.metricsListen)
	}
}

// TestUnresolvedListenNameRefusalsSayTheNameDidNotResolve: the refusals that an unresolved name
// triggers name the cause, and the resolvable-name refusals keep their own wording.
func TestUnresolvedListenNameRefusalsSayTheNameDidNotResolve(t *testing.T) {
	stubListenLookup(t, map[string][]string{"lan-host.corp": {"192.168.1.50"}})
	err := refusePlaintextListen("-listen", "nope.invalid:8080", tlsPosture{}, false)
	if err == nil || !strings.Contains(err.Error(), "did not resolve") || strings.Contains(err.Error(), "binds a specific") {
		t.Errorf("plaintext refusal for an unresolved name = %v", err)
	}
	err = refusePlaintextListen("-listen", pinListenHost("lan-host.corp:8080", map[string]string{}), tlsPosture{}, false)
	if err == nil || strings.Contains(err.Error(), "did not resolve") || !strings.Contains(err.Error(), "binds a specific") {
		t.Errorf("plaintext refusal for a resolvable name = %v", err)
	}

	demo := testLocalModeFlags("nope.invalid:8080", false)
	*demo.adminToken = demoAdminToken
	if _, err := resolveLocalMode(demo); err == nil || !strings.Contains(err.Error(), "demo token") || !strings.Contains(err.Error(), "did not resolve") {
		t.Errorf("demo token refusal for an unresolved name = %v", err)
	}
	if _, err := resolveLocalMode(testLocalModeFlags("nope.invalid:8080", false)); err == nil || !strings.Contains(err.Error(), "-local-mode") || !strings.Contains(err.Error(), "did not resolve") {
		t.Errorf("-local-mode refusal for an unresolved name = %v", err)
	}
}

// TestUnresolvedListenNameIsNotBound: each listener that boot binds refuses a host name that did not resolve, and
// names its flag; the internal listener only when it binds (an https control-plane URL), and an off listener never.
func TestUnresolvedListenNameIsNotBound(t *testing.T) {
	for _, c := range []struct {
		name, flag, controlURL string
		set                    func(f *bootFlags, addr string)
	}{
		{"console", "-listen", "https://wardynd:8443", func(f *bootFlags, a string) { *f.listen = a }},
		{"internal listener", "-internal-listen", "https://wardynd:8443", func(f *bootFlags, a string) { *f.internalListen = a }},
		{"internal listener off", "", "http://127.0.0.1:8080", func(f *bootFlags, a string) { *f.internalListen = a }},
		{"ui-sandbox gateway", "-ui-sandbox-listen", "https://wardynd:8443", func(f *bootFlags, a string) { *f.uiListen = a }},
		{"metrics listener", "-metrics-listen", "https://wardynd:8443", func(f *bootFlags, a string) { *f.metricsListen = a }},
		{"ssh gateway: its failed bind does not stop boot", "", "https://wardynd:8443", func(f *bootFlags, a string) { *f.sshListen = a }},
	} {
		t.Run(c.name, func(t *testing.T) {
			listen, internal, ui, metrics, ssh, controlURL := "127.0.0.1:8080", ":8443", "", "", "", c.controlURL
			f := &bootFlags{listen: &listen, internalListen: &internal, uiListen: &ui, metricsListen: &metrics, sshListen: &ssh, controlURL: &controlURL}
			if err := unresolvedListenBindRefusal(f); err != nil {
				t.Fatalf("literal and off listeners refused: %v", err)
			}
			c.set(f, "nope.invalid:9999")
			err := unresolvedListenBindRefusal(f)
			if c.flag == "" {
				if err != nil {
					t.Errorf("refused: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), c.flag+" address") || !strings.Contains(err.Error(), "did not resolve") {
				t.Errorf("refusal = %v; want one naming %s and that the name did not resolve", err, c.flag)
			}
		})
	}
}

// TestUISandboxFallbackURLKeepsTheHostAsWritten: the UI-sandbox gateway binds its pinned address, while the value
// boot hands api.Config.UIListenAddr keeps the host as written. With no advertise URL or origin template the
// gateway's URLs are "http://" + that value, so localhost:8081 is published as http://localhost:8081 and a console
// on localhost:8080 reaches it same-site.
func TestUISandboxFallbackURLKeepsTheHostAsWritten(t *testing.T) {
	stubListenLookup(t, map[string][]string{"ui.corp": {"10.0.0.9"}})
	for _, c := range []struct{ ui, wantBind, wantURL string }{
		{"localhost:8081", "127.0.0.1:8081", "http://localhost:8081"},
		{"ui.corp:8081", "10.0.0.9:8081", "http://ui.corp:8081"},
		{"", "", ""},
	} {
		listen, ui, empty := ":8080", c.ui, ""
		f := &bootFlags{listen: &listen, uiListen: &ui, metricsListen: &empty, sshListen: &empty, internalListen: &empty}
		pinListenFlags(f)
		if *f.uiListen != c.wantBind {
			t.Errorf("-ui-sandbox-listen %q is bound at %q, want %q", c.ui, *f.uiListen, c.wantBind)
		}
		url := ""
		if f.uiListenTyped != "" {
			url = "http://" + f.uiListenTyped
		}
		if url != c.wantURL {
			t.Errorf("-ui-sandbox-listen %q publishes fallback %q, want %q", c.ui, url, c.wantURL)
		}
	}
}
