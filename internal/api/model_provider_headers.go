// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"maps"
	"net/http"
	"net/textproto"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/headerfold"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider can carry non-secret headers the run proxy sets on every request to its
// gateway, for a gateway that routes on a header (Portkey's x-portkey-provider). The default is none, and
// a change removes every person's stored credential, as a base_url change does. The name and value rules
// live with the proxy (proxy.ReservedExtraHeader, proxy.ExtraHeaderValueRefusal), which runs the same
// rules when it loads a run's config.
const (
	mp400HeadersUnused = "model_providers: %q: extra_headers applies only to a custom_endpoint provider"
	mp400HeadersMany   = "model_providers: %q: extra_headers: %d headers, at most %d"
	mp400HeaderDup     = "model_providers: %q: extra_headers: %q is listed twice (names are compared ignoring punctuation and case)"
	mp400HeaderName    = "model_providers: %q: extra_headers: %w"
	mp400HeaderValue   = "model_providers: %q: extra_headers: header %q: %w"
)

// normalizeProviderHeaders puts each name in its canonical case and trims each value, so one header has
// one spelling; no headers is nil, the same as absent.
func normalizeProviderHeaders(mp *types.ModelProvider) {
	for i := range mp.ExtraHeaders {
		h := &mp.ExtraHeaders[i]
		h.Name, h.Value = textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(h.Name)), strings.TrimSpace(h.Value)
		h.Secret = strings.TrimSpace(h.Secret)
	}
	if len(mp.ExtraHeaders) == 0 {
		mp.ExtraHeaders = nil
	}
}

// refuseReceivedHeaderNames holds each custom endpoint's extra-header names, as the admin wrote them, to the
// proxy's name rule for a header already stored, and answers 400 with errPrefix when one is refused. It runs
// before normalizeModelProviders puts the names in canonical case, since the credential-word rule reads the
// spelling (X-DbPassword is two words, X-Dbpassword is one). The stored reading is used so that no name a
// save leaves as stored is refused for a rule it did not pass; the current rule runs on the canonical names
// afterwards. A name the current credential-word rule refuses as written and accepts in canonical case is
// refused here too (X-PasswdHash is the words Passwd and Hash as written, the one word Passwdhash once
// canonical). A stored name is canonical, so a name re-sent as stored is not refused by that check.
func refuseReceivedHeaderNames(w http.ResponseWriter, p *types.ModelProviders, errPrefix string) bool {
	if p == nil {
		return false
	}
	for _, mp := range p.Providers {
		if mp.Kind != types.ModelProviderCustomEndpoint {
			continue
		}
		for _, h := range mp.ExtraHeaders {
			if strings.TrimSpace(h.Secret) != "" {
				continue // a secret-backed header may have a credential name: checkSecretProviderHeaders holds its rule
			}
			name := strings.TrimSpace(h.Name)
			err := proxy.StoredExtraHeaderRefusal(name)
			if written := proxy.CredentialNameRefusal(name); err == nil && written != nil &&
				proxy.CredentialNameRefusal(textproto.CanonicalMIMEHeaderKey(name)) == nil {
				err = written
			}
			if err != nil {
				err = fmt.Errorf(mp400HeaderName, strings.TrimSpace(mp.ID), err)
				writeErrorReasonField(w, http.StatusBadRequest, reasonSiteConfigInvalid, errPrefix+err.Error(), "")
				return true
			}
		}
	}
	return false
}

// validateProviderHeaders holds a provider's extra headers to the proxy's name and value rules. No
// refusal carries a value: the field is non-secret, and a pasted secret must not come back in a response.
func validateProviderHeaders(mp types.ModelProvider) error { return checkProviderHeaders(mp, false) }

// validateStoredProviderHeaders is validateProviderHeaders for a provider whose extra headers this save leaves
// as stored: the rule they passed when saved (names compared ignoring case only), so a save that does not
// touch them is not refused for a spelling the older rule did not see.
func validateStoredProviderHeaders(mp types.ModelProvider) error {
	return checkProviderHeaders(mp, true)
}

// unchangedProviderHeaders is the ids of the providers in next whose extra headers equal those the stored block
// holds for the same id.
func unchangedProviderHeaders(next, stored *types.ModelProviders) map[string]bool {
	if next == nil || stored == nil {
		return nil
	}
	old := map[string][]types.ProviderHeader{}
	for _, p := range stored.Providers {
		old[p.ID] = p.ExtraHeaders
	}
	var out map[string]bool
	for _, p := range next.Providers {
		if prev, ok := old[p.ID]; ok && len(p.ExtraHeaders) > 0 && slices.Equal(prev, p.ExtraHeaders) {
			if out == nil {
				out = map[string]bool{}
			}
			out[p.ID] = true
		}
	}
	return out
}

