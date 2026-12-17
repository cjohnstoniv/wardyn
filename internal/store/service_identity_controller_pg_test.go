// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An identity controller's writes: a person's re-suspend takes a controller's suspension over, and every refusal
// writes nothing. Guarded by WARDYN_TEST_PG.
func TestPG_ServiceIdentityControllerWrites(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	ctx := context.Background()
	st := store.NewPG(pool)
	if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: "sub-s", Issuer: "https://issuer.test", Email: "s@corp.example"}, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, controller bool) types.ServiceIdentity {
		si, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: name, Sponsor: "sub-s", UserType: types.UserTypeStandard, CreatedBy: "seed", Controller: controller})
		if err != nil || si.Controller != controller {
			t.Fatalf("create %s = %+v, %v, want controller %v", name, si, err, controller)
		}
		return si
	}
	ctl, other, target := mk("ctl-bot", true), mk("ctl-other", true), mk("work-bot", false)
	const ctlPrincipal = "service:ctl-bot"
	asCtl := store.WithActingController(ctx, ctl.Name, ctl.SponsorSince)
	yes, no := true, false

	// A suspend by the controller records the controller as the suspender.
	got, err := st.UpdateServiceIdentity(asCtl, target.Name, store.ServiceIdentityChange{Suspended: &yes, By: ctlPrincipal, TargetNotController: true})
	if err != nil || got.After.SuspendedBy != ctlPrincipal || got.After.SuspendedAt == nil {
		t.Fatalf("controller suspend = %+v, %v, want suspended_by %s", got, err, ctlPrincipal)
	}
	suspendedAt := *got.After.SuspendedAt

	// A person's re-suspend takes it over and keeps the suspension time.
	got, err = st.UpdateServiceIdentity(ctx, target.Name, store.ServiceIdentityChange{Suspended: &yes, By: "person-sec"})
	if err != nil || got.After.SuspendedBy != "person-sec" || got.After.SuspendedAt == nil || !got.After.SuspendedAt.Equal(suspendedAt) {
		t.Fatalf("person re-suspend = %+v, %v, want suspended_by person-sec and the same suspended_at %v", got, err, suspendedAt)
	}
	// A controller's re-suspend of a person's suspension takes nothing over.
	got, err = st.UpdateServiceIdentity(asCtl, target.Name, store.ServiceIdentityChange{Suspended: &yes, By: ctlPrincipal, TargetNotController: true})
	if err != nil || got.After.SuspendedBy != "person-sec" {
		t.Fatalf("controller re-suspend = %+v, %v, want suspended_by to stay person-sec", got, err)
	}

	// The controller cannot resume a suspension it did not make, and nothing is written.
	_, err = st.UpdateServiceIdentity(asCtl, target.Name, store.ServiceIdentityChange{Suspended: &no, By: ctlPrincipal, TargetNotController: true, ResumeOnlyIfSuspendedBy: ctlPrincipal})
	if !errors.Is(err, store.ErrServiceSuspensionNotOwn) {
		t.Fatalf("resume of a person's suspension: %v, want ErrServiceSuspensionNotOwn", err)
	}
	if cur, _ := st.GetServiceIdentity(ctx, target.Name); cur.SuspendedAt == nil || cur.SuspendedBy != "person-sec" {
		t.Errorf("a refused resume changed the row: %+v", cur)
	}
	// A resume of an identity that is not suspended is not refused.
	if _, err = st.UpdateServiceIdentity(ctx, target.Name, store.ServiceIdentityChange{Suspended: &no, By: "person-sec"}); err != nil {
		t.Fatalf("person resume: %v", err)
	}
	if _, err = st.UpdateServiceIdentity(asCtl, target.Name, store.ServiceIdentityChange{Suspended: &no, By: ctlPrincipal, TargetNotController: true, ResumeOnlyIfSuspendedBy: ctlPrincipal}); err != nil {
		t.Fatalf("controller resume of an active identity: %v, want a no-op", err)
	}

	// An identity controller is never the target, and the refused change writes nothing beside the refusal.
	desc := "changed"
	_, err = st.UpdateServiceIdentity(asCtl, other.Name, store.ServiceIdentityChange{Description: &desc, Suspended: &yes, By: ctlPrincipal, TargetNotController: true})
	if !errors.Is(err, store.ErrServiceIdentityControlTarget) {
		t.Fatalf("suspend of a controller: %v, want ErrServiceIdentityControlTarget", err)
	}
	if cur, _ := st.GetServiceIdentity(ctx, other.Name); cur.SuspendedAt != nil || cur.Description != "" {
		t.Errorf("a refused target changed the row: %+v", cur)
	}

	// A controller that is suspended after its token was admitted writes nothing: its own row is read first.
	if _, err = st.UpdateServiceIdentity(ctx, ctl.Name, store.ServiceIdentityChange{Suspended: &yes, By: "person-sec"}); err != nil {
		t.Fatal(err)
	}
	_, err = st.UpdateServiceIdentity(asCtl, target.Name, store.ServiceIdentityChange{Suspended: &yes, By: ctlPrincipal, TargetNotController: true})
	if !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("update by a suspended controller: %v, want ErrIdentityDeactivated", err)
	}
	if _, err = st.RetireServiceIdentity(asCtl, target.Name, ctlPrincipal); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("retire by a suspended controller: %v, want ErrIdentityDeactivated", err)
	}
	if cur, _ := st.GetServiceIdentity(ctx, target.Name); cur.SuspendedAt != nil || cur.RetiredAt != nil {
		t.Errorf("a suspended controller's refused writes changed the target: %+v", cur)
	}
	// A controller whose admission predates its sponsorship is refused too, and a non-controller never acts as one.
	if _, err = st.UpdateServiceIdentity(ctx, ctl.Name, store.ServiceIdentityChange{Suspended: &no, By: "person-sec"}); err != nil {
		t.Fatal(err)
	}
	stale := store.WithActingController(ctx, ctl.Name, ctl.SponsorSince.Add(-time.Hour))
	if _, err = st.RetireServiceIdentity(stale, target.Name, ctlPrincipal); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("retire by a controller admitted under another sponsorship: %v, want ErrIdentityDeactivated", err)
	}
	notCtl := store.WithActingController(ctx, target.Name, target.SponsorSince)
	if _, err = st.RetireServiceIdentity(notCtl, other.Name, "service:work-bot"); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("retire by an identity that is no controller: %v, want ErrIdentityDeactivated", err)
	}
	if _, err = st.RetireServiceIdentity(asCtl, target.Name, ctlPrincipal); err != nil {
		t.Fatalf("retire by the controller: %v", err)
	}
}
