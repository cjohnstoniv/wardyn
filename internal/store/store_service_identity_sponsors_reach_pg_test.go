// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// What a co-sponsor reaches: the readers that ask "does this person sponsor the identity", the locked flows that act
// for one, and what erasure, the expiry notice and the PATCH and DELETE answers do about them. Guarded by
// WARDYN_TEST_PG.

func serviceNamesOf(list []types.ServiceIdentity) []string {
	out := []string{}
	for _, si := range list {
		out = append(out, si.Name)
	}
	return out
}

func TestPG_ListServiceIdentitiesBySponsorIncludesCoSponsored(t *testing.T) {
	f := newSponsorFix(t)
	f.identity(t, "other", f.b)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	for who, want := range map[string][]string{
		f.a:                                  {"svc"},
		p[0]:                                 {"svc"},
		f.b:                                  {"other"},
		"sub-nobody":                         {},
		"":                                   {"other", "svc"},
		types.ServicePrincipalPrefix + "svc": {},
	} {
		list, err := f.st.ListServiceIdentities(f.ctx, who, store.Page{})
		if err != nil || !sameNames(serviceNamesOf(list), want) {
			t.Errorf("list for %q = %v, %v, want %v", who, serviceNamesOf(list), err, want)
		}
	}
	list, err := f.st.ListServiceIdentities(f.ctx, p[0], store.Page{})
	if err != nil || len(list) != 1 || !sameNames(coSponsorNames(list[0]), p) {
		t.Errorf("the co-sponsored identity carries co-sponsors %v (%v), want %v", list, err, p)
	}
	// A hand-over ends the co-sponsors, so the person no longer reaches it.
	if err := f.sponsor(f.svc, f.b); err != nil {
		t.Fatal(err)
	}
	if list, err = f.st.ListServiceIdentities(f.ctx, p[0], store.Page{}); err != nil || len(list) != 0 {
		t.Errorf("list for a former co-sponsor after a hand-over = %v, %v, want none", serviceNamesOf(list), err)
	}
}

func TestPG_RunsPageBySponsorIncludesCoSponsoredServices(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p[0])
	run := newRun(types.RunRunning)
	run.CreatedBy = types.ServicePrincipalPrefix + f.svc
	run = persistRun(t, f.ctx, f.pool, run)
	reaches := func(who string) bool {
		t.Helper()
		runs, err := f.st.ListRunsPageByCreatorOrSponsor(f.ctx, who, store.Page{})
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range runs {
			if r.ID == run.ID {
				return true
			}
		}
		return false
	}
	for who, want := range map[string]bool{f.a: true, p[0]: true, p[1]: false, f.b: false} {
		if got := reaches(who); got != want {
			t.Errorf("run of the service reached by %q = %v, want %v", who, got, want)
		}
	}
	if _, err := f.remove(f.svc, p[0], ""); err != nil {
		t.Fatal(err)
	}
	if reaches(p[0]) {
		t.Error("a removed co-sponsor still reaches the service's runs")
	}
}

