// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/notify"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// approvalNotifyChannelIDRe is the channel id grammar (internal/notify's channelIDRe). An id outside it
// is answered as unknown, never echoed.
var approvalNotifyChannelIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)

// approvalNotifyTestLimiter spends one token per test send, keyed on the channel id: two at once, then
// one every five minutes. It is the destination that is protected, so no number of admins or sessions
// raises one channel's volume. Process-local: each replica holds its own bucket.
//
// Its keys are configured channel ids, checked before they reach it, so no caller can rotate them: authenticated mode
// keeps one bucket per channel however many are configured, rather than sharing one overflow bucket past the table's size.
var approvalNotifyTestLimiter = &principalLimiter{rate: 1.0 / 300, burst: 2, authenticated: true}

// approvalNotifyAuditBound is how long the answer waits for the audit write after the send. The send already happened,
// so a recorder that stalls must not hold the caller; the shared recorder chain keeps its own spool fallback.
var approvalNotifyAuditBound = 5 * time.Second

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
	// The audit write's slot is taken before anything is delivered: a send is refused while every slot is busy, so no
	// delivered test is left without its row. The slot is the write's once it starts.
	select {
	case approvalNotifyAuditSlots <- struct{}{}:
	default:
		w.Header().Set("Retry-After", "5")
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalNotifyTestBusy, approvalNotifyTestBusyMsg)
		return
	}
	slotHeld := true
	defer func() {
		if slotHeld {
			<-approvalNotifyAuditSlots
		}
	}()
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
	ev := s.auditEvent(nil, actorTypeFromRequest(r), actor, "approval.notify.test", res.Channel,
		outcomeBool(resp.Accepted), mustJSON(map[string]any{
			"accepted": resp.Accepted, "channel": res.Channel, "delivery_id": res.DeliveryID, "error": resp.Error, "type": res.Type,
		}))
	slotHeld = false
	s.recordNotifyTestAudit(ctx, ev, resp)
	writeJSON(w, http.StatusOK, resp)
}

// approvalNotifyAuditSlots bounds the post-delivery audit writes still outstanding: a recorder that stalls must not
// pile up one waiting goroutine per test. When every slot is taken a test is refused before it sends (503).
var approvalNotifyAuditSlots = make(chan struct{}, 4)

// recordNotifyTestAudit writes the attempt's audit row, in the slot the caller holds, on its own bounded, detached context and never lets the write
// change the answer: the endpoint has already been tried, so a recorder outage must not make the caller resend. The
// answer waits at most approvalNotifyAuditBound. A row not confirmed by then may still be written or spooled afterwards
// and is lost only if the store and the spool both fail; either way it is logged with the delivery class.
func (s *Server) recordNotifyTestAudit(ctx context.Context, ev types.AuditEvent, resp approvalNotifyTestResponse) {
	warn := func(msg string) {
		slog.WarnContext(ctx, msg, slog.String("channel", resp.Channel), slog.Bool("accepted", resp.Accepted), slog.String("error", resp.Error))
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), approvalNotifyAuditBound)
	defer cancel()
	done := make(chan bool, 1)
	var panicked atomic.Bool
	s.goBackground(func() {
		defer func() { <-approvalNotifyAuditSlots }()
		// goBackground does not recover, so a recorder that panics here would end the process. Only the class is
		// logged: a panic value can carry anything the recorder held.
		defer func() {
			if recover() != nil {
				panicked.Store(true)
				warn("approval notify test: audit row not written, the recorder panicked")
				done <- false
			}
		}()
		done <- s.recordAuditDurably(actx, ev)
	})
	select {
	case ok := <-done:
		if !ok && !panicked.Load() {
			warn("approval notify test: audit row not written")
		}
	case <-actx.Done():
		warn("approval notify test: audit row not confirmed within 5s")
	}
}
