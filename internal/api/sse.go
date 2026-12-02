// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"io"
	"net/http"
)

// openEventStream writes an event stream's headers and its first bytes and flushes them, so an intermediary
// that waits for body bytes passes the stream at once, and one that buffers or compresses is told not to.
func openEventStream(w http.ResponseWriter, rc *http.ResponseController) error {
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache, no-transform")
	h.Set("X-Accel-Buffering", "no")
	if _, err := io.WriteString(w, "retry: 1000\n: open\n\n"); err != nil {
		return err
	}
	return rc.Flush()
}
