// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// Reserving a must-record send at the control plane. On a run this server started, the audit rows the proxy
// writes after a send are queued and best-effort, so one can be lost after the upstream already saw the
// request. A send of the must-record class therefore waits until wardynd has kept a record for it
// (POST /api/v1/internal/egress/reserve) and is refused, with nothing sent, when that does not happen in time.
// A runner's proxy never reserves here: its own spool admits every request (decision_spool.go).

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

const (
	// ruleSourceReserveUnavailable marks the deny written for a must-record send the control plane did not keep a
	// record for in time. The send was never made.
	ruleSourceReserveUnavailable = "builtin:reserve-unavailable"

	// The causes a reservation names, in the order mustRecord tests them.
	reserveCauseApproval   = "approval"
	reserveCauseCredential = "credential"
	reserveCauseMutating   = "mutating"
	reserveCauseTunnel     = "tunnel"

	// reservePathBytes bounds the path a reservation carries, so its body stays well inside the 8 KiB the control
	// plane takes even when every byte is escaped. A longer path is cut: the record names the request, and the
	// decision row that follows keeps what the sink keeps.
	reservePathBytes = 900
	reserveHostBytes = 253
)

// reserver posts reservations to the control plane's reserve route.
type reserver struct {
	endpoint string
	token    *tokenSource
	client   *http.Client
	// timeout bounds one reservation; spoolAdmitTimeout unless a test shortens it.
	timeout time.Duration
}

func newReserver(controlPlaneURL string, token *tokenSource, client *http.Client) *reserver {
	return &reserver{
		endpoint: controlPlaneEndpoint(controlPlaneURL, "/api/v1/internal/egress/reserve"),
		token:    token,
		client:   client,
		timeout:  spoolAdmitTimeout,
	}
}

// reserveRefusal is a must-record send the control plane did not keep a record for: the error
// roundTripUpstream and openTunnel return, never sent. log is the deny row it wrote, so the answer can name the
// host as the other refusals do.
type reserveRefusal struct {
	cause string
	log   egress.DecisionLog
}

func (e *reserveRefusal) Error() string {
	return "wardyn: the control plane did not keep the audit record of a " + e.cause + " send"
}

// reserveBody is what the control plane's reserve route decodes.
type reserveBody struct {
	ID            uuid.UUID  `json:"id"`
	Host          string     `json:"host"`
	Port          int        `json:"port"`
	Method        string     `json:"method"`
	Path          string     `json:"path,omitempty"`
	Cause         string     `json:"cause"`
	ApprovalID    *uuid.UUID `json:"approval_id,omitempty"`
	GatewayCallID string     `json:"gateway_call_id,omitempty"`
}

// post sends b and reports whether the control plane kept it: a 2xx from the reserve route itself. It never follows a
// redirect, as tokenDoor does not: a 3xx is no record kept, and a redirect's target answering 2xx says nothing of
// one. Nothing is retried here; the agent retries on the answer's Retry-After.
func (rs *reserver) post(ctx context.Context, b reserveBody) error {
	body, err := json.Marshal(b)
	if err != nil {
		return err
	}
	body = maskDecisionBytes(body)
	ctx, cancel := context.WithTimeout(ctx, rs.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rs.endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+rs.token.Get())
	noRedirect := *rs.client
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := noRedirect.Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("reserve: status %d", resp.StatusCode)
	}
	return nil
}

// bareSendKey marks, in the context, a request its lane sent with no credential of the proxy's on it. Only the
// proxy sets it. Without it a send through roundTripUpstream counts as credentialed.
type bareSendKey struct{}

// withBareSend marks ctx's request as one that carries nothing the proxy added.
func withBareSend(ctx context.Context) context.Context {
	return context.WithValue(ctx, bareSendKey{}, true)
}

// approvalReleasedKey marks, in the context, a request an approval released: a request of a plain forward the
// approval admitted, or an inner request of a tunnel the approval opened. Its value is the approval, or nil
// when the lane does not hold the id. Only the proxy sets it.
type approvalReleasedKey struct{}

// withApprovalReleased marks ctx as released by approval id.
func withApprovalReleased(ctx context.Context, id *uuid.UUID) context.Context {
	return context.WithValue(ctx, approvalReleasedKey{}, id)
}

// plainApprovalUseKey carries, in the context of a plain forward an approval released, that forward's allow row: a
// reserve that refuses the send names the approval and gives a once grant back (refundOnceUse), as a failed dial does.
type plainApprovalUseKey struct{}

// approvalReleased reports whether ctx carries a release by an approval, and the approval when it is known.
func approvalReleased(ctx context.Context) (*uuid.UUID, bool) {
	v := ctx.Value(approvalReleasedKey{})
	if v == nil {
		return nil, false
	}
	id, _ := v.(*uuid.UUID)
	return id, true
}

// reservationKey carries a request's reservation holder, which the audit admission puts in the context of a
// request on a run that reserves. A lane's rows are built from the request it received, while the send is made
// on a request the lane built from it, so the holder is how the send's reservation reaches the rows.
type reservationKey struct{}

func withReservationHolder(ctx context.Context) context.Context {
	return context.WithValue(ctx, reservationKey{}, &egress.Reservation{})
}

// noteReservation records id as the latest reservation of the request ctx belongs to.
func noteReservation(ctx context.Context, id uuid.UUID) {
	reservationOf(ctx).Set(id)
}

// reservationOf is the holder of the request ctx belongs to, nil on a run that reserves nothing.
func reservationOf(ctx context.Context) *egress.Reservation {
	h, _ := ctx.Value(reservationKey{}).(*egress.Reservation)
	return h
}

// mustRecord says whether req is a send whose record must be kept before it goes, and why. The first of these that
// holds names the cause: an approval released it; the proxy put a credential on it (every send through
// roundTripUpstream counts as credentialed unless its lane marked it bare); its method is not GET, HEAD or
// OPTIONS. A send the proxy makes for itself is never must-record. An opaque tunnel is judged by openTunnel, which
// cannot see a method.
func (p *Proxy) mustRecord(req *http.Request) (cause string, ok bool) {
	ctx := req.Context()
	if ctx.Value(proxyOwnSend{}) != nil {
		return "", false
	}
	_, released := approvalReleased(ctx)
	switch {
	case released || isExactSend(req) || ctx.Value(hostCallAdmittedKey{}) != nil:
		return reserveCauseApproval, true
	case ctx.Value(bareSendKey{}) == nil:
		return reserveCauseCredential, true
	case !readOnlyMethod(req.Method):
		return reserveCauseMutating, true
	}
	return "", false
}

// readOnlyMethod is the methods a send may carry and stay unreserved when it carries no credential. A method token
// is case-sensitive, so only these exact spellings are read-only: a host may read "get" as another method.
func readOnlyMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	return false
}

// reserveSend has the control plane keep a record of req before it is sent, and returns the reservation's id. Any
// answer but a 2xx, a transport error and the timeout all return a *reserveRefusal.
func (p *Proxy) reserveSend(req *http.Request, cause string) (uuid.UUID, error) {
	host, port := splitHostPort(req.URL.Host, defaultPortForScheme(req.URL.Scheme))
	b := reserveBody{
		ID:            uuid.New(),
		Host:          clipUTF8(strings.ToLower(host), reserveHostBytes),
		Port:          port,
		Method:        clipUTF8(req.Method, 16),                          // as sent: the host reads the token's case
		Path:          clipUTF8(req.URL.EscapedPath(), reservePathBytes), // escaped: a decoded %3F would read as a query
		Cause:         cause,
		GatewayCallID: clipUTF8(req.Header.Get(gatewayCallIDHeader), 64),
	}
	b.ApprovalID, _ = approvalReleased(req.Context())
	return b.ID, p.reservePost(req.Context(), b)
}

// reservePost posts b and returns the *reserveRefusal a failure makes.
func (p *Proxy) reservePost(ctx context.Context, b reserveBody) error {
	if err := p.reserve.post(ctx, b); err != nil {
		slog.Warn("proxy could not have its must-record send reserved", "cause", b.Cause, "host", b.Host, "err", err)
		return &reserveRefusal{cause: b.Cause}
	}
	return nil
}

// clipUTF8 cuts s to at most n bytes without leaving a broken character.
func clipUTF8(s string, n int) string {
	return strings.ToValidUTF8(s[:min(len(s), n)], "")
}

// reserveOutbound is the seam in front of an upstream send: when req is must-record and the run reserves, it keeps
// a record at the control plane first. It returns nil to go on, with the reservation noted for the send's rows, or a
// *reserveRefusal after writing the deny row and closing req's body: a body can hold a slot (an exact request's) that is
// released only by closing it, and nothing else will close it once the send is not made.
func (p *Proxy) reserveOutbound(req *http.Request) error {
	if p.reserve == nil {
		return nil
	}
	cause, ok := p.mustRecord(req)
	if !ok {
		return nil
	}
	id, err := p.reserveSend(req, cause)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		host, port := splitHostPort(req.URL.Host, defaultPortForScheme(req.URL.Scheme))
		seen, _ := req.Context().Value(plainApprovalUseKey{}).(*egress.DecisionLog)
		return p.reserveRefused(p.reqOf(req, host, port), cause, seen, err)
	}
	noteReservation(req.Context(), id)
	return nil
}

// reserveRefused writes the one deny row of a send that was not made for want of a record and returns the
// refusal that carries it.
func (p *Proxy) reserveRefused(r egress.Request, cause string, seen *egress.DecisionLog, err error) error {
	ref, _ := err.(*reserveRefusal)
	if ref == nil {
		ref = &reserveRefusal{cause: cause}
	}
	ref.log = decisionLog(r, egress.Deny, ruleSourceReserveUnavailable)
	ref.log.Cause = "the control plane did not keep the audit record of a " + cause + " send in time, so it was not sent"
	if seen != nil {
		p.refundOnceUse(&ref.log, seen, r.Host) // before the answer, so the sandbox's retry finds the grant
	}
	if p.sink != nil {
		p.sink.emit(ref.log)
	}
	return ref
}

// reserveTunnel is reserveOutbound for an opaque tunnel about to dial: the CONNECT's own host and port, cause
// tunnel, or approval when an approval released it. Refused, it writes the deny row, hands back a once approval's
// use, and answers 503 with a retry hint; the caller then does not dial. It reports whether the tunnel may go on.
// A reservation made is noted on log, so the tunnel's allow row names it.
func (p *Proxy) reserveTunnel(w http.ResponseWriter, r *http.Request, host string, port int, log *egress.DecisionLog) bool {
	if p.reserve == nil || p.noNetwork {
		return true
	}
	b := reserveBody{ID: uuid.New(), Host: clipUTF8(strings.ToLower(host), reserveHostBytes), Port: port, Method: http.MethodConnect, Cause: reserveCauseTunnel}
	if log != nil && log.ApprovalID != nil {
		b.Cause, b.ApprovalID = reserveCauseApproval, log.ApprovalID
	}
	if err := p.reservePost(r.Context(), b); err != nil {
		req := p.reqOf(r, host, port)
		if log != nil {
			req = log.Request
		}
		ref := p.reserveRefused(req, b.Cause, log, err).(*reserveRefusal)
		p.writeReserveRefusal(w, shapePlain, host, ref)
		return false
	}
	if log != nil {
		if log.Request.Reserved == nil {
			log.Request.Reserved = &egress.Reservation{}
		}
		log.Request.Reserved.Set(b.ID)
	}
	return true
}

// writeReserveRefusal answers a must-record send that was not made: 503, with Retry-After and X-Should-Retry so an SDK
// tries again, and the same reason a full audit spool gives, in the route's error shape.
func (p *Proxy) writeReserveRefusal(w http.ResponseWriter, shape errShape, host string, ref *reserveRefusal) {
	const plain = "egress audit unavailable"
	sentence := "the control plane could not keep the audit record of this " + ref.cause + " request now, so it was not sent; retry"
	w.Header().Set("Retry-After", spoolRetryAfter)
	w.Header().Set("X-Should-Retry", "true")
	slog.Warn("proxy refused a must-record request its audit could not keep", "reason", reasonAuditUnavailable, "cause", ref.cause, "host", host)
	if shape == shapePlain {
		w.Header().Set(egressHeaderWardynReason, reasonAuditUnavailable)
		http.Error(w, plain+": "+sentence, http.StatusServiceUnavailable)
		return
	}
	writeProviderError(w, shape, http.StatusServiceUnavailable, reasonAuditUnavailable, "wardyn: "+reasonAuditUnavailable+": "+sentence, nil)
}

// answerReserveRefusal answers err when it is a reserve refusal, in the route's error shape. The deny row was
// written when it was made.
func (p *Proxy) answerReserveRefusal(w http.ResponseWriter, shape errShape, err error) bool {
	var rr *reserveRefusal
	if !errors.As(err, &rr) {
		return false
	}
	p.writeReserveRefusal(w, shape, rr.log.Request.Host, rr)
	return true
}

// extraHeadersApply reports whether applyExtraHeaders would set a configured header on a request to host: a header the
// operator configured for a gateway can carry its key, so the request is not bare.
func (p *Proxy) extraHeadersApply(host string, port int, tls bool) bool {
	return len(p.inject.llmHeadersFor(p.originHost(host))) > 0 && p.extraHeadersTarget(host, port, tls)
}
