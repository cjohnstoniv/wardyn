// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net"
	"testing"
	"time"
)

// tcpPair returns the two ends of one loopback TCP connection.
func tcpPair(t *testing.T) (dialled, accepted *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	d, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	a := <-acc
	t.Cleanup(func() { _ = d.Close(); _ = a.Close() })
	return d.(*net.TCPConn), a.(*net.TCPConn)
}

// A client that half-closes after its request still receives the upstream's reply: the
// upstream reads to the end of the request, then answers.
func TestTunnelRelaysTheReplyAfterTheClientHalfCloses(t *testing.T) {
	client, proxyClient := tcpPair(t)
	proxyUpstream, upstream := tcpPair(t)
	go tunnel(proxyClient, proxyUpstream)

	go func() {
		req, _ := io.ReadAll(upstream)
		time.Sleep(100 * time.Millisecond) // the reply comes after the proxy has seen the client finish
		_, _ = upstream.Write(append([]byte("reply to "), req...))
		_ = upstream.Close()
	}()

	if _, err := client.Write([]byte("request")); err != nil {
		t.Fatal(err)
	}
	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	got, err := io.ReadAll(client)
	if err != nil || string(got) != "reply to request" {
		t.Fatalf("client read %q (err %v), want the whole reply", got, err)
	}
}

// After the client half-closes, a silent upstream holds the tunnel only for the wait.
func TestTunnelEndsAfterTheWaitWhenTheUpstreamStaysSilent(t *testing.T) {
	saved := tunnelHalfCloseWait
	tunnelHalfCloseWait = 200 * time.Millisecond
	t.Cleanup(func() { tunnelHalfCloseWait = saved })
	client, proxyClient := tcpPair(t)
	proxyUpstream, upstream := tcpPair(t)
	go tunnel(proxyClient, proxyUpstream)

	if err := client.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	// The upstream stays silent and open; the tunnel must end the client's wait itself.
	_ = upstream.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.ReadAll(upstream)
	_ = client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("client read err = %v, want the tunnel closed once the wait ended", err)
	}
}
