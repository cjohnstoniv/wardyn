// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

// windowStep is one scripted answer of the fake control plane's mint route.
type windowStep struct {
	status int
	body   string
}

// windowUpstream answers the mint route from a script (the last step repeats) and every approval poll
// APPROVED.
type windowUpstream struct {
	srv       *httptest.Server
	mu        sync.Mutex
	mintCalls int
	pollCalls int
}

func newWindowUpstream(t *testing.T, approvalID uuid.UUID, steps []windowStep) *windowUpstream {
	t.Helper()
	u := &windowUpstream{}
	u.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		defer u.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.HasPrefix(r.URL.Path, "/api/v1/internal/approvals/") {
			u.pollCalls++
			_, _ = io.WriteString(w, `{"id":"`+approvalID.String()+`","state":"APPROVED"}`)
			return
		}
		st := steps[min(u.mintCalls, len(steps)-1)]
		u.mintCalls++
		w.WriteHeader(st.status)
		_, _ = io.WriteString(w, st.body)
	}))
	t.Cleanup(u.srv.Close)
	return u
}

const (
	windowUnknown = `{"error":"the run's start is not confirmed yet","reason":"approval_policy_unknown"}`
	windowOK      = `{"token":"tok-1","username":"x-access-token","expires_at":"2099-01-01T00:00:00Z"}`
)

func (u *windowUpstream) counts() (mints, polls int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.mintCalls, u.pollCalls
}

func windowProxy(t *testing.T, up *windowUpstream) (*Proxy, uuid.UUID) {
	t.Helper()
	orig := gitApprovalPollInterval
	gitApprovalPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { gitApprovalPollInterval = orig })
	grantID := uuid.New()
	p, _ := newGitBrokerProxy(t, map[string]uuid.UUID{"octocat/hello-world": grantID}, upstreamAddr(up.srv))
	return p, grantID
}

// A first mint that meets the start window and then a 409 polls the one approval and succeeds.
func TestGitBrokerWindowThenApproval(t *testing.T) {
	aid := uuid.New()
	up := newWindowUpstream(t, aid, []windowStep{
		{503, windowUnknown}, {503, windowUnknown},
		{409, `{"approval_id":"` + aid.String() + `"}`},
		{200, windowOK},
	})
	p, grant := windowProxy(t, up)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tok, _, _, err := p.mintGitToken(ctx, grant)
	if err != nil || tok != "tok-1" {
		t.Fatalf("tok=%q err=%v, want tok-1 and no error", tok, err)
	}
	if m, pl := up.counts(); m != 4 || pl != 1 {
		t.Fatalf("mintCalls=%d pollCalls=%d, want 4 and 1", m, pl)
	}
}

// 503 approval_policy_unknown for good: the error comes at the budget, not at once.
func TestGitBrokerWindowUntilBudget(t *testing.T) {
	up := newWindowUpstream(t, uuid.New(), []windowStep{{503, windowUnknown}})
	p, grant := windowProxy(t, up)
	const budget = 300 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), budget)
	defer cancel()
	start := time.Now()
	_, _, _, err := p.mintGitToken(ctx, grant)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("err=%v, want the timeout error", err)
	}
	if el := time.Since(start); el < budget-50*time.Millisecond {
		t.Fatalf("returned after %s, want about the budget %s", el, budget)
	}
	if m, _ := up.counts(); m < 3 {
		t.Fatalf("mintCalls=%d, want repeated asks", m)
	}
}

// Any other 503 reason, a bare 503 and a 500 are errors at once, with no second ask.
func TestGitBrokerWindowOtherAnswersFailAtOnce(t *testing.T) {
	for name, st := range map[string]windowStep{
		"other reason": {503, `{"error":"x","reason":"approval_policy_changed"}`},
		"bare 503":     {503, `unavailable`},
		"500":          {500, `{"error":"boom"}`},
	} {
		t.Run(name, func(t *testing.T) {
			up := newWindowUpstream(t, uuid.New(), []windowStep{st, {200, windowOK}})
			p, grant := windowProxy(t, up)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, _, _, err := p.mintGitToken(ctx, grant)
			if err == nil || !strings.Contains(err.Error(), "mint status") {
				t.Fatalf("err=%v, want a mint status error", err)
			}
			if m, _ := up.counts(); m != 1 {
				t.Fatalf("mintCalls=%d, want 1", m)
			}
		})
	}
}

// After APPROVED the re-mint waits out the window too.
func TestGitBrokerWindowAfterApproval(t *testing.T) {
	aid := uuid.New()
	up := newWindowUpstream(t, aid, []windowStep{
		{409, `{"approval_id":"` + aid.String() + `"}`},
		{503, windowUnknown},
		{200, windowOK},
	})
	p, grant := windowProxy(t, up)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	tok, _, _, err := p.mintGitToken(ctx, grant)
	if err != nil || tok != "tok-1" {
		t.Fatalf("tok=%q err=%v, want tok-1", tok, err)
	}
	if m, _ := up.counts(); m != 3 {
		t.Fatalf("mintCalls=%d, want 3", m)
	}
}
