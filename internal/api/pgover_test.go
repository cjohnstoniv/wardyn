// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// pgOver is what a test double that overrides some store methods goes through. A double used to embed store.PG, and the
// compiler writes a wrapper for every promoted method of every type declared in the package, called or not: store.PG has
// over a thousand methods, so each such double cost tens of megabytes of test compile. A double now holds the store as a
// named field, PG, which promotes nothing, and overPG(d) builds the one store value the code under test is handed:
// the dispatch methods in pgover_methods_test.go ask d for the method and otherwise call PG. overPG copies PG when it
// is called, so call it after PG is set.

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type pgOver struct {
	store.PG
	o any
}

// pgOverDispatched is every store method pgOver can route to a double: the dispatch methods in pgover_methods_test.go.
// A double method of any other exported name is refused by overPG, so an override can never be skipped silently.
var pgOverDispatched = map[string]bool{
	"AssistantSessionsToSweep":      true,
	"BeatControlPlane":              true,
	"BeginKeptMachineDeleteForKill": true,
	"BeginMemberDriveTakeover":      true,
	"BlankRunTaskByID":              true,
	"BlankRunTasks":                 true,
	"ClaimInvitation":               true,
	"ClaimSuspensionKillAt":         true,
	"ClearRunCreateResponseOfRun":   true,
	"ClearRunPaused":                true,
	"ClearTeardownOwed":             true,
	"CreateExchangedToken":          true,
	"CreateQueuedRun":               true,
	"CreateRun":                     true,
	"CreateRunUnderCap":             true,
	"CreateServiceToken":            true,
	"DBClientSessions":              true,
	"DecideGovernanceChange":        true,
	"DeleteCapabilityGrant":         true,
	"DeleteWorkload":                true,
	"DropWorkloadRunEndIfHeld":      true,
	"DryRunGovernance":              true,
	"EndUnstartedRun":               true,
	"EnsureDeprovisionJobs":         true,
	"FailDeprovisionJob":            true,
	"FinishDeprovisionJob":          true,
	"FinishSuspensionJobAt":         true,
	"GetDelegateByID":               true,
	"GetIdentity":                   true,
	"GetInvitation":                 true,
	"GetKeptMachineByRun":           true,
	"GetPortalGrantByID":            true,
	"GetRun":                        true,
	"GetRunOutput":                  true,
	"GetRunSchedule":                true,
	"GetRunner":                     true,
	"GetRunnerPool":                 true,
	"GetRunnerPoolOrgDefaults":      true,
	"GetServiceIdentity":            true,
	"GetSignInRecord":               true,
	"GetSiteConfig":                 true,
	"GetUserType":                   true,
	"GetWorkspace":                  true,
	"HealRunnerLinkWindows":         true,
	"HeldEmails":                    true,
	"IdentityAliasValues":           true,
	"IdentityBlocked":               true,
	"InsertPendingRunOutput":        true,
	"IssueMemberDriveDelete":        true,
	"LapseCensus":                   true,
	"ListAPITokens":                 true,
	"ListAPITokensByIdentity":       true,
	"ListCapabilityRestrictions":    true,
	"ListComponents":                true,
	"ListDeprovisionJobs":           true,
	"ListGovernanceChanges":         true,
	"ListGrantsByRun":               true,
	"ListLaunchPresets":             true,
	"ListMemberDrivesOf":            true,
	"ListMemberDrivesOfWithHeld":    true,
	"ListMembershipsFor":            true,
	"ListNonTerminalRunsBy":         true,
	"ListRemoteRunners":             true,
	"ListRoleMappings":              true,
	"ListRunMCPSandboxes":           true,
	"ListRunnerPoolMembers":         true,
	"ListRunners":                   true,
	"ListRunnersByOwner":            true,
	"ListRunsToEndBy":               true,
	"ListUnitDeciders":              true,
	"ListUserDrives":                true,
	"ListWorkspaces":                true,
	"MarkEndedRunUsageNoReading":    true,
	"MarkPortalIdentityPurged":      true,
	"MarkRunInputsStaged":           true,
	"MarkRunUsageNoReading":         true,
	"MarkTeardownOwed":              true,
	"MatchInboundTrust":             true,
	"MemberDriveOwnerStarting":      true,
	"MintAttachTicket":              true,
	"MintDelegatedToken":            true,
	"MoveRecordingSeal":             true,
	"NarrowPrincipalGroups":         true,
	"NextRunOutputCapture":          true,
	"PendingGroupRemovals":          true,
	"PendingLeavers":                true,
	"PersonRunIDs":                  true,
	"PinPortalEvent":                true,
	"PromoteRunQueue":               true,
	"PruneOutageWindows":            true,
	"PutPrincipalGroups":            true,
	"PutRunHarnesses":               true,
	"PutRunnerPoolOrgDefaults":      true,
	"QueryAuditEvents":              true,
	"QueueOwnerEntries":             true,
	"QueueRecordingRunOutput":       true,
	"ReadEgressListsSnapshot":       true,
	"RecordProxyPauses":             true,
	"RecordRunSchedule":             true,
	"RecordingSeal":                 true,
	"RefreshRunOutputClaim":         true,
	"ReleaseLegacyMacDrives":        true,
	"ReleaseServiceImageCheckWork":  true,
	"RequeuePromotedRun":            true,
	"ResumeRunSchedule":             true,
	"RevokeAPIToken":                true,
	"RunContainers":                 true,
	"RunInputCount":                 true,
	"RunLostCutPending":             true,
	"RunModelUsage":                 true,
	"RunTasksErased":                true,
	"RunTokenLineage":               true,
	"RunTreeLedger":                 true,
	"RunUsageAggregates":            true,
	"RunnerPoolSlotCounts":          true,
	"RunnerUsage":                   true,
	"RunsInsertedAfter":             true,
	"SaveFinalRunOutput":            true,
	"SaveGapRunOutput":              true,
	"SaveRecordingRunOutput":        true,
	"ServiceImageCheckLive":         true,
	"SetKeptMachineDeleteIntent":    true,
	"SetRunProxyPauses":             true,
	"SetWorkloadRun":                true,
	"StalePromotedRuns":             true,
	"StartGroupRemoval":             true,
	"SuspendIdentity":               true,
	"UnitScope":                     true,
	"UntaggedClientSessions":        true,
	"UpdateRunStateIf":              true,
	"WorkloadHoldsRun":              true,
	"WriteGovernance":               true,
}

