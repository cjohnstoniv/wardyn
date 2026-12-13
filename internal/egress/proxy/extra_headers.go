// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"cmp"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/net/http/httpguts"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
)

// Extra gateway headers are the non-secret headers an admin sets on a custom_endpoint provider, for a
// gateway that routes on a header (Portkey reads x-portkey-provider). They are set on every request to
// that provider's gateway host, after the credential, so a sandbox header of the same name is
// overwritten. The default is none, and the rules below keep them from becoming a second credential or
// a way to change how the proxy frames the request: the same rules run when the admin saves the
// provider (ignoring punctuation and case) and when the proxy loads its config (see ReservedExtraHeader).
const (
	// MaxExtraHeaders is how many headers one gateway host takes.
	MaxExtraHeaders = 8
	// MaxExtraHeaderValue is the longest value, in bytes.
	MaxExtraHeaderValue = 2048
)

// framingHeaders are the headers the proxy and the Go transport own: the request's framing, its body
// encoding and its content negotiation.
var framingHeaders = []string{
	"Host", "Content-Length", "Content-Type", "Content-Encoding", "Transfer-Encoding", "Expect",
	"Accept-Encoding", "Range", "If-Range",
}

// credentialNameWords are the words that make a name read as a credential. The gateway's credential is the injected one; an
// admin who needs another secret on the wire uses a second integration, not a plain-text header.
var credentialNameWords = []string{"key", "token", "secret", "auth", "password", "cookie", "credential", "authorization", "authentication", "authenticate", "oauth"}

