// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/api"
)

// TestValidateServiceTokenMaxTTL: boot accepts WARDYN_SERVICE_TOKEN_MAX_TTL unset (0) and any positive value up
// to 90 days, the personal cap's own limit or above it, and refuses a negative value or one above 90 days.
func TestValidateServiceTokenMaxTTL(t *testing.T) {
	const day = 24 * time.Hour
	for _, c := range []struct {
		ttl     time.Duration
		refused bool
	}{
		{0, false},
		{time.Hour, false},
		{30 * day, false},
		{60 * day, false},
		{90 * day, false},
		{-time.Second, true},
		{90*day + time.Second, true},
		{365 * day, true},
	} {
		err := validateServiceTokenMaxTTL(c.ttl)
		if (err != nil) != c.refused || (err != nil && !strings.Contains(err.Error(), "WARDYN_SERVICE_TOKEN_MAX_TTL")) {
			t.Errorf("validateServiceTokenMaxTTL(%s) = %v, want refused %v naming WARDYN_SERVICE_TOKEN_MAX_TTL", c.ttl, err, c.refused)
		}
	}
	if api.MaxServiceTokenTTL != 90*day {
		t.Errorf("api.MaxServiceTokenTTL = %s, want 90 days", api.MaxServiceTokenTTL)
	}
}
