// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// withdrawnStore is the capability rows (capStore), the organisation's components (fakeComponentStore)
// and the sign-in records the live doors' component re-check reads: records by principal for a sign-in
// to Wardyn itself, viaPortal by principal and portal id for a portal's token exchange.
type withdrawnStore struct {
	*capStore
	fakeComponentStore
	records     map[string]store.PrincipalGroups
	viaPortal   map[[2]string]store.PrincipalGroups
	recordErr   error
	recordReads int

	mappingsErr  error
	userTypesErr error
}

func (s *withdrawnStore) GetPrincipalGroups(_ context.Context, principal, portal string) (store.PrincipalGroups, error) {
	s.recordReads++
	if s.recordErr != nil {
		return store.PrincipalGroups{}, s.recordErr
	}
	rec, ok := s.records[principal]
	if portal != "" {
		rec, ok = s.viaPortal[[2]string{principal, portal}]
	}
	if !ok {
		return store.PrincipalGroups{}, store.ErrNotFound
	}
	return rec, nil
}

func (s *withdrawnStore) ListRoleMappings(context.Context) ([]types.RoleMapping, error) {
	return nil, s.mappingsErr
}

func (s *withdrawnStore) ListUserTypes(context.Context) ([]types.UserType, error) {
	return s.userTypes, s.userTypesErr
}

// withdrawnFixture is a server over a withdrawnStore and a run of capSub's that carries one
// organisation component, restricted ("Available to") as its create leaves it, so only an allow
// naming it admits anyone.
func withdrawnFixture(t *testing.T) (*Server, *withdrawnStore, types.AgentRun, []types.RunComponent) {
	t.Helper()
	st := &withdrawnStore{capStore: &capStore{}, records: map[string]store.PrincipalGroups{}, viaPortal: map[[2]string]store.PrincipalGroups{}}
	id := st.seedComponent("")
	st.capStore.restricted = map[string]map[string]bool{capComponent: {id.String(): true}}
	return capServer(st), st, types.AgentRun{ID: uuid.New(), CreatedBy: capSub},
		[]types.RunComponent{{ComponentID: &id, Name: "org-tool"}}
}

func componentRow(st types.CapabilitySubjectType, subject string, c types.RunComponent, effect types.CapabilityEffect) types.CapabilityGrant {
	return grant(st, subject, capComponent, c.ComponentID.String(), effect)
}

func wantWithdrawn(t *testing.T, srv *Server, run types.AgentRun, comps []types.RunComponent, step, want string) {
	t.Helper()
	got, err := srv.componentWithdrawn(t.Context(), run, comps)
	if err != nil || got != want {
		t.Fatalf("%s: componentWithdrawn = %q, %v; want %q", step, got, err, want)
	}
}

// A component the owner holds through a group stands while the record of their last sign-in names
// the group; once the grant is gone, the run is no longer given credentials. A run that carries no
// component reads no record.
func TestComponentWithdrawnSeesAGrantHeldThroughAGroup(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	wantWithdrawn(t, srv, run, nil, "no components", "")
	if st.recordReads != 0 {
		t.Fatalf("%d sign-in record reads for a run with no components, want none", st.recordReads)
	}
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectGroup, "eng", comps[0], types.CapabilityAllow)}
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, run, comps, "held through the owner's group", "")
	st.grants = nil
	wantWithdrawn(t, srv, run, comps, "grant withdrawn", reasonOwnerCapabilityComponent)
}

