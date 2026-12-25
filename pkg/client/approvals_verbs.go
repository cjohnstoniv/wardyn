// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The verbs beside Approve and Deny. A human_takeover request is answered with TakeOverApproval or
// DeclineTakeover, never Approve or Deny (409 takeover_not_decidable); any other kind answers these three
// takeover calls with 409 not_a_takeover_request.

// TakeoverResult is the answer to a take over or a hand back: the request, and where the person drives.
type TakeoverResult struct {
	types.ApprovalRequest
	// Surface is "desktop" or "terminal".
	Surface string `json:"surface"`
	// App is the UI app a desktop surface means; empty for the terminal.
	App string `json:"app,omitempty"`
}

// TakeOverApproval gives the caller control of the run a human_takeover request is on. On a request
// someone else holds, it replaces them. The caller must be allowed to enter the run.
func (c *Client) TakeOverApproval(ctx context.Context, id uuid.UUID) (TakeoverResult, error) {
	var out TakeoverResult
	err := c.do(ctx, http.MethodPost, "/api/v1/approvals/"+id.String()+"/take-over", nil, &out)
	return out, err
}

// HandBackApproval returns control to the agent. Only the person holding it may
// (409 takeover_not_holder).
func (c *Client) HandBackApproval(ctx context.Context, id uuid.UUID) (TakeoverResult, error) {
	var out TakeoverResult
	err := c.do(ctx, http.MethodPost, "/api/v1/approvals/"+id.String()+"/hand-back", nil, &out)
	return out, err
}

// DeclineTakeover says no to a human_takeover request: it ends DENIED and the agent carries on.
func (c *Client) DeclineTakeover(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	var out types.ApprovalRequest
	err := c.do(ctx, http.MethodPost, "/api/v1/approvals/"+id.String()+"/decline", nil, &out)
	return out, err
}

// CloseStaleApproval closes a request still pending under an earlier policy, without deciding it: it ends
// CANCELLED with reason policy_changed. reason is optional. One that matches the current policy again
// stays pending and answers 409 approval_policy_current. A human_takeover or credential_reauth request is
// refused with 409, as it is on approve and deny.
func (c *Client) CloseStaleApproval(ctx context.Context, id uuid.UUID, reason string) (types.ApprovalRequest, error) {
	var out types.ApprovalRequest
	err := c.do(ctx, http.MethodPost, "/api/v1/approvals/"+id.String()+"/close-stale", approvalDecisionRequest{Reason: reason}, &out)
	return out, err
}
