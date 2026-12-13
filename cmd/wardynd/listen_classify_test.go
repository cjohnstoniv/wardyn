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
// needed it.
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
		// Fail closed on the routable question, and NOT loopback-only.
		{"dual-stack: one loopback, one LAN", "dual.corp:8080", true, false,
			"one LAN-reachable address is enough to re-open the surface; loopback-only is a claim about the whole set"},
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
			if got := listenBindsSpecificRoutable(c.listen); got != c.wantRoutable {
				t.Errorf("listenBindsSpecificRoutable(%q) = %v, want %v — %s", c.listen, got, c.wantRoutable, c.why)
			}
			if got := listenIsLoopback(c.listen); got != c.wantLoopback {
				t.Errorf("listenIsLoopback(%q) = %v, want %v — %s", c.listen, got, c.wantLoopback, c.why)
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
			f := testLocalModeFlags(c.listen, true)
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
// ANY, not all, exactly like listenBindsSpecificRoutable: one publicly-routable
// address is enough to be serving no-auth on the internet.
func TestListenIsRoutablePublicResolvesHostnames(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"public-host.example.com": {"203.0.113.10"},
		"lan-host.corp":           {"192.168.1.50"},
		"loop-alias.corp":         {"127.0.0.1"},
		"split.example.com":       {"10.0.0.7", "198.51.100.9"}, // private AND public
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
		{"split private/public", "split.example.com:8080", true,
			"ANY: one public address is enough to be serving no-auth on the internet"},
		{"hostname that does not resolve", "nope.invalid:8080", true,
			"an unresolved name may be the public interface; the refusal applies"},
		{"loopback literal", "127.0.0.1:8080", false, "unchanged"},
		{"private literal", "10.0.0.5:8080", false, "unchanged"},
		{"unspecified bind", "0.0.0.0:8080", false, "warned, never refused"},
		{"empty host", ":8080", false, "unchanged"},
		{"localhost", "localhost:8080", false, "unchanged"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := listenIsRoutablePublic(c.listen); got != c.want {
				t.Errorf("listenIsRoutablePublic(%q) = %v, want %v — %s", c.listen, got, c.want, c.why)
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

// TestListenNameIsPinnedToTheAddressItWasJudgedOn: the console's host name is
// resolved once at parse time and replaced by the address the listener binds, so
// the policy decision and the served socket are one address even when the
// resolver answers differently on the next call.
func TestListenNameIsPinnedToTheAddressItWasJudgedOn(t *testing.T) {
	answers := [][]string{{"192.168.1.50"}, {"127.0.0.1"}}
	calls := 0
	prev := lookupListenIPs
	t.Cleanup(func() { lookupListenIPs = prev })
	lookupListenIPs = func(_ context.Context, _ string) ([]net.IPAddr, error) {
		a := answers[min(calls, len(answers)-1)]
		calls++
		out := make([]net.IPAddr, 0, len(a))
		for _, s := range a {
			out = append(out, net.IPAddr{IP: net.ParseIP(s)})
		}
		return out, nil
	}

	got := normalizeListenAddr("flip.corp:8080")
	if got != "192.168.1.50:8080" {
		t.Fatalf("normalizeListenAddr(flip.corp:8080) = %q, want the resolved address", got)
	}
	// The next answer is loopback; the pinned address no longer asks the resolver.
	if !listenBindsSpecificRoutable(got) {
		t.Errorf("listenBindsSpecificRoutable(%q) = false; the pinned LAN address must be judged as a LAN address", got)
	}
	posture := tlsPosture{}
	if err := refusePlaintextListen("-listen", got, posture, false); err == nil {
		t.Errorf("plaintext on the pinned LAN address %q was not refused", got)
	}
	if calls != 1 {
		t.Errorf("resolver called %d times, want 1: the pinned address is judged without another lookup", calls)
	}
}

// TestListenPinPicksTheAddressTheListenerBinds: a name with both families is
// pinned to its first IPv4 address, as net.Listen would pick it; a name that
// does not resolve, a literal and a loopback name are left as they were.
func TestListenPinPicksTheAddressTheListenerBinds(t *testing.T) {
	stubListenLookup(t, map[string][]string{
		"dual.corp": {"2001:db8::1", "10.0.0.7"},
		"v6.corp":   {"2001:db8::2"},
	})
	for in, want := range map[string]string{
		"dual.corp:8080":     "10.0.0.7:8080",
		"v6.corp:8080":       "[2001:db8::2]:8080",
		"nope.invalid:8080":  "nope.invalid:8080",
		"10.1.2.3:8080":      "10.1.2.3:8080",
		"localhost:8080":     "localhost:8080",
		":8080":              ":8080",
		"[::1]:8080":         "[::1]:8080",
		"no-port-given.corp": "no-port-given.corp",
	} {
		if got := normalizeListenAddr(in); got != want {
			t.Errorf("normalizeListenAddr(%q) = %q, want %q", in, got, want)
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
	err = refusePlaintextListen("-listen", "lan-host.corp:8080", tlsPosture{}, false)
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
