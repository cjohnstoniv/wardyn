// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/awssso"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// awsSignInChooseTTL is how long a session waits, untouched, for the person
// to choose an account and role. awsSignInTokensTTL is how long a pending
// record keeps a session AWS returned while the portal could not be read.
const (
	awsSignInChooseTTL = 10 * time.Minute
	awsSignInTokensTTL = 15 * time.Minute
)

// awsSignInPending is one person's server sign-in for one provider or AWS CLI
// row, stored in their own namespace (awsSignInPendingName) so any replica can
// finish it. It holds the device code and client registration until AWS
// returns the session, then the session too while the person chooses.
type awsSignInPending struct {
	SignInID              string        `json:"sign_in_id"`
	DeviceCode            string        `json:"device_code"`
	ClientID              string        `json:"client_id"`
	ClientSecret          string        `json:"client_secret"`
	RegistrationExpiresAt time.Time     `json:"registration_expires_at"`
	VerificationURL       string        `json:"verification_url"`
	UserCode              string        `json:"user_code"`
	ExpiresAt             time.Time     `json:"expires_at"`
	IntervalSeconds       int           `json:"interval_seconds"`
	StartedAt             time.Time     `json:"started_at"`
	Stamp                 loginRunStamp `json:"stamp"`
	// Set once AWS has returned the session. Accounts is set while the person
	// chooses (choosing), from ChooseSince.
	AccessToken    string             `json:"access_token,omitempty"`
	RefreshToken   string             `json:"refresh_token,omitempty"`
	TokenExpiresAt time.Time          `json:"token_expires_at,omitzero"`
	Accounts       []awsSignInAccount `json:"accounts,omitempty"`
	ChooseSince    time.Time          `json:"choose_since,omitzero"`
	// SpentSeenAt is when a poll first found the device code spent with no
	// session kept: another poll may have redeemed it and not kept it yet.
	SpentSeenAt time.Time `json:"spent_seen_at,omitzero"`
}

func (p awsSignInPending) choosing() bool { return len(p.Accounts) > 0 }

func (p awsSignInPending) chooseExpired(now time.Time) bool {
	return now.After(p.ChooseSince.Add(awsSignInChooseTTL))
}

// listed reports whether AWS listed role in account for this sign-in.
func (p awsSignInPending) listed(account, role string) bool {
	return slices.ContainsFunc(p.Accounts, func(a awsSignInAccount) bool {
		return a.AccountID == account && slices.Contains(a.Roles, role)
	})
}

// state is the state a record in hand answers with.
func (p awsSignInPending) state() string {
	if p.choosing() {
		return awsSignInChoose
	}
	return awsSignInWaiting
}

// reply is the answer for state: the link and code while waiting, the list
// while choosing.
func (p awsSignInPending) reply(state string) awsSignInReply {
	r := awsSignInReply{Flow: "server", SignInID: p.SignInID, State: state}
	switch state {
	case awsSignInWaiting:
		r.VerificationURL, r.UserCode, r.IntervalSeconds = p.VerificationURL, p.UserCode, p.IntervalSeconds
		r.ExpiresAt = awsSignInExpiresAt(p.ExpiresAt)
	case awsSignInChoose:
		r.Accounts = p.Accounts
	}
	return r
}

// awsSignInPendingName is where scope's pending sign-in is stored, beside
// the session it becomes.
func awsSignInPendingName(scope awsSSOScope) string {
	if scope.cli != "" {
		return cliSecretName(scope.cli, providerSSOPendingPart)
	}
	return providerSecretName(scope.provider, providerSSOPendingPart)
}

// readAWSSignInPending reads scope's pending sign-in from the owner's own
// namespace only (ownSecret): a namespaced Get falls back to the operator's row.
func (s *Server) readAWSSignInPending(ctx context.Context, scope awsSSOScope) (awsSignInPending, bool, error) {
	var rec awsSignInPending
	if !scope.namespaced() {
		return rec, false, nil
	}
	raw, ok, err := s.ownSecret(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), scope.owner, awsSignInPendingName(scope))
	if err != nil || !ok {
		return rec, false, err
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, false, fmt.Errorf("parse aws sign-in: %w", err)
	}
	return rec, true, nil
}

