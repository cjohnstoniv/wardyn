// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// scheduleBookingKey carries the occurrence a booking's create is for, as the sweep read it, so the queued insert
// stores the run only while the schedule is still active at that slot under that authority generation
// (store.RunQueueEntry.Booking).
type scheduleBookingKey struct{}

// scheduleBookingFrom is the occurrence a create books, nil for any other create.
func scheduleBookingFrom(ctx context.Context) *store.ScheduleBooking {
	if b, ok := ctx.Value(scheduleBookingKey{}).(store.ScheduleBooking); ok {
		return &b
	}
	return nil
}

// retryableBooking is an answer the same key may meet again: another create under it still running, or a
// server fault.
func retryableBooking(code int, body []byte) bool {
	return code >= 500 || (code == http.StatusConflict && bookingReason(body) == reasonIdempotencyKeyInFlight)
}

func bookingReason(body []byte) string {
	var b struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal(body, &b) //nolint:errcheck // a body with no reason has none
	return b.Reason
}

// scheduleRecorder is the answer a booking's create wrote.
type scheduleRecorder struct {
	code   int
	header http.Header
	body   bytes.Buffer
}

func (r *scheduleRecorder) Header() http.Header { return r.header }

func (r *scheduleRecorder) WriteHeader(code int) {
	if r.code == 0 {
		r.code = code
	}
}

func (r *scheduleRecorder) Write(b []byte) (int, error) {
	if r.code == 0 {
		r.code = http.StatusOK
	}
	return r.body.Write(b)
}
