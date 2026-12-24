// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"io"
	"net"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/loopback"
	"github.com/spf13/cobra"
)

// proxyrelay.go — a host-side TCP relay for the LOOPBACK-ONLY corporate proxy.
//
// Some corporate connectivity clients bind their forward proxy to 127.0.0.1
// only. That is reachable from host processes but from nothing else: a sandbox's
// 127.0.0.1 is its own, and on a VM-backed Docker host (Rancher Desktop / Lima /
// Docker Desktop) the runtime VM cannot reach the host's loopback either. So
// wardyn-proxy has no usable upstream and every APPROVED egress fails to reach
// the corp proxy — the sandbox is correctly configured and still cannot connect.
//
// This relay listens on all interfaces and forwards raw bytes to the loopback
// proxy, giving the sandbox an address it CAN reach. It is deliberately dumb: no
// TLS, no parsing, no policy. Wardyn's egress policy is enforced by wardyn-proxy
// BEFORE traffic ever arrives here — this only moves bytes across the interface
// boundary the corp client refuses to cross.
//
// It is a FOREGROUND command, not a daemon: Wardyn supervises no host processes,
// and an operator who needs it past a reboot should wrap it in their own
// user-level service (launchd/systemd --user). `wardyn setup status` points here
// when it detects a loopback-bound proxy.
//
// SECURITY: this exposes the corp proxy to anything that can reach the listen
// address. Bind it to the narrowest interface that works (--listen-addr), and
// remember the corp proxy's own authentication still applies to every request.

// relayMaxConns and relayIdle bound what a caller that reaches the relay can hold open: as many connections as
// one run's proxy may hold tunnels, and none that has carried no byte either way for relayIdle.
const (
	relayMaxConns = 1024
	relayIdle     = 30 * time.Minute
)

func setupProxyRelayCmd() *cobra.Command {
	var listenAddr string
	var targetHost string

	cmd := &cobra.Command{
		Use:   "proxy-relay <listen-port> <proxy-port>",
		Short: "Forward a reachable port to a loopback-only corporate proxy (foreground)",
		Long: "Forward <listen-port> on this host to <proxy-port> on loopback, so a sandbox can\n" +
			"reach a corporate proxy that is bound to 127.0.0.1 and would otherwise be\n" +
			"unreachable from any container.\n\n" +
			"Runs in the FOREGROUND until interrupted. Store the relay's address as the\n" +
			"upstream-proxy secret and reference it from site-config; the sandbox's egress\n" +
			"policy is still enforced by wardyn-proxy before anything reaches the relay.\n\n" +
			"--target-host takes a loopback address only. The relay holds at most 1024 connections\n" +
			"at once, and closes one that carries nothing either way for 30 minutes.\n\n" +
			"SECURITY: the relay is UNAUTHENTICATED, and --listen-addr defaults to 0.0.0.0 —\n" +
			"every interface on this host. Anything that can reach <listen-port> reaches your\n" +
			"corporate proxy through it (the proxy's own authentication still applies to every\n" +
			"request). Narrow --listen-addr to the one interface your sandbox uses, or\n" +
			"firewall the port.",
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			listenPort, err := strconv.Atoi(args[0])
			if err != nil || listenPort < 1 || listenPort > 65535 {
				return fmt.Errorf("listen-port %q is not a valid TCP port", args[0])
			}
			proxyPort, err := strconv.Atoi(args[1])
			if err != nil || proxyPort < 1 || proxyPort > 65535 {
				return fmt.Errorf("proxy-port %q is not a valid TCP port", args[1])
			}

			// The relay asks no one who they are, so it only ever dials this computer.
			host := strings.ToLower(strings.TrimSpace(targetHost))
			if !loopback.Host(host) {
				return fmt.Errorf("--target-host %q is not a loopback address: the relay only reaches a proxy bound to this computer (use 127.0.0.1, ::1 or localhost)", targetHost)
			}
			target := net.JoinHostPort(host, strconv.Itoa(proxyPort))
			// Fail fast when nothing is listening on the corp proxy port: an
			// operator who mistypes it should learn now, not from a stalled run.
			probe, err := net.Dial("tcp", target)
			if err != nil {
				return fmt.Errorf("nothing is listening on %s — check the port your corporate proxy client binds: %w", target, err)
			}
			_ = probe.Close()

			ln, err := net.Listen("tcp", net.JoinHostPort(listenAddr, strconv.Itoa(listenPort)))
			if err != nil {
				return fmt.Errorf("listen on %s:%d: %w", listenAddr, listenPort, err)
			}
			defer ln.Close()

			ctx, stop := signal.NotifyContext(cmd.Context(), syscall.SIGINT, syscall.SIGTERM)
			defer stop()
			go func() { <-ctx.Done(); _ = ln.Close() }()

			fmt.Fprintf(cmd.OutOrStdout(), "relaying %s -> %s (Ctrl-C to stop)\n", ln.Addr(), target)
			// On stderr, not stdout: a script piping stdout (to a log, to
			// `tee`) otherwise captures a security WARNING as if it were routine
			// informational output. Printed next to the address it describes: an
			// operator who started this from a script never reads --help, and
			// would otherwise never see the exposure the default carries.
			if warn := relayExposureWarning(listenAddr); warn != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), warn)
			}
			fmt.Fprintf(cmd.OutOrStdout(),
				"store this as the upstream-proxy secret, replacing <host-gateway> with the address your sandbox reaches this host on:\n"+
					"    wardyn secret set upstream-proxy-url   # then paste: http://<host-gateway>:%d\n", listenPort)

			err = serveProxyRelay(ln, target, relayMaxConns, relayIdle)
			if ctx.Err() != nil {
				fmt.Fprintln(cmd.OutOrStdout(), "stopped")
				return nil
			}
			return fmt.Errorf("accept: %w", err)
		},
	}
	cmd.Flags().StringVar(&listenAddr, "listen-addr", "0.0.0.0",
		"address to listen on; narrow this when a specific interface reaches your sandbox")
	cmd.Flags().StringVar(&targetHost, "target-host", "127.0.0.1",
		"loopback address the corporate proxy is bound to")
	return cmd
}

