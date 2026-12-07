// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/notify"
)

// approvalNotifyChannelIDRe is the channel id grammar (internal/notify's channelIDRe). An id outside it
// is answered as unknown, never echoed.
var approvalNotifyChannelIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// approvalNotifyTestLimiter spends one token per test send, keyed on the channel id: two at once, then
// one every five minutes. It is the destination that is protected, so no number of admins or sessions
// raises one channel's volume. Process-local: each replica holds its own bucket.
var approvalNotifyTestLimiter = &principalLimiter{rate: 1.0 / 300, burst: 2}

type approvalNotifyTestResponse struct {
	Channel  string    `json:"channel"`
	Accepted bool      `json:"accepted"`
	Error    string    `json:"error,omitempty"`
	At       time.Time `json:"at"`
}

// handleApprovalNotifyTestSend (securityOps) sends one marked test message to one configured channel
// and answers whether the endpoint took it. The path id is the only input: no body is read, so no URL,
// host, recipient or text can be supplied, and a destination stays writable only through the boot
// config. It writes no outbox row and no counter; the audit row is the only record.
func (s *Server) handleApprovalNotifyTestSend(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	if !approvalNotifyChannelIDRe.MatchString(id) || !slices.ContainsFunc(notify.ChannelInfos(), func(in notify.ChannelInfo) bool { return in.ID == id }) {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotifyChannelNotFound, approvalNotifyChannelNotFoundMsg)
		return
	}
	if !approvalNotifyTestLimiter.allow(id, s.cfg.Now()) {
		w.Header().Set("Retry-After", "300")
		writeErrorReason(w, http.StatusTooManyRequests, reasonApprovalNotifyTestRateLimited, approvalNotifyTestRateLimitedMsg)
		return
	}
	// The attempt is audited even when the caller disconnects mid-send.
	ctx := context.WithoutCancel(r.Context())
	now := s.cfg.Now().UTC()
	res, ok := notify.TestSend(ctx, id, now)
	if !ok {
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotifyChannelNotFound, approvalNotifyChannelNotFoundMsg)
		return
	}
	resp := approvalNotifyTestResponse{Channel: res.Channel, Accepted: res.Class == "", At: now}
	if errClassRe.MatchString(res.Class) {
		resp.Error = res.Class
	}
	actor := principalFromRequest(r)
	s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), actor, "approval.notify.test", res.Channel,
		outcomeBool(resp.Accepted), mustJSON(map[string]any{
			"accepted": resp.Accepted, "channel": res.Channel, "delivery_id": res.DeliveryID, "error": resp.Error, "type": res.Type,
		})))
	writeJSON(w, http.StatusOK, resp)
}
