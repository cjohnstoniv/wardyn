// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"path"
	"slices"
	"strings"
	"unicode"
)

// PathPrefixRefusal is why p cannot be an injection rule's path prefix, or "" when it can: a clean
// absolute path below "/", with no trailing slash, dot segment, empty segment, percent escape, ";" path
// parameter, query, fragment, backslash, space or control character. Refusing every escape keeps one
// spelling per prefix, so an encoded "..", or an encoded slash, can never stand in for a path the prefix
// does not name, and a gateway that drops path parameters never reads a different path than was matched.
func PathPrefixRefusal(p string) string {
	switch {
	case !strings.HasPrefix(p, "/") || p == "/":
		return `must be a path below "/", starting with "/"`
	case strings.ContainsAny(p, `%?#\;`) || strings.ContainsFunc(p, func(c rune) bool { return unicode.IsSpace(c) || unicode.IsControl(c) }):
		return `must be a plain path: no scheme, host, query, fragment, percent escape, ";", backslash or space`
	case path.Clean(p) != p:
		return `must be a clean path: no trailing slash, empty segment, "." or ".."`
	}
	return ""
}

// UnderPathPrefix reports whether the request path reqPath is prefix or lies under it on whole
// segments: "/deployments" covers "/deployments" and "/deployments/x", never "/deploymentsX". A path
// with a dot segment, a backslash or a control character is under nothing, since the upstream may
// normalise it to somewhere outside the prefix: the brokered route and the gateway identity route
// (proxy GatewayIdentityRoute.covers) refuse the same paths. An empty prefix covers every other path.
func UnderPathPrefix(reqPath, prefix string) bool {
	if strings.ContainsFunc(reqPath, func(c rune) bool { return c == '\\' || c < 0x20 || c == 0x7f }) ||
		slices.ContainsFunc(strings.Split(reqPath, "/"), dotSegment) {
		return false
	}
	prefix = strings.TrimSuffix(prefix, "/")
	return prefix == "" || reqPath == prefix || strings.HasPrefix(reqPath, prefix+"/")
}

// dotSegment reports whether seg is "." or "..", with any ";" parameter ignored (proxy isDotSegment).
func dotSegment(seg string) bool {
	s, _, _ := strings.Cut(seg, ";")
	return s == "." || s == ".."
}
