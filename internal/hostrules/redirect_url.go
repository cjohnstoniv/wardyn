// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package hostrules

import "strings"

// The reasons RedirectURLRefusal gives. They name the part of the URL, never its value, so a caller
// can put one in an error or an audit row without echoing what was refused.
const (
	RedirectRefusalCredentials = "contains credentials"
	RedirectRefusalQuery       = "has a query string"
	RedirectRefusalFragment    = "has a fragment"
	RedirectRefusalScheme      = "has a scheme other than http or https"
)

// RedirectURLRefusal reports why raw may not be an artifact-registry redirect or mirror endpoint, or ""
// when it may. An endpoint is topology: a full http(s) URL, or the scheme-less "host", "host:port" and
// "host/path" a network-only redirect may use. Whichever shape it has, it carries no userinfo, query
// string or fragment. The check is on the bytes, not on a parse, so no spelling a parser reads
// differently from HostOf gets past it.
func RedirectURLRefusal(raw string) string {
	s := strings.TrimSpace(raw)
	rest := s
	if i := strings.Index(s, "://"); i >= 0 && !strings.ContainsAny(s[:i], "/?#") {
		if scheme := strings.ToLower(s[:i]); scheme != "http" && scheme != "https" {
			return RedirectRefusalScheme
		}
		rest = s[i+3:]
	}
	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]
	}
	switch {
	case strings.Contains(authority, "@"):
		return RedirectRefusalCredentials
	case strings.Contains(s, "?"):
		return RedirectRefusalQuery
	case strings.Contains(s, "#"):
		return RedirectRefusalFragment
	}
	return ""
}

// RedactRedirectURL is what a read path shows for a stored endpoint: the value itself when
// RedirectURLRefusal accepts it, else the value without its userinfo, query and fragment and with a
// "?redacted" marker. The marker keeps the redacted text from passing RedirectURLRefusal, so a client
// that sends it back is refused, never saved as a different URL.
func RedactRedirectURL(raw string) string {
	if RedirectURLRefusal(raw) == "" {
		return raw
	}
	s := strings.TrimSpace(raw)
	prefix := ""
	if i := strings.Index(s, "://"); i >= 0 && !strings.ContainsAny(s[:i], "/?#") {
		prefix, s = s[:i+3], s[i+3:]
	}
	if i := strings.IndexAny(s, "?#"); i >= 0 {
		s = s[:i]
	}
	authority, path := s, ""
	if i := strings.IndexByte(s, '/'); i >= 0 {
		authority, path = s[:i], s[i:]
	}
	if i := strings.LastIndexByte(authority, '@'); i >= 0 {
		authority = authority[i+1:]
	}
	return prefix + authority + path + "?redacted"
}
