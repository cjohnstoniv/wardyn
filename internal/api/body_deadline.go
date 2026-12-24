// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// bodyReadWindow bounds how long a request body the server reads whole may take to arrive. The listeners set no
// ReadTimeout, which would also end the streams, so the reader of a body bounds it: cappedBody and timedBody here,
// readWindow for a recording upload. A body that is itself a stream (a desktop file upload, a request relayed to a
// sandbox's app or to the organisation) has no window. A var so tests can shorten it.
var bodyReadWindow = 60 * time.Second

// unreadBodyWindow bounds net/http's read of a body its handler left unread (up to 256 KiB, before the answer is sent).
var unreadBodyWindow = 10 * time.Second

// cappedBody is r's body under a size cap and bodyReadWindow: what a handler reads a whole request body through.
func cappedBody(w http.ResponseWriter, r *http.Request, capBytes int64) io.ReadCloser {
	return http.MaxBytesReader(w, timedBody(w, r), capBytes)
}

// timedBody is r's body under bodyReadWindow alone, for a reader that caps it itself.
func timedBody(w http.ResponseWriter, r *http.Request) io.ReadCloser {
	return &deadlineBody{ReadCloser: r.Body, rc: http.NewResponseController(w)}
}

// deadlineBody sets the connection's read deadline at its first Read and clears it once the body has been read whole:
// from then on net/http reads the connection to notice a client that left, and a deadline would end the request.
type deadlineBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	armed bool
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	if !b.armed {
		b.armed = true
		_ = b.rc.SetReadDeadline(time.Now().Add(bodyReadWindow)) // a writer with no connection has none to bound
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		_ = b.rc.SetReadDeadline(time.Time{})
	}
	return n, err
}

// boundUnreadBody sets unreadBodyWindow once next has returned from a request that has a body, so a refused request's
// body cannot hold the connection. net/http sets its own deadline again for the next request. A handler that ends its
// body itself (ownsBodyWindow) keeps the deadline it set.
func boundUnreadBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ContentLength == 0 || r.ProtoMajor != 1 {
			next.ServeHTTP(w, r)
			return
		}
		owned := new(atomic.Bool)
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), bodyWindowKey{}, owned)))
		if !owned.Load() {
			_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(unreadBodyWindow))
		}
	})
}

type bodyWindowKey struct{}

// ownsBodyWindow tells boundUnreadBody that this request's handler bounds the reading of its body itself.
func ownsBodyWindow(r *http.Request) {
	if owned, ok := r.Context().Value(bodyWindowKey{}).(*atomic.Bool); ok {
		owned.Store(true)
	}
}
