// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import "strings"

// quoteArgs shell-quotes each arg so the joined `-c` command string that
// asciinema runs via `$SHELL -c` both preserves argument boundaries AND can
// never be interpreted as shell syntax. This is security-critical: agentArgv
// can contain untrusted run-task/command data, so any byte with shell meaning
// ($(), backticks, ;, |, &, >, <, *, whitespace, newlines, ...) MUST be
// neutralized. A token is emitted verbatim only when it is composed solely of
// known shell-safe characters; otherwise it is single-quoted with embedded
// single quotes escaped via the `'\”` idiom. Inside single quotes a POSIX
// shell treats every other byte literally, so quoted tokens cannot inject.
func quoteArgs(args []string) []string {
	out := make([]string, len(args))
	for i, a := range args {
		out[i] = shellQuote(a)
	}
	return out
}

// shellQuote returns a single POSIX-shell token that expands back to exactly s.
// Fully shell-safe (and non-empty) strings are returned unquoted for
// readability; everything else — including the empty string and anything with
// shell metacharacters — is wrapped in single quotes with embedded single
// quotes escaped as '\”.
func shellQuote(s string) string {
	if s != "" && isShellSafe(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// isShellSafe reports whether every rune of s is drawn from a conservative set
// of characters that carry no special meaning to a POSIX shell and therefore
// need no quoting. Anything outside this set (including all shell
// metacharacters and whitespace) forces quoting.
func isShellSafe(s string) bool {
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			// alphanumeric: safe
		case r == '@' || r == '%' || r == '+' || r == ':' ||
			r == ',' || r == '.' || r == '/' || r == '-' || r == '_':
			// safe punctuation. Not '=': an unquoted NAME=value leading the
			// command is a variable assignment, not the program to run.
		default:
			return false
		}
	}
	return true
}
