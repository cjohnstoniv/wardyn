// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/loopback"
)

// PreviewDomainUnderConsole reports whether the host previews are served from is the console's own host or a
// subdomain of it, so that a page there can set a Domain cookie the console receives. The console's host is the
// host of WARDYN_OIDC_REDIRECT_URL, which its sign-in cookies are tied to; the preview host is the host of
// WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE ({run} read as one label), else of WARDYN_UI_SANDBOX_ADVERTISE. Either one
// unset or unparsable, and a console on localhost or a loopback address (the compose demo's console and gateway,
// which share it), report nothing; any other IP address that is also the preview host reports, since cookies
// ignore ports, however either address is spelled. Both hosts come back lower-cased for the message.
func PreviewDomainUnderConsole(redirectURL, advertise, originTemplate string) (preview, console string, under bool) {
	console = urlHostOf(redirectURL)
	if originTemplate != "" {
		preview = urlHostOf(strings.ReplaceAll(originTemplate, "{run}", "run"))
	} else {
		preview = urlHostOf(advertise)
	}
	if console == "" || preview == "" || loopback.Host(console) {
		return preview, console, false
	}
	if pa, ok := ipLiteral(preview); ok {
		if ca, ok := ipLiteral(console); ok {
			return preview, console, pa == ca // one address may be spelled expanded or compressed
		}
	}
	return preview, console, preview == console || strings.HasSuffix(preview, "."+console)
}

// ipLiteral parses host as an IP address with any zone dropped, so equal addresses compare equal however
// they were spelled. An IPv4-mapped IPv6 host stays IPv6: a browser keeps its cookies apart from the IPv4 host's.
func ipLiteral(host string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return a.WithZone(""), true
}

// urlHostOf is the lower-cased host of raw, without port or trailing dot; "" when it names none.
func urlHostOf(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
}

// previewDomainCheck is the /setup/status row for a preview domain that sits at or under the console's host: a
// page served there can set cookies the console receives (docs/UI-SANDBOXES.md, Where the UI origin sits). It
// shows only while the UI-sandbox gateway is on and only for that posture, so a safe configuration has no row.
// Never Blocking.
func previewDomainCheck(uiListen, redirectURL, advertise, originTemplate string) (SetupCheck, bool) {
	if uiListen == "" {
		return SetupCheck{}, false
	}
	preview, console, under := PreviewDomainUnderConsole(redirectURL, advertise, originTemplate)
	if !under {
		return SetupCheck{}, false
	}
	return SetupCheck{
		ID: "preview_domain", Label: "Preview domain", Status: "warn",
		Detail: fmt.Sprintf("Previews are served from %s, which is the console's own host (%s) or a subdomain of it. A page served there shares the console's cookie scope and can set cookies the console receives.", preview, console),
		Fix:    "Serve previews from a sibling host of the console, not from it or under it: the same scheme and registrable domain, such as the console at https://wardyn.example.com and previews at https://run-{run}.ui.example.com (set WARDYN_UI_SANDBOX_ORIGIN_TEMPLATE). A host on another registrable domain is refused by the gateway's bind check.",
	}, true
}

// appendCookieDomainChecks adds the /setup/status rows about the console's sign-in cookies: the TLS posture of
// the session cookie, and a preview domain under the console's host. Each is conditional.
func (s *Server) appendCookieDomainChecks(checks []SetupCheck, oidcConfigured bool) []SetupCheck {
	if chk, ok := tlsCookiePostureCheck(oidcConfigured, s.cfg.OIDCRedirectURL, s.cfg.OIDCSecureCookies); ok {
		checks = append(checks, chk)
	}
	if chk, ok := previewDomainCheck(s.cfg.UIListenAddr, s.cfg.OIDCRedirectURL, s.cfg.UIAdvertiseURL, s.cfg.UIOriginTemplate); ok {
		checks = append(checks, chk)
	}
	return checks
}