// With no record the owner's groups and email are unknown, not empty: they are judged by sub and user
// type alone, as an admin's revive of their run is. A grant held through a group is not seen, a grant
// to the person still stands, and a deny of the component that a group or the email could carry
// refuses until a sign-in records them.
func TestComponentWithdrawnWithoutARecordJudgesTheOwnerBySubAlone(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectGroup, "eng", comps[0], types.CapabilityAllow)}
	wantWithdrawn(t, srv, run, comps, "group grant, no record", reasonOwnerCapabilityComponent)
	st.grants = append(st.grants, componentRow(types.CapabilitySubjectUser, capSub, comps[0], types.CapabilityAllow))
	wantWithdrawn(t, srv, run, comps, "a grant to the person, no record", "")
	deny := componentRow(types.CapabilitySubjectGroup, "contractors", comps[0], types.CapabilityDeny)
	st.grants = append(st.grants, deny)
	wantWithdrawn(t, srv, run, comps, "a group deny, no record", reasonOwnerCapabilityComponent)
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, run, comps, "a group deny the record rules out", "")

	st.grants[2] = componentRow(types.CapabilitySubjectUser, capEmail, comps[0], types.CapabilityDeny)
	wantWithdrawn(t, srv, run, comps, "a deny to the recorded email", reasonOwnerCapabilityComponent)
	delete(st.records, capSub)
	wantWithdrawn(t, srv, run, comps, "a deny to the email, no record", reasonOwnerCapabilityComponent)
}

// An owner the current role mappings make an admin, from the record of their last sign-in, keeps the run
// while admin runs stand outside governance; not when admin runs are governed, not for a portal's launch,
// and not once the mappings stop making them one. A partial group list still makes an admin of one a
// mapping matches in what it holds, never of one whose admin role is the default role.
func TestComponentWithdrawnSparesAnUngovernedAdminOwner(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	srv.cfg.OIDC = newAccessAuth(t, map[string]string{"wardyn-admins": oidc.RoleAdmin}, oidc.RoleUser, nil, nil)
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"wardyn-admins"}}
	wantWithdrawn(t, srv, run, comps, "admin owner", "")

	portal := run
	via := uuid.New()
	portal.CreatedVia = &via
	st.viaPortal[[2]string{capSub, via.String()}] = store.PrincipalGroups{Email: capEmail, Groups: []string{"wardyn-admins"}}
	wantWithdrawn(t, srv, portal, comps, "a portal's launch", reasonOwnerCapabilityComponent)

	srv.cfg.GovernAdminRuns = true
	wantWithdrawn(t, srv, run, comps, "admin runs governed", reasonOwnerCapabilityComponent)
	srv.cfg.GovernAdminRuns = false

	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"wardyn-admins"}, Truncated: true}
	wantWithdrawn(t, srv, run, comps, "partial groups, an admin mapping matched", "")

	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, run, comps, "no longer an admin", reasonOwnerCapabilityComponent)

	// Admin by default, and a group the list may lack maps lower.
	srv.cfg.OIDC = newAccessAuth(t, map[string]string{"contractors": oidc.RoleUser}, oidc.RoleAdmin, nil, nil)
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, run, comps, "admin by default, complete groups", "")
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}, Truncated: true}
	wantWithdrawn(t, srv, run, comps, "admin by default, partial groups", reasonOwnerCapabilityComponent)
	// The default role never spares an owner with no record: nothing says what they hold.
	delete(st.records, capSub)
	wantWithdrawn(t, srv, run, comps, "admin by default, no record", reasonOwnerCapabilityComponent)
}

// The owner's groups are read from the record of the door that launched the run: a portal's token
// exchange for a run it launched, their sign-in to Wardyn itself for any other. Neither door's record
// stands in for the other's.
func TestComponentWithdrawnReadsTheRecordOfTheLaunchingDoor(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectGroup, "eng", comps[0], types.CapabilityAllow)}
	via := uuid.New()
	portal := run
	portal.CreatedVia = &via
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, run, comps, "a sign-in's run, eng signed in", "")
	wantWithdrawn(t, srv, portal, comps, "a portal's run, no exchange recorded", reasonOwnerCapabilityComponent)
	st.viaPortal[[2]string{capSub, via.String()}] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, portal, comps, "a portal's run, eng exchanged", "")
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"ops"}}
	wantWithdrawn(t, srv, run, comps, "a sign-in's run, eng only through the portal", reasonOwnerCapabilityComponent)
	wantWithdrawn(t, srv, portal, comps, "a portal's run, eng still exchanged", "")
}