// putAWSSignInPending writes rec as scope's pending sign-in.
func (s *Server) putAWSSignInPending(ctx context.Context, scope awsSSOScope, rec awsSignInPending) error {
	if s.cfg.Secrets == nil || !scope.namespaced() {
		return errors.New("an aws sign-in has no namespace to be stored in")
	}
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	// The store's sweep deletes a record nothing finished: at the device
	// code's expiry while waiting, the choice's while choosing.
	at := rec.ExpiresAt
	switch {
	case rec.choosing():
		at = rec.ChooseSince.Add(awsSignInChooseTTL)
	case rec.AccessToken != "":
		at = s.cfg.Now().UTC().Add(awsSignInTokensTTL)
	}
	return s.putOwned(secretstore.WithExpiry(ctx, at), scope.owner, func(c context.Context) error {
		return s.cfg.Secrets.For(scope.owner).Put(c, awsSignInPendingName(scope), raw)
	})
}

// dropAWSSignInPending deletes scope's pending sign-in while it is still id's,
// and reports whether it did. The caller holds lockAWSSSOCapture.
func (s *Server) dropAWSSignInPending(ctx context.Context, scope awsSSOScope, id string) (bool, error) {
	cur, ok, err := s.readAWSSignInPending(ctx, scope)
	if err != nil || !ok || cur.SignInID != id {
		return false, err
	}
	err = s.cfg.Secrets.For(scope.owner).Delete(ctx, awsSignInPendingName(scope))
	if errors.Is(err, secretstore.ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// awsSignInStored reports whether scope's stored session is the one sign-in
// id stored. An uploaded session carries its login run and never matches.
func (s *Server) awsSignInStored(ctx context.Context, scope awsSSOScope, id string) (bool, error) {
	blob, found, err := s.readAWSSSOBlob(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), scope)
	if err != nil {
		return false, err
	}
	return found && blob.SourceRunID == "" && blob.SignInID == id, nil
}

// awsSignInStoredPair reports whether the session sign-in id stored is for account and role. A read that
// fails reports true: the store itself answered done, and only a pair read back can contradict it.
func (s *Server) awsSignInStoredPair(ctx context.Context, scope awsSSOScope, id, account, role string) bool {
	blob, found, err := s.readAWSSSOBlob(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), scope)
	if err != nil || !found || blob.SourceRunID != "" || blob.SignInID != id {
		return true
	}
	return blob.AccountID == account && blob.RoleName == role
}

// awsSignInDoneReply is done for sign-in id when scope's stored session is
// the one it stored: the account, role and renewal bound read back from it,
// with accountName when AWS listed it. ok=false: it stored none; err: the
// session could not be read.
func (s *Server) awsSignInDoneReply(ctx context.Context, scope awsSSOScope, id, accountName string) (awsSignInReply, bool, error) {
	if id == "" || !scope.namespaced() {
		return awsSignInReply{}, false, nil
	}
	blob, found, err := s.readAWSSSOBlob(secretstore.WithPurpose(ctx, secretstore.PurposeStatus), scope)
	if err != nil || !found || blob.SourceRunID != "" || blob.SignInID != id {
		return awsSignInReply{}, false, err
	}
	return awsSignInReply{Flow: "server", SignInID: id, State: awsSignInDone, AccountID: blob.AccountID, RoleName: blob.RoleName,
		AccountName: accountName, RenewsUntil: awsSignInExpiresAt(blob.lastUsable())}, true, nil
}

// replaceAWSSignInPending writes rec over scope's pending sign-in while it is
// still rec's. ok=false: a newer sign-in replaced it, and nothing was written.
func (s *Server) replaceAWSSignInPending(ctx context.Context, scope awsSSOScope, rec awsSignInPending) (bool, error) {
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, scope)
	if err != nil {
		return false, err
	}
	defer unlock()
	cur, ok, err := s.readAWSSignInPending(lctx, scope)
	if err != nil || !ok || cur.SignInID != rec.SignInID {
		return false, err
	}
	return true, s.putAWSSignInPending(lctx, scope, rec)
}

