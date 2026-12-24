// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package vmnet is wardyn-vmnet, a desktop VM's network relay: every connection
// the desktop makes goes through it, and it hands allowed ones to the run's
// proxy and drops the rest.
//
// QEMU's virtio-net backend (-netdev stream) connects to a unix socket the relay
// serves, so the guest's Ethernet frames land in a user-space TCP/IP stack
// (gVisor netstack) and nowhere else. The relay answers ARP and DNS itself:
// a name gets a synthetic address (names.go) and nothing is looked up upstream.
// Each guest TCP flow to a synthetic address is put to the proxy as a CONNECT
// named by that DNS answer, asked before the guest's handshake completes (a
// refusal is a reset, an approval hold is a held SYN) and tunnelled only after
// the first flight passed the TLS server-name check (firstflight.go); port 80
// goes as forward-proxy requests (httpfwd.go). A flow to the proxy the guest's
// proxy variables name is spliced to it unchanged (proxyDirect); the relay's
// own requests use the proxy's relay listener, which that splice never opens. A
// flow to any other address, UDP other than DNS, and every frame that is not
// ARP, IPv4/TCP or IPv4/UDP are dropped and reported (report.go). The relay
// holds no token and no policy: the proxy decides, and its decision log carries
// the relay's refusals too.
package vmnet

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/link/ethernet"
	"gvisor.dev/gvisor/pkg/tcpip/network/arp"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"
	"gvisor.dev/gvisor/pkg/waiter"
)

// The link the guest sees: it is 10.0.2.15/24 (static, from the reference image's
// 10-wardyn-link.network); the relay is its gateway and resolver at 10.0.2.2.
var (
	gatewayMAC = tcpip.LinkAddress("\x5a\x94\xef\xe4\x0c\xdd")
	gatewayIP  = tcpip.AddrFrom4([4]byte{10, 0, 2, 2})
)

const (
	nicID   = 1
	linkMTU = 1500

	// maxOpaqueTunnels is the most opaque guest tunnels a run's relay holds at
	// once, pending ones included. It is a deliberate bound, cheap to raise if a
	// real run ever hits it. Opaque is every granted port except 80, which takes
	// the HTTP path (httpfwd.go) and is counted apart, to the same bound, so idle
	// web connections never use up the tunnels. One past either bound is
	// refused with reasonTunnelLimit; the bound never evicts an established one.
	maxOpaqueTunnels = 1024

	// reasonTunnelLimit is the refusal reason for a tunnel past the bound. The
	// proxy's closed set of relay reasons (vmnetReasons) names it too.
	reasonTunnelLimit = "tunnel-limit"
)

// inFlightBound is how many guest SYNs the stack's forwarder holds at once, for
// a relay whose opaque bound is opaque. A forwarder entry lasts until the
// handler completes the flow, and an opaque flow completes only after its proxy
// ask, so every pending ask holds one. The bound is therefore twice the opaque
// bound: with every slot pending, a further opaque SYN still reaches handleTCP
// and gets the typed refusal instead of being dropped unseen, and port-80 and
// refused flows have headroom. It stays finite.
func inFlightBound(opaque int) int { return 2 * opaque }

// A guest tunnel can outlive its peer without a FIN: a guest that was killed,
// a NAT that dropped the flow. Keepalive probes on both legs notice it, so the
// copy ends and the tunnel's slot frees. The guest leg is a gVisor endpoint and
// takes the probes below; the proxy leg is a native socket (proxyDialer).
const (
	keepaliveIdle     = 60 * time.Second
	keepaliveInterval = 30 * time.Second
	keepaliveCount    = 4
)

// Config is how a relay reaches its proxy.
type Config struct {
	// Proxy is the run's wardyn-proxy at its relay listener, host:port: the
	// relay's asks, tunnels, port-80 requests and refusal reports go there, and
	// the guest's splice never opens it.
	Proxy string
	// GuestProxy is the proxy as the guest's proxy variables name it, host:port
	// (wardyn-proxy:3128). A guest flow to exactly that name and port is spliced
	// to it unchanged (proxyDirect); "" turns that off.
	GuestProxy string
	// Log receives one JSON line per DNS addition, eviction, allow and
	// refusal (refusals rate limited per kind).
	Log *slog.Logger
	// DHCP answers the guest's DHCPv4 with the link's one lease (dhcp.go). A
	// macOS guest needs it; a Linux guest is static and leaves it off.
	DHCP bool
	// Prep makes this a base-image preparation relay: no run proxy, so every
	// guest flow is refused at its SYN and nothing leaves the stack. The only
	// traffic is the host dialling the guest's own address (DialGuest), and DHCP
	// is on. Proxy and Dial are unused.
	Prep bool
	// Dial and Now are seams for tests; nil means net.Dialer and time.Now.
	Dial func(ctx context.Context, network, addr string) (net.Conn, error)
	Now  func() time.Time

	// maxOpaque overrides maxOpaqueTunnels; tests only.
	maxOpaque int
}

