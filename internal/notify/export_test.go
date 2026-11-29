// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package notify

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"
)

// SendMail exposes the SMTP transport to the external test package: it returns the failure class (empty
// on success) and whether the worker would retry.
func SendMail(ctx context.Context, ch Channel, client *http.Client, body []byte, now time.Time) (string, bool) {
	r := ch.sendMail(ctx, client, body, now)
	return r.class, r.retryable
}

// SetFactsQueryForTest swaps the facts read for q until restore runs.
func SetFactsQueryForTest(q string) (restore func()) {
	old := factsQuery
	factsQuery = q
	return func() { factsQuery = old }
}

// LoadNextTierDueAt exposes the sla_due_at read of loadFacts to the external test package.
func (w *Worker) LoadNextTierDueAt(ctx context.Context, approvalID uuid.UUID, tier int16) (*time.Time, error) {
	f, _, err := w.loadFacts(ctx, approvalID, tier)
	return f.NextTierDueAt, err
}

// UnitAdminEmails exposes the unit_admins target's read to the external test package.
func (w *Worker) UnitAdminEmails(ctx context.Context, unit *uuid.UUID) ([]string, error) {
	return w.unitAdminEmails(ctx, unit)
}
