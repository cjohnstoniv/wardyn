// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hoptls

import (
	"crypto/tls"
	"errors"
	"io"
	"net"
	"sync/atomic"
)

// EndConn is the raw connection under a TLS server that must tell a peer's TLS close (close_notify) from a
// connection that just ended. crypto/tls answers io.EOF for both when the end falls between records, but reads
// nothing more after a close_notify, so a raw read that met the end is the one without it
// (TestEndConnTellsATLSCloseFromARawEnd pins that behaviour).
type EndConn struct {
	net.Conn
	rawEnd atomic.Bool
}

// Read reads from the raw connection, noting a read that met its end.
func (c *EndConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		c.rawEnd.Store(true)
	}
	return n, err
}

// RawEnd reports whether a read met the raw connection's end. Under a tls.Conn whose Read answered io.EOF, true
// is a peer that closed without a close_notify, false one that sent it.
func (c *EndConn) RawEnd() bool { return c.rawEnd.Load() }

// CloseRaw closes c without a close_notify: a *tls.Conn's raw connection, any other c itself. A peer reading
// through an EndConn then sees no TLS close.
func CloseRaw(c net.Conn) error {
	if tc, ok := c.(*tls.Conn); ok {
		return tc.NetConn().Close()
	}
	return c.Close()
}