// validateModelProviderHeaders is the extra-header rule for a save of next, decided against the document the
// store holds: a provider whose headers equal the stored provider's keeps the rule they passed when saved, any
// other is held to the current rule. A write door runs it under its write lock, on the read it persists
// against, so a concurrent save cannot leave it comparing with a document that has since changed.
func validateModelProviderHeaders(next, stored *types.ModelProviders) error {
	if next == nil {
		return nil
	}
	unchanged := unchangedProviderHeaders(next, stored)
	for _, mp := range next.Providers {
		check := validateProviderHeaders
		if unchanged[mp.ID] {
			check = validateStoredProviderHeaders
		}
		if err := check(mp); err != nil {
			return err
		}
	}
	return nil
}

func checkProviderHeaders(mp types.ModelProvider, stored bool) error {
	if len(mp.ExtraHeaders) == 0 {
		return nil
	}
	if mp.Kind != types.ModelProviderCustomEndpoint {
		return fmt.Errorf(mp400HeadersUnused, mp.ID)
	}
	if len(mp.ExtraHeaders) > proxy.MaxExtraHeaders {
		return fmt.Errorf(mp400HeadersMany, mp.ID, len(mp.ExtraHeaders), proxy.MaxExtraHeaders)
	}
	var own []string // the credential headers this provider sends: the credential's alone
	if mp.Auth != nil {
		own = append(own, mp.Auth.Header)
	}
	for _, h := range mp.Harnesses {
		own = append(own, h.AuthHeader)
	}
	refusal := proxy.ReservedExtraHeader
	key := headerfold.Fold
	if stored {
		refusal, key = proxy.StoredExtraHeaderRefusal, strings.ToLower
	}
	if err := checkSecretProviderHeaders(mp, own); err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, h := range mp.ExtraHeaders {
		if h.Secret != "" {
			continue // held to its own rule above
		}
		lower := key(h.Name)
		if seen[lower] {
			return fmt.Errorf(mp400HeaderDup, mp.ID, h.Name)
		}
		seen[lower] = true
		if err := refusal(h.Name, own...); err != nil {
			return fmt.Errorf(mp400HeaderName, mp.ID, err)
		}
		if err := proxy.ExtraHeaderValueRefusal(h.Value); err != nil {
			return fmt.Errorf(mp400HeaderValue, mp.ID, h.Name, err)
		}
	}
	return nil
}

// extraHeadersAddress is a provider's extra headers as one string, in name order, for the address rule: a
// header changes where, and how, a person's credential is received. A secret-backed header is its name and source,
// never a value, so adding, removing or re-sourcing one moves it and a rotation of its value does not.
func extraHeadersAddress(p types.ModelProvider) string {
	hs := slices.SortedFunc(slices.Values(p.ExtraHeaders), func(a, b types.ProviderHeader) int { return strings.Compare(a.Name, b.Name) })
	var b strings.Builder
	for _, h := range hs {
		if h.Secret != "" {
			b.WriteString(h.Name + ";secret=" + h.Secret + "\n")
			continue
		}
		b.WriteString(h.Name + ":" + h.Value + "\n")
	}
	return b.String()
}

// extraHeaderAuditNames is each provider's header names by provider id, for the audit row; never a value.
// Nil when no provider has any.
func extraHeaderAuditNames(block types.ModelProviders) map[string][]string {
	var out map[string][]string
	for _, p := range block.Providers {
		if len(p.ExtraHeaders) == 0 {
			continue
		}
		if out == nil {
			out = map[string][]string{}
		}
		for _, h := range p.ExtraHeaders {
			out[p.ID] = append(out[p.ID], h.Name)
		}
		slices.Sort(out[p.ID])
	}
	return out
}

// addExtraHeaders records lane l's provider's extra headers under its gateway host, for
// ProxyConfig.LLMHeaders. Only a custom_endpoint lane that goes to its own address has any; every other
// lane adds nothing, so a run's config carries no key unless its provider has headers. One provider holds
// a host in a run (laneConflict), so a host never has two header sets.
func (d *providerDispatch) addExtraHeaders(l providerKeyLane) {
	if l.provider.Kind != types.ModelProviderCustomEndpoint || len(l.provider.ExtraHeaders) == 0 || l.upstream == "" {
		return
	}
	hs := make(map[string]string, len(l.provider.ExtraHeaders))
	for _, h := range l.provider.ExtraHeaders {
		if h.Secret == "" { // a secret-backed header rides its own grant (authorProviderHeaderGrants), never llm_headers
			hs[h.Name] = h.Value
		}
	}
	if len(hs) == 0 {
		return
	}
	if d.extraHeaders == nil {
		d.extraHeaders = map[string]map[string]string{}
	}
	d.extraHeaders[strings.ToLower(l.host)] = maps.Clone(hs)
}
