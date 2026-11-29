// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "testing"

func TestIdentityNarrowing_DefaultIsEnforce(t *testing.T) {
	t.Setenv(envIdentityNarrowing, "")
	if !identityNarrowingEnforced() {
		t.Fatal("unset must enforce")
	}
	if identityNarrowingDefault != "enforce" {
		t.Fatalf("default = %q, want enforce", identityNarrowingDefault)
	}
	if got := identityNarrowingMode(); got != "enforce" {
		t.Fatalf("mode = %q, want enforce", got)
	}
}

func TestIdentityNarrowing_AuditSelects(t *testing.T) {
	t.Setenv(envIdentityNarrowing, "audit")
	if identityNarrowingEnforced() {
		t.Fatal("audit must not enforce")
	}
	if got := identityNarrowingMode(); got != "audit" {
		t.Fatalf("mode = %q, want audit", got)
	}
}

func TestIdentityNarrowing_ValidateRefusesOtherValues(t *testing.T) {
	for _, v := range []string{"on", "true", "Enforce", " audit"} {
		t.Setenv(envIdentityNarrowing, v)
		if err := validateIdentityNarrowingSwitch(); err == nil {
			t.Errorf("%q: want an error", v)
		}
	}
	for _, v := range []string{"audit", "enforce", ""} {
		t.Setenv(envIdentityNarrowing, v)
		if err := validateIdentityNarrowingSwitch(); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
}

// A value boot would refuse, read at request time, falls back to the default and enforces.
func TestIdentityNarrowing_GarbageAtRequestEnforces(t *testing.T) {
	for _, v := range []string{"treu", "off", "false", "AUDIT", " audit", "audit "} {
		t.Setenv(envIdentityNarrowing, v)
		if !identityNarrowingEnforced() {
			t.Errorf("%q at request time: want enforce", v)
		}
		if got := identityNarrowingMode(); got != "enforce" {
			t.Errorf("%q: mode = %q, want enforce", v, got)
		}
	}
}

func TestIdentityNarrowing_EnforceSelects(t *testing.T) {
	t.Setenv(envIdentityNarrowing, "enforce")
	if !identityNarrowingEnforced() {
		t.Fatal("enforce must select")
	}
	if got := identityNarrowingMode(); got != "enforce" {
		t.Fatalf("mode = %q, want enforce", got)
	}
}