func TestPG_UnbindBlockedWhileCoSponsoring(t *testing.T) {
	f := newSponsorFix(t)
	person := "sub-unbind-" + uuid.NewString()[:8]
	row, err := f.st.UpsertLoginIdentity(f.ctx, store.LoginIdentity{Principal: person, Issuer: "https://issuer.test",
		TenantID: uuid.NewString(), ObjectID: uuid.NewString(), Email: person + "@corp.example"}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	f.mustAdd(t, f.svc, person)
	var inUse *store.PrincipalInUseError
	if err := f.st.UnbindIdentity(f.ctx, row.ID, person); !errors.As(err, &inUse) || inUse.Sponsored != 1 {
		t.Fatalf("unbind while co-sponsoring = %v, want a PrincipalInUseError with one sponsored identity", err)
	}
	if _, err := f.remove(f.svc, person, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.st.UnbindIdentity(f.ctx, row.ID, person); err != nil {
		t.Errorf("unbind after the removal = %v, want nil", err)
	}
}

// A run started by a current co-sponsor names that person in the rows a runner spools; a co-sponsor since removed, or
// no author, falls back to the sponsor.
func TestPG_RunnerRunIdentityNamesCurrentAuthor(t *testing.T) {
	for name, tc := range map[string]struct {
		author  func(co string) string
		removed bool
		want    func(co string) string
	}{
		"a current co-sponsor": {author: func(co string) string { return co }, want: func(co string) string { return co }},
		"a removed co-sponsor": {author: func(co string) string { return co }, removed: true, want: func(string) string { return "boss@example.com" }},
		"no author":            {author: func(string) string { return "" }, want: func(string) string { return "boss@example.com" }},
		"a stranger":           {author: func(string) string { return "sub-stranger" }, want: func(string) string { return "boss@example.com" }},
	} {
		t.Run(name, func(t *testing.T) {
			pool, st, rn, run, row := spoolPGFixture(t)
			ctx := context.Background()
			const co = "sub-co-author"
			for _, p := range []string{"boss@example.com", co} {
				if _, err := st.UpsertLoginIdentity(ctx, store.LoginIdentity{Principal: p, Issuer: "https://issuer.test", Email: p}, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := st.CreateServiceIdentity(ctx, types.ServiceIdentity{Name: "ci-bot", Sponsor: "boss@example.com", UserType: types.UserTypeStandard, CreatedBy: "admin"}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.AddServiceIdentitySponsorQ(ctx, pool, "ci-bot", co); err != nil {
				t.Fatal(err)
			}
			if tc.removed {
				if _, err := store.RemoveServiceIdentitySponsorQ(ctx, pool, "ci-bot", co, ""); err != nil {
					t.Fatal(err)
				}
			}
			// A service owns no runner: its local run reports through an organisation runner (runnerReportsOn).
			org, err := st.CreateRunner(ctx, newOrgRunner())
			if err != nil {
				t.Fatal(err)
			}
			if rn, err = st.ClaimOrgRunner(ctx, org.ID, org.KeyFingerprint, org.OrgURLSHA256, "admin", time.Now()); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.Exec(ctx, `UPDATE agent_runs SET created_by = 'service:ci-bot', human_author = $2, runner_id = $3 WHERE id = $1`, run.ID, tc.author(co), rn.ID); err != nil {
				t.Fatal(err)
			}
			if ok, err := st.IngestRunnerDecision(ctx, rn.ID, row, prepareSpoolTest); err != nil || !ok {
				t.Fatalf("ingest: %v %v", ok, err)
			}
			var got string
			if err := pool.QueryRow(ctx, `SELECT data->>'sponsor' FROM audit_events WHERE run_id = $1 AND data->>'spooled' = 'true' LIMIT 1`, run.ID).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if want := tc.want(co); got != want {
				t.Errorf("the spooled row's sponsor = %q, want %q", got, want)
			}
		})
	}
}

func TestPG_AttachTicketByCoSponsorRefusedAfterRemoval(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p[0])
	run := newRun(types.RunRunning)
	run.CreatedBy = types.ServicePrincipalPrefix + f.svc
	run = persistRun(t, f.ctx, f.pool, run)
	now := time.Now().UTC()
	mint := func(who string) error {
		return f.st.MintAttachTicket(f.ctx, uuid.NewString(), store.AttachTicket{RunID: run.ID, ActorType: types.ActorHuman,
			Principal: who, Role: "user", SponsorService: f.svc}, now, now.Add(time.Minute))
	}
	if err := mint(p[0]); err != nil {
		t.Fatalf("mint by a co-sponsor = %v, want it written", err)
	}
	if err := mint(f.a); err != nil {
		t.Fatalf("mint by the sponsor = %v, want it written", err)
	}
	if err := mint(p[1]); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Fatalf("mint by a stranger = %v, want ErrServiceIdentityInactive", err)
	}
	removal, err := f.remove(f.svc, p[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if removal.TicketsEnded != 1 {
		t.Errorf("the removal ended %d attach tickets, want 1", removal.TicketsEnded)
	}
	if err := mint(p[0]); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("mint by a removed co-sponsor = %v, want ErrServiceIdentityInactive", err)
	}
}

func TestPG_TrustConfirmAndDeleteByCoSponsor(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p[0])
	// A trust the sponsor has not confirmed: another person created and "confirmed" it before the call under test.
	other := func(name string) types.InboundTrust {
		return f.trust(t, name, f.svc, func(in *types.InboundTrust) { in.CreatedBy, in.ConfirmedBy = "admin", f.a })
	}
	confirm := func(id uuid.UUID, who string) error {
		_, err := f.st.ConfirmInboundTrust(f.ctx, store.InboundTrustConfirm{ID: id, Service: f.svc, Sponsor: who, At: time.Now(), Seq: f.seq(t)})
		return err
	}
	tr := other("reach-confirm")
	if err := confirm(tr.ID, p[0]); err != nil {
		t.Fatalf("confirm by a co-sponsor = %v, want it confirmed", err)
	}
	if got, err := f.st.GetInboundTrust(f.ctx, tr.ID); err != nil || got.ConfirmedBy != p[0] {
		t.Fatalf("trust after the confirm = %+v, %v, want it confirmed by %s", got, err, p[0])
	}
	if err := confirm(tr.ID, p[1]); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("confirm by a stranger = %v, want ErrNotFound", err)
	}
	// Delete by a co-sponsor, then by a removed one.
	if _, _, err := f.st.DeleteInboundTrust(f.ctx, store.InboundTrustDelete{ID: tr.ID, Service: f.svc, Sponsor: p[1]}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("delete by a stranger = %v, want ErrNotFound", err)
	}
	if _, _, err := f.st.DeleteInboundTrust(f.ctx, store.InboundTrustDelete{ID: tr.ID, Service: f.svc, Sponsor: p[0]}); err != nil {
		t.Fatalf("delete by a co-sponsor = %v, want it deleted", err)
	}
	f.wantTrustGone(t, tr.ID)
	kept := other("reach-delete")
	if _, err := f.remove(f.svc, p[0], ""); err != nil {
		t.Fatal(err)
	}
	if err := confirm(kept.ID, p[0]); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("confirm by a removed co-sponsor = %v, want ErrNotFound", err)
	}
	if _, _, err := f.st.DeleteInboundTrust(f.ctx, store.InboundTrustDelete{ID: kept.ID, Service: f.svc, Sponsor: p[0]}); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("delete by a removed co-sponsor = %v, want ErrNotFound", err)
	}
	if _, err := f.st.GetInboundTrust(f.ctx, kept.ID); err != nil {
		t.Errorf("the trust after the refused calls: %v", err)
	}
}