// Relay is one VM's relay. It serves one QEMU connection at a time and keeps
// its name table across QEMU reconnects.
type Relay struct {
	stack *stack.Stack
	link  *channel.Endpoint
	names *nameTable
	proxy *proxyClient
	rep   *reporter
	log   *slog.Logger
	stop  chan struct{}
	dhcp  bool
	prep  bool
	// dhcpSeen counts the guest's DHCP requests: a reboot or a reset link
	// asks for its lease again, so prepare's stage 1 reads it as the boot's
	// epoch.
	dhcpSeen atomic.Uint64
	// opaque counts the opaque tunnels this relay holds, from before the
	// proxy ask until both copy directions have ended, and web the port-80
	// connections; maxOpaque is the bound of each.
	opaque    atomic.Int64
	web       atomic.Int64
	maxOpaque int64
	resets    *resetMemory // the SYNs just reset (resetMemory)
	syns      *synTable    // the initial sequence number of each SYN the forwarder admitted (synTable)
	// guestProxy is Config.GuestProxy, and proxyName and proxyPort its host and
	// port (proxyDirect).
	guestProxy string
	proxyName  string
	proxyPort  uint16
}

// New builds a relay's stack. Close releases it.
func New(cfg Config) (*Relay, error) {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	rl := &Relay{
		link:  channel.New(1024, linkMTU, gatewayMAC),
		names: newNameTable(now, maxNames),
		proxy: newProxyClient(cfg.Proxy, cfg.Dial),
		log:   log,
		stop:  make(chan struct{}),
		dhcp:  cfg.DHCP || cfg.Prep,
		prep:  cfg.Prep,

		maxOpaque: maxOpaqueTunnels,
		resets:    newResetMemory(now),
	}
	if cfg.maxOpaque > 0 {
		rl.maxOpaque = int64(cfg.maxOpaque)
	}
	if h, p, err := net.SplitHostPort(cfg.GuestProxy); err == nil {
		if n, err := strconv.ParseUint(p, 10, 16); err == nil {
			rl.guestProxy = cfg.GuestProxy
			rl.proxyName, rl.proxyPort = strings.TrimSuffix(strings.ToLower(h), "."), uint16(n)
		}
	}
	rl.rep = newReporter(now, log, func(r refusal) {
		if rl.prep {
			return // no proxy to report to; the relay's own log line has it
		}
		if err := rl.proxy.send(r); err != nil {
			log.Warn("refusal report failed", "reason", r.Reason, "err", err.Error())
		}
	})
	if !rl.prep {
		rl.rep.sendDNS = func(q dnsRecord) {
			if err := rl.proxy.sendDNS(q); err != nil {
				log.Warn("dns report failed", "err", err.Error())
			}
		}
	}
	s := stack.New(stack.Options{
		NetworkProtocols:   []stack.NetworkProtocolFactory{ipv4.NewProtocol, arp.NewProtocol},
		TransportProtocols: []stack.TransportProtocolFactory{tcp.NewProtocol, udp.NewProtocol},
	})
	rl.stack = s
	if err := s.CreateNIC(nicID, ethernet.New(rl.link)); err != nil {
		return nil, errors.New(err.String())
	}
	if err := s.AddProtocolAddress(nicID, tcpip.ProtocolAddress{Protocol: ipv4.ProtocolNumber,
		AddressWithPrefix: tcpip.AddressWithPrefix{Address: gatewayIP, PrefixLen: 24}}, stack.AddressProperties{}); err != nil {
		return nil, errors.New(err.String())
	}
	s.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: nicID}})
	// Promiscuous + spoofing: the stack accepts a guest flow to ANY address and
	// answers as it, so the forwarders below see every flow and decide on it.
	if err := s.SetPromiscuousMode(nicID, true); err != nil {
		return nil, errors.New(err.String())
	}
	if err := s.SetSpoofing(nicID, true); err != nil {
		return nil, errors.New(err.String())
	}
	bound := inFlightBound(int(rl.maxOpaque))
	rl.syns = newSynTable(bound, tcp.NewForwarder(s, 0, bound, rl.handleTCP).HandlePacket)
	s.SetTransportProtocolHandler(tcp.ProtocolNumber, rl.syns.handlePacket)
	s.SetTransportProtocolHandler(udp.ProtocolNumber, udp.NewForwarder(s, func(r *udp.ForwarderRequest) bool {
		id := r.ID()
		rl.rep.refuse(refusal{Reason: "udp", Host: id.LocalAddress.String(), Port: int(id.LocalPort)})
		return true // swallowed: no endpoint, no reply
	}).HandlePacket)
	dnsConn, err := gonet.DialUDP(s, &tcpip.FullAddress{NIC: nicID, Addr: gatewayIP, Port: 53}, nil, ipv4.ProtocolNumber)
	if err != nil {
		return nil, err
	}
	go rl.serveDNS(dnsConn)
	go func() {
		t := time.NewTicker(reportInterval)
		defer t.Stop()
		for {
			select {
			case <-rl.stop:
				return
			case <-t.C:
				rl.rep.flush()
			}
		}
	}()
	return rl, nil
}

