// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package guestagent

import (
	"context"
	"net"
	"net/http"
	"testing"
	"time"
)

// On a macOS guest's session too, an exec whose input goes unread fills only its own stream's window: another
// request with a body still gets through. Mutation: serve the session with net/http's own windows.
func TestVsockSessionInputLeftUnreadStallsNoOtherStream(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, spec, err := ReadFrame(r.Body)
		if err != nil {
			return
		}
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		if string(spec) != `{"argv":["echo"]}` {
			<-r.Context().Done() // reads no stdin
			return
		}
		if _, p, err := ReadFrame(r.Body); err == nil {
			_ = WriteFrame(w, FrameStdout, p)
		}
	})
	go func() {
		_ = serveVsock(ctx, func(ctx context.Context) (net.Conn, error) {
			return new(net.Dialer).DialContext(ctx, "tcp", l.Addr().String())
		}, h, time.Millisecond)
	}()
	c := NewClient(func(context.Context) (net.Conn, error) { return l.Accept() }) // the host's end of the pairing
	defer c.Close()

	stuck, err := c.Exec(ctx, ExecRequest{Argv: []string{"stuck"}})
	if err != nil {
		t.Fatal(err)
	}
	defer stuck.Close()
	go func() { _, _ = stuck.Stdin.Write(make([]byte, 16<<20)) }()
	time.Sleep(300 * time.Millisecond) // the write fills whatever window it may
	other, err := c.Exec(ctx, ExecRequest{Argv: []string{"echo"}})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	got := make(chan error, 1)
	go func() {
		if _, err := other.Stdin.Write([]byte("hi")); err != nil {
			got <- err
			return
		}
		_, err := other.Stdout.Read(make([]byte, 2))
		got <- err
	}()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the other exec's input waited behind input nobody reads")
	}
}
