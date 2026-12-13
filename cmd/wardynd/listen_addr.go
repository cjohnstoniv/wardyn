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
	"log/slog"
	"net"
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
	// set, so a name that resolves to 127.0.0.1 AND a LAN address is not
	// loopback-only. The routable twin below asks the opposite question and so
	// uses ANY — both fail closed, in opposite directions.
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
	// address is enough to be serving a no-auth admin API on the internet, so a
	// dual-stack name whose A record is private and whose AAAA is public must
	// still refuse. Resolving the hostname AT ALL is the fix: this was the last
	// of the three classifiers still doing a bare net.ParseIP, so naming the
	// public interface instead of numbering it skipped the -local-mode refusal
	// entirely.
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
//
// A host NAME is resolved here too, once, and replaced by the one address the
// listener would bind (pinListenHost), so the answer the classifiers judge is
// the socket that is served and a later change of DNS answer cannot move it.
func normalizeListenAddr(listen string) string {
	if strings.TrimSpace(listen) == "" {
		return defaultListenAddr
	}
	return pinListenHost(listen)
}

// pinListenHost replaces the host name of a "host:port" listen address with the
// address net.Listen would pick for it: the first IPv4 address the name resolves
// to, else the first address. An IP literal, a loopback name, an empty host and
// a name that does not resolve are returned as given; the last is judged
// unresolved by the classifiers, which refuse where the answer matters.
func pinListenHost(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	host = strings.TrimSpace(host)
	if err != nil || host == "" || net.ParseIP(host) != nil || loopback.Host(strings.ToLower(host)) {
		return listen
	}
	addrs, err := lookupListenHost(host)
	if err != nil {
		slog.Warn("wardynd: a listen host name did not resolve, so it cannot be bound at a checked address; the boot refusals that depend on the address apply to it",
			slog.String("host", host), slog.Any("err", err))
		return listen
	}
	pick := addrs[0]
	for _, a := range addrs {
		if a.IP.To4() != nil {
			pick = a
			break
		}
	}
	return net.JoinHostPort(pick.String(), port)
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
	// surface these two callers refuse for, so a dual-stack name whose A record
	// is a LAN address and whose AAAA is ::1 must still refuse.
	for _, ip := range ips {
		if !ip.IsLoopback() && !ip.IsUnspecified() {
			return true
		}
	}
	return false
}

// lookupListenIPs is net.DefaultResolver.LookupIPAddr, indirected so the boot
// classifier can be tested without depending on the test host's DNS or /etc/hosts.
var lookupListenIPs = net.DefaultResolver.LookupIPAddr

// listenHostIPs resolves a listen host to the addresses it actually binds: the
// literal for an IP, and the RESOLVED set for a hostname. ok=false means "cannot
// be classified"; classifyListenHost says which of the two ways that happens.
//
// Resolving the hostname matters. The callers ask one question — does this
// address bind a specific non-loopback interface a LAN peer can reach — and the
// answer for `lan-host.corp:8080` is yes, identically to the literal it resolves
// to. Treating every hostname as unclassifiable would let the
// -local-trust-forwarder refusal, whose entire job is catching a LAN bind with
// the loopback-peer gate disabled, be skipped by naming the interface instead of
// numbering it. The plaintext-listen refusal has the same hole.
func listenHostIPs(host string) ([]net.IP, bool) {
	ips, ok, _ := classifyListenHost(host)
	return ips, ok
}

// classifyListenHost is listenHostIPs with the unknown answer kept apart from
// the harmless one. ok=false with unresolved=false is a bind that names no
// interface to judge (the empty host), which the callers read as "do not
// refuse". unresolved=true is a name whose addresses
// could not be established (a failed or empty lookup): the classifiers that gate
// a refusal read it as "may be the interface the refusal exists for", so a
// resolver failure cannot clear one.
//
// Bounded so a slow or dead resolver cannot hang boot: a hung daemon is a worse
// outcome than a slow refusal.
func classifyListenHost(host string) (ips []net.IP, ok, unresolved bool) {
	if host == "" {
		return nil, false, false
	}
	if ip := net.ParseIP(host); ip != nil {
		return []net.IP{ip}, true, false
	}
	// "localhost" is loopback BY DEFINITION (RFC 6761) and is answered without a
	// lookup, exactly as it was before this function existed. Resolving it would
	// make the most common local bind depend on the host's resolver — and a
	// deployment whose /etc/hosts is odd would silently lose the loopback
	// classification rather than gain a better one.
	if loopback.Host(strings.ToLower(host)) {
		return []net.IP{net.IPv4(127, 0, 0, 1)}, true, false
	}
	addrs, err := lookupListenHost(host)
	for _, a := range addrs {
		ips = append(ips, a.IP)
	}
	return ips, err == nil, err != nil
}

// listenNameUnresolved reports whether listen's host is a name whose addresses could not be established,
// so a refusal that rests on the address can say that, not that the bind is a specific interface.
func listenNameUnresolved(listen string) bool {
	_, _, unresolved := classifyListenHost(listenHost(listen))
	return unresolved
}

// lookupListenHost resolves a host name through lookupListenIPs under
// listenLookupTimeout; the error is the lookup's, or says the answer was empty.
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

// pinListenFlags normalizes -listen and pins every other listener flag through the same function, so the
// same-address guards compare addresses that were resolved once and the listeners bind what was compared.
func pinListenFlags(f *bootFlags) {
	*f.listen = normalizeListenAddr(*f.listen)
	for _, addr := range []*string{f.internalListen, f.sshListen, f.uiListen, f.metricsListen} {
		*addr = pinListenHost(*addr)
	}
}

// listenLookupTimeout bounds the one boot-time DNS lookup above.
const listenLookupTimeout = 2 * time.Second
