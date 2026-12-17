// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Co-sponsors of a service identity: the writes, what each removal ends, and the races the locks settle. Guarded by
// WARDYN_TEST_PG.

// sponsorFix is a migrated database with the service identity "svc" sponsored by f.a.
type sponsorFix struct {
	*inboundFix
	svc string
}

func newSponsorFix(t *testing.T) *sponsorFix {
	t.Helper()
	f := &sponsorFix{inboundFix: newInboundFix(t), svc: "svc"}
	f.identity(t, f.svc, f.a)
	return f
}

// people makes n bound people and returns their principals.
func (f *sponsorFix) people(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("sub-person-%d-%s", i, uuid.NewString()[:8])
		f.person(t, out[i])
	}
	return out
}

// tx runs fn in one read-committed transaction, which it commits when fn returns nil.
func (f *sponsorFix) tx(fn func(q store.Querier) error) error {
	tx, err := f.pool.BeginTx(f.ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(f.ctx) }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(f.ctx)
}

func (f *sponsorFix) add(svc, who string) (store.ServiceIdentityChanged, error) {
	var out store.ServiceIdentityChanged
	err := f.tx(func(q store.Querier) (err error) {
		out, err = store.AddServiceIdentitySponsorQ(f.ctx, q, svc, who)
		return err
	})
	return out, err
}

func (f *sponsorFix) remove(svc, who, reviewed string) (store.ServiceSponsorRemoval, error) {
	var out store.ServiceSponsorRemoval
	err := f.tx(func(q store.Querier) (err error) {
		out, err = store.RemoveServiceIdentitySponsorQ(f.ctx, q, svc, who, reviewed)
		return err
	})
	return out, err
}

func (f *sponsorFix) mustAdd(t *testing.T, svc string, who ...string) {
	t.Helper()
	for _, w := range who {
		if _, err := f.add(svc, w); err != nil {
			t.Fatalf("add %s: %v", w, err)
		}
	}
}

func (f *sponsorFix) get(t *testing.T, svc string) types.ServiceIdentity {
	t.Helper()
	si, err := f.st.GetServiceIdentity(f.ctx, svc)
	if err != nil {
		t.Fatal(err)
	}
	return si
}

// mint makes a token of svc as sponsor.
func (f *sponsorFix) mint(t *testing.T, svc, sponsor string) types.APIToken {
	t.Helper()
	tok, err := f.mintErr(svc, sponsor)
	if err != nil {
		t.Fatalf("mint as %s: %v", sponsor, err)
	}
	return tok
}

func (f *sponsorFix) mintErr(svc, sponsor string) (types.APIToken, error) {
	exp := time.Now().UTC().Add(time.Hour)
	return f.st.CreateServiceToken(f.ctx, svc, sponsor, 50, types.APIToken{
		ID: uuid.New(), Principal: types.ServicePrincipalPrefix + svc, Role: "user", UserType: types.UserTypeStandard,
		Name: "tok-" + sponsor, ExpiresAt: &exp,
	}, "wdn_"+uuid.NewString())
}

func (f *sponsorFix) revoked(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	exists, revoked := f.tokenRow(t, id)
	if !exists {
		t.Fatalf("token %s does not exist", id)
	}
	return revoked
}

func (f *sponsorFix) rows(t *testing.T, svc, sponsor string) int {
	t.Helper()
	return rowCount(t, f.pool, `SELECT count(*) FROM service_identity_sponsors WHERE service_name = $1 AND sponsor = $2`, svc, sponsor)
}

// plantStale writes a co-sponsor row of an earlier sponsorship, which no reader counts and the next write may delete.
func (f *sponsorFix) plantStale(t *testing.T, svc string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `INSERT INTO service_identity_sponsors (service_name, sponsor, since, granted_under)
		VALUES ($1, 'stale-person', now(), now() - interval '1 day')`, svc); err != nil {
		t.Fatal(err)
	}
}

func (f *sponsorFix) deactivate(t *testing.T, who string) {
	t.Helper()
	if _, err := f.pool.Exec(f.ctx, `UPDATE principal_identities SET deactivated_at = now() WHERE principal = $1`, who); err != nil {
		t.Fatal(err)
	}
}