var (
	pgOverStoreType    = reflect.TypeOf(store.PG{})
	pgOverStorePtrType = reflect.TypeOf(&store.PG{})
	pgOverMethods      = reflect.TypeOf(pgOver{})
)

// overPG returns the store value for the double o, a struct or a pointer to one with a PG field (store.PG or
// *store.PG, possibly promoted from an embedded double). It panics when the double would be wired wrongly: an exported
// method that is not dispatched, one whose type differs from pgOver's method of that name, or a dispatched method
// declared on *T when o is a T.
func overPG(o any) pgOver {
	v := reflect.ValueOf(o)
	if !v.IsValid() {
		panic("overPG: nil double")
	}
	t, byValue := v.Type(), v.Kind() != reflect.Pointer
	pt := t
	if byValue {
		pt = reflect.PointerTo(t)
	} else {
		if v.IsNil() {
			panic(fmt.Sprintf("overPG: nil %T", o))
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		panic(fmt.Sprintf("overPG: %T is not a struct", o))
	}
	checkPGOverMethods(o, t, pt, byValue)
	return pgOver{PG: pgOverStore(o, v), o: o}
}

func pgOverStore(o any, v reflect.Value) store.PG {
	sf, ok := v.Type().FieldByName("PG")
	if !ok {
		panic(fmt.Sprintf("overPG: %T has no PG field", o))
	}
	fv, err := v.FieldByIndexErr(sf.Index)
	if err != nil {
		panic(fmt.Sprintf("overPG: %T: %v", o, err))
	}
	switch sf.Type {
	case pgOverStoreType:
		return fv.Interface().(store.PG)
	case pgOverStorePtrType:
		if p := fv.Interface().(*store.PG); p != nil {
			return *p
		}
		panic(fmt.Sprintf("overPG: %T has a nil *store.PG", o))
	}
	panic(fmt.Sprintf("overPG: the PG field of %T is %v, not store.PG or *store.PG", o, sf.Type))
}

func checkPGOverMethods(o any, t, pt reflect.Type, byValue bool) {
	for i := 0; i < pt.NumMethod(); i++ {
		m := pt.Method(i)
		if !pgOverDispatched[m.Name] {
			panic(fmt.Sprintf("overPG: %T declares %s, which pgOver does not dispatch; add it to pgOverDispatched and pgover_methods_test.go", o, m.Name))
		}
		if !sameMethodType(m.Type, mustPGOverMethod(m.Name).Type) {
			panic(fmt.Sprintf("overPG: %T declares %s with signature %v, which differs from the store method it would replace", o, m.Name, m.Type))
		}
		if _, ok := t.MethodByName(m.Name); byValue && !ok {
			panic(fmt.Sprintf("overPG: %s is declared on *%T only, so a %T value would skip it; pass a pointer", m.Name, o, o))
		}
	}
}

func mustPGOverMethod(name string) reflect.Method {
	m, ok := pgOverMethods.MethodByName(name)
	if !ok {
		panic("overPG: pgOverDispatched names a method pgOver lacks: " + name)
	}
	return m
}

// sameMethodType compares two method types from reflect, receiver excluded.
func sameMethodType(a, b reflect.Type) bool {
	if a.NumIn() != b.NumIn() || a.NumOut() != b.NumOut() || a.IsVariadic() != b.IsVariadic() {
		return false
	}
	for i := 1; i < a.NumIn(); i++ {
		if a.In(i) != b.In(i) {
			return false
		}
	}
	for i := 0; i < a.NumOut(); i++ {
		if a.Out(i) != b.Out(i) {
			return false
		}
	}
	return true
}

type pgOverUndispatched struct{ PG store.PG }

func (pgOverUndispatched) ListRunnerPoolCatalogue() {}

type pgOverWrongSignature struct{ PG store.PG }

func (pgOverWrongSignature) GetRun() {}

type pgOverPointerOverride struct{ PG store.PG }

func (*pgOverPointerOverride) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{Task: "pointer"}, nil
}