// findAWSSignIn is the caller's own sign-in id: this replica's copy, else the
// one stored in the caller's namespace for this door, read once. err is that
// read failing: the sign-in may still be stored.
func (s *Server) findAWSSignIn(ctx context.Context, scope awsSSOScope, id string) (awsSignInPending, bool, error) {
	if id == "" || !scope.namespaced() {
		return awsSignInPending{}, false, nil
	}
	if rec, ok := s.awsSignIns.get(scope, id); ok {
		return rec, true, nil
	}
	rec, ok, err := s.readAWSSignInPending(ctx, scope)
	if err != nil || !ok || rec.SignInID != id {
		return awsSignInPending{}, false, err
	}
	return rec, true, nil
}

// adoptAWSSignInChoice is this replica's copy rec, or the same sign-in's stored record cur when another replica has
// since listed the accounts to choose from: the newer list, and the time the person has to choose from it, win.
func (s *Server) adoptAWSSignInChoice(rec, cur awsSignInPending) awsSignInPending {
	if !cur.choosing() || !cur.ChooseSince.After(rec.ChooseSince) {
		return rec
	}
	s.awsSignIns.update(cur)
	return cur
}

// advanceAWSSignIn takes a claimed sign-in one step: AWS is asked at most
// once, outside any lock, and never for a session already returned.
func (s *Server) advanceAWSSignIn(w http.ResponseWriter, r *http.Request, t loginTarget, rec awsSignInPending, now time.Time) {
	ctx := r.Context()
	var st awsSignInStep
	switch {
	case rec.choosing() && rec.chooseExpired(now):
		st = s.endAWSSignIn(ctx, t.scope, rec, awsSignInExpired, reasonAWSSignInExpired)
	case rec.choosing():
		st = awsSignInStep{state: awsSignInChoose}
	case rec.AccessToken != "":
		st = s.settleAWSSignIn(ctx, t, &rec)
	case !now.Before(rec.ExpiresAt):
		st = s.endAWSSignIn(ctx, t.scope, rec, awsSignInExpired, reasonAWSSignInExpired)
	default:
		st = s.redeemAWSSignIn(ctx, t, &rec)
	}
	if st.status == 0 && st.state == awsSignInDone {
		// A session that cannot be read back still answers done, from the step itself.
		if reply, ok, _ := s.awsSignInDoneReply(ctx, t.scope, rec.SignInID, st.accountName); ok {
			writeJSON(w, http.StatusOK, reply)
			return
		}
	}
	st.write(w, rec)
}

// redeemAWSSignIn asks AWS once whether the device code was approved.
func (s *Server) redeemAWSSignIn(ctx context.Context, t loginTarget, rec *awsSignInPending) awsSignInStep {
	tok, err := s.awsSSOClient(rec.Stamp.SSORegion).Redeem(ctx,
		awssso.Registration{ClientID: rec.ClientID, ClientSecret: rec.ClientSecret}, rec.DeviceCode)
	if err != nil && awssso.KindOf(err) != awssso.KindPending && awssso.KindOf(err) != awssso.KindSlowDown {
		logAWSSignInError(ctx, "redeem", err)
	}
	switch awssso.KindOf(err) {
	case awssso.KindPending:
		return awsSignInStep{state: awsSignInWaiting}
	case awssso.KindSlowDown:
		rec.IntervalSeconds += 5
		s.awsSignIns.update(*rec)
		return awsSignInStep{state: awsSignInWaiting}
	case awssso.KindExpired:
		return s.endAWSSignIn(ctx, t.scope, *rec, awsSignInExpired, reasonAWSSignInExpired)
	case awssso.KindDenied:
		return s.endAWSSignIn(ctx, t.scope, *rec, awsSignInDenied, reasonAWSSignInDenied)
	case awssso.KindInvalidGrant:
		return s.awsSignInSpent(ctx, t, rec)
	case awssso.KindRefused:
		st := s.endAWSSignIn(ctx, t.scope, *rec, awsSignInFailed, reasonAWSSignInRefused)
		st.awsCode = awsSignInCode(err)
		return st
	}
	if err != nil {
		return unreachableStep(rec.IntervalSeconds, s.awsSignInHost(rec.Stamp.SSORegion, err))
	}
	// AWS will not return this session again: finish it even if the caller
	// goes away, and keep it before the portal is read, so another replica's
	// redeem of the spent code finds it (awsSignInSpent).
	ctx = context.WithoutCancel(ctx)
	rec.AccessToken, rec.RefreshToken = tok.AccessToken, tok.RefreshToken
	rec.TokenExpiresAt = s.cfg.Now().UTC().Add(tok.ExpiresIn)
	s.keepAWSSignInTokens(ctx, t, *rec)
	return s.settleAWSSignIn(ctx, t, rec)
}

