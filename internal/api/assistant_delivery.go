// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantDeliveryRefusal re-checks, when records are about to reach the run, what the session's stored records
// were permitted under: the person's role, the session's own binding with its never-sent kind and deferral, that
// the person can still read the target, that run history is still allowed when records carries it, and that every
// template the records name is one the person can still see. records
// is what the turn delivers; nil reads the ones the session began with. A refusal with a reason has ended the
// session, so its pending turn is never delivered and the person previews again; a read that failed leaves the
// session as it is.
func (s *Server) assistantDeliveryRefusal(r *http.Request, ss store.AssistantSessionStore, sess types.AssistantSession, records []types.AssistantSection) *assistantRefusal {
	snap := assistantSnapshotOfSession(sess)
	tctx, release, err := s.assistantToolCtx(r, snap)
	if err != nil {
		if errors.Is(err, errAssistantRoleDenied) {
			s.endAssistantSession(r.Context(), ss, sess, types.AssistantEndRoleDenied, true)
		}
		return s.assistantToolCtxRefusal(err)
	}
	defer release()
	if ref := s.assistantStillAvailable(tctx, ss, sess); ref != nil {
		return ref
	}
	rt, ref := s.assistantResolveTarget(r.WithContext(tctx), types.AssistantTarget{Kind: sess.TargetKind, ID: sess.TargetKey}, snap)
	if ref == nil && records == nil {
		if records, err = s.assistantStoredRecords(r.Context(), ss, sess.ID); err != nil {
			ref = assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the records.")
		}
	}
	if ref == nil {
		ref = s.assistantHistoryWithdrawn(r, records)
	}
	if ref == nil {
		ref = s.assistantTemplatesWithdrawn(r.WithContext(tctx), sess, rt, records)
	}
	if ref != nil && ref.reason != "" {
		s.endAssistantSession(r.Context(), ss, sess, types.AssistantEndTurnedOff, true)
	}
	return ref
}

// assistantHistoryWithdrawn is the preview-stale refusal of records that carry run history once the organisation
// has turned run history off. Records without it are within what the setting allows either way.
func (s *Server) assistantHistoryWithdrawn(r *http.Request, records []types.AssistantSection) *assistantRefusal {
	if !slices.ContainsFunc(records, func(x types.AssistantSection) bool { return x.Label == assistant.LabelHistory }) {
		return nil
	}
	sc, err := s.cfg.Store.GetSiteConfig(r.Context())
	if err != nil {
		return assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the settings.")
	}
	if sc.Assistant != nil && sc.Assistant.RunHistoryCounts {
		return nil
	}
	return assistantRefusalFor(http.StatusConflict, reasonAssistantPreviewStale, "What will be sent changed since the preview. Preview again.")
}

// assistantCutLine is the last line of a section cut to its size (the assistant package's cut mark).
const assistantCutLine = "(cut: too long to send)"

// assistantTemplatesWithdrawn is the preview-stale refusal of records whose template lines name a template the
// person cannot see now, read through tr's context: their groups as they stand, so a group they left or a
// template whose visibility was withdrawn counts, and the template the session is about when rt, the target as just
// re-read, is one. The section is never sent reduced: the person previews again. A section cut to its size may end
// on a part of a line, which only has to begin a line the person can see.
func (s *Server) assistantTemplatesWithdrawn(tr *http.Request, sess types.AssistantSession, rt assistantTarget, records []types.AssistantSection) *assistantRefusal {
	i := slices.IndexFunc(records, func(x types.AssistantSection) bool { return x.Label == assistant.LabelTemplates })
	if i < 0 {
		return nil
	}
	stale := assistantRefusalFor(http.StatusConflict, reasonAssistantPreviewStale, "What will be sent changed since the preview. Preview again.")
	ts, ok := s.cfg.Store.(store.TemplateStore)
	if !ok {
		return stale
	}
	ctx := tr.Context()
	visible, err := ts.ListTemplatesVisible(ctx, sess.Principal, oidcGroupsFromContext(ctx), store.Page{})
	if err != nil {
		return assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the templates.")
	}
	letters := assistant.LettersFromMap(sess.PersonLetters)
	if rt.template != nil {
		visible = append(visible, *rt.template)
	}
	seen := make([]string, 0, len(visible))
	for _, t := range visible {
		seen = append(seen, letters.Apply(assistantTemplateLine(t)))
	}
	lines := strings.Split(records[i].Text, "\n")
	if n := len(lines); n > 1 && lines[n-1] == assistantCutLine {
		part := lines[n-2]
		lines = lines[:n-2]
		if !slices.ContainsFunc(seen, func(l string) bool { return strings.HasPrefix(l, part) }) {
			return stale
		}
	}
	for _, l := range lines {
		if !slices.Contains(seen, l) {
			return stale
		}
	}
	return nil
}
