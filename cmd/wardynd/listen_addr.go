// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The LISTEN-ADDRESS CLASSIFIERS: the one place that answers "what does this
// bind actually expose", split out of main.go for the 1000-line file-size gate
// (scripts/check-file-size.sh) when hostname resolution was added.
//
// They are together because they are ONE question asked three ways — is this
// loopback, is it a specific routable interface, is it publicly routable — and
// three boot refusals rest on the answers: -local-mode on a public bind,
// -local-trust-forwarder on a LAN bind, and plaintext HTTP on a LAN bind. Kept
// in one file so a future fourth caller finds the whole rule rather than the
// arm nearest to it.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/loopback"
)

// listenHost extracts the host portion of a listen address, tolerating a bare
// host, a bare ":port", or "host:port".
func listenHost(listen string) string {
	if host, _, err := net.SplitHostPort(listen); err == nil {
		return strings.TrimSpace(host)
	}
	return strings.TrimSpace(listen)
}

// listenIsLoopback reports whether the listen address binds ONLY the loopback
// interface (127.0.0.0/8, ::1, or host "localhost"). An empty host (":8080") or
// 0.0.0.0/[::] binds all interfaces and is NOT loopback.
func listenIsLoopback(listen string) bool {
	ips, ok := listenHostIPs(listenHost(listen))
	if !ok {
		return false
	}
	// EVERY address, not any: "binds only loopback" is a claim about the whole
	// set. The routable twin below asks the opposite question and so uses ANY —
	// both fail closed, in opposite directions.
	for _, ip := range ips {
		if !ip.IsLoopback() {
			return false
		}
	}
	return true
}

// listenIsRoutablePublic reports whether the listen address binds a SPECIFIC,
// globally-routable public IP (not loopback, not private/RFC1918, not link-local,
// and not the unspecified all-interfaces bind). It is the fail-closed gate for
// LocalMode: a no-auth public API must never be served on a public IP. The
// unspecified bind (":8080"/0.0.0.0) is treated as non-public here — it MIGHT
// include a public IP, so it earns a loud warning rather than a refusal (refusing
// it would block the common docker-bridge/compose single-host case).
func listenIsRoutablePublic(listen string) bool {
	ips, ok, unresolved := classifyListenHost(listenHost(listen))
	if unresolved {
		return true // a name with no known address may be a public one — see classifyListenHost
	}
	if !ok {
		return false // nothing to classify — see listenHostIPs on why that is not a refusal
	}
	// ANY address, not all — the same direction as listenBindsSpecificRoutable
	// and the opposite of listenIsLoopback's "every". One publicly-routable
	// address is enough to be serving a no-auth admin API on the internet. A
	// host name is judged at the address pinListenFlags pinned it to, the one
	// the listener binds, so naming the public interface refuses as numbering
	// it does.
	for _, ip := range ips {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		if ip.IsGlobalUnicast() {
			return true
		}
	}
	return false
}

// defaultListenAddr is the compiled-in -listen/WARDYN_LISTEN default, named so
// the flag registration (parseBootFlags) and normalizeListenAddr below cannot
// drift apart.
const defaultListenAddr = ":8080"

// normalizeListenAddr turns an empty (or whitespace-only) listen address into
// the documented default.
//
// An empty value is not a bind: net/http reads Server.Addr == "" as ":http",
// i.e. 0.0.0.0:80, while every classifier above reads it as "cannot classify"
// and so silences ALL THREE listen-based boot refusals on the way there —
// -local-mode on a public bind, -local-trust-forwarder on a LAN bind, and
// plaintext HTTP on a LAN bind. It arrives that way from `docker run -e
// WARDYN_LISTEN` with no value, a compose `WARDYN_LISTEN=` passthrough, or a
// bare `-listen=`, none of which state an intent worth honouring. Normalising
// once at parse time means the classifiers and the server see the same real
// address.
func normalizeListenAddr(listen string) string {
	if strings.TrimSpace(listen) == "" {
		return defaultListenAddr
	}
	return listen
}