// awsSignInSpent answers a device code AWS says is spent: another poll of the
// same sign-in redeemed it. Under the credential lock, so that poll's store
// has landed or not: done when it did; the list when it waits for a choice;
// waiting while that poll reads the portal with the session it kept, which
// this replica takes up too; waiting for one interval while that poll may
// not have kept it yet; else refused.
func (s *Server) awsSignInSpent(ctx context.Context, t loginTarget, rec *awsSignInPending) awsSignInStep {
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, t.scope)
	if err != nil {
		return busyStep()
	}
	defer unlock()
	if done, err := s.awsSignInStored(lctx, t.scope, rec.SignInID); err != nil {
		return storeErrorStep(ctx, "read aws sign-in session", err)
	} else if done {
		s.awsSignIns.drop(rec.SignInID)
		return awsSignInStep{state: awsSignInDone}
	}
	cur, ok, err := s.readAWSSignInPending(lctx, t.scope)
	switch {
	case err != nil:
		return storeErrorStep(ctx, "read aws sign-in", err)
	case !ok || cur.SignInID != rec.SignInID:
		s.awsSignIns.drop(rec.SignInID)
		return awsSignInStep{state: awsSignInNone}
	case cur.choosing():
		*rec = cur
		s.awsSignIns.update(cur)
		return awsSignInStep{state: awsSignInChoose}
	case cur.AccessToken != "":
		*rec = cur
		s.awsSignIns.update(cur)
		return awsSignInStep{state: awsSignInWaiting}
	}
	now := s.cfg.Now().UTC()
	if cur.SpentSeenAt.IsZero() || now.Sub(cur.SpentSeenAt) < time.Duration(max(cur.IntervalSeconds, 1))*time.Second {
		if cur.SpentSeenAt.IsZero() {
			cur.SpentSeenAt = now
			if err := s.putAWSSignInPending(lctx, t.scope, cur); err != nil {
				return storeErrorStep(ctx, "mark aws sign-in", err)
			}
		}
		*rec = cur
		s.awsSignIns.update(cur)
		return awsSignInStep{state: awsSignInWaiting}
	}
	if dropped, err := s.dropAWSSignInPending(lctx, t.scope, rec.SignInID); err != nil {
		return storeErrorStep(ctx, "end aws sign-in", err)
	} else if dropped {
		s.refuseAWSSignIn(ctx, t.scope, rec.SignInID, reasonAWSSignInRefused)
	}
	s.awsSignIns.drop(rec.SignInID)
	return failedStep(awsSignInFailed, reasonAWSSignInRefused)
}

// settleAWSSignIn decides the account and role of a returned session: the
// pin's, verified at the portal; the only pair there is; or the person's
// choice from the list, kept in the pending record.
func (s *Server) settleAWSSignIn(ctx context.Context, t loginTarget, rec *awsSignInPending) awsSignInStep {
	c := s.awsSSOClient(rec.Stamp.SSORegion)
	if pin := (awsSSOPin{AccountID: rec.Stamp.SSOAccountID, RoleName: rec.Stamp.SSORoleName}); pin.set() {
		roles, err := c.Roles(ctx, rec.AccessToken, pin.AccountID)
		if err != nil {
			logAWSSignInError(ctx, "roles", err)
		}
		switch {
		case awssso.KindOf(err) == awssso.KindUnreachable:
			s.keepAWSSignInTokens(ctx, t, *rec)
			return unreachableStep(rec.IntervalSeconds, s.awsSignInHost(rec.Stamp.SSORegion, err))
		case err != nil || !slices.Contains(roles, pin.RoleName):
			st := s.endAWSSignIn(ctx, t.scope, *rec, awsSignInFailed, reasonCaptureAccountRolePin)
			st.awsCode = awsSignInCode(err)
			return st
		}
		return s.storeAWSSignIn(ctx, t, *rec, pin.AccountID, pin.RoleName)
	}
	accounts, err := listAWSSignInAccounts(ctx, c, rec.AccessToken)
	if err != nil {
		logAWSSignInError(ctx, "list accounts", err)
	}
	switch {
	case awssso.KindOf(err) == awssso.KindUnreachable:
		s.keepAWSSignInTokens(ctx, t, *rec)
		return unreachableStep(rec.IntervalSeconds, s.awsSignInHost(rec.Stamp.SSORegion, err))
	case err != nil:
		st := s.endAWSSignIn(ctx, t.scope, *rec, awsSignInFailed, reasonAWSSignInRefused)
		st.awsCode = awsSignInCode(err)
		return st
	case len(accounts) == 0:
		return s.endAWSSignIn(ctx, t.scope, *rec, awsSignInFailed, reasonCaptureBlobShape)
	case len(accounts) == 1 && len(accounts[0].Roles) == 1:
		st := s.storeAWSSignIn(ctx, t, *rec, accounts[0].AccountID, accounts[0].Roles[0])
		st.accountName = accounts[0].AccountName
		return st
	}
	rec.Accounts, rec.ChooseSince = accounts, s.cfg.Now().UTC()
	s.awsSignIns.update(*rec)
	ok, err := s.replaceAWSSignInPending(ctx, t.scope, *rec)
	switch {
	case err != nil:
		return busyStep()
	case !ok:
		s.awsSignIns.drop(rec.SignInID)
		return awsSignInStep{state: awsSignInNone}
	}
	return awsSignInStep{state: awsSignInChoose}
}

