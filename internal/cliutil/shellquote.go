// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package cliutil

import "strings"

// ShellQuote returns s as one POSIX-shell word: always wrapped in single quotes,
// with each embedded single quote closed, backslash-escaped and reopened.
func ShellQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
