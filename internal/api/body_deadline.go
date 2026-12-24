// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// bodyReadWindow is how long a request body the server reads whole may go without a byte arriving. The listeners set
// no ReadTimeout, which would also end the streams, so the reader of a body bounds it: cappedBody and timedBody here,
// readWindow for a recording upload. A body that is itself a stream (a desktop file upload, a request relayed to a
// sandbox's app or to the organisation) has no window. A var so tests can shorten it.
var bodyReadWindow = 60 * time.Second

// bodyMinRate, in bytes a second, bounds the whole read, so a trickle ends too: bodyReadWindow plus the time the
// body's size cap takes at this rate, which is 572 seconds for the largest cap (8 MiB) and 124 for a JSON body's 1 MiB.
const bodyMinRate = 16 << 10

// errBodyTimeout is the read error of a body that ran out of time, in place of a net error that names addresses.
var errBodyTimeout = errors.New("the request body did not arrive in time")

// unreadBodyWindow bounds net/http's read of a body its handler left unread (up to 256 KiB, before the answer is sent).
var unreadBodyWindow = 10 * time.Second

// cappedBody is r's body under a size cap and its time bounds: what a handler reads a whole request body through.
func cappedBody(w http.ResponseWriter, r *http.Request, capBytes int64) io.ReadCloser {
	return http.MaxBytesReader(w, timedBody(w, r, capBytes), capBytes)
}

// timedBody is r's body under the time bounds alone, for a reader that caps it at capBytes itself.
func timedBody(w http.ResponseWriter, r *http.Request, capBytes int64) io.ReadCloser {
	total := bodyReadWindow + time.Duration(capBytes)*time.Second/bodyMinRate
	return &deadlineBody{ReadCloser: r.Body, rc: http.NewResponseController(w), total: total}
}

// deadlineBody sets the connection's read deadline before each Read: bodyReadWindow from now, and never past total
// from the first Read. It clears it once the body has been read whole: from then on net/http reads the connection to
// notice a client that left, and a deadline would end the request. The first error is kept, so a second reader of a
// body that ran out of time (a keyed run create) is not given a fresh window.
type deadlineBody struct {
	io.ReadCloser
	rc    *http.ResponseController
	total time.Duration
	end   time.Time // total from the first Read
	err   error
}

func (b *deadlineBody) Read(p []byte) (int, error) {
	if b.err != nil {
		return 0, b.err
	}
	now := time.Now()
	if b.end.IsZero() {
		b.end = now.Add(b.total)
	}
	deadline := now.Add(bodyReadWindow)
	if b.end.Before(deadline) {
		deadline = b.end
	}
	_ = b.rc.SetReadDeadline(deadline) // a writer with no connection has none to bound
	n, err := b.ReadCloser.Read(p)
	switch {
	case err == io.EOF:
		_ = b.rc.SetReadDeadline(time.Time{})
	case errors.Is(err, os.ErrDeadlineExceeded):
		err = errBodyTimeout
	}
	b.err = err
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
