// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package egresslist fetches and reads an organisation's list of allowed or denied domains. It holds the
// guarded fetch, the parse and the failure classes, and nothing that stores or serves a list.
package egresslist

import (
	"errors"
	"strconv"
)

// The failure classes. A class is the only thing a failure carries: it is safe to store, log and answer.
const (
	ClassFetchRefusedAddress = "fetch_refused_address"
	ClassFetchDeniedHost     = "fetch_denied_host"
	ClassFetchTimeout        = "fetch_timeout"
	ClassFetchTLS            = "fetch_tls"
	ClassFetchStatus         = "fetch_status"
	ClassFetchTooLarge       = "fetch_too_large"
	ClassFetchFailed         = "fetch_failed"
	ClassFetchProxyRefused   = "fetch_proxy_refused"

	ClassGitHubRefused       = "github_refused"
	ClassGitHubNotConfigured = "github_not_configured"

	ClassADORefused    = "ado_refused"
	ClassADORowMissing = "ado_row_missing"

	ClassCredentialMissing            = "credential_missing"
	ClassCredentialExpired            = "credential_expired"
	ClassCredentialDestinationChanged = "credential_destination_changed"

	ClassParseInvalid   = "parse_invalid"
	ClassEmptyList      = "empty_list"
	ClassReasonRequired = "reason_required"
	ClassTooManyEntries = "too_many_entries"

	ClassTargetRefused = "target_refused"

	ClassSourceChanged = "source_changed"
)

// Error is a failed fetch or read. It carries a class and, for a parse failure, the line number, and never
// the upstream body, the status text, the URL or a token, so it may reach a log, a row or an answer as is.
// Limit is the entry cap a too_many_entries failure ran into: an integer, never upstream text.
type Error struct {
	Class string
	Line  int // 1-based; 0 when the failure is not about one line
	Limit int // the entry cap for too_many_entries; 0 for every other class
}

func (e *Error) Error() string {
	if e.Class == ClassTooManyEntries && e.Limit > 0 {
		return e.Class + " (limit " + strconv.Itoa(e.Limit) + ", line " + strconv.Itoa(e.Line) + ")"
	}
	if e.Line > 0 {
		return e.Class + " (line " + strconv.Itoa(e.Line) + ")"
	}
	return e.Class
}

// ClassOf is the class err carries, or fetch_failed for an error that carries none.
func ClassOf(err error) string {
	var e *Error
	if errors.As(err, &e) {
		return e.Class
	}
	return ClassFetchFailed
}

func failure(class string) *Error { return &Error{Class: class} }