// listAWSSignInAccounts lists every account the session reaches with the
// person's roles in it; an account that lists no role for them is left out.
func listAWSSignInAccounts(ctx context.Context, c *awssso.Client, token string) ([]awsSignInAccount, error) {
	accts, err := c.Accounts(ctx, token)
	if err != nil {
		return nil, err
	}
	listed, err := c.RolesByAccount(ctx, token, accts)
	if err != nil {
		return nil, err
	}
	out := make([]awsSignInAccount, 0, len(listed))
	for _, a := range listed {
		out = append(out, awsSignInAccount{AccountID: a.ID, AccountName: a.Name, Roles: a.Roles})
	}
	return out, nil
}

// storeAWSSignIn stores the session for account and role, bound and stored as
// an upload's is, and only while rec is still the person's pending sign-in:
// under the credential lock, the pending record re-read, the session stored,
// then the record deleted, the capture recorded and any held run's request
// answered, in the upload's order.
func (s *Server) storeAWSSignIn(ctx context.Context, t loginTarget, rec awsSignInPending, account, role string) awsSignInStep {
	blob := awsSSOBlob{
		AccessToken: rec.AccessToken, RefreshToken: rec.RefreshToken, ClientID: rec.ClientID, ClientSecret: rec.ClientSecret,
		StartURL: rec.Stamp.SSOStartURL, Region: rec.Stamp.SSORegion, AccountID: account, RoleName: role,
		ExpiresAt: rec.TokenExpiresAt, RegistrationExpiresAt: rec.RegistrationExpiresAt, CapturedAt: s.cfg.Now().UTC(),
		SignInID: rec.SignInID, SignInStartedAt: rec.StartedAt,
	}
	if msg, reason := s.bindSSOBlob(blob, rec.Stamp); msg != "" {
		return s.endAWSSignIn(ctx, t.scope, rec, awsSignInFailed, reason)
	}
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, t.scope)
	if err != nil {
		s.awsSignIns.update(rec)
		return busyStep()
	}
	// The resume of a run a resolved request held takes the run's lock, which
	// must follow the AWS owner lock's release (db.LockOrder).
	var resolved []uuid.UUID
	st, pending := s.awsSignInStillPending(lctx, t.scope, rec)
	if pending {
		var changed bool
		if t.scope.cli != "" {
			changed, err = s.storeCLISignIn(lctx, rec.Stamp, t.scope, blob)
		} else {
			changed, err = s.storeProviderSignIn(lctx, rec.Stamp, t.scope, blob)
		}
		st = s.finishAWSSignInStore(lctx, t.scope, rec, changed, err, &resolved)
	}
	unlock()
	s.approvalsClosed(ctx, resolved)
	return st
}