type pgOverSentinel struct{ PG store.PG }

func (pgOverSentinel) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{Task: "sentinel"}, nil
}

// pgOverPanicText is what overPG panics with for o, or "" when it does not.
func pgOverPanicText(o any) (msg string) {
	defer func() {
		if r := recover(); r != nil {
			msg = fmt.Sprint(r)
		}
	}()
	overPG(o)
	return ""
}

func TestOverPGRefusesUndispatchedMethod(t *testing.T) {
	// A method that is not in pgOverDispatched would otherwise be skipped, as the store's own method would run.
	if got := pgOverPanicText(pgOverUndispatched{}); !strings.Contains(got, "does not dispatch") {
		t.Fatalf("overPG did not refuse an undispatched method: %q", got)
	}
}

func TestOverPGRefusesSignatureMismatch(t *testing.T) {
	// A name that is dispatched but declared with another signature would never match the dispatch assertion.
	if got := pgOverPanicText(pgOverWrongSignature{}); !strings.Contains(got, "signature") {
		t.Fatalf("overPG did not refuse a mismatched signature: %q", got)
	}
}

func TestOverPGRefusesPointerOverrideByValue(t *testing.T) {
	if got := pgOverPanicText(pgOverPointerOverride{}); !strings.Contains(got, "pass a pointer") {
		t.Fatalf("overPG did not refuse a pointer override held by value: %q", got)
	}
	if got := pgOverPanicText(&pgOverPointerOverride{}); got != "" {
		t.Fatalf("overPG refused the pointer: %q", got)
	}
}

func TestOverPGDispatchesOverride(t *testing.T) {
	// The embedded store is empty, so a call that fell through to it would panic on its nil pool.
	for name, d := range map[string]any{"value": pgOverSentinel{}, "pointer": &pgOverSentinel{}} {
		run, err := overPG(d).GetRun(context.Background(), uuid.New())
		if err != nil || run.Task != "sentinel" {
			t.Fatalf("%s: GetRun = %+v, %v; want the double's answer", name, run, err)
		}
	}
}