func coSponsorNames(si types.ServiceIdentity) []string {
	out := []string{}
	for _, c := range si.CoSponsors {
		out = append(out, c.Sponsor)
	}
	return out
}

func sameNames(got, want []string) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestPG_ServiceSponsorAddAndList(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p[0])
	out, err := f.add(f.svc, p[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := coSponsorNames(out.After); !sameNames(got, p) || len(out.Before.CoSponsors) != 1 {
		t.Fatalf("add answered before %v and after %v, want one co-sponsor then %v", out.Before.CoSponsors, got, p)
	}
	if got := coSponsorNames(f.get(t, f.svc)); !sameNames(got, p) {
		t.Errorf("GetServiceIdentity co-sponsors = %v, want %v", got, p)
	}
	list, err := f.st.ListServiceIdentities(f.ctx, "", store.Page{})
	if err != nil || len(list) != 1 || !sameNames(coSponsorNames(list[0]), p) {
		t.Errorf("ListServiceIdentities = %+v, %v, want one identity with co-sponsors %v", list, err, p)
	}
	if got := f.get(t, f.svc); got.Sponsor != f.a || got.PrimarySince != nil {
		t.Errorf("the sponsor = %q (primary_since %v), want %q and none", got.Sponsor, got.PrimarySince, f.a)
	}
}

func TestPG_ServiceSponsorAddRefusesSponsorDuplicateLimitRetiredUnbound(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, types.MaxServiceCoSponsors+2)
	refuse := func(name, svc, who string, want error) {
		t.Helper()
		if _, err := f.add(svc, who); !errors.Is(err, want) {
			t.Errorf("%s: add = %v, want %v", name, err, want)
		}
		if n := f.rows(t, svc, "stale-person"); n != 1 {
			t.Errorf("%s: the planted stale row count = %d, want 1: a refused add wrote", name, n)
		}
	}
	f.plantStale(t, f.svc)
	refuse("the sponsor", f.svc, f.a, store.ErrServiceSponsorExists)
	refuse("unbound", f.svc, "sub-never-bound", store.ErrServiceSponsorInvalid)
	// Adding p[0] clears the stale row, so each later refusal plants its own.
	f.mustAdd(t, f.svc, p[0])
	f.plantStale(t, f.svc)
	refuse("a duplicate", f.svc, p[0], store.ErrServiceSponsorExists)

	f.identity(t, "full", f.a)
	f.mustAdd(t, "full", p[:types.MaxServiceCoSponsors]...)
	f.plantStale(t, "full")
	refuse("the limit", "full", p[types.MaxServiceCoSponsors], store.ErrServiceSponsorLimit)

	f.identity(t, "gone", f.a)
	if _, err := f.st.RetireServiceIdentity(f.ctx, "gone", "admin"); err != nil {
		t.Fatal(err)
	}
	f.plantStale(t, "gone")
	refuse("retired", "gone", p[1], store.ErrServiceIdentityInactive)
}

func TestPG_ServiceSponsorRemoveRevokesOnlyTheirTokens(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p...)
	own, theirs, other := f.mint(t, f.svc, f.a), f.mint(t, f.svc, p[0]), f.mint(t, f.svc, p[1])
	out, err := f.remove(f.svc, p[0], "")
	if err != nil {
		t.Fatal(err)
	}
	if out.TokensRevoked != 1 || out.Promoted != "" {
		t.Errorf("removal = %+v, want one token revoked and no promotion", out)
	}
	if !f.revoked(t, theirs.ID) || f.revoked(t, own.ID) || f.revoked(t, other.ID) {
		t.Errorf("revoked: removed person's %v, sponsor's %v, other co-sponsor's %v; want true, false, false",
			f.revoked(t, theirs.ID), f.revoked(t, own.ID), f.revoked(t, other.ID))
	}
	if got := coSponsorNames(out.After); !sameNames(got, p[1:]) || out.After.Sponsor != f.a {
		t.Errorf("after = sponsor %q co-sponsors %v, want %q and %v", out.After.Sponsor, got, f.a, p[1:])
	}
	for name, who := range map[string]string{"again": p[0], "a stranger": "sub-stranger"} {
		if _, err := f.remove(f.svc, who, ""); !errors.Is(err, store.ErrServiceSponsorNotFound) {
			t.Errorf("remove %s = %v, want ErrServiceSponsorNotFound", name, err)
		}
	}
}

