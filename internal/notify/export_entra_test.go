// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"net/http"
	"time"
)

// SendForEntraTest exposes send to the external test package: it returns the failure class (empty on
// success) and whether the worker would retry.
func SendForEntraTest(ctx context.Context, ch Channel, client *http.Client, body []byte, now time.Time) (string, bool) {
	r := ch.send(ctx, client, "delivery-1", body, now)
	return r.class, r.retryable
}

// SetEntraClockForTest replaces the clock of ch's token source.
func SetEntraClockForTest(ch Channel, now func() time.Time) { ch.entra.clock = now }
