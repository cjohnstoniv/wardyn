// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hoptls

import (
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"
)

// TestEndConnTellsATLSCloseFromARawEnd pins the crypto/tls behaviour a reader of an EndConn relies on: a peer's
// close_notify and a peer's raw close between records both reach the TLS reader as io.EOF, after every byte sent
// before them, and only the raw close is read from the raw connection. A Go release that changes either fails here.
func TestEndConnTellsATLSCloseFromARawEnd(t *testing.T) {
	srv, cli := hopPair(t)
	srv.SessionTicketsDisabled = true // a ticket the client never reads would turn its close into a reset
	for _, tc := range []struct {
		name   string
		close  func(*tls.Conn) error
		rawEnd bool
	}{
		{"close_notify", (*tls.Conn).Close, false},
		{"raw close", func(c *tls.Conn) error { return CloseRaw(c) }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			sent := make(chan error, 1)
			go func() {
				raw, err := net.Dial("tcp", ln.Addr().String())
				if err != nil {
					sent <- err
					return
				}
				c := tls.Client(raw, cli)
				if _, err = c.Write([]byte("last")); err == nil {
					err = tc.close(c)
				}
				_ = raw.Close()
				sent <- err
			}()
			raw, err := ln.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer raw.Close()
			_ = raw.SetDeadline(time.Now().Add(10 * time.Second))
			ec := &EndConn{Conn: raw}
			s := tls.Server(ec, srv)
			var got []byte
			buf := make([]byte, 64)
			for {
				n, rerr := s.Read(buf)
				got = append(got, buf[:n]...)
				if rerr != nil {
					err = rerr
					break
				}
			}
			if serr := <-sent; serr != nil {
				t.Fatalf("the peer's write and close: %v", serr)
			}
			if string(got) != "last" || err != io.EOF || ec.RawEnd() != tc.rawEnd { //nolint:errorlint // the exact value is pinned
				t.Fatalf("read %q, end %v, raw end %v; want %q, io.EOF, raw end %v", got, err, ec.RawEnd(), "last", tc.rawEnd)
			}
		})
	}
}