// withdrawnTreeStore is a withdrawnStore that also reads run trees: every run's ancestors, nearest first.
type withdrawnTreeStore struct {
	*withdrawnStore
	ancestors    []types.AgentRun
	ancestorsErr error
}

var _ store.RunTrees = (*withdrawnTreeStore)(nil)

func (s *withdrawnTreeStore) RunAncestors(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return s.ancestors, s.ancestorsErr
}

func (*withdrawnTreeStore) RunLiveDescendants(context.Context, uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}
func (*withdrawnTreeStore) OrphanChildRuns(context.Context, int) ([]types.AgentRun, error) {
	return nil, nil
}
func (*withdrawnTreeStore) RunTreeLedger(context.Context, uuid.UUID) (int64, bool, error) {
	return 0, false, nil
}
func (*withdrawnTreeStore) SetRunTreeRootMax(context.Context, uuid.UUID, int64) error { return nil }
func (*withdrawnTreeStore) RunTreeRootMax(context.Context, uuid.UUID) (int64, error)  { return 0, nil }

// A child run is judged through its first run's door, since its parent, not a portal, started it: a grant the owner
// lost only on the portal's exchange withdraws the child's component as it does the first run's, whatever their own
// sign-in holds, an admin sign-in spares the child of a portal's run no more than that run, and the first run's user
// type is the one asked. A child whose
// ancestors cannot be read is the error, never an answer.
func TestComponentWithdrawnChildJudgedByItsFirstRunsPortal(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectGroup, "eng", comps[0], types.CapabilityAllow)}
	via := uuid.New()
	root := run
	root.CreatedVia = &via
	child := types.AgentRun{ID: uuid.New(), CreatedBy: capSub, ParentRunID: &root.ID, RootRunID: &root.ID, ChildDepth: 1}
	trees := &withdrawnTreeStore{withdrawnStore: st, ancestors: []types.AgentRun{root}}
	srv.cfg.Store = trees
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	st.viaPortal[[2]string{capSub, via.String()}] = store.PrincipalGroups{Email: capEmail, Groups: []string{"eng"}}
	wantWithdrawn(t, srv, root, comps, "the first run, eng exchanged", "")
	wantWithdrawn(t, srv, child, comps, "its child, eng exchanged", "")
	st.viaPortal[[2]string{capSub, via.String()}] = store.PrincipalGroups{Email: capEmail, Groups: []string{"ops"}}
	wantWithdrawn(t, srv, root, comps, "the first run, eng lost on the exchange", reasonOwnerCapabilityComponent)
	wantWithdrawn(t, srv, child, comps, "its child, eng lost only on the exchange", reasonOwnerCapabilityComponent)

	srv.cfg.OIDC = newAccessAuth(t, map[string]string{"wardyn-admins": oidc.RoleAdmin}, oidc.RoleUser, nil, nil)
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"wardyn-admins"}}
	wantWithdrawn(t, srv, child, comps, "an admin's child of a portal's run", reasonOwnerCapabilityComponent)
	trees.ancestors = []types.AgentRun{run}
	wantWithdrawn(t, srv, child, comps, "an admin's child of their own run", "")

	// The user type is the first run's too: a type deleted since that run's launch withholds from its child, with or
	// without a record of the owner's sign-in.
	srv.cfg.OIDC = nil
	st.grants = append(st.grants, componentRow(types.CapabilitySubjectUser, capSub, comps[0], types.CapabilityAllow))
	wantWithdrawn(t, srv, child, comps, "a grant to the person, the first run's type standing", "")
	gone := run
	gone.UserType = "contractor"
	trees.ancestors = []types.AgentRun{gone}
	wantWithdrawn(t, srv, child, comps, "the first run's user type deleted", reasonOwnerCapabilityComponent)
	delete(st.records, capSub)
	wantWithdrawn(t, srv, child, comps, "the first run's user type deleted, no record", reasonOwnerCapabilityComponent)

	trees.ancestors = nil
	if got, err := srv.componentWithdrawn(t.Context(), child, comps); !errors.Is(err, errChildRunNoAncestors) || got != "" {
		t.Errorf("a child with no ancestors = %q, %v; want the error", got, err)
	}
	boom := errors.New("down")
	trees.ancestorsErr = boom
	if got, err := srv.componentWithdrawn(t.Context(), child, comps); !errors.Is(err, boom) || got != "" {
		t.Errorf("unread ancestors = %q, %v; want the read error", got, err)
	}
}

