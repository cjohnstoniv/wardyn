// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// svcPrefix is the prewrapped prefix these tests grant.
const svcPrefix = "registry.example.com/team/*"

// oldSponsorshipRefused reports that a registration admitted under the sponsorship `since` is refused: it names the old
// sponsor_since, so the grant, bound to the current one, does not hold.
func oldSponsorshipRefused(t *testing.T, e svcGovEnv, since time.Time) {
	t.Helper()
	now := time.Now().UTC()
	_, err := e.st.RegisterServicePrewrappedImage(context.Background(), store.ServicePrewrappedRegistration{
		ServicePrewrappedAuthority: store.ServicePrewrappedAuthority{Name: svcName, Since: since, Prefix: svcPrefix},
		MaxChecking:                4, Namespace: "checks",
		Audit: &types.AuditEvent{ID: uuid.New(), Time: now, ActorType: types.ActorService, Actor: svcPrin, Action: "base_image.write", Target: "x", Outcome: "success"},
		Entry: types.BaseImageEntry{ID: uuid.New(), Kind: types.BaseImageKindPrewrapped, Name: "x",
			Image: "registry.example.com/team/x@sha256:" + "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", CreatedAt: now, UpdatedAt: now,
			Check: &types.BaseImageCheck{Attempt: uuid.New()}},
	})
	if !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("a registration admitted under the old sponsorship = %v, want ErrServiceIdentityInactive", err)
	}
}

// TestPG_ServicePrewrapped_SponsorChangeKeepsNamedPrefix: a PATCH that moves the sponsor and names the prefix the
// identity already has grants it to the new sponsorship, held with a second person or applied by the admin token. A
// move that names none clears it.
func TestPG_ServicePrewrapped_SponsorChangeKeepsNamedPrefix(t *testing.T) {
	e := newSvcGovEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	if w := e.patch(t, e.sec, svcName, `{"prewrapped_prefix":"`+svcPrefix+`"}`); w.Code != http.StatusOK {
		t.Fatalf("grant: %d %s, want 200", w.Code, w.Body.String())
	}
	first := e.stored(t, svcName)
	if first.PrewrappedPrefix != svcPrefix {
		t.Fatalf("the prefix reads %q, want %q", first.PrewrappedPrefix, svcPrefix)
	}

	e.on(t)
	body := `{"sponsor":"` + svcSponsor2 + `","prewrapped_prefix":"` + svcPrefix + `"}`
	ch := e.held(t, e.patch(t, e.sec, svcName, body))
	if si := e.stored(t, svcName); si.Sponsor != svcSponsor || si.PrewrappedPrefix != svcPrefix {
		t.Fatalf("a held change applied before approval: %+v", si)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s, want 200", w.Code, w.Body.String())
	}
	moved := e.stored(t, svcName)
	if moved.Sponsor != svcSponsor2 || moved.PrewrappedPrefix != svcPrefix || !moved.SponsorSince.After(first.SponsorSince) {
		t.Fatalf("after approval %+v, want sponsor %q holding %q under a newer sponsorship", moved, svcSponsor2, svcPrefix)
	}
	oldSponsorshipRefused(t, e, first.SponsorSince)

	// The admin token applies the same PATCH directly, with the switch on.
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken,
		`{"sponsor":"`+svcSponsor+`","prewrapped_prefix":"`+svcPrefix+`"}`); w.Code != http.StatusOK {
		t.Fatalf("admin-token move: %d %s, want 200", w.Code, w.Body.String())
	}
	back := e.stored(t, svcName)
	if back.Sponsor != svcSponsor || back.PrewrappedPrefix != svcPrefix || !back.SponsorSince.After(moved.SponsorSince) {
		t.Fatalf("after the admin-token move %+v, want sponsor %q holding %q under a newer sponsorship", back, svcSponsor, svcPrefix)
	}
	oldSponsorshipRefused(t, e, moved.SponsorSince)

	// A move that names no prefix leaves the new sponsor with none.
	if w := do(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, adminToken, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusOK {
		t.Fatalf("admin-token move without a prefix: %d %s", w.Code, w.Body.String())
	}
	if si := e.stored(t, svcName); si.PrewrappedPrefix != "" {
		t.Errorf("a move that names no prefix leaves %q, want none", si.PrewrappedPrefix)
	}
}