// awsSignInStillPending re-reads scope's pending record under the credential
// lock. pending=false: the answer is st, and nothing is stored.
func (s *Server) awsSignInStillPending(ctx context.Context, scope awsSSOScope, rec awsSignInPending) (awsSignInStep, bool) {
	cur, ok, err := s.readAWSSignInPending(ctx, scope)
	if err != nil {
		s.awsSignIns.update(rec)
		return storeErrorStep(ctx, "read aws sign-in", err), false
	}
	if ok && cur.SignInID == rec.SignInID {
		return awsSignInStep{}, true
	}
	s.awsSignIns.drop(rec.SignInID)
	// Gone because another replica stored this same sign-in: done.
	if done, err := s.awsSignInStored(ctx, scope, rec.SignInID); err != nil {
		return storeErrorStep(ctx, "read aws sign-in session", err), false
	} else if done {
		return awsSignInStep{state: awsSignInDone}, false
	}
	return awsSignInStep{state: awsSignInNone}, false
}

// finishAWSSignInStore answers a store attempt under the credential lock.
func (s *Server) finishAWSSignInStore(ctx context.Context, scope awsSSOScope, rec awsSignInPending, changed bool, err error, resolved *[]uuid.UUID) awsSignInStep {
	changedReason := reasonCaptureProviderChanged
	if scope.cli != "" {
		changedReason = reasonCLISignInCaptureChanged
	}
	switch {
	case changed:
		if dropped, _ := s.dropAWSSignInPending(ctx, scope, rec.SignInID); dropped {
			s.refuseAWSSignIn(ctx, scope, rec.SignInID, changedReason)
		}
		s.awsSignIns.drop(rec.SignInID)
		return failedStep(awsSignInFailed, changedReason)
	case db.LockRefused(err):
		_ = s.putAWSSignInPending(ctx, scope, rec)
		s.awsSignIns.update(rec)
		return busyStep()
	case err != nil:
		_ = s.putAWSSignInPending(ctx, scope, rec)
		s.awsSignIns.update(rec)
		return storeErrorStep(ctx, "store aws sign-in", err)
	}
	_, _ = s.dropAWSSignInPending(ctx, scope, rec.SignInID)
	s.awsSignIns.drop(rec.SignInID)
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", "harness.credential.capture", scope.ssoSecret(), "success",
		mustJSON(map[string]any{
			"provider": awsSSOProvider, "source": "server", "owner": scope.owner,
			"credential_source": awsSSOCredentialSourceLabel(scope), "model_provider": rec.Stamp.ModelProvider,
			"sign_in_id": rec.SignInID,
		})))
	if scope.cli != "" {
		s.auditCLIServerCapture(ctx, scope, "success", "")
	}
	*resolved = s.resolvePendingReauth(ctx, scope, scope.owner, rec.StartedAt, reauthRef{signInID: rec.SignInID})
	return awsSignInStep{state: awsSignInDone}
}

// endAWSSignIn ends a sign-in AWS or the binding refused: its pending record
// deleted, and a refuse row written by whichever poll deleted it.
func (s *Server) endAWSSignIn(ctx context.Context, scope awsSSOScope, rec awsSignInPending, state, reason string) awsSignInStep {
	lctx, unlock, err := s.lockAWSSSOCapture(ctx, scope)
	if err != nil {
		return busyStep()
	}
	dropped, err := s.dropAWSSignInPending(lctx, scope, rec.SignInID)
	unlock()
	if err != nil {
		return storeErrorStep(ctx, "end aws sign-in", err)
	}
	if dropped {
		s.refuseAWSSignIn(ctx, scope, rec.SignInID, reason)
	}
	s.awsSignIns.drop(rec.SignInID)
	return failedStep(state, reason)
}

// storeErrorStep is a store read or write that failed: 500, nothing changed.
func storeErrorStep(ctx context.Context, what string, err error) awsSignInStep {
	return awsSignInStep{status: http.StatusInternalServerError, reason: reasonStoreError, msg: loggedMsg(ctx, what, err)}
}

// logAWSSignInError logs which AWS call of a sign-in failed and AWS's error
// code, never the request or response.
func logAWSSignInError(ctx context.Context, step string, err error) {
	var e *awssso.Error
	if !errors.As(err, &e) {
		slog.WarnContext(ctx, "wardynd: an aws sign-in call failed", slog.String("step", step))
		return
	}
	slog.WarnContext(ctx, "wardynd: an aws sign-in call failed", slog.String("step", step), slog.String("op", e.Op),
		slog.String("code", e.Code), slog.Int("kind", int(e.Kind)))
}