// skKeyValue is the shape of the common "sk-" API keys, which the content scanner's catalog leaves out.
var skKeyValue = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`)

// ReservedExtraHeader returns why name may not be an extra gateway header, or nil. own is the credential
// header names that provider and its harnesses send (their auth_header values), which are the
// credential's alone. Names are compared ignoring punctuation and case, since a server may read
// "Content_Type" as Content-Type. This is the rule when an admin saves a provider; the proxy loading a
// config already stored applies the older exact-name rule (see validateLLMHeaders) and skips, at
// startup, any extra this rule refuses (see setLLMHeaders), so a stored config is never refused.
func ReservedExtraHeader(name string, own ...string) error {
	if !egress.ValidHeaderName(name) {
		return fmt.Errorf("%q is not a valid HTTP header name", name)
	}
	if err := reservedHeaderName(name, own, true); err != nil {
		return err
	}
	return credentialNameRefusal(name)
}

// StoredExtraHeaderRefusal is the rule a header already stored passed when it was saved: names are compared
// ignoring case only, and an override name is held to its older reading. A save that leaves a provider's
// extra headers as stored is checked by this, never by ReservedExtraHeader, so an upgrade does not block an
// unrelated save.
func StoredExtraHeaderRefusal(name string, own ...string) error {
	if !egress.ValidHeaderName(name) {
		return fmt.Errorf("%q is not a valid HTTP header name", name)
	}
	return cmp.Or(reservedHeaderName(name, own, false), storedCredentialNameRefusal(name))
}

// reservedHeaderName is ReservedExtraHeader's check against the lists of names the proxy owns. folded
// reads names ignoring punctuation and case; otherwise only case is ignored.
func reservedHeaderName(name string, own []string, folded bool) error {
	norm := func(s string) string {
		if folded {
			return headerfold.Fold(s)
		}
		return strings.ToLower(s)
	}
	n := norm(name)
	isListed := func(list []string) bool {
		return slices.ContainsFunc(list, func(l string) bool { return norm(l) == n })
	}
	switch {
	case isListed(strippedCredentialHeaders), n == norm("proxy-authorization"):
		return fmt.Errorf("%q is a credential header the proxy owns", name)
	case isListed(hopByHopHeaders):
		return fmt.Errorf("%q is a hop-by-hop header", name)
	case isListed(framingHeaders):
		return fmt.Errorf("%q is set by the proxy", name)
	case strings.HasPrefix(n, norm("x-wardyn-")):
		return fmt.Errorf("%q is a Wardyn header", name)
	case isListed(own):
		return fmt.Errorf("%q is this provider's own credential header", name)
	case (folded || plainHeaderName(name)) && armscope.MethodOverrideHeader(name):
		return fmt.Errorf("%q is reserved: it can make a host run another method than the request line's", name)
	case (folded || plainHeaderName(name)) && armscope.RouteOverrideHeader(name):
		return fmt.Errorf("%q is reserved: it can make a host serve another path or host than the request line's", name)
	}
	return nil
}

// plainHeaderName reports whether name holds only ASCII letters, digits, '-' and '_': the only names the
// override check matched before it ignored all punctuation. A stored config is held to that older reading.
func plainHeaderName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

// credentialNameCompounds are credential words that run two words together; they match a whole token, which
// catches the all-caps spellings (X-APIKEY) that camelCase cannot split.
var credentialNameCompounds = []string{"apikey", "authkey", "accesskey", "authtoken", "accesstoken", "secretkey", "privatekey", "clientsecret", "sessiontoken", "refreshtoken", "bearertoken"}

// credentialNameSuffixes end a token that reads as a credential when the name is written in one case
// (x-dbpassword, x-usertoken, x-sessioncookie). Only the end of a token counts, never its start or middle, so
// Tokenizer is no match. credentialNamePasswdSuffix is the one suffix that the rule for a stored config leaves out.
var credentialNameSuffixes = []string{"password", "token", "secret", "credential", "cookie"}

const credentialNamePasswdSuffix = "passwd"

// credentialNameRefusal says why name reads as a credential, or nil. The name is cut into tokens at every
// byte that is not an ASCII letter or digit, between a letter and a digit, and at camelCase steps (ApiKey,
// APIKey), read as written. A name is a credential name when a token, ignoring case and one trailing "s", is a
// credential word or one of credentialNameCompounds, or ends with one of credentialNameSuffixes or "passwd". A
// word inside a longer token (Monkey, Keyring, Tokenizer, Author) is not a match, "key" and "auth" need a whole
// token, and a token of digits matches nothing. One rule for a save, the startup skip and the send, so a name
// that is sent is one the save accepts. A product name such as portkey is one token that is no credential word,
// so x-portkey-provider needs no exemption while x-portkey-api-key is still refused by "key", and
// X-PortKey-Provider is refused because camelCase makes Key a whole token.
func credentialNameRefusal(name string) error { return credentialNameCheck(name, true) }

// CredentialNameRefusal is the credential-word part of ReservedExtraHeader alone, on name as written: why a
// word of name reads as a credential, or nil.
func CredentialNameRefusal(name string) error { return credentialNameRefusal(name) }

// storedCredentialNameRefusal is credentialNameRefusal for a config already stored: the "passwd" suffix is left
// out, since the rule a stored config passed when it was saved did not read it. A stored config is never refused
// here for a spelling that rule did not see; the startup skip drops such an extra and a new save refuses it.
func storedCredentialNameRefusal(name string) error { return credentialNameCheck(name, false) }

func credentialNameCheck(name string, passwdSuffix bool) error {
	for _, tok := range nameTokens(name) {
		lower := strings.ToLower(tok)
		for _, form := range []string{lower, strings.TrimSuffix(lower, "s")} {
			if slices.Contains(credentialNameWords, form) || slices.Contains(credentialNameCompounds, form) ||
				slices.ContainsFunc(credentialNameSuffixes, func(suf string) bool { return strings.HasSuffix(form, suf) }) ||
				passwdSuffix && strings.HasSuffix(form, credentialNamePasswdSuffix) {
				return fmt.Errorf("%q reads as a credential (its name has the word %q)", name, tok)
			}
		}
	}
	return nil
}

// nameTokens cuts name at bytes that are no ASCII letter or digit, between a letter and a digit, and before
// an upper-case letter that follows a lower-case one (ApiKey) or that starts a capitalised word after an
// upper-case run (APIKey).
func nameTokens(name string) []string {
	upper := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	lower := func(c byte) bool { return c >= 'a' && c <= 'z' }
	digit := func(c byte) bool { return c >= '0' && c <= '9' }
	var toks []string
	start := -1
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case !upper(c) && !lower(c) && !digit(c):
			if start >= 0 {
				toks = append(toks, name[start:i])
				start = -1
			}
		case start < 0:
			start = i
		case digit(c) != digit(name[i-1]),
			upper(c) && (lower(name[i-1]) || upper(name[i-1]) && i+1 < len(name) && lower(name[i+1])):
			toks = append(toks, name[start:i])
			start = i
		}
	}
	if start >= 0 {
		toks = append(toks, name[start:])
	}
	return toks
}

// ExtraHeaderValueRefusal returns why value may not be an extra gateway header's value, or nil. The
// reason never carries the value: a pasted secret must not come back in a response or a log.
func ExtraHeaderValueRefusal(value string) error {
	switch {
	case value == "":
		return fmt.Errorf("the value is empty")
	case len(value) > MaxExtraHeaderValue:
		return fmt.Errorf("the value is longer than %d bytes", MaxExtraHeaderValue)
	case !httpguts.ValidHeaderFieldValue(value):
		return fmt.Errorf("the value has characters a header cannot carry")
	case skKeyValue.MatchString(value):
		return fmt.Errorf("the value looks like an API key")
	}
	if format, ok := contentscan.MatchSecretFormat(value); ok {
		return fmt.Errorf("the value looks like a credential (%s)", format)
	}
	return nil
}

// validateLLMHeaders holds Config.LLMHeaders to the rules above and to the gateway hosts LLMUpstreams
// names: headers for any other host would never be sent, which is a config that was not authored here.
func (c *Config) validateLLMHeaders() error {
	for _, host := range slices.Sorted(maps.Keys(c.LLMHeaders)) {
		hs := c.LLMHeaders[host]
		switch {
		case strings.TrimSpace(host) == "" || (strings.ContainsAny(host, ":/@ ") && !bareIPv6(host)):
			return fmt.Errorf("config: llm_headers[%q]: the key must be a bare hostname or a bare IPv6 address", host)
		case !c.isLLMGatewayHost(host):
			return fmt.Errorf("config: llm_headers[%q]: the host is not the host of any llm_upstreams entry", host)
		case len(hs) > MaxExtraHeaders:
			return fmt.Errorf("config: llm_headers[%q]: %d headers, at most %d", host, len(hs), MaxExtraHeaders)
		}
		seen := map[string]bool{}
		for _, name := range slices.Sorted(maps.Keys(hs)) {
			lower := strings.ToLower(name)
			if seen[lower] {
				return fmt.Errorf("config: llm_headers[%q]: header %q is listed twice (names are case-insensitive)", host, lower)
			}
			seen[lower] = true
			// A stored config passed the exact-name rule when it was saved: it is never refused here for a
			// spelling that rule did not see (the "passwd" suffix). setLLMHeaders skips such an extra instead.
			if !egress.ValidHeaderName(name) {
				return fmt.Errorf("config: llm_headers[%q]: %q is not a valid HTTP header name", host, name)
			}
			if err := cmp.Or(reservedHeaderName(name, nil, false), storedCredentialNameRefusal(name)); err != nil {
				return fmt.Errorf("config: llm_headers[%q]: %w", host, err)
			}
			if err := ExtraHeaderValueRefusal(hs[name]); err != nil {
				return fmt.Errorf("config: llm_headers[%q]: header %q: %w", host, name, err)
			}
		}
	}
	return nil
}

// isLLMGatewayHost reports whether host is the host of one of c.LLMUpstreams' addresses.
func (c *Config) isLLMGatewayHost(host string) bool {
	want := hostKey(host)
	for _, raw := range c.LLMUpstreams {
		if u, err := url.Parse(raw); err == nil && u.Hostname() != "" && sameHostIP(hostKey(u.Hostname()), want) {
			return true
		}
	}
	return false
}

// setLLMHeaders keys Config.LLMHeaders by hostKey, like every host lookup. Called once, before the proxy serves.
// An extra whose name the save rule (ReservedExtraHeader) refuses is skipped when it is reserved once
// punctuation is ignored (Content_Type), since setting it would replace the real header; and of several names that differ only in punctuation or
// case the first in sorted order of the raw names is kept: the result never depends on map order. Each
// skip is logged once, here, naming the header and the reason, never the value and never per request.
func (i *injector) setLLMHeaders(m map[string]map[string]string) {
	if len(m) == 0 {
		return
	}
	i.llmHeaders = make(map[string]map[string]string, len(m))
	for host, hs := range m {
		kept := make(map[string]string, len(hs))
		winner := map[string]string{} // fold -> the raw name kept
		for _, name := range slices.Sorted(maps.Keys(hs)) {
			if err := ReservedExtraHeader(name); err != nil { // the rule a save applies to a new name
				slog.Warn("proxy: an extra gateway header is skipped: the current rule refuses its name", "host", host, "header", name, "reason", err.Error())
				continue
			}
			f := headerfold.Fold(name)
			if first, dup := winner[f]; dup {
				slog.Warn("proxy: an extra gateway header is skipped: another header with the same name ignoring punctuation and case comes first", "host", host, "header", name, "kept", first)
				continue
			}
			winner[f] = name
			kept[name] = hs[name]
		}
		i.llmHeaders[hostKey(host)] = kept
	}
}

// llmHeadersFor is the extra headers configured for host; nil when there are none, and on a nil injector.
func (i *injector) llmHeadersFor(host string) map[string]string {
	if i == nil {
		return nil
	}
	return i.llmHeaders[hostKey(host)]
}

// applyExtraHeaders sets host's extra headers on h, last, once the gateway strip and the credential are done,
// only on the leg to the configured gateway itself: its host (or one of its alias hosts), its port and its
// scheme (extraHeadersTarget). Another port or scheme of the same host gets nothing, and neither does a host
// that is no configured gateway's. A sandbox header of the same name, ignoring punctuation and case, is removed
// and replaced. The header the credential rule owns is never replaced in any such spelling, whatever a config says.
func (p *Proxy) applyExtraHeaders(h http.Header, host string, port int, tls bool, ownedHeader string) {
	hs := p.inject.llmHeadersFor(p.originHost(host))
	if len(hs) == 0 {
		return
	}
	if !p.extraHeadersTarget(host, port, tls) {
		return
	}
	for name, value := range hs {
		if ownedHeader != "" && headerfold.Fold(name) == headerfold.Fold(ownedHeader) {
			continue
		}
		for k := range h { // a sandbox spelling of the name never rides beside the configured value
			if headerfold.Fold(k) == headerfold.Fold(name) {
				delete(h, k)
			}
		}
		h.Set(name, value)
	}
}