// pinListenHost replaces the host of a "host:port" listen address with the one
// address boot judges and binds for it: a name's first IPv4 address, else its
// first address (the one net.Listen would pick), and 127.0.0.1 for localhost,
// the address classifyListenHost gives it. pinned carries each lower-cased
// name's answer from flag to flag, "" for a name that did not resolve, so a
// name is looked up once however many flags give it. An IP literal, an empty
// host, a value with no port and a name that did not resolve are returned as
// given; classifyListenHost judges the last unresolved.
func pinListenHost(listen string, pinned map[string]string) string {
	host, port, err := net.SplitHostPort(listen)
	host = strings.TrimSpace(host)
	if err != nil || host == "" || listenIPLiteral(host) != nil {
		return listen
	}
	key := strings.ToLower(host)
	ip, seen := pinned[key]
	if !seen {
		ip = resolveListenPin(key)
		pinned[key] = ip
	}
	if ip == "" {
		return listen
	}
	return net.JoinHostPort(ip, port)
}

// resolveListenPin is pinListenHost's lookup of one name: the address to bind,
// or "" when the name did not resolve, logged once per name.
func resolveListenPin(host string) string {
	if loopback.Host(host) {
		return "127.0.0.1"
	}
	addrs, err := lookupListenHost(host)
	if err != nil {
		slog.Warn("wardynd: a listen host name did not resolve, so it has no checked address and is not bound; the boot refusals that depend on the address apply to it",
			slog.String("host", host), slog.Any("err", err))
		return ""
	}
	pick := addrs[0]
	for _, a := range addrs {
		if a.IP.To4() != nil {
			pick = a
			break
		}
	}
	return pick.String()
}