// The expiry notice names the sponsor the token was made under, not the identity's own sponsor.
func TestPG_ExpiryNoticeGoesToTokenSponsor(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	co, own := f.mint(t, f.svc, p[0]), f.mint(t, f.svc, f.a)
	// Date the sponsorships 60 and 50 days back and the mints 30 days back, so the tokens postdate both.
	for _, q := range []string{
		`UPDATE service_identities SET sponsor_since = now() - interval '60 days' WHERE name = 'svc'`,
		`UPDATE service_identity_sponsors SET since = now() - interval '50 days', granted_under = (SELECT sponsor_since FROM service_identities WHERE name = 'svc') WHERE service_name = 'svc'`,
		`UPDATE api_tokens SET created_at = now() - interval '30 days', expires_at = now() + interval '1 day' WHERE principal = 'service:svc'`,
		`UPDATE api_tokens t SET sponsor_since = cs.since FROM service_identity_sponsors cs WHERE cs.service_name = 'svc' AND cs.sponsor = t.sponsor`,
		`UPDATE api_tokens t SET sponsor_since = si.sponsor_since FROM service_identities si WHERE si.name = 'svc' AND si.sponsor = t.sponsor`,
	} {
		if _, err := f.pool.Exec(f.ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	if n, err := f.st.WarnExpiringServiceTokens(f.ctx, 14*24*time.Hour, 100, nil); err != nil || n != 2 {
		t.Fatalf("sweep warned %d tokens (%v), want 2", n, err)
	}
	for id, want := range map[uuid.UUID]string{co.ID: p[0], own.ID: f.a} {
		var got string
		if err := f.pool.QueryRow(f.ctx, `SELECT data->>'sponsor' FROM audit_events WHERE action = 'service_identity.token.expiring' AND target = $1`, id.String()).Scan(&got); err != nil || got != want {
			t.Errorf("token %s: the notice names %q (%v), want %q", id, got, err, want)
		}
	}
}

func TestPG_EraseClearsTokenSponsorAndStaleRows(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.identity(t, "gone", f.a)
	f.identity(t, "old", f.a)
	f.mustAdd(t, f.svc, p[0])
	f.mustAdd(t, "gone", p[0])
	tok := f.mint(t, f.svc, p[0])
	other := f.mint(t, f.svc, f.a)
	// svc is handed over, which ends its co-sponsors and revokes its tokens; "gone" is retired with its row kept; a
	// row of an earlier sponsorship sits on "old".
	if err := f.sponsor(f.svc, f.b); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.RetireServiceIdentity(f.ctx, "gone", "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO service_identity_sponsors (service_name, sponsor, since, granted_under)
		VALUES ('old', $1, now(), now() - interval '1 day')`, p[0]); err != nil {
		t.Fatal(err)
	}
	_, sponsored, err := f.st.EraseServiceIdentityAttributionOf(f.ctx, p[0])
	if err != nil || len(sponsored) != 0 {
		t.Fatalf("erase = %v, %v, want no identity still sponsored", sponsored, err)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM service_identity_sponsors WHERE sponsor = $1`, p[0]); n != 0 {
		t.Errorf("%d co-sponsor rows still name the erased person, want 0", n)
	}
	var sponsor string
	var since *time.Time
	var revoked bool
	if err := f.pool.QueryRow(f.ctx, `SELECT sponsor, sponsor_since, revoked_at IS NOT NULL FROM api_tokens WHERE id = $1`, tok.ID).Scan(&sponsor, &since, &revoked); err != nil {
		t.Fatal(err)
	}
	if sponsor != "" || since != nil || !revoked {
		t.Errorf("the erased person's token = sponsor %q since %v revoked %v, want no sponsor, no since and revoked", sponsor, since, revoked)
	}
	if err := f.pool.QueryRow(f.ctx, `SELECT sponsor FROM api_tokens WHERE id = $1`, other.ID).Scan(&sponsor); err != nil || sponsor != f.a {
		t.Errorf("another sponsor's token = %q (%v), want %q untouched", sponsor, err, f.a)
	}
}

func TestPG_EraseRefusedWhileCoSponsoring(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	tok := f.mint(t, f.svc, p[0])
	_, sponsored, err := f.st.EraseServiceIdentityAttributionOf(f.ctx, p[0])
	if err != nil || !sameNames(sponsored, []string{f.svc}) {
		t.Fatalf("erase = %v, %v, want %s still sponsored", sponsored, err, f.svc)
	}
	if n := f.rows(t, f.svc, p[0]); n != 1 {
		t.Errorf("the current co-sponsor row count = %d, want 1: erasure deleted a live row", n)
	}
	if exists, revoked := f.tokenRow(t, tok.ID); !exists || revoked {
		t.Errorf("the co-sponsor's token exists %v revoked %v after the refused erase, want it kept live", exists, revoked)
	}
	var sponsor string
	if err := f.pool.QueryRow(f.ctx, `SELECT sponsor FROM api_tokens WHERE id = $1`, tok.ID).Scan(&sponsor); err != nil || sponsor != p[0] {
		t.Errorf("the co-sponsor's token names %q (%v) after the refused erase, want %q", sponsor, err, p[0])
	}
}

// A refused erasure leaves a trust the co-sponsor confirmed naming them, so it never falls back to the sponsor's
// authority, and removing the co-sponsor afterwards still deletes it.
func TestPG_EraseRefusedKeepsCoSponsorTrust(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	tr := f.trust(t, "erase-kept", f.svc, func(in *types.InboundTrust) { in.CreatedBy, in.ConfirmedBy = "admin", f.a })
	if _, err := f.st.ConfirmInboundTrust(f.ctx, store.InboundTrustConfirm{ID: tr.ID, Service: f.svc, Sponsor: p[0], At: time.Now(), Seq: f.seq(t)}); err != nil {
		t.Fatal(err)
	}
	f.deactivate(t, p[0])
	_, sponsored, err := f.st.EraseServiceIdentityAttributionOf(f.ctx, p[0])
	if err != nil || !sameNames(sponsored, []string{f.svc}) {
		t.Fatalf("erase = %v, %v, want %s still sponsored", sponsored, err, f.svc)
	}
	got, err := f.st.GetInboundTrust(f.ctx, tr.ID)
	if err != nil || got.ConfirmedBy != p[0] {
		t.Fatalf("trust after the refused erase = %+v, %v, want it still confirmed by %s", got, err, p[0])
	}
	if who := f.get(t, f.svc).TrustSponsor(got.ConfirmedBy); who != p[0] {
		t.Errorf("the trust speaks for %q after the refused erase, want the co-sponsor %q, never the sponsor", who, p[0])
	}
	out, err := f.remove(f.svc, p[0], "")
	if err != nil {
		t.Fatal(err)
	}
	f.wantTrustGone(t, tr.ID)
	if out.TrustsRemoved != 1 {
		t.Errorf("the removal removed %d trusts, want 1", out.TrustsRemoved)
	}
}

func TestPG_UpdateAndRetireCarryCoSponsors(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p...)
	desc := "a new description"
	out, err := f.st.UpdateServiceIdentity(f.ctx, f.svc, store.ServiceIdentityChange{Description: &desc, By: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if !sameNames(coSponsorNames(out.Before), p) || !sameNames(coSponsorNames(out.After), p) {
		t.Errorf("a description change answers co-sponsors %v then %v, want %v both times", coSponsorNames(out.Before), coSponsorNames(out.After), p)
	}
	out, err = f.st.RetireServiceIdentity(f.ctx, f.svc, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if !sameNames(coSponsorNames(out.Before), p) || !sameNames(coSponsorNames(out.After), p) {
		t.Errorf("a retire answers co-sponsors %v then %v, want %v both times", coSponsorNames(out.Before), coSponsorNames(out.After), p)
	}
	// A hand-over answers the co-sponsors before it and none after.
	f.identity(t, "handed", f.a)
	f.mustAdd(t, "handed", p[0])
	out, err = f.st.UpdateServiceIdentity(f.ctx, "handed", store.ServiceIdentityChange{Sponsor: &f.b, By: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if !sameNames(coSponsorNames(out.Before), p[:1]) || len(out.After.CoSponsors) != 0 {
		t.Errorf("a hand-over answers co-sponsors %v then %v, want %v then none", coSponsorNames(out.Before), coSponsorNames(out.After), p[:1])
	}
}

func TestPG_ServiceSponsorStandingModes(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	time.Sleep(50 * time.Millisecond)
	asOf := time.Now().UTC()
	time.Sleep(50 * time.Millisecond)
	f.mustAdd(t, f.svc, p[0]) // since is after asOf
	cases := []struct {
		name           string
		who            string
		at             time.Time
		anchored, want bool
	}{
		{"the sponsor, anchored", f.a, asOf, true, true},
		{"the sponsor, identity", f.a, asOf, false, true},
		{"a co-sponsor since after asOf, anchored", p[0], asOf, true, false},
		{"a co-sponsor since after asOf, identity", p[0], asOf, false, true},
		{"a co-sponsor, anchored, asked now", p[0], time.Now().UTC().Add(time.Second), true, true},
		{"a stranger, identity", p[1], asOf, false, false},
		{"nobody, identity", "", asOf, false, false},
		{"the sponsor before the sponsorship began, identity", f.a, asOf.Add(-time.Hour), false, false},
	}
	for _, c := range cases {
		got, err := f.st.ServiceSponsorStanding(f.ctx, f.svc, c.who, c.at, c.anchored)
		if err != nil || got != c.want {
			t.Errorf("%s = %v, %v, want %v", c.name, got, err, c.want)
		}
	}
	if got, err := f.st.ServiceStillSponsored(f.ctx, f.svc, p[0], asOf); err != nil || got {
		t.Errorf("ServiceStillSponsored for a co-sponsor since after asOf = %v, %v, want false (anchored)", got, err)
	}
	// Removing the sponsor promotes the co-sponsor, whose primary_since is after asOf: a run from before the
	// promotion keeps its standing in identity mode, an anchored check refuses it, and the removed sponsor has none.
	if out, err := f.remove(f.svc, f.a, ""); err != nil || out.Promoted != p[0] {
		t.Fatalf("remove the sponsor = %+v, %v, want %s promoted", out, err, p[0])
	}
	for _, c := range []struct {
		name           string
		who            string
		anchored, want bool
	}{
		{"the promoted sponsor, identity", p[0], false, true},
		{"the promoted sponsor, anchored", p[0], true, false},
		{"the removed sponsor, identity", f.a, false, false},
	} {
		if got, err := f.st.ServiceSponsorStanding(f.ctx, f.svc, c.who, asOf, c.anchored); err != nil || got != c.want {
			t.Errorf("after the promotion, %s = %v, %v, want %v", c.name, got, err, c.want)
		}
	}
	yes := true
	if _, err := f.st.UpdateServiceIdentity(f.ctx, f.svc, store.ServiceIdentityChange{Suspended: &yes, By: "admin"}); err != nil {
		t.Fatal(err)
	}
	if got, err := f.st.ServiceSponsorStanding(f.ctx, f.svc, p[0], time.Now().UTC().Add(time.Second), false); err != nil || got {
		t.Errorf("standing on a suspended identity = %v, %v, want false", got, err)
	}
}