func TestPG_ServiceSponsorRemovePrimaryPromotesLongestStanding(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	prefix := "registry.example.com/team"
	if _, err := f.st.UpdateServiceIdentity(f.ctx, f.svc, store.ServiceIdentityChange{PrewrappedPrefix: &prefix, By: "admin"}); err != nil {
		t.Fatal(err)
	}
	f.mustAdd(t, f.svc, p...)
	before := f.get(t, f.svc)
	f.on(t)
	// A token an earlier release made carries no sponsor and stands for the sponsor.
	legacy, own, promotedOwn, otherOwn := f.mint(t, f.svc, f.a), f.mint(t, f.svc, f.a), f.mint(t, f.svc, p[0]), f.mint(t, f.svc, p[1])
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_tokens SET sponsor = '', sponsor_since = NULL WHERE id = $1`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	byOther := f.trust(t, "by-other", f.svc, func(in *types.InboundTrust) { in.ConfirmedBy = p[1] })
	byPromoted := f.trust(t, "by-promoted", f.svc, func(in *types.InboundTrust) { in.ConfirmedBy = p[0] })
	byOutgoing := f.trust(t, "by-outgoing", f.svc, func(in *types.InboundTrust) { in.ConfirmedBy = f.a })
	byStranger := f.trust(t, "by-stranger", f.svc, nil)

	out, err := f.remove(f.svc, f.a, p[0])
	if err != nil {
		t.Fatal(err)
	}
	after := out.After
	if out.Promoted != p[0] || after.Sponsor != p[0] || !sameNames(coSponsorNames(after), p[1:]) {
		t.Fatalf("removal = promoted %q, sponsor %q, co-sponsors %v; want %q and %v", out.Promoted, after.Sponsor, coSponsorNames(after), p[0], p[1:])
	}
	if !after.SponsorSince.Equal(before.SponsorSince) || after.PrimarySince == nil || !after.PrimarySince.After(before.SponsorSince) {
		t.Errorf("sponsor_since %v then %v, primary_since %v: want sponsor_since unchanged and primary_since later", before.SponsorSince, after.SponsorSince, after.PrimarySince)
	}
	if after.PrewrappedPrefix != prefix {
		t.Errorf("prefix = %q, want %q kept", after.PrewrappedPrefix, prefix)
	}
	if !f.revoked(t, legacy.ID) || !f.revoked(t, own.ID) || f.revoked(t, promotedOwn.ID) || f.revoked(t, otherOwn.ID) {
		t.Errorf("revoked: legacy %v, outgoing's %v, promoted's %v, other's %v; want true, true, false, false",
			f.revoked(t, legacy.ID), f.revoked(t, own.ID), f.revoked(t, promotedOwn.ID), f.revoked(t, otherOwn.ID))
	}
	f.wantTrustGone(t, byOutgoing.ID)
	f.wantTrustGone(t, byStranger.ID)
	for _, kept := range []types.InboundTrust{byOther, byPromoted} {
		if _, err := f.st.GetInboundTrust(f.ctx, kept.ID); err != nil {
			t.Errorf("trust %s, confirmed by a remaining sponsor, was deleted: %v", kept.Name, err)
		}
	}
	if out.TrustsRemoved != 2 {
		t.Errorf("TrustsRemoved = %d, want 2", out.TrustsRemoved)
	}
	if f.rows(t, f.svc, p[0]) != 0 || f.rows(t, f.svc, p[1]) != 1 {
		t.Errorf("rows: promoted %d, other %d; want 0 and 1", f.rows(t, f.svc, p[0]), f.rows(t, f.svc, p[1]))
	}
}

func TestPG_ServiceSponsorPromotionSkipsUnboundCoSponsor(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p...)
	f.deactivate(t, p[0])
	out, err := f.remove(f.svc, f.a, "")
	if err != nil {
		t.Fatal(err)
	}
	if out.Promoted != p[1] || out.After.Sponsor != p[1] {
		t.Errorf("promoted %q, sponsor %q, want the second co-sponsor %q", out.Promoted, out.After.Sponsor, p[1])
	}
	if f.rows(t, f.svc, p[0]) != 1 || f.rows(t, f.svc, p[1]) != 0 {
		t.Errorf("rows: skipped %d, promoted %d; want 1 and 0", f.rows(t, f.svc, p[0]), f.rows(t, f.svc, p[1]))
	}
}

func TestPG_ServiceSponsorRemoveLastRefused(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	own := f.mint(t, f.svc, f.a)
	check := func(name string) {
		t.Helper()
		if _, err := f.remove(f.svc, f.a, ""); !errors.Is(err, store.ErrServiceSponsorLast) {
			t.Errorf("%s: remove the sponsor = %v, want ErrServiceSponsorLast", name, err)
		}
		if si := f.get(t, f.svc); si.Sponsor != f.a || f.revoked(t, own.ID) {
			t.Errorf("%s: sponsor %q, token revoked %v: a refused removal wrote", name, si.Sponsor, f.revoked(t, own.ID))
		}
	}
	check("no co-sponsor")
	f.mustAdd(t, f.svc, p...)
	f.deactivate(t, p[0])
	f.deactivate(t, p[1])
	check("every co-sponsor deactivated")
	if f.rows(t, f.svc, p[0]) != 1 || f.rows(t, f.svc, p[1]) != 1 {
		t.Error("a refused removal deleted a co-sponsor row")
	}
}

func TestPG_ServiceSponsorRemoveRefusesChangedPromotion(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	f.mustAdd(t, f.svc, p...)
	own := f.mint(t, f.svc, f.a)
	// The dry run an approver sees: it promotes p[0], and rolls back.
	errDry := errors.New("dry run")
	var dry store.ServiceSponsorRemoval
	err := f.tx(func(q store.Querier) (err error) {
		if dry, err = store.RemoveServiceIdentitySponsorQ(f.ctx, q, f.svc, f.a, ""); err != nil {
			return err
		}
		return errDry
	})
	if !errors.Is(err, errDry) || dry.After.Sponsor != p[0] {
		t.Fatalf("dry run = sponsor %q, %v; want %q promoted and rolled back", dry.After.Sponsor, err, p[0])
	}
	f.deactivate(t, p[0])
	if _, err := f.remove(f.svc, f.a, p[0]); !errors.Is(err, store.ErrServiceSponsorPromotionChanged) {
		t.Fatalf("remove reviewed as %q after they were deactivated = %v, want ErrServiceSponsorPromotionChanged", p[0], err)
	}
	if f.revoked(t, own.ID) || f.get(t, f.svc).Sponsor != f.a || f.rows(t, f.svc, p[0]) != 1 || f.rows(t, f.svc, p[1]) != 1 {
		t.Error("a stale removal revoked a token or changed a row")
	}
}

func TestPG_ServiceSponsorRemoveDeletesTheirTrusts(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	f.on(t)
	theirs := f.trust(t, "theirs", f.svc, func(in *types.InboundTrust) { in.ConfirmedBy = p[0] })
	mine := f.trust(t, "mine", f.svc, func(in *types.InboundTrust) { in.ConfirmedBy = f.a })
	si := f.get(t, f.svc)
	since, _ := si.SponsorshipOf(p[0])
	tok, err := f.exchangeAs(theirs, p[0], since)
	if err != nil {
		t.Fatal(err)
	}
	out, err := f.remove(f.svc, p[0], "")
	if err != nil {
		t.Fatal(err)
	}
	f.wantTrustGone(t, theirs.ID)
	if _, err := f.st.GetInboundTrust(f.ctx, mine.ID); err != nil {
		t.Errorf("the sponsor's trust was deleted: %v", err)
	}
	if !f.revoked(t, tok.ID) || out.TrustsRemoved != 1 || out.TokensRevoked != 1 {
		t.Errorf("exchanged token revoked %v, trusts removed %d, tokens revoked %d; want true, 1, 1", f.revoked(t, tok.ID), out.TrustsRemoved, out.TokensRevoked)
	}
}

// exchangeAs exchanges under trust as the authority sponsor, who has held a sponsorship since since.
func (f *sponsorFix) exchangeAs(trust types.InboundTrust, sponsor string, since time.Time) (types.APIToken, error) {
	exp := time.Now().UTC().Add(time.Duration(trust.TokenTTLSeconds) * time.Second)
	return f.st.CreateExchangedToken(f.ctx, trust, types.APIToken{
		ID: uuid.New(), Principal: types.ServicePrincipalPrefix + trust.ServiceIdentity, Role: "user", UserType: types.UserTypeStandard,
		Groups: []string{}, Name: "inbound:" + trust.Name, ExpiresAt: &exp, Kind: types.APITokenKindInbound,
		Sponsor: sponsor, SponsorSince: &since,
	}, "wdn_"+uuid.NewString(), nil)
}

func TestPG_HandOverEndsCoSponsors(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	tok := f.mint(t, f.svc, p[0])
	to := f.b
	out, err := f.st.UpdateServiceIdentity(f.ctx, f.svc, store.ServiceIdentityChange{Sponsor: &to, By: "admin"})
	if err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, f.svc); got.Sponsor != f.b || len(got.CoSponsors) != 0 || got.PrimarySince != nil {
		t.Errorf("after the hand-over: sponsor %q, co-sponsors %v, primary_since %v; want %q, none, none", got.Sponsor, got.CoSponsors, got.PrimarySince, f.b)
	}
	if f.rows(t, f.svc, p[0]) != 0 || !f.revoked(t, tok.ID) || out.TokensRevoked != 1 {
		t.Errorf("rows %d, co-sponsor's token revoked %v, tokens revoked %d; want 0, true, 1", f.rows(t, f.svc, p[0]), f.revoked(t, tok.ID), out.TokensRevoked)
	}
}

// An older server's hand-over moves sponsor_since and knows nothing of the table: the rows stop counting by themselves.
func TestPG_OlderHandOverEndsCoSponsors(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	if _, err := f.pool.Exec(f.ctx, `UPDATE service_identities SET sponsor = $2, sponsor_since = clock_timestamp() WHERE name = $1`, f.svc, f.b); err != nil {
		t.Fatal(err)
	}
	if got := f.get(t, f.svc); len(got.CoSponsors) != 0 {
		t.Errorf("co-sponsors after an older hand-over = %v, want none", got.CoSponsors)
	}
	if f.rows(t, f.svc, p[0]) != 1 {
		t.Error("the row was expected to remain, uncounted")
	}
	if _, err := f.mintErr(f.svc, p[0]); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("a mint by the old co-sponsor = %v, want ErrServiceIdentityInactive", err)
	}
}

// The SQL rule a token is accepted by and the Go rule agree, whichever sponsorship the token was made under.
func TestPG_ServiceTokenAcceptedMatchesGoRule(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 2)
	// The legacy token is made before the co-sponsors join, so a promotion cuts it by primary_since alone (its
	// revoked_at is not part of either rule).
	legacy := f.mint(t, f.svc, f.a)
	if _, err := f.pool.Exec(f.ctx, `UPDATE api_tokens SET sponsor = '', sponsor_since = NULL WHERE id = $1`, legacy.ID); err != nil {
		t.Fatal(err)
	}
	f.mustAdd(t, f.svc, p...)
	f.mint(t, f.svc, f.a)
	f.mint(t, f.svc, p[0])
	f.mint(t, f.svc, p[1])
	agree := func(phase string, wantAccepted int) {
		t.Helper()
		si := f.get(t, f.svc)
		toks, err := f.st.ListAPITokensByPrincipal(f.ctx, types.ServicePrincipalPrefix+f.svc)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := f.pool.Query(f.ctx, `SELECT t.id FROM api_tokens t JOIN service_identities si ON t.principal = 'service:' || si.name
			WHERE si.name = $1 AND `+db.ServiceTokenAcceptedSQL, f.svc)
		if err != nil {
			t.Fatal(err)
		}
		sql := map[uuid.UUID]bool{}
		for rows.Next() {
			var id uuid.UUID
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			sql[id] = true
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		goCount := 0
		for _, tok := range toks {
			who, since := si.TokenSponsorship(tok)
			want := si.Usable() && tok.CreatedAt.After(si.SponsorSince) && tok.CreatedAt.After(since) && si.HoldsSponsorship(who, since)
			if want {
				goCount++
			}
			if sql[tok.ID] != want {
				t.Errorf("%s: token of %q (recorded %q): SQL accepts %v, Go rule %v", phase, who, tok.Sponsor, sql[tok.ID], want)
			}
		}
		if goCount != wantAccepted {
			t.Errorf("%s: %d tokens accepted, want %d", phase, goCount, wantAccepted)
		}
	}
	agree("everyone sponsors", 4)
	if _, err := f.remove(f.svc, p[1], ""); err != nil {
		t.Fatal(err)
	}
	agree("a co-sponsor removed", 3)
	if _, err := f.remove(f.svc, f.a, ""); err != nil {
		t.Fatal(err)
	}
	agree("the sponsor removed and a co-sponsor promoted", 1)
	if _, err := f.pool.Exec(f.ctx, `UPDATE service_identities SET sponsor_since = clock_timestamp() WHERE name = $1`, f.svc); err != nil {
		t.Fatal(err)
	}
	agree("a sponsor change on an older server", 0)
}

// holdLock starts a transaction that holds name's row FOR UPDATE, as a removal does, and returns it with a function
// that waits until a statement matching like queues behind it. The hold is on a pool of its own: the test goes on
// using f.pool while the hold is open (WARDYN_TEST_POOL_GUARD).
func (f *sponsorFix) holdLock(t *testing.T, name string) (pgx.Tx, func(like string)) {
	t.Helper()
	holdPool, err := pgxpool.New(f.ctx, f.pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(holdPool.Close)
	tx, err := holdPool.Begin(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	if _, err := tx.Exec(f.ctx, `SELECT 1 FROM service_identities WHERE name = $1 FOR UPDATE`, name); err != nil {
		t.Fatal(err)
	}
	var pid int
	if err := tx.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return tx, func(like string) {
		t.Helper()
		waitFor(t, "a statement queued behind the identity row", func() bool {
			var queued bool
			if err := f.pool.QueryRow(f.ctx, `SELECT EXISTS (SELECT 1 FROM pg_stat_activity
				WHERE wait_event_type = 'Lock' AND $1 = ANY(pg_blocking_pids(pid)) AND query ILIKE $2)`, pid, like).Scan(&queued); err != nil {
				t.Fatal(err)
			}
			return queued
		})
	}
}

// removeIn removes who as a sponsor inside tx and commits it.
func (f *sponsorFix) removeIn(t *testing.T, tx pgx.Tx, svc, who string) {
	t.Helper()
	if _, err := store.RemoveServiceIdentitySponsorQ(f.ctx, tx, svc, who, ""); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(f.ctx); err != nil {
		t.Fatal(err)
	}
}

func TestPG_IdentityGuardRefusesRemovedSponsor(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	si := f.get(t, f.svc)
	since, _ := si.SponsorshipOf(p[0])
	tx, queued := f.holdLock(t, f.svc)
	done := make(chan error, 1)
	go func() {
		g := store.IdentityGuard{Principal: types.ServicePrincipalPrefix + f.svc, Epoch: -1, ServiceSince: si.SponsorSince,
			ServiceSponsor: p[0], ServiceSponsorSince: since}
		_, err := f.st.CreateAPIToken(store.WithIdentityGuard(f.ctx, g), types.APIToken{ID: uuid.New(), Principal: g.Principal, Role: "user",
			UserType: types.UserTypeStandard, Name: "guarded"}, "wdn_"+uuid.NewString())
		done <- err
	}()
	queued("%service_identities%FOR SHARE%")
	f.removeIn(t, tx, f.svc, p[0])
	if err := <-done; !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("a guarded write queued behind the removal = %v, want ErrIdentityDeactivated", err)
	}
}

func TestPG_CreateServiceTokenRacesRemoval(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	tx, queued := f.holdLock(t, f.svc)
	done := make(chan error, 1)
	go func() {
		_, err := f.mintErr(f.svc, p[0])
		done <- err
	}()
	queued("%service_identities%FOR UPDATE%")
	f.removeIn(t, tx, f.svc, p[0])
	if err := <-done; !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Fatalf("a mint queued behind the removal = %v, want ErrServiceIdentityInactive", err)
	}
	if n := rowCount(t, f.pool, `SELECT count(*) FROM api_tokens WHERE principal = $1 AND sponsor = $2 AND revoked_at IS NULL`,
		types.ServicePrincipalPrefix+f.svc, p[0]); n != 0 {
		t.Errorf("%d unrevoked tokens of the removed person exist", n)
	}
}

func TestPG_CreateServiceTokenByCoSponsorRecordsSponsorship(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	si := f.get(t, f.svc)
	co := f.mint(t, f.svc, p[0])
	if since, _ := si.SponsorshipOf(p[0]); co.Sponsor != p[0] || co.SponsorSince == nil || !co.SponsorSince.Equal(since) {
		t.Errorf("a co-sponsor's token records %q since %v, want %q since %v", co.Sponsor, co.SponsorSince, p[0], since)
	}
	prim := f.mint(t, f.svc, f.a)
	if prim.Sponsor != f.a || prim.SponsorSince == nil || !prim.SponsorSince.Equal(si.SponsorSince) {
		t.Errorf("the sponsor's token records %q since %v, want %q since %v", prim.Sponsor, prim.SponsorSince, f.a, si.SponsorSince)
	}
	if _, err := f.mintErr(f.svc, f.b); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("a mint by a non-sponsor = %v, want ErrServiceIdentityInactive", err)
	}
}

func TestPG_CreateExchangedTokenRecordsAuthority(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	f.on(t)
	trust := f.trust(t, "authority", f.svc, nil)
	si := f.get(t, f.svc)
	since, _ := si.SponsorshipOf(p[0])
	co, err := f.exchangeAs(trust, p[0], since)
	if err != nil || co.Sponsor != p[0] || co.SponsorSince == nil || !co.SponsorSince.Equal(since) {
		t.Errorf("exchange as a co-sponsor = %+v, %v; want sponsor %q since %v", co, err, p[0], since)
	}
	legacy, err := exchange(t, f.st, trust)
	primarySince, _ := si.SponsorshipOf(si.Sponsor)
	if err != nil || legacy.Sponsor != f.a || legacy.SponsorSince == nil || !legacy.SponsorSince.Equal(primarySince) {
		t.Errorf("exchange with no sponsor named = %+v, %v; want the sponsor %q since %v", legacy, err, f.a, primarySince)
	}
	if _, err := f.exchangeAs(trust, p[0], since.Add(-time.Hour)); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("exchange under a sponsorship that was never held = %v, want ErrServiceIdentityInactive", err)
	}
	if _, err := f.exchangeAs(trust, f.b, since); !errors.Is(err, store.ErrServiceIdentityInactive) {
		t.Errorf("exchange as a non-sponsor = %v, want ErrServiceIdentityInactive", err)
	}
}

func TestPG_ActingControllerRefusedAfterItsSponsorRemoved(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	if _, err := f.st.CreateServiceIdentity(f.ctx, types.ServiceIdentity{Name: "ctl", Sponsor: f.a, UserType: types.UserTypeStandard, CreatedBy: "seed", Controller: true}); err != nil {
		t.Fatal(err)
	}
	f.mustAdd(t, "ctl", p[0])
	ctl := f.get(t, "ctl")
	since, _ := ctl.SponsorshipOf(p[0])
	ctx := store.WithActingControllerSponsorship(store.WithActingController(f.ctx, "ctl", ctl.SponsorSince), p[0], since)
	desc := "changed by the controller"
	change := store.ServiceIdentityChange{Description: &desc, By: types.ServicePrincipalPrefix + "ctl", TargetNotController: true}
	if _, err := f.st.UpdateServiceIdentity(ctx, f.svc, change); err != nil {
		t.Fatalf("a controller admitted by a current co-sponsor was refused: %v", err)
	}
	if _, err := f.remove("ctl", p[0], ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.UpdateServiceIdentity(ctx, f.svc, change); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Errorf("a controller admitted by a removed co-sponsor = %v, want ErrIdentityDeactivated", err)
	}
}

// A write a co-sponsor asked for on the identity's own authority holds to the co-sponsor's sponsorship too: once
// only they are removed, the guarded write is refused though the sponsor it speaks for still holds theirs.
func TestPG_IdentityGuardRefusesRemovedRequester(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	si := f.get(t, f.svc)
	sponsorSince, _ := si.SponsorshipOf(si.Sponsor)
	asked, _ := si.SponsorshipOf(p[0])
	g := store.IdentityGuard{Principal: types.ServicePrincipalPrefix + f.svc, Epoch: -1, ServiceSince: si.SponsorSince,
		ServiceSponsor: si.Sponsor, ServiceSponsorSince: sponsorSince, ServiceRequester: p[0], ServiceRequesterSince: asked}
	mint := func() error {
		_, err := f.st.CreateAPIToken(store.WithIdentityGuard(f.ctx, g), types.APIToken{ID: uuid.New(), Principal: g.Principal, Role: "user",
			UserType: types.UserTypeStandard, Name: "guarded-" + uuid.NewString()[:8]}, "wdn_"+uuid.NewString())
		return err
	}
	if err := mint(); err != nil {
		t.Fatalf("a guarded write while both hold their sponsorship = %v, want it written", err)
	}
	if _, err := f.remove(f.svc, p[0], ""); err != nil {
		t.Fatal(err)
	}
	if err := mint(); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("a guarded write after only the requester was removed = %v, want ErrIdentityDeactivated", err)
	}
}

// A restart a co-sponsor asks for is refused once they no longer hold their sponsorship, and leaves the workload as
// it was; while they hold it, or with no requester, it restarts.
func TestPG_RestartWorkloadHoldsToTheRequesterSponsorship(t *testing.T) {
	f := newSponsorFix(t)
	p := f.people(t, 1)
	f.mustAdd(t, f.svc, p[0])
	asked, _ := f.get(t, f.svc).SponsorshipOf(p[0])
	by := store.ServiceRequester{Service: f.svc, Person: p[0], Since: asked}
	w := mustPutWorkload(t, f.st, workloadPut(types.ServicePrincipalPrefix+f.svc, "svc-wl", "d1"))
	launched := func() {
		t.Helper()
		run := persistRun(t, f.ctx, f.pool, newRun(types.RunRunning)).ID
		if _, err := f.st.SetWorkloadRun(f.ctx, w.ID, mustClaim(t, f.st, w.ID), w.Generation, run); err != nil {
			t.Fatal(err)
		}
	}
	launched()
	if r, err := f.st.RestartWorkload(f.ctx, w.ID, by); err != nil || r.CurrentGeneration != 0 {
		t.Fatalf("restart by a holding co-sponsor = %+v, %v; want it restarted", r, err)
	}
	launched()
	if _, err := f.remove(f.svc, p[0], ""); err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.RestartWorkload(f.ctx, w.ID, by); !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Fatalf("restart by a removed co-sponsor = %v, want ErrIdentityDeactivated", err)
	}
	if v, err := f.st.GetWorkload(f.ctx, w.Owner, w.Name); err != nil || v.CurrentGeneration != w.Generation {
		t.Fatalf("workload after a refused restart = %+v (%v), want current_generation %d", v, err, w.Generation)
	}
	if r, err := f.st.RestartWorkload(f.ctx, w.ID, store.ServiceRequester{}); err != nil || r.CurrentGeneration != 0 {
		t.Fatalf("restart with no requester = %+v, %v", r, err)
	}
}