// relayExposureWarning returns the line to print when the relay is NOT bound to
// loopback — i.e. whenever something other than this host can reach it. Empty
// for a loopback bind, which exposes nothing new. An unparseable or empty
// address warns: the default ("0.0.0.0") and a bare hostname both land here,
// and the fail-safe direction for an exposure warning is to print it.
func relayExposureWarning(listenAddr string) string {
	host := strings.ToLower(strings.TrimSpace(listenAddr))
	if loopback.Host(host) {
		return ""
	}
	return "WARNING: this relay is unauthenticated and is bound to " + listenAddr +
		" — anything that can reach this port reaches your corporate proxy. " +
		"Narrow it with --listen-addr, or firewall the port."
}

// serveProxyRelay relays each connection ln accepts to target until Accept fails, and returns that error. A
// connection past maxConns is closed at once, never queued behind the ones held.
func serveProxyRelay(ln net.Listener, target string, maxConns int, idle time.Duration) error {
	slots := make(chan struct{}, maxConns)
	for {
		client, err := ln.Accept()
		if err != nil {
			return err
		}
		select {
		case slots <- struct{}{}:
			go func() {
				defer func() { <-slots }()
				relayConn(client, target, idle)
			}()
		default:
			_ = client.Close()
		}
	}
}

// relayConn pumps bytes both ways between an accepted client and a fresh
// connection to the corp proxy, closing both when both directions have ended,
// or when neither has carried a byte for idle.
func relayConn(client net.Conn, target string, idle time.Duration) {
	defer client.Close()
	upstream, err := net.Dial("tcp", target)
	if err != nil {
		return // the client sees a closed connection; wardyn-proxy reports the failure
	}
	defer upstream.Close()

	// A byte in either direction moves both legs' deadline, so a long download does not time out its quiet side.
	touch := func() {
		deadline := time.Now().Add(idle)
		_ = client.SetDeadline(deadline)
		_ = upstream.SetDeadline(deadline)
	}
	touch()
	var wg sync.WaitGroup
	wg.Add(2)
	cp := func(dst, src net.Conn) {
		defer wg.Done()
		_, _ = io.Copy(dst, touchingReader{src, touch})
		// Half-close the write side so the peer sees EOF rather than stalling.
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	go cp(client, upstream)
	go cp(upstream, client)
	wg.Wait()
}

// touchingReader calls touch after every read that carried data.
type touchingReader struct {
	r     io.Reader
	touch func()
}

func (t touchingReader) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if n > 0 {
		t.touch()
	}
	return n, err
}
