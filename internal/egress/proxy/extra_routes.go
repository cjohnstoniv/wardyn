// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// An extra container in a pod of its own is reached only through this proxy: the agent sends
// http://<name>:<port>, and the proxy forwards it to that container's in-cluster address over plain HTTP. The
// route is the one place the name resolves and the one way the address is reached, so every request is a row of
// the run. Nothing is injected and nothing is intercepted: the container is the run's own, and the headers the
// agent sends are the ones it receives.

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ExtraRoute is one extra container of the run in a pod of its own: the agent's requests to http://Name:port, for a
// port in Ports, go to Addr:port and nowhere else. Only the control plane writes it, at dispatch, before the config
// is stored.
type ExtraRoute struct {
	Name  string `json:"name"`
	Addr  string `json:"addr"` // a literal IP, the extra's Service address
	Ports []int  `json:"ports"`
}

const (
	ruleSourceExtra       = "brokered:extra"        // an allowed request to an extra container's route
	ruleSourceExtraDirect = "brokered:extra:direct" // an extra container's name or address on any other lane or port
	extraDirectCause      = "an extra container is reached only as http://<name>:<port> through the proxy"
	maxExtraRoutes        = 4
	maxExtraRoutePorts    = 8
)

var extraRouteNameRE = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,38}[a-z0-9])?$`)

// validateExtraRoutes refuses a route that is malformed, repeats another, names a host a more specific route of
// the config already owns (a via_org destination, an attached MCP server or a local model server), or names a host
// a host rule holds for a person (extraRouteHeldHosts).
func (c *Config) validateExtraRoutes() error {
	if len(c.ExtraRoutes) > maxExtraRoutes {
		return fmt.Errorf("config: extra_routes: %d routes, at most %d", len(c.ExtraRoutes), maxExtraRoutes)
	}
	taken, held := c.extraRouteTakenHosts(), c.extraRouteHeldHosts()
	names, addrs := map[string]bool{}, map[string]bool{}
	for i, rt := range c.ExtraRoutes {
		addr, err := netip.ParseAddr(rt.Addr)
		switch {
		case !extraRouteNameRE.MatchString(rt.Name):
			return fmt.Errorf("config: extra_routes[%d].name: want 1-40 lower-case letters, digits or '-', starting and ending with a letter or digit", i)
		case err != nil || addr.Zone() != "":
			return fmt.Errorf("config: extra_routes[%d].addr: not a literal IP address", i)
		case !relayAddrOK(netip.AddrPortFrom(addr, 1)):
			return fmt.Errorf("config: extra_routes[%d].addr: a loopback, unspecified, multicast or link-local address", i)
		}
		if err := extraRoutePortsErr(i, rt.Ports); err != nil {
			return err
		}
		name, key := hostKey(rt.Name), hostKey(rt.Addr)
		switch {
		case names[name]:
			return fmt.Errorf("config: extra_routes[%d].name: repeats an earlier route", i)
		case addrs[key]:
			return fmt.Errorf("config: extra_routes[%d].addr: repeats an earlier route", i)
		case taken[name]:
			return fmt.Errorf("config: extra_routes[%d].name: also the host of a via_org destination, an MCP server or a local model server", i)
		case taken[key]:
			return fmt.Errorf("config: extra_routes[%d].addr: also the host of a via_org destination, an MCP server or a local model server", i)
		case held[name]:
			return fmt.Errorf("config: extra_routes[%d].name: a host rule holds this host for a person (hold or approve_each), and an extra container's route has no wait for one", i)
		}
		names[name], addrs[key] = true, true
	}
	return nil
}

// extraRoutePortsErr refuses a route's port list that is empty, long, repeats a port or holds one outside 1024-65535.
func extraRoutePortsErr(i int, ports []int) error {
	if len(ports) == 0 || len(ports) > maxExtraRoutePorts {
		return fmt.Errorf("config: extra_routes[%d].ports: want 1 to %d ports", i, maxExtraRoutePorts)
	}
	for j, port := range ports {
		switch {
		case port < 1024 || port > 65535:
			return fmt.Errorf("config: extra_routes[%d].ports[%d]: %d is outside 1024-65535", i, j, port)
		case slices.Contains(ports[:j], port):
			return fmt.Errorf("config: extra_routes[%d].ports[%d]: %d is repeated", i, j, port)
		}
	}
	return nil
}

// extraRouteTakenHosts is the hostKey set of the hosts that take a request before an extra route does: the
// via_org destinations (ServeHTTP), the attached MCP servers' origins and the local model servers (evaluate).
func (c *Config) extraRouteTakenHosts() map[string]bool {
	taken := map[string]bool{}
	for _, rt := range c.ViaOrgRoutes {
		taken[hostKey(rt.Host)] = true
	}
	for _, s := range c.MCPServers {
		if u, err := url.Parse(s.URL); err == nil && s.Relay == nil && u.Hostname() != "" {
			taken[hostKey(strings.TrimRight(u.Hostname(), "."))] = true
		}
	}
	for raw := range c.LocalModels {
		if key, _, ok := localModelURLKey(raw); ok {
			taken[strings.SplitN(key, "\x00", 2)[0]] = true
		}
	}
	return taken
}

// extraRouteHeldHosts is the hostKey set of the hosts a rule of policy.host_rules holds for a person. serveExtraRoute
// sends a route's request without the wait the plain lane and the outbound gate give a held request, so a route
// may not take such a name; a deny rule needs no such check, as the plain lane's first look refuses it.
func (c *Config) extraRouteHeldHosts() map[string]bool {
	held := map[string]bool{}
	for _, set := range c.Policy.HostRules {
		for _, r := range set.Rules {
			if r.Effect == types.HostRuleHold || r.Effect == types.HostRuleApproveEach {
				held[hostKey(r.Host)] = true
			}
		}
	}
	return held
}

// compileExtraRoutes keys the routes by name; nil when there are none.
func compileExtraRoutes(routes []ExtraRoute) map[string]ExtraRoute {
	if len(routes) == 0 {
		return nil
	}
	out := make(map[string]ExtraRoute, len(routes))
	for _, rt := range routes {
		out[hostKey(rt.Name)] = rt
	}
	return out
}

// extraRoute is the route that covers host and port, if any.
func (p *Proxy) extraRoute(host string, port int) (ExtraRoute, bool) {
	rt, ok := p.extras[hostKey(host)]
	return rt, ok && slices.Contains(rt.Ports, port)
}

// extraHost reports whether host is any route's name or address, in any spelling and on any port.
func (p *Proxy) extraHost(host string) bool {
	if len(p.extras) == 0 {
		return false
	}
	key := hostKey(host)
	for _, rt := range p.extras {
		if key == hostKey(rt.Name) || key == hostKey(rt.Addr) {
			return true
		}
	}
	return false
}

// extraAddrIn reports whether any address of a vetted dial target (the "ip:port" list egressTarget returns) is an
// extra container's. A target that names a host, as an upstream proxy's does, holds no address to compare.
func (p *Proxy) extraAddrIn(target string) bool {
	if len(p.extras) == 0 {
		return false
	}
	for addr := range strings.SplitSeq(target, dialTargetSep) {
		h, _, err := net.SplitHostPort(addr)
		ip := net.ParseIP(h)
		if err != nil || ip == nil {
			continue
		}
		for _, rt := range p.extras {
			if want := net.ParseIP(rt.Addr); want != nil && want.Equal(ip) {
				return true
			}
		}
	}
	return false
}

// extraDeny records and answers a refusal of a request to an extra container's route.
func (p *Proxy) extraDeny(w http.ResponseWriter, r *http.Request, host string, port int, cause string) {
	log := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourceExtraDirect)
	log.Cause = cause
	if p.sink != nil {
		p.sink.emit(log)
	}
	p.writeEgressDeny(w, host, port, &log, false)
}

// wantsUpgrade reports whether the request asks to switch protocols, however it names the header.
func wantsUpgrade(h http.Header) bool {
	if h.Get("Upgrade") != "" {
		return true
	}
	for _, v := range h.Values("Connection") {
		for tok := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

// serveExtraRoute answers a plain-lane request to an extra container's route and reports whether it did. It
// answers only an http:// request to a declared name and port; anything else for the name or address is refused in evaluate.
// A live egress edit that denies the name and port holds here too, as it does on every other lane.
func (p *Proxy) serveExtraRoute(w http.ResponseWriter, r *http.Request) bool {
	if r.URL == nil || r.URL.Scheme != "http" || len(p.extras) == 0 {
		return false
	}
	host, port := splitHostPort(r.URL.Host, defaultPortForScheme(r.URL.Scheme))
	rt, ok := p.extraRoute(host, port)
	if !ok {
		return false
	}
	switch {
	case p.policy != nil && p.policy.live.denies(host, port):
		p.extraDeny(w, r, rt.Name, port, "a live egress edit denied this extra container")
	case wantsUpgrade(r.Header):
		p.extraDeny(w, r, rt.Name, port, "an extra container is reached over http requests only")
	case p.pqRequire:
		p.extraDeny(w, r, rt.Name, port, "post-quantum TLS is required and an extra container is reached over plain http")
	default:
		p.forwardExtra(w, r, rt, port)
	}
	return true
}

// forwardExtra sends the request to the route's address and relays the answer. The extra is the run's own
// container, so the agent's own Authorization, Cookie and API-key headers go as sent and nothing is injected.
func (p *Proxy) forwardExtra(w http.ResponseWriter, r *http.Request, rt ExtraRoute, port int) {
	dial := net.JoinHostPort(rt.Addr, strconv.Itoa(port))
	// The request names the container, so a refused reserve's row does too; the vetted key is what is dialled.
	u := url.URL{Scheme: "http", Host: net.JoinHostPort(rt.Name, strconv.Itoa(port)), Path: r.URL.Path, RawPath: r.URL.RawPath, RawQuery: r.URL.RawQuery}
	// The control-plane transport dials the address on the context and nothing else, and never chains through an
	// upstream proxy: the route is not the internet. The agent's own credential, if any, goes as it is, so only a
	// mutating send is reserved.
	ctx := withBareSend(context.WithValue(r.Context(), vettedIPKey{}, dial))
	out, err := http.NewRequestWithContext(ctx, r.Method, u.String(), r.Body)
	log := decisionLog(p.reqOf(r, rt.Name, port), egress.Allow, ruleSourceExtra)
	if err != nil {
		p.failUpstream(w, err, &log, rt.Name, "build the extra container request")
		return
	}
	out.ContentLength = r.ContentLength
	out.Host = net.JoinHostPort(rt.Name, strconv.Itoa(port))
	copyHeader(out.Header, r.Header)
	removeHopByHop(out.Header)
	p.stripGatewayHeaders(out.Header)
	if err := p.reserveOutbound(out); err != nil {
		p.failUpstream(w, err, &log, rt.Name, "the extra container was not sent")
		return
	}
	p.stampTrace(out, false)
	callOf(out.Context()).Sent(p.now())
	resp, err := p.controlTransport.RoundTrip(out)
	resp = p.traceAnswer(out, resp, err)
	if err != nil {
		p.failUpstream(w, err, &log, rt.Name, "the extra container did not answer")
		return
	}
	defer func() { _ = resp.Body.Close() }()
	// emitDialledAllow would stamp the hop from the upstream setting; the control-plane transport always dials direct.
	log.Via = viaDirect
	if p.sink != nil {
		p.sink.emit(log)
	}
	p.relay(w, resp)
}