// A service identity resolves with its complete, empty group snapshot and a device as itself: neither
// reads a sign-in record, and a group deny cannot reach a service.
func TestComponentWithdrawnServiceAndDeviceOwners(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	svc := run
	svc.CreatedBy = types.ServicePrincipalPrefix + "ci-bot"
	st.grants = []types.CapabilityGrant{
		componentRow(types.CapabilitySubjectUser, svc.CreatedBy, comps[0], types.CapabilityAllow),
		componentRow(types.CapabilitySubjectGroup, "contractors", comps[0], types.CapabilityDeny),
	}
	wantWithdrawn(t, srv, svc, comps, "service with a grant", "")
	st.grants = st.grants[1:]
	wantWithdrawn(t, srv, svc, comps, "service, grant withdrawn", reasonOwnerCapabilityComponent)

	dev := run
	dev.CreatedBy = "device:" + uuid.NewString()
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectAll, "", comps[0], types.CapabilityAllow)}
	wantWithdrawn(t, srv, dev, comps, "device, granted to everyone", "")
	st.grants = nil
	wantWithdrawn(t, srv, dev, comps, "device, grant withdrawn", reasonOwnerCapabilityComponent)
	if st.recordReads != 0 {
		t.Errorf("%d sign-in record reads for a service and a device, want none", st.recordReads)
	}
}

// A run that is not operator-owned and names no owner is no admin token's: its components stand only
// on grants to everyone.
func TestComponentWithdrawnRunWithNoOwnerIsNotTheOperator(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	run.CreatedBy = ""
	wantWithdrawn(t, srv, run, comps, "no owner, no grant", reasonOwnerCapabilityComponent)
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectAll, "", comps[0], types.CapabilityAllow)}
	wantWithdrawn(t, srv, run, comps, "no owner, granted to everyone", "")
}

// A deleted organisation component is gone for every run, an operator-owned one included; an
// operator-owned run is otherwise not asked.
func TestComponentWithdrawnDeletedComponentIsGoneForEveryRun(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	op := run
	op.OperatorOwned = true
	wantWithdrawn(t, srv, op, comps, "operator-owned, no grant", "")
	if st.recordReads != 0 {
		t.Errorf("%d sign-in record reads for an operator-owned run, want none", st.recordReads)
	}
	if _, err := st.DeleteComponent(t.Context(), *comps[0].ComponentID, ""); err != nil {
		t.Fatal(err)
	}
	wantWithdrawn(t, srv, op, comps, "operator-owned, component deleted", reasonOwnerComponentGone)
	wantWithdrawn(t, srv, run, comps, "component deleted", reasonOwnerComponentGone)
}

// A component the owner defined asks the custom_component feature, as a revive does.
func TestComponentWithdrawnOwnComponentAsksTheFeature(t *testing.T) {
	srv, st, run, _ := withdrawnFixture(t)
	own := []types.RunComponent{{SelfDefined: true}}
	wantWithdrawn(t, srv, run, own, "feature on by default", "")
	st.grants = []types.CapabilityGrant{grant(types.CapabilitySubjectUser, capSub, capFeature, featureCustomComponent, types.CapabilityDeny)}
	wantWithdrawn(t, srv, run, own, "feature denied", reasonOwnerCapabilityComponent)
}