// listenBindsSpecificRoutable reports whether the listen address binds a
// SPECIFIC non-loopback interface — a private/RFC1918, link-local, or public IP
// a LAN peer can reach directly. It EXCLUDES loopback (peers are already local)
// and the unspecified all-interfaces bind (0.0.0.0/[::]), which from inside a
// container is indistinguishable from the safe compose 127.0.0.1-publish
// topology. It is the fail-closed gate for -local-trust-forwarder, which
// disables the loopback-PEER check and is therefore safe ONLY on a loopback or
// unspecified/compose bind. Unlike listenIsRoutablePublic this DELIBERATELY
// catches private and link-local too: with the peer gate disabled, those are
// LAN-reachable no-auth surfaces as well.
func listenBindsSpecificRoutable(listen string) bool {
	ips, ok, unresolved := classifyListenHost(listenHost(listen))
	if unresolved {
		// An unknown answer must not read as a permitted one: a name whose
		// addresses could not be established may bind a LAN interface, so the
		// refusals that rest on this answer apply to it too.
		return true
	}
	if !ok {
		return false // nothing to classify — see listenHostIPs on why that is not a refusal
	}
	// ANY address, not all: one LAN-reachable address is enough to re-open the
	// surface these two callers refuse for.
	for _, ip := range ips {
		if !ip.IsLoopback() && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// lookupListenIPs is net.DefaultResolver.LookupIPAddr, indirected so the boot
// listen pin can be tested without depending on the test host's DNS or /etc/hosts.
var lookupListenIPs = net.DefaultResolver.LookupIPAddr

// listenHostIPs is the address a listen host is judged at: the literal for an
// IP and 127.0.0.1 for localhost. ok=false means "cannot be classified";
// classifyListenHost says which of the two ways that happens.
//
// A host name is judged at the address pinListenFlags pinned it to, so the
// answer for `lan-host.corp:8080` is the answer for the LAN address it resolved
// to: naming the interface instead of numbering it leaves the
// -local-trust-forwarder and plaintext-listen refusals where they were.
func listenHostIPs(host string) ([]net.IP, bool) {
	ips, ok, _ := classifyListenHost(host)
	return ips, ok
}

// classifyListenHost is listenHostIPs with the unknown answer kept apart from
// the harmless one. ok=false with unresolved=false is a bind that names no
// interface to judge (the empty host), which the callers read as "do not
// refuse". unresolved=true is any other host name. It is not looked up here:
// pinListenFlags replaced every listener flag's name that resolved with its
// address, so a name left in one is a name whose one lookup failed, and asking
// again could judge an answer no listener binds. A name from elsewhere is judged
// the same way. The classifiers that gate a refusal read unresolved as "may be
// the interface the refusal exists for", so a resolver failure cannot clear one.
func classifyListenHost(host string) (ips []net.IP, ok, unresolved bool) {
	if host == "" {
		return nil, false, false
	}
	if ip := listenIPLiteral(host); ip != nil {
		return []net.IP{ip}, true, false
	}
	// "localhost" is loopback BY DEFINITION (RFC 6761) and is answered without a
	// lookup, exactly as it was before this function existed. Resolving it would
	// make the most common local bind depend on the host's resolver — and a
	// deployment whose /etc/hosts is odd would silently lose the loopback
	// classification rather than gain a better one. pinListenHost binds it at
	// this same address.
	if loopback.Host(strings.ToLower(host)) {
		return []net.IP{net.IPv4(127, 0, 0, 1)}, true, false
	}
	return nil, false, true
}

// listenIPLiteral parses host as an IP address, a zoned IPv6 one included
// (net.ParseIP refuses the zone), or returns nil.
func listenIPLiteral(host string) net.IP {
	a, err := netip.ParseAddr(host)
	if err != nil {
		return nil
	}
	return net.IP(a.AsSlice())
}

// listenNameUnresolved reports whether listen's host is a name pinListenFlags could not resolve (classifyListenHost),
// so a refusal that rests on the address can say that, not that the bind is a specific interface.
func listenNameUnresolved(listen string) bool {
	_, _, unresolved := classifyListenHost(listenHost(listen))
	return unresolved
}

// lookupListenHost resolves a host name through lookupListenIPs under
// listenLookupTimeout; the error is the lookup's, or says the answer was empty.
// Bounded so a slow or dead resolver cannot hang boot: a hung daemon is a worse
// outcome than a slow refusal.
func lookupListenHost(host string) ([]net.IPAddr, error) {
	ctx, cancel := context.WithTimeout(context.Background(), listenLookupTimeout)
	defer cancel()
	addrs, err := lookupListenIPs(ctx, host)
	if err == nil && len(addrs) == 0 {
		err = errors.New("the lookup returned no addresses")
	}
	if err != nil {
		return nil, err
	}
	return addrs, nil
}

// pinListenFlags gives an empty -listen its default and pins every listener flag through one map, so each
// distinct host name is looked up once: the classifiers, the same-address guards and the binds all read that
// one answer, however the resolver answers later. -ui-sandbox-listen is kept as written too (uiListenTyped).
func pinListenFlags(f *bootFlags) {
	*f.listen = normalizeListenAddr(*f.listen)
	f.uiListenTyped = *f.uiListen
	pinned := map[string]string{}
	for _, addr := range []*string{f.listen, f.internalListen, f.sshListen, f.uiListen, f.metricsListen} {
		*addr = pinListenHost(*addr, pinned)
	}
}

// unresolvedListenBindRefusal is what a bind makes of a pin that found no address. Binding the name would look
// it up again and serve on an address no boot check judged, so a listener whose name did not resolve is not
// bound and boot stops, as it does when a bind's own lookup fails. It runs before the first bind and after the
// boot checks, so refusePlaintextListen and resolveLocalMode name the cause first where they apply. The SSH
// gateway is not here: a failed bind of it does not stop boot (bindSSHGatewayEarly).
func unresolvedListenBindRefusal(f *bootFlags) error {
	for _, l := range []struct{ flag, addr string }{
		{"-listen", *f.listen},
		{"-internal-listen", boundInternalListen(*f.internalListen, *f.controlURL)},
		{"-ui-sandbox-listen", *f.uiListen},
		{"-metrics-listen", *f.metricsListen},
	} {
		if listenNameUnresolved(l.addr) {
			return fmt.Errorf("refusing to start: the host name in the %s address %q did not resolve at boot, so it has no checked address to bind; "+
				"use an IP address or a name that resolves", l.flag, l.addr)
		}
	}
	return nil
}

// listenLookupTimeout bounds the one boot-time lookup of each listen host name (resolveListenPin).
const listenLookupTimeout = 2 * time.Second
