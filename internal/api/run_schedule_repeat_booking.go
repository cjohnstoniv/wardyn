// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
)

// scheduleBookingKey carries the schedule a booking's create is for, so the queued insert holds that schedule's row
// (store.RunQueueEntry.Schedule).
type scheduleBookingKey struct{}

// scheduleBookingFrom is the schedule a create books for, nil for any other create.
func scheduleBookingFrom(ctx context.Context) *uuid.UUID {
	if id, ok := ctx.Value(scheduleBookingKey{}).(uuid.UUID); ok {
		return &id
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
