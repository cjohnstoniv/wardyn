// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// grantListFailsStore answers every other call as the wrapped store does and
// fails the run's grant list the way a transient store outage does.
type grantListFailsStore struct{ store.Store }

func (grantListFailsStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return nil, errors.New("store: connection reset by peer")
}

// A grant list that did not answer is a transient 503, never a missing
// snapshot: the proxy keeps its last-good header across a 503 and drops it on
// a 403.
func TestResolveAWSSSOInjection_GrantListErrorIsStoreUnavailable(t *testing.T) {
	f := newReauthFixture(t, nil)
	f.putBlob(t, "alice@example.com", liveSSOBlob())
	f.srv.cfg.Store = grantListFailsStore{f.srv.cfg.Store}

	w := f.resolve(t)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"reason":"`+reasonSinkStoreUnavailable+`"`) {
		t.Fatalf("resolve = %d %s, want 503 %s", w.Code, w.Body.String(), reasonSinkStoreUnavailable)
	}
	if strings.Contains(w.Body.String(), reauthToken) {
		t.Errorf("a refused resolve carries the token: %s", w.Body.String())
	}
	if !f.audit.hasReason("secret.read", reasonSinkStoreUnavailable) {
		t.Error("no secret.read failure row naming store_unavailable")
	}
}

func TestResolveADOInjection_GrantListErrorIsStoreUnavailable(t *testing.T) {
	rf := newADOResolveFixture(t)
	rf.srv.cfg.Store = grantListFailsStore{rf.srv.cfg.Store}

	w := rf.resolve(t, rf.subject, "dev.azure.com")
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("resolve = %d %s, want 503", w.Code, w.Body.String())
	}
	if d := rf.failureReason(t); d["reason"] != reasonSinkStoreUnavailable {
		t.Errorf("reason = %v, want %s", d["reason"], reasonSinkStoreUnavailable)
	}
}
