// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An egress redirect's From and To are topology. hostrules.RedirectURLRefusal is the one rule: no
// userinfo, query string or fragment, whichever valid shape the endpoint has. A save is refused on it
// (validateSiteConfig). A row stored before the rule is inert instead: no run, export, probe or audit
// row uses its URL, and no read shows it.

// unsafeRedirectReason names the endpoint of r that RedirectURLRefusal refuses ("to contains credentials"),
// or "" when both endpoints pass. It never carries a URL.
func unsafeRedirectReason(r types.EgressRedirect) string {
	if why := hostrules.RedirectURLRefusal(r.To); why != "" {
		return "to " + why
	}
	if why := hostrules.RedirectURLRefusal(r.From); why != "" {
		return "from " + why
	}
	return ""
}

// redactedEgressRedirects is rows as a read path shows them: a refused endpoint without its userinfo,
// query and fragment (hostrules.RedactRedirectURL). It returns rows itself when nothing needs redacting,
// else a copy; the stored slice is never changed.
func redactedEgressRedirects(rows []types.EgressRedirect) []types.EgressRedirect {
	var out []types.EgressRedirect
	for i, r := range rows {
		if unsafeRedirectReason(r) == "" {
			continue
		}
		if out == nil {
			out = append([]types.EgressRedirect(nil), rows...)
		}
		out[i].From, out[i].To = hostrules.RedactRedirectURL(r.From), hostrules.RedactRedirectURL(r.To)
	}
	if out == nil {
		return rows
	}
	return out
}

// restoreInertRedirects makes an unrelated PUT /site-config leave an inert row as it is. GET shows such a
// row redacted, so a client that reads and writes back sends the redacted pair; each body row whose pair
// is the redacted form of a stored inert row takes the stored endpoints again, and its index is returned
// so validation skips the endpoint rules for it. Any other redacted text still fails them.
func restoreInertRedirects(cfg *types.SiteConfig, stored types.SiteConfig) map[int]bool {
	var inert map[int]bool
	for _, s := range stored.EgressRedirects {
		if unsafeRedirectReason(s) == "" {
			continue
		}
		from := normalizeRedirectEndpoint(hostrules.RedactRedirectURL(s.From))
		to := normalizeRedirectEndpoint(hostrules.RedactRedirectURL(s.To))
		for i := range cfg.EgressRedirects {
			row := &cfg.EgressRedirects[i]
			if inert[i] || row.From != from || row.To != to {
				continue
			}
			row.From, row.To = s.From, s.To
			if inert == nil {
				inert = map[int]bool{}
			}
			inert[i] = true
			break
		}
	}
	return inert
}

// inertRedirectsStillStored answers false, after writing the 412, when a row restoreInertRedirects
// restored is no longer in the stored document the save is about to replace: another writer repaired it
// since the read that restored it, and this save must not bring the old value back.
func inertRedirectsStillStored(w http.ResponseWriter, cfg types.SiteConfig, inert map[int]bool, existing types.SiteConfig) bool {
	for i := range inert {
		found := false
		for _, s := range existing.EgressRedirects {
			if s.From == cfg.EgressRedirects[i].From && s.To == cfg.EgressRedirects[i].To {
				found = true
				break
			}
		}
		if !found {
			writeErrorReason(w, http.StatusPreconditionFailed, reasonSiteConfigStale,
				"an egress redirect changed since it was read — GET /site-config again and retry")
			return false
		}
	}
	return true
}

// restoreStoredInertRedirects reads the stored document restoreInertRedirects compares a body against.
func (s *Server) restoreStoredInertRedirects(ctx context.Context, cfg *types.SiteConfig) (map[int]bool, error) {
	if len(cfg.EgressRedirects) == 0 {
		return nil, nil
	}
	stored, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("get site config: %w", err)
	}
	return restoreInertRedirects(cfg, stored), nil
}

// echoRedirectValue is raw quoted for a refusal message, or "(value withheld)" when it holds an "@" or a
// percent-encoded one: a spelling the credential rule does not name may still carry userinfo, and a
// refusal never echoes that.
func echoRedirectValue(raw string) string {
	if strings.Contains(raw, "@") || strings.Contains(strings.ToLower(raw), "%40") {
		return "(value withheld)"
	}
	return strconv.Quote(raw)
}