// A record or a row the store cannot read is an error for the door to answer as unread, never an
// answer; a user type deleted since launch withholds, as it refuses at every other door, whether or not
// the owner's groups are on record, and writes no refusal row in the owner's name, who asked for nothing.
func TestComponentWithdrawnUnreadIsAnErrorAndAGoneTypeWithholds(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	st.grants = []types.CapabilityGrant{componentRow(types.CapabilitySubjectUser, capSub, comps[0], types.CapabilityAllow)}
	boom := errors.New("store down")
	st.recordErr = boom
	if got, err := srv.componentWithdrawn(t.Context(), run, comps); !errors.Is(err, boom) || got != "" {
		t.Fatalf("record unread: %q, %v; want the error and no answer", got, err)
	}
	st.recordErr = nil
	st.capStore.err = boom
	if got, err := srv.componentWithdrawn(t.Context(), run, comps); !errors.Is(err, boom) || got != "" {
		t.Fatalf("rows unread, no record: %q, %v; want the error and no answer", got, err)
	}
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{}}
	if got, err := srv.componentWithdrawn(t.Context(), run, comps); !errors.Is(err, boom) || got != "" {
		t.Fatalf("rows unread, on record: %q, %v; want the error and no answer", got, err)
	}
	st.capStore.err = nil
	gone := run
	gone.UserType = "contractor"
	wantWithdrawn(t, srv, gone, comps, "user type deleted, on record", reasonOwnerCapabilityComponent)
	delete(st.records, capSub)
	wantWithdrawn(t, srv, gone, comps, "user type deleted, no record", reasonOwnerCapabilityComponent)
	rec := &recRecorder{}
	srv.cfg.Audit, srv.cfg.Now = rec, time.Now
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{}}
	wantWithdrawn(t, srv, gone, comps, "user type deleted, audited", reasonOwnerCapabilityComponent)
	for _, ev := range rec.snapshot() {
		if ev.Action == authz.AuditAction {
			t.Fatalf("a re-check of a run whose owner's user type is gone wrote %s %s", ev.Action, ev.Data)
		}
	}
}

// A store that keeps no sign-in record asks nothing: a build with no record of who holds what.
func TestComponentWithdrawnStoreWithoutARecordAsksNothing(t *testing.T) {
	st := &struct {
		*capStore
		fakeComponentStore
	}{capStore: &capStore{}}
	srv := capServer(st)
	wantWithdrawn(t, srv, types.AgentRun{ID: uuid.New(), CreatedBy: capSub}, []types.RunComponent{{ComponentID: new(uuid.UUID)}},
		"no record store", "")
}

// A role mapping or user type read that fails is the error, never "exempt": an admin owner's run is not given
// the component's credentials on a fault.
func TestComponentWithdrawnExemptionReadFaultIsTheError(t *testing.T) {
	srv, st, run, comps := withdrawnFixture(t)
	srv.cfg.OIDC = newAccessAuth(t, map[string]string{"wardyn-admins": oidc.RoleAdmin}, oidc.RoleUser, nil, nil)
	st.records[capSub] = store.PrincipalGroups{Email: capEmail, Groups: []string{"wardyn-admins"}}
	wantWithdrawn(t, srv, run, comps, "admin owner", "")
	boom := errors.New("read failed")
	for name, set := range map[string]func(error){
		"role mappings": func(e error) { st.mappingsErr = e },
		"user types":    func(e error) { st.userTypesErr = e },
	} {
		set(boom)
		if got, err := srv.componentWithdrawn(t.Context(), run, comps); !errors.Is(err, boom) {
			t.Errorf("%s fault: componentWithdrawn = %q, %v; want the fault", name, got, err)
		}
		set(nil)
	}
}
