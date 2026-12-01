// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"path"
	"slices"
	"strings"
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
	case strings.ContainsFunc(p, func(c rune) bool { return !pathPrefixByte(c) }):
		return `must be a plain path: ASCII letters, digits and - . _ ~ $ & + , = : @ / only; no scheme, host, query, fragment, percent escape, ";", backslash, space or other text`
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

// pathPrefixByte reports whether c may appear in a path prefix: the bytes Go's URL escaping leaves as they
// are in a path, and types.NormalizeRequestPath too, so a prefix is spelled exactly as the proxy compares it
// on every lane (the brokered one re-escapes its path).
// Any other text (non-ASCII included) reaches the proxy percent-escaped and could never match.
func pathPrefixByte(c rune) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-._~$&+,=:@/", c)
}

// dotSegment reports whether seg is "." or "..", with any ";" parameter ignored (proxy isDotSegment).
func dotSegment(seg string) bool {
	s, _, _ := strings.Cut(seg, ";")
	return s == "." || s == ".."
}