// ErrNotPrep is DialGuest on a relay that is not a preparation relay.
var ErrNotPrep = errors.New("vmnet: DialGuest is for a preparation relay")

// DialGuest opens a TCP connection from the relay's stack to the guest's own
// address (10.0.2.15) on port. It is how the host reaches the guest while its
// base image is prepared; only a Prep relay does it, and it can reach nothing
// but that one address.
func (rl *Relay) DialGuest(ctx context.Context, port uint16) (net.Conn, error) {
	if !rl.prep {
		return nil, ErrNotPrep
	}
	c, err := gonet.DialContextTCP(ctx, rl.stack, tcpip.FullAddress{NIC: nicID, Addr: guestIP, Port: port}, ipv4.ProtocolNumber)
	if err != nil {
		// gonet's nil *TCPConn would make a non-nil net.Conn whose Close panics.
		return nil, err
	}
	return c, nil
}

// DHCPRequests is how many DHCP requests the guest has sent this relay.
func (rl *Relay) DHCPRequests() uint64 { return rl.dhcpSeen.Load() }

// Close stops the relay.
func (rl *Relay) Close() {
	close(rl.stop)
	rl.stack.Close()
}

// Serve carries one QEMU connection's frames until it ends. Open guest flows
// survive a reconnect only as long as the guest's own retries do.
func (rl *Relay) Serve(c net.Conn) error { return rl.ServeStream(c, c) }

// ServeStream is Serve over separate directions, such as a process's stdin and
// stdout (wardyn-vmnet -stdio). It ends when r does.
func (rl *Relay) ServeStream(r io.Reader, w io.Writer) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wmu sync.Mutex // the stack's frames and DHCP replies share w
	write := func(frame []byte) error {
		wmu.Lock()
		defer wmu.Unlock()
		return writeFrame(w, frame)
	}
	go func() {
		for {
			pkt := rl.link.ReadContext(ctx)
			if pkt == nil {
				return
			}
			frame := pkt.ToView().AsSlice()
			err := write(frame)
			pkt.DecRef()
			if err != nil {
				return
			}
		}
	}()
	buf := make([]byte, maxFrame)
	for {
		frame, err := readFrame(r, buf)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if pass, kind := filterFrame(frame); !pass {
			rl.rep.refuse(refusal{Reason: "dropped-frame", Detail: kind})
			continue
		}
		if rl.dhcp && isDHCPRequest(frame) {
			rl.dhcpSeen.Add(1)
			if reply, ok := dhcpReply(frame); ok {
				if err := write(reply); err != nil {
					return err
				}
			} else if addr, msg, declined := dhcpDeclined(frame); declined {
				rl.rep.refuseLocal("guest declined the DHCP lease as an address in use", "address", addr, "message", msg)
			} else {
				rl.rep.refuse(refusal{Reason: "dropped-frame", Detail: "dhcp_unanswered"})
			}
			continue
		}
		if !reachesStack(frame) {
			continue
		}
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{Payload: buffer.MakeWithData(frame)})
		rl.link.InjectInbound(header.Ethernet(frame).Type(), pkt)
		pkt.DecRef()
	}
}

// reachesStack reports whether a guest frame may go to the stack: anything but
// an ARP request for an address other than the gateway. The stack spoofs, so it
// would answer who-has for any address, the guest's own included: a macOS DHCP
// client probes its offered address before taking it (RFC 5227), takes the
// stack's answer as a conflict and declines the lease. The gateway is the
// guest's only on-link peer; DNS answers are off-link (names.go).
func reachesStack(frame []byte) bool {
	if header.Ethernet(frame).Type() != header.ARPProtocolNumber {
		return true
	}
	a := header.ARP(frame[header.EthernetMinimumSize:])
	if !a.IsValid() || a.Op() != header.ARPRequest {
		return true // the stack drops an invalid one; a reply resolves the guest for DialGuest
	}
	return tcpip.AddrFrom4Slice(a.ProtocolAddressTarget()) == gatewayIP
}

