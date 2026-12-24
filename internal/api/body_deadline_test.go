// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// stalledRequest sends a request's head and part of its body, then nothing, and gives the status it is answered with.
func stalledRequest(t *testing.T, srv *httptest.Server, path string) (status int, conn net.Conn, br *bufio.Reader) {
	t.Helper()
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(conn, "POST "+path+" HTTP/1.1\r\nHost: x\r\nContent-Length: 100\r\n\r\n{"); err != nil {
		t.Fatal(err)
	}
	br = bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("%s: no answer to a stalled body: %v", path, err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode, conn, br
}

// A client that sends its headers and then stops cannot hold a connection: not while a handler reads the body, and
// not when the handler refused the request without reading it. A handler that runs on after a whole body keeps its request.
func TestStalledRequestBodyIsEnded(t *testing.T) {
	oldRead, oldUnread := bodyReadWindow, unreadBodyWindow
	bodyReadWindow, unreadBodyWindow = 200*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { bodyReadWindow, unreadBodyWindow = oldRead, oldUnread })

	mux := http.NewServeMux()
	mux.HandleFunc("/read", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := readCappedBody(w, r, 1<<10, "request body"); ok {
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("/refuse", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		if _, ok := readCappedBody(w, r, 1<<10, "request body"); !ok {
			return
		}
		select {
		case <-r.Context().Done():
			w.WriteHeader(http.StatusTeapot)
		case <-time.After(3 * bodyReadWindow):
			w.WriteHeader(http.StatusNoContent)
		}
	})
	srv := httptest.NewServer(boundUnreadBody(mux))
	defer srv.Close()

	for path, want := range map[string]int{"/read": http.StatusBadRequest, "/refuse": http.StatusUnauthorized} {
		status, _, br := stalledRequest(t, srv, path)
		if status != want {
			t.Errorf("%s: status %d, want %d", path, status, want)
		}
		if _, err := br.ReadByte(); err != io.EOF {
			t.Errorf("%s: the connection was not closed: %v", path, err)
		}
	}

	// Twice on one connection: the first answer's deadline does not outlive it.
	for range 2 {
		resp, err := srv.Client().Post(srv.URL+"/slow", "text/plain", http.NoBody)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		resp, err = srv.Client().Post(srv.URL+"/slow", "application/json", io.LimitReader(zeros{}, 64))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("a request whose body arrived whole answered %d after the window, want 204", resp.StatusCode)
		}
	}
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }
