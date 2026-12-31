// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The AWS sign-in wardynd runs itself (WARDYN_AWS_SIGNIN=server). wardynd asks
// AWS IAM Identity Center for a device code inside the person's own
// authenticated POST, the person approves it in their own browser, and AWS
// returns the session to wardynd when the person's next GET redeems it; it is
// stored where a sandbox sign-in's is. Only wardynd holds the device code and
// the client secret, so only wardynd can redeem it, into the namespace of the
// person who asked. It is a device-code sign-in, as the sandbox's is: whoever
// approves the code at AWS signs the session in, and nothing binds that to the
// person's Wardyn browser session.
package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/awssso"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// AWSSignInFlagDefault is WARDYN_AWS_SIGNIN's default: the sign-in runs in wardynd.
const AWSSignInFlagDefault = "server"

// ResolveAWSSignIn reads WARDYN_AWS_SIGNIN: server runs an AWS sign-in in
// wardynd, sandbox in a sign-in sandbox (trimmed, any case). Empty takes the
// default; any other value is an error naming both.
func ResolveAWSSignIn(raw string) (server bool, err error) {
	switch v := strings.ToLower(strings.TrimSpace(raw)); v {
	case "":
		return AWSSignInFlagDefault == "server", nil
	case "server", "sandbox":
		return v == "server", nil
	}
	return false, fmt.Errorf("WARDYN_AWS_SIGNIN=%s is not server or sandbox", strings.TrimSpace(raw))
}

// The server sign-in's states, on the wire.
const (
	awsSignInWaiting = "waiting"
	awsSignInChoose  = "choose"
	awsSignInDone    = "done"
	awsSignInExpired = "expired"
	awsSignInDenied  = "denied"
	awsSignInFailed  = "failed"
	awsSignInNone    = "none"
)

const (
	awsSignInRegionRefusal   = "The AWS region %q is not an AWS region — ask your admin to correct it before you sign in"
	awsSignInRefusedSentence = "AWS IAM Identity Center refused the sign-in for this access portal — ask your admin to check the access portal URL and region"
	awsSignInLinkSentence    = "AWS IAM Identity Center answered with a sign-in link Wardyn does not recognise, so it is not shown — start the sign-in again"
	awsSignInUnreachableMsg  = "Wardyn could not reach AWS IAM Identity Center just now — the sign-in is kept; try again in a moment"
	awsSignInChoiceBody      = `Body must be {"sign_in_id":"<the sign-in>","account_id":"<account>","role_name":"<role>"}`
	awsSignInNotChoosingMsg  = "This sign-in is not waiting for an account and role — check its state first"
	awsSignInNotListedMsg    = "AWS did not list that account and role for this sign-in — choose one from the list"
)

// awsSignInAccount is one account a session reaches, with the roles listed for
// the person in it.
type awsSignInAccount struct {
	AccountID   string   `json:"account_id"`
	AccountName string   `json:"account_name"`
	Roles       []string `json:"roles"`
}

// awsSignInReply is the server sign-in's answer to POST and GET. It never
// carries the device code, the client secret or a token.
type awsSignInReply struct {
	Flow            string             `json:"flow"`
	SignInID        string             `json:"sign_in_id,omitempty"`
	State           string             `json:"state"`
	VerificationURL string             `json:"verification_url,omitempty"`
	UserCode        string             `json:"user_code,omitempty"`
	ExpiresAt       *time.Time         `json:"expires_at,omitempty"`
	IntervalSeconds int                `json:"interval_seconds,omitempty"`
	Accounts        []awsSignInAccount `json:"accounts,omitempty"`
	Reason          string             `json:"reason,omitempty"`
	// AWSCode is AWS's error code on a failed sign-in: the code only, never
	// AWS's message.
	AWSCode string `json:"aws_code,omitempty"`
	// On done: the account and role the stored session is for, the account's
	// name when AWS listed it, and the last time the session can be used or
	// renewed (unset when that is unknown).
	AccountID   string     `json:"account_id,omitempty"`
	RoleName    string     `json:"role_name,omitempty"`
	AccountName string     `json:"account_name,omitempty"`
	RenewsUntil *time.Time `json:"renews_until,omitempty"`
}

// awsSignInChoice is POST …/sign-in/choice's body.
type awsSignInChoice struct {
	SignInID  string `json:"sign_in_id"`
	AccountID string `json:"account_id"`
	RoleName  string `json:"role_name"`
}

// A person may start awsSignInStartBurst server sign-ins at once, then one every
// awsSignInStartEverySecs seconds, per replica.
const (
	awsSignInStartEverySecs  = 12
	awsSignInStartRatePerSec = 1.0 / awsSignInStartEverySecs
	awsSignInStartBurst      = 5
	awsSignInStartCapMsg     = "You have started too many AWS sign-ins in a short time, so this one was not started; try again in a few seconds"
)

// awsSSOClient is the AWS client a sign-in for region uses: the renewal's
// transport and timeout, and the endpoint override when it is set.
func (s *Server) awsSSOClient(region string) *awssso.Client {
	return awssso.New(region, s.cfg.AWSSSOEndpointOverride, s.awsSSOTuning().Timeout)
}

// awsSignInLinkOK reports whether link is one the console may show: all of it
// an AWS sign-in link (signInURLRe), unless the test endpoint override is set.
func (s *Server) awsSignInLinkOK(link string) bool {
	if s.cfg.AWSSSOEndpointOverride != "" {
		return link != ""
	}
	loc := signInURLRe.FindStringIndex(signInASCIILower(link))
	return loc != nil && loc[0] == 0 && loc[1] == len(link)
}

// awsSignInStamp is the harness.login.start data of a server sign-in: the
// sandbox launch's stamp without its egress, and the flow.
func awsSignInStamp(t loginTarget) map[string]any {
	stamp := map[string]any{
		"provider": awsSSOProvider, "flow": "server",
		"sso_start_url":     t.startURL,
		"credential_source": awsSSOCredentialSourceLabel(t.scope),
		"owner":             t.scope.owner,
		"sso_account_id":    t.pin.AccountID,
		"sso_role_name":     t.pin.RoleName,
	}
	t.stampProvider(stamp)
	return stamp
}

// startAWSSignIn is the POST of a server sign-in: a device code from AWS, the
// person's pending record replaced by it, and the link and code answered.
func (s *Server) startAWSSignIn(w http.ResponseWriter, r *http.Request, t loginTarget) {
	if !awsSSORegionPattern.MatchString(t.region) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAWSSignInRefused, fmt.Sprintf(awsSignInRegionRefusal, t.region))
		return
	}
	if s.cfg.Secrets == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonModelProviderCredentialNoStore, mpcNoStore)
		return
	}
	// Each start registers a client at AWS and writes a record and an audit row: a person's starts are
	// bounded (per replica), as the sandbox door's launch lock and run cost bounded them.
	if !s.awsSignInStartLimiter.allow(t.scope.owner, s.cfg.Now()) {
		// signin_busy, the reason clients already retry on, with the cap's own sentence and refill time.
		awsSignInStep{status: http.StatusServiceUnavailable, reason: reasonCaptureSignInBusy, msg: awsSignInStartCapMsg,
			retryAfter: awsSignInStartEverySecs}.write(w, awsSignInPending{})
		return
	}
	ctx := r.Context()
	d, err := s.awsSSOClient(t.region).Start(ctx, t.startURL)
	if err != nil {
		logAWSSignInError(ctx, "start", err)
	}
	switch {
	case awssso.KindOf(err) == awssso.KindUnreachable:
		writeJSON(w, http.StatusServiceUnavailable, errorBody{Error: awsSignInUnreachableMsg, Reason: reasonAWSSignInUnreachable,
			Host: s.awsSignInHost(t.region, err)})
		return
	case err != nil:
		writeJSON(w, http.StatusUnprocessableEntity, errorBody{Error: awsSignInRefusedSentence, Reason: reasonAWSSignInRefused,
			Detail: awsSignInCode(err)})
		return
	}
	link := cmp.Or(d.VerificationURIComplete, d.VerificationURI)
	if !s.awsSignInLinkOK(link) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAWSSignInRefused, awsSignInLinkSentence)
		return
	}
	data := awsSignInStamp(t)
	var stamp loginRunStamp
	if err := json.Unmarshal(mustJSON(data), &stamp); err != nil {
		writeServerError(w, r, "stamp aws sign-in", err)
		return
	}
	now := s.cfg.Now().UTC()
	rec := awsSignInPending{
		SignInID: uuid.NewString(), DeviceCode: d.DeviceCode, ClientID: d.ClientID, ClientSecret: d.ClientSecret,
		RegistrationExpiresAt: d.ExpiresAt, VerificationURL: link, UserCode: d.UserCode,
		ExpiresAt: now.Add(d.ExpiresIn), IntervalSeconds: int(d.Interval / time.Second), StartedAt: now, Stamp: stamp,
	}
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, t.scope)
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonCaptureSignInBusy, signInBusyRefusal)
		return
	}
	err = s.putAWSSignInPending(lctx, t.scope, rec)
	unlock()
	if err != nil {
		writeServerError(w, r, "store aws sign-in", err)
		return
	}
	s.awsSignIns.put(t.scope, rec)
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", "harness.login.start", rec.SignInID, "success", mustJSON(data)))
	writeJSON(w, http.StatusOK, rec.reply(awsSignInWaiting))
}

// serveAWSSignInPoll is a server sign-in's GET ?sign_in=<id>: its state,
// advanced at most once per interval by asking AWS once.
func (s *Server) serveAWSSignInPoll(w http.ResponseWriter, r *http.Request, t loginTarget) {
	id := r.URL.Query().Get("sign_in")
	if !s.cfg.AWSSignInServer {
		s.dropAWSSignInOnSandbox(r.Context(), t.scope, id)
		writeJSON(w, http.StatusOK, awsSignInReply{Flow: "server", State: awsSignInNone})
		return
	}
	rec, ok, err := s.findAWSSignIn(r.Context(), t.scope, id)
	if err != nil {
		signInReadStep(r.Context(), err).write(w, rec)
		return
	}
	if !ok {
		s.answerAWSSignInGone(w, r, t.scope, id)
		return
	}
	now := s.cfg.Now().UTC()
	rec, claimed := s.awsSignIns.claim(t.scope, rec, now)
	if !claimed {
		writeJSON(w, http.StatusOK, rec.reply(rec.state()))
		return
	}
	defer s.awsSignIns.release(id, now)
	// This replica's copy may be one a POST on another replica has since replaced: the stored record is
	// asked before AWS is, so a replaced sign-in answers none and is never redeemed. (A POST landing between
	// this read and AWS's answer can still let the old code be redeemed; the store under the credential lock
	// then refuses it, so nothing is stored.)
	cur, ok, err := s.readAWSSignInPending(r.Context(), t.scope)
	switch {
	case err != nil:
		// AWS is not asked on this poll.
		signInReadStep(r.Context(), err).write(w, rec)
		return
	case !ok || cur.SignInID != id:
		s.awsSignIns.drop(id)
		s.answerAWSSignInGone(w, r, t.scope, id)
		return
	}
	s.advanceAWSSignIn(w, r, t, s.adoptAWSSignInChoice(rec, cur), now)
}

// signInReadStep answers a failed read of a stored sign-in or its session: a store blip is a 503, which the
// console and the CLI poll through.
func signInReadStep(ctx context.Context, err error) awsSignInStep {
	if errors.Is(err, secretstore.ErrUnavailable) {
		return busyStep()
	}
	return storeErrorStep(ctx, "read aws sign-in", err)
}

// answerAWSSignInGone answers sign-in id with no pending record: done again when it stored its session, else
// none. A session that cannot be read is neither, as none is final to the console.
func (s *Server) answerAWSSignInGone(w http.ResponseWriter, r *http.Request, scope awsSSOScope, id string) {
	reply, done, err := s.awsSignInDoneReply(r.Context(), scope, id, "")
	switch {
	case err != nil:
		signInReadStep(r.Context(), err).write(w, awsSignInPending{})
	case done:
		writeJSON(w, http.StatusOK, reply)
	default:
		writeJSON(w, http.StatusOK, awsSignInReply{Flow: "server", State: awsSignInNone})
	}
}

// dropAWSSignInOnSandbox ends the caller's pending server sign-in id once WARDYN_AWS_SIGNIN is sandbox:
// its record is dropped, and nothing is redeemed or stored for it.
func (s *Server) dropAWSSignInOnSandbox(ctx context.Context, scope awsSSOScope, id string) {
	if id == "" || !scope.namespaced() {
		return
	}
	if _, ok := s.awsSignIns.get(scope, id); ok {
		s.awsSignIns.drop(id)
	}
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, scope)
	if err != nil {
		return // the record expires on its own; no door redeems it on sandbox
	}
	defer unlock()
	if _, err := s.dropAWSSignInPending(lctx, scope, id); err != nil {
		slog.WarnContext(ctx, "wardynd: could not drop a pending AWS sign-in on sandbox; it expires on its own", slog.Any("err", err))
	}
}

// serveAWSSignInChoice is a server sign-in's POST …/sign-in/choice: the
// account and role the person chose from the list AWS returned, stored.
func (s *Server) serveAWSSignInChoice(w http.ResponseWriter, r *http.Request, t loginTarget) {
	var body awsSignInChoice
	if err := types.DecodeOneJSON(cappedBody(w, r, 4<<10), &body, false); err != nil || body.SignInID == "" {
		writeErrorReason(w, http.StatusBadRequest, reasonAWSSignInChoiceInvalid, awsSignInChoiceBody)
		return
	}
	if !s.cfg.AWSSignInServer {
		s.dropAWSSignInOnSandbox(r.Context(), t.scope, body.SignInID)
		writeErrorReason(w, http.StatusConflict, reasonAWSSignInNotChoosing, awsSignInNotChoosingMsg)
		return
	}
	rec, ok, err := s.findAWSSignIn(r.Context(), t.scope, body.SignInID)
	if err != nil {
		signInReadStep(r.Context(), err).write(w, rec)
		return
	}
	if !ok {
		writeJSON(w, http.StatusOK, awsSignInReply{Flow: "server", State: awsSignInNone})
		return
	}
	// The list the person chose from may have come from another replica.
	cur, stored, err := s.readAWSSignInPending(r.Context(), t.scope)
	switch {
	case err != nil:
		signInReadStep(r.Context(), err).write(w, rec)
		return
	case stored && cur.SignInID == rec.SignInID:
		rec = s.adoptAWSSignInChoice(rec, cur)
	}
	now := s.cfg.Now().UTC()
	if rec.choosing() && rec.chooseExpired(now) {
		s.endAWSSignIn(r.Context(), t.scope, rec, awsSignInExpired, reasonAWSSignInExpired)
		rec.Accounts = nil
	}
	if !rec.choosing() {
		writeErrorReason(w, http.StatusConflict, reasonAWSSignInNotChoosing, awsSignInNotChoosingMsg)
		return
	}
	if !rec.listed(body.AccountID, body.RoleName) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAWSSignInChoiceNotListed, awsSignInNotListedMsg)
		return
	}
	res := s.storeAWSSignIn(r.Context(), t, rec, body.AccountID, body.RoleName)
	switch {
	case res.state == awsSignInDone && !s.awsSignInStoredPair(r.Context(), t.scope, rec.SignInID, body.AccountID, body.RoleName):
		// A second choice racing the first finds the sign-in stored for the first's pair, not this one.
		writeErrorReason(w, http.StatusConflict, reasonAWSSignInNotChoosing, awsSignInNotChoosingMsg)
	case res.state == awsSignInDone:
		w.WriteHeader(http.StatusNoContent)
	case res.state == awsSignInNone:
		writeErrorReason(w, http.StatusConflict, reasonAWSSignInNotChoosing, awsSignInNotChoosingMsg)
	default:
		res.write(w, rec)
	}
}

// handleProviderSignInState is GET /api/v1/model-providers/{id}/sign-in.
func (s *Server) handleProviderSignInState(w http.ResponseWriter, r *http.Request) {
	if t, hl, ok := s.providerSignInTarget(w, r); ok && hl.regionalSSOEgress {
		s.serveAWSSignInPoll(w, r, t)
	} else if ok {
		writeJSON(w, http.StatusOK, awsSignInReply{Flow: "server", State: awsSignInNone})
	}
}

// handleProviderSignInChoice is POST /api/v1/model-providers/{id}/sign-in/choice.
func (s *Server) handleProviderSignInChoice(w http.ResponseWriter, r *http.Request) {
	if t, hl, ok := s.providerSignInTarget(w, r); ok && hl.regionalSSOEgress {
		s.serveAWSSignInChoice(w, r, t)
	} else if ok {
		writeErrorReason(w, http.StatusConflict, reasonAWSSignInNotChoosing, awsSignInNotChoosingMsg)
	}
}

// handleCLISignInState is GET /api/v1/components/{id}/sign-in.
func (s *Server) handleCLISignInState(w http.ResponseWriter, r *http.Request) {
	if t, ok := s.cliSignInTarget(w, r); ok {
		s.serveAWSSignInPoll(w, r, t)
	}
}

// handleCLISignInChoice is POST /api/v1/components/{id}/sign-in/choice.
func (s *Server) handleCLISignInChoice(w http.ResponseWriter, r *http.Request) {
	if t, ok := s.cliSignInTarget(w, r); ok {
		s.serveAWSSignInChoice(w, r, t)
	}
}

// awsSignInStep is where one step of a server sign-in ended: a state for the
// reply, or a refusal to answer with (status set).
type awsSignInStep struct {
	state      string
	reason     string
	status     int
	msg        string
	retryAfter int
	// awsCode is AWS's error code on a failed state; host the AWS host an
	// unreachable answer names; accountName the account's listed name on done.
	awsCode, host, accountName string
}

// write answers a step that is not a plain state: a refusal, or a terminal
// state with its reason.
func (st awsSignInStep) write(w http.ResponseWriter, rec awsSignInPending) {
	if st.status == 0 {
		reply := rec.reply(st.state)
		reply.Reason, reply.AWSCode = st.reason, st.awsCode
		writeJSON(w, http.StatusOK, reply)
		return
	}
	if st.retryAfter > 0 {
		w.Header().Set("Retry-After", fmt.Sprint(st.retryAfter))
	}
	writeJSON(w, st.status, errorBody{Error: st.msg, Reason: st.reason, Host: st.host})
}

// unreachableStep is AWS giving no usable answer: 503, retry at the interval,
// naming the host that did not answer.
func unreachableStep(interval int, host string) awsSignInStep {
	return awsSignInStep{status: http.StatusServiceUnavailable, reason: reasonAWSSignInUnreachable,
		msg: awsSignInUnreachableMsg, retryAfter: max(interval, 1), host: host}
}

// awsSignInCodeRe is the shape of an AWS error code a reply may carry: a
// short plain token, so nothing of AWS's message rides along.
// An AWS exception name, the "status NNN" the client gives an unnamed refusal,
// or the client's own "unusable response".
var awsSignInCodeRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9]{0,63}|status [0-9]{3}|unusable response)$`)

// awsSignInCode is err's AWS error code, or "" when it has none of that shape.
func awsSignInCode(err error) string {
	var e *awssso.Error
	if errors.As(err, &e) && awsSignInCodeRe.MatchString(e.Code) {
		return e.Code
	}
	return ""
}

// awsSignInHost is the AWS host the failed call of err dials: the access
// portal's for the account and role lists, else the OIDC service's; the
// endpoint override's host when that is set.
func (s *Server) awsSignInHost(region string, err error) string {
	if s.cfg.AWSSSOEndpointOverride != "" {
		if u, perr := url.Parse(s.cfg.AWSSSOEndpointOverride); perr == nil {
			return u.Host
		}
		return ""
	}
	var e *awssso.Error
	if errors.As(err, &e) && strings.HasPrefix(e.Op, "list-") {
		return "portal.sso." + region + ".amazonaws.com"
	}
	return "oidc." + region + ".amazonaws.com"
}

// busyStep is the credential lock not taken: 503, nothing changed.
func busyStep() awsSignInStep {
	return awsSignInStep{status: http.StatusServiceUnavailable, reason: reasonCaptureSignInBusy, msg: signInBusyRefusal, retryAfter: 5}
}

// failedStep is a terminal refusal: the record is gone and the reply says why.
func failedStep(state, reason string) awsSignInStep {
	return awsSignInStep{state: state, reason: reason}
}

// awsSignInExpiresAt is the pointer the reply carries for t.
func awsSignInExpiresAt(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// keepAWSSignInTokens writes a session AWS already returned into the pending
// record, so the next poll finishes it without redeeming the spent code again.
// This replica's copy keeps it even when the write fails.
func (s *Server) keepAWSSignInTokens(ctx context.Context, t loginTarget, rec awsSignInPending) {
	s.awsSignIns.update(rec)
	if _, err := s.replaceAWSSignInPending(ctx, t.scope, rec); err != nil {
		slog.WarnContext(ctx, "wardynd: an aws sign-in's session could not be kept; this replica's next poll finishes it", slog.Any("err", err))
	}
}