func (rl *Relay) serveDNS(c *gonet.UDPConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := c.ReadFrom(buf)
		if err != nil {
			return
		}
		if rl.prep {
			if resp, res, err := refuseAll(buf[:n]); err == nil {
				_, _ = c.WriteTo(resp, from)
				rl.rep.dns(res.query())
			}
			continue
		}
		resp, res, err := answer(rl.names, buf[:n])
		if err != nil {
			continue
		}
		if res.evicted != "" {
			rl.log.Info("evict", "name", res.evicted, "for", res.name)
		}
		_, _ = c.WriteTo(resp, from)
		// Reported after the reply, so the audit never delays the guest's lookup.
		rl.rep.dns(res.query())
	}
}

func (rl *Relay) handleTCP(r *tcp.ForwarderRequest) {
	id := r.ID()
	port := id.LocalPort
	isn := rl.syns.isn(id)
	if rl.resets.recent(id, isn) {
		// A retransmit of a SYN this relay just reset (resetMemory): the same answer, and nothing else.
		rl.syns.complete(r, true)
		return
	}
	if rl.prep {
		// Base preparation has no egress: reset at the SYN, whatever the target.
		rl.syns.complete(r, true)
		rl.rep.refuse(refusal{Reason: "prep-egress", Host: id.LocalAddress.String(), Port: int(port)})
		return
	}
	name, named := rl.names.lookup(id.LocalAddress.As4())
	if !named {
		// Not an address the relay handed out, so the flow has no name to put
		// to the proxy: reset at the SYN, nothing leaves the stack.
		rl.syns.complete(r, true)
		rl.rep.refuse(refusal{Reason: "literal-ip", Host: id.LocalAddress.String(), Port: int(port)})
		return
	}
	flow := newFlowID()
	if name == rl.proxyName && port == rl.proxyPort {
		rl.proxyDirect(r, flow, name, port)
		return
	}
	if port == 80 {
		if !rl.admit(&rl.web) {
			rl.refuseAtLimit(r, flow, name, port)
			return
		}
		defer rl.web.Add(-1)
		gc := rl.accept(r)
		if gc == nil {
			return
		}
		defer gc.Close()
		tr := rl.proxy.forwarder()
		defer tr.CloseIdleConnections()
		if reason := serveHTTP(gc, name, tr); reason != "" {
			rl.rep.refuse(refusal{Flow: flow, Reason: reason, Host: name, Port: 80})
		}
		return
	}
	// Every path from here is an opaque tunnel (see maxOpaqueTunnels). The slot
	// is taken before the ask and given back when this flow ends, after both
	// copy directions in splice have finished, or on any earlier return.
	if !rl.admit(&rl.opaque) {
		rl.refuseAtLimit(r, flow, name, port)
		return
	}
	defer rl.opaque.Add(-1)
	t0 := time.Now()
	ok, status, err := rl.proxy.ask(name, port, flow)
	if !ok {
		// The proxy logged its own refusal or hold; the guest sees a reset.
		rl.resets.add(id, isn)
		rl.syns.complete(r, true)
		rl.log.Info("tcp_deny", "flow", flow, "host", name, "port", port, "proxy_status", status, "err", errString(err))
		return
	}
	gc := rl.accept(r)
	if gc == nil {
		return
	}
	defer gc.Close()
	fl, err := readFlight(gc, port)
	var reason, detail string
	switch {
	case errors.Is(err, errSNIMissing):
		reason = "sni-missing"
	case err != nil:
		return // the guest went away; the parked ask expires with no row
	case fl.kind == flightTLS && fl.sni != name:
		reason, detail = "sni-mismatch", fl.sni
	case fl.kind == flightNone && port == 443:
		reason = "first-flight-timeout"
	}
	if reason != "" {
		rl.rep.refuse(refusal{Flow: flow, Reason: reason, Host: name, Port: int(port), Detail: detail, asked: true})
		return
	}
	pc, status, err := rl.proxy.tunnel(name, port, flow)
	if pc == nil {
		rl.log.Info("tcp_deny", "flow", flow, "host", name, "port", port, "proxy_status", status, "err", errString(err))
		return
	}
	defer pc.Close()
	rl.log.Info("tcp_allow", "flow", flow, "host", name, "port", port, "connect_ms", time.Since(t0).Milliseconds())
	if len(fl.bytes) > 0 {
		if _, err := pc.Write(fl.bytes); err != nil {
			return
		}
	}
	splice(gc, pc)
}

