// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantDeliveryRefusal re-checks, when records are about to reach the run, what the session's stored records
// were permitted under: the person's role, the session's own binding with its never-sent kind and deferral, that
// the person can still read the target, and that run history is still allowed when records carries it. records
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
	_, ref := s.assistantResolveTarget(r.WithContext(tctx), types.AssistantTarget{Kind: sess.TargetKind, ID: sess.TargetKey}, snap)
	if ref == nil {
		ref = s.assistantHistoryWithdrawn(r, ss, sess, records)
	}
	if ref != nil && ref.reason != "" {
		s.endAssistantSession(r.Context(), ss, sess, types.AssistantEndTurnedOff, true)
	}
	return ref
}

// assistantHistoryWithdrawn is the preview-stale refusal of records that carry run history once the organisation
// has turned run history off. Records without it are within what the setting allows either way.
func (s *Server) assistantHistoryWithdrawn(r *http.Request, ss store.AssistantSessionStore, sess types.AssistantSession, records []types.AssistantSection) *assistantRefusal {
	if records == nil {
		var err error
		if records, err = s.assistantStoredRecords(r.Context(), ss, sess.ID); err != nil {
			return assistantRefusalFor(http.StatusInternalServerError, "", "Could not read the records.")
		}
	}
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