// refuseAWSSignIn writes a server sign-in's harness.credential.refuse row
// (and an AWS CLI row's cli.signin.capture failure) and forgets the sign-in.
func (s *Server) refuseAWSSignIn(ctx context.Context, scope awsSSOScope, id, reason string) {
	s.awsSignIns.drop(id)
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", "harness.credential.refuse", scope.ssoSecret(), "failure",
		mustJSON(map[string]any{
			"reason": reason, "owner": scope.owner, "credential_source": awsSSOCredentialSourceLabel(scope), "sign_in_id": id,
		})))
	if scope.cli != "" {
		s.auditCLIServerCapture(ctx, scope, "failure", reason)
	}
}

// awsSignInMemo is this replica's copy of the server sign-ins it has served,
// keyed by sign_in_id: a poll inside the interval answers from it without
// asking AWS or reading the store. The zero value is ready to use.
type awsSignInMemo struct {
	mu   sync.Mutex
	byID map[string]*awsSignInLive
}

type awsSignInLive struct {
	rec      awsSignInPending
	key      string // whose door: the owner and pending name
	lastPoll time.Time
	polling  bool
}

func awsSignInKey(scope awsSSOScope) string {
	return scope.owner + "\x00" + awsSignInPendingName(scope)
}

// get is id's copy when it is scope's.
func (m *awsSignInMemo) get(scope awsSSOScope, id string) (awsSignInPending, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := m.byID[id]
	if e == nil || e.key != awsSignInKey(scope) {
		return awsSignInPending{}, false
	}
	return e.rec, true
}

// put keeps rec as scope's one sign-in, forgetting the one it replaced and
// any whose code and choice have both lapsed.
func (m *awsSignInMemo) put(scope awsSSOScope, rec awsSignInPending) {
	m.mu.Lock()
	defer m.mu.Unlock()
	key := awsSignInKey(scope)
	for id, e := range m.byID {
		if e.key == key {
			delete(m.byID, id)
		}
	}
	m.sweepLocked(rec.StartedAt)
	if m.byID == nil {
		m.byID = map[string]*awsSignInLive{}
	}
	m.byID[rec.SignInID] = &awsSignInLive{rec: rec, key: key}
}

// claim takes the right to ask AWS about rec now: refused while another poll
// of it is in flight or inside its interval, when the copy answers.
func (m *awsSignInMemo) claim(scope awsSSOScope, rec awsSignInPending, now time.Time) (awsSignInPending, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.sweepLocked(now)
	if m.byID == nil {
		m.byID = map[string]*awsSignInLive{}
	}
	e := m.byID[rec.SignInID]
	if e == nil || e.key != awsSignInKey(scope) {
		e = &awsSignInLive{rec: rec, key: awsSignInKey(scope)}
		m.byID[rec.SignInID] = e
	}
	interval := time.Duration(max(e.rec.IntervalSeconds, 1)) * time.Second
	if e.polling || (!e.lastPoll.IsZero() && now.Sub(e.lastPoll) < interval) {
		return e.rec, false
	}
	e.polling = true
	return e.rec, true
}

// sweepLocked forgets every copy no poll holds whose code, choice and kept
// session have all lapsed at now; the store's own copy stays authoritative.
func (m *awsSignInMemo) sweepLocked(now time.Time) {
	for id, e := range m.byID {
		r := e.rec
		if !e.polling && now.After(r.ExpiresAt) && now.After(r.ChooseSince.Add(awsSignInChooseTTL)) &&
			(r.AccessToken == "" || now.After(e.lastPoll.Add(awsSignInTokensTTL))) {
			delete(m.byID, id)
		}
	}
}

// release ends id's poll at now.
func (m *awsSignInMemo) release(id string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.byID[id]; e != nil {
		e.polling, e.lastPoll = false, now
	}
}

// update replaces the copy of rec's sign-in, if this replica holds one.
func (m *awsSignInMemo) update(rec awsSignInPending) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.byID[rec.SignInID]; e != nil {
		e.rec = rec
	}
}

func (m *awsSignInMemo) drop(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.byID, id)
}