// proxyDirect carries a guest flow to the proxy the guest's proxy variables
// name. It is spliced to that address unchanged, with no ask and no
// first-flight check: the guest is the proxy's explicit client, as a
// container is. It holds an opaque-tunnel slot like any other.
func (rl *Relay) proxyDirect(r *tcp.ForwarderRequest, flow, name string, port uint16) {
	if !rl.admit(&rl.opaque) {
		rl.refuseAtLimit(r, flow, name, port)
		return
	}
	defer rl.opaque.Add(-1)
	ctx, cancel := context.WithTimeout(context.Background(), dialBudget)
	pc, err := rl.proxy.dial(ctx, "tcp", rl.guestProxy)
	cancel()
	if err != nil {
		rl.resets.add(r.ID(), rl.syns.isn(r.ID()))
		rl.syns.complete(r, true)
		rl.log.Info("tcp_deny", "flow", flow, "host", name, "port", port, "err", err.Error())
		return
	}
	defer pc.Close()
	gc := rl.accept(r)
	if gc == nil {
		return
	}
	defer gc.Close()
	rl.log.Info("proxy-direct", "flow", flow, "host", name, "port", port)
	splice(gc, pc)
}

// refuseAtLimit resets a flow past its bound (maxOpaqueTunnels) and reports it.
func (rl *Relay) refuseAtLimit(r *tcp.ForwarderRequest, flow, name string, port uint16) {
	rl.resets.add(r.ID(), rl.syns.isn(r.ID()))
	rl.syns.complete(r, true)
	rl.rep.refuse(refusal{Flow: flow, Reason: reasonTunnelLimit, Host: name, Port: int(port)})
}

// admit takes one slot of held, the opaque tunnels or the port-80 connections,
// or reports that the run is at its bound.
func (rl *Relay) admit(held *atomic.Int64) bool {
	for {
		n := held.Load()
		if n >= rl.maxOpaque {
			return false
		}
		if held.CompareAndSwap(n, n+1) {
			return true
		}
	}
}

// accept completes the guest's handshake and turns on TCP keepalive for the
// guest leg.
func (rl *Relay) accept(r *tcp.ForwarderRequest) *gonet.TCPConn {
	var wq waiter.Queue
	ep, err := r.CreateEndpoint(&wq)
	if err != nil {
		rl.syns.complete(r, true)
		return nil
	}
	rl.syns.complete(r, false)
	setKeepalive(ep)
	return gonet.NewTCPConn(&wq, ep)
}

func setKeepalive(ep tcpip.Endpoint) {
	idle, interval := tcpip.KeepaliveIdleOption(keepaliveIdle), tcpip.KeepaliveIntervalOption(keepaliveInterval)
	ep.SocketOptions().SetKeepAlive(true)
	_ = ep.SetSockOpt(&idle)
	_ = ep.SetSockOpt(&interval)
	_ = ep.SetSockOptInt(tcpip.KeepaliveCountOption, keepaliveCount)
}

// splice copies both ways, half-closing each side when the other finishes. A
// copy that ends in an error (a reset, a read failure) is not a half-close: it
// closes both ends, which unblocks the other direction, so the tunnel and its
// slot do not wait on a peer that keeps its own half open.
func splice(gc *gonet.TCPConn, pc net.Conn) {
	done := make(chan struct{}, 2)
	abort := func() {
		_ = gc.Close()
		_ = pc.Close()
	}
	go func() {
		if _, err := io.Copy(pc, gc); err != nil {
			abort()
		} else if cw, ok := pc.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		if _, err := io.Copy(gc, pc); err != nil {
			abort()
		} else {
			_ = gc.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

func newFlowID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func errString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Listen serves QEMU's stream socket at path (mode 0660, for QEMU's group)
// until ctx ends, one connection at a time.
func (rl *Relay) Listen(ctx context.Context, path string) error {
	l, err := (&net.ListenConfig{}).Listen(ctx, "unix", path)
	if err != nil {
		return err
	}
	go func() { <-ctx.Done(); _ = l.Close() }()
	if err := os.Chmod(path, 0o660); err != nil {
		return err
	}
	rl.log.Info("listening", "socket", path, "proxy", rl.proxy.addr)
	for {
		c, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		rl.log.Info("qemu_connected")
		// A silent guest must not outlive the context: closing c ends Serve.
		// AfterFunc also fires at once if ctx ended since Accept.
		stop := context.AfterFunc(ctx, func() { _ = c.Close() })
		err = rl.Serve(c)
		stop()
		_ = c.Close()
		rl.log.Info("qemu_disconnected", "err", errString(err))
	}
}
