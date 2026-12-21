// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The runner pool contract (0.9). A pool is a set of runners: an organization
// pool of remote-hosted runners (administrators keep it) or one person's own user
// pool of their own self-hosted runners and the remote-hosted runners an
// administrator made available to people's pools (only they keep or use it).
// Choosing one constrains where a run may go and grants nothing. A server that cannot honour pools yet answers every method below,
// and a CreateRunRequest.RunnerPoolID, with a refusal rather than ignoring it.

// The canonical pool shapes, re-exported so SDK callers can name them.
type (
	RunnerPool          = types.RunnerPool
	RunnerPoolScope     = types.RunnerPoolScope
	RunnerKind          = types.RunnerKind
	RunnerPoolState     = types.RunnerPoolState
	RunnerPoolMember    = types.RunnerPoolMember
	RunnerPoolDefaults  = types.RunnerPoolDefaults
	RunnerPoolSelection = types.RunnerPoolSelection
	ResolvedRunnerPool  = types.ResolvedRunnerPool
	RunnerPoolSubject   = types.RunnerPoolSubject
	RunnerPoolUsePolicy = types.RunnerPoolUsePolicy
	// The pool's own limits and what a run of each type effectively gets.
	RunnerPoolLimits            = types.RunnerPoolLimits
	RunnerPoolBackgroundLimits  = types.RunnerPoolBackgroundLimits
	RunnerPoolInteractiveLimits = types.RunnerPoolInteractiveLimits
	RunnerPoolAmount            = types.RunnerPoolAmount
	RunnerPoolDuration          = types.RunnerPoolDuration
	RunnerPoolRunType           = types.RunnerPoolRunType
	EffectiveRunLimits          = types.EffectiveRunLimits
	EffectiveLimit              = types.EffectiveLimit
	LimitAmount                 = types.LimitAmount
	LimitSource                 = types.LimitSource
	ConcurrencyBound            = types.ConcurrencyBound
	RunEndReason                = types.RunEndReason
	// RunnerPoolReason is a pool selection refusal reason; it matches APIError.Reason.
	RunnerPoolReason = runnerpool.Reason
)

// The scopes, runner kinds, lifecycle states and selection provenance values.
const (
	RunnerPoolOrganization = types.RunnerPoolOrganization
	RunnerPoolUser         = types.RunnerPoolUser

	RunnerKindSelfHosted   = types.RunnerKindSelfHosted
	RunnerKindRemoteHosted = types.RunnerKindRemoteHosted

	RunnerPoolActive   = types.RunnerPoolActive
	RunnerPoolDisabled = types.RunnerPoolDisabled
	RunnerPoolDeleted  = types.RunnerPoolDeleted

	RunnerPoolSelectedExplicit = types.RunnerPoolSelectedExplicit
	RunnerPoolSelectedPersonal = types.RunnerPoolSelectedPersonal
	RunnerPoolSelectedOrg      = types.RunnerPoolSelectedOrg
	RunnerPoolSelectedSite     = types.RunnerPoolSelectedSite

	RunnerPoolRunBackground  = types.RunnerPoolRunBackground
	RunnerPoolRunInteractive = types.RunnerPoolRunInteractive

	LimitSourcePool       = types.LimitSourcePool
	LimitSourceGovernance = types.LimitSourceGovernance
	LimitSourceDeployment = types.LimitSourceDeployment
	LimitSourceRunner     = types.LimitSourceRunner

	// RunEndMaxLifetimeReached is the reason a run is KILLED at its maximum lifetime.
	RunEndMaxLifetimeReached = types.RunEndMaxLifetimeReached
)

// Whether a permitted pool can take a run right now.
const (
	RunnerPoolAvailable   = "available"
	RunnerPoolUnavailable = "unavailable"
	RunnerPoolUnknown     = "unknown" // the answer could not be read; never read as available
)

// RunnerPoolChoice is one pool a person may choose, as the preflight and the
// policy preview show it. Only pools the caller may use appear; an inaccessible
// pool's name, members and counts are never sent. Reason says why a pool that is
// not available is not: a pool refusal reason or one of
// runnerpool.AvailabilityReasons. The pool list answers the same five leading
// fields for the same pool and caller (RunnerPoolCatalogueEntry).
//
// Limits and Barriers are never filled on these doors: the list carries a
// pool's limits and barrier_options, and preflight carries this run's.
// MainDrive and MyRunners are filled on the list and on both doors.
type RunnerPoolChoice struct {
	ID           uuid.UUID                `json:"id"`
	Name         string                   `json:"name"`
	Scope        RunnerPoolScope          `json:"scope"`
	Availability string                   `json:"availability"`
	Reason       RunnerPoolReason         `json:"reason,omitempty"`
	Limits       []EffectiveRunLimits     `json:"limits,omitempty"`
	Barriers     []types.ConfinementClass `json:"barriers,omitempty"`
	// MainDrive is what this pool's runners do with a run's main-drive size, for the caller's own eligible
	// targets. Absent on a pool the caller may only manage. The enforcement word reaches members only here.
	MainDrive *MainDriveFacts `json:"main_drive,omitempty"`
	// MyRunners is every one of the caller's OWN self-hosted runners that is a member of a user pool,
	// whether or not it can take a run now; never another person's. It is how a person reads which
	// pools each of their runners is in, and how Review says how many are online. Filled on the pool
	// list and on both dry doors.
	MyRunners []PoolRunner `json:"my_runners,omitempty"`
}

// MainDriveEnforcement is how a pool binds a run's main-drive size. Never request or external.
type MainDriveEnforcement string

// MainDriveCoverage is how much of the sandbox the enforced size covers.
type MainDriveCoverage string

const (
	MainDriveFilesystem MainDriveEnforcement = "filesystem"
	MainDriveEviction   MainDriveEnforcement = "eviction"
	MainDriveNone       MainDriveEnforcement = "none"
	MainDriveUnknown    MainDriveEnforcement = "unknown"

	// MainDriveCoverageAll is the sandbox's writable layer (Docker's /tmp is a separate in-memory tmpfs).
	MainDriveCoverageAll MainDriveCoverage = "all"
	// MainDriveCoverageScratch is /tmp, /home/agent/work and /home/agent/.cache only.
	MainDriveCoverageScratch MainDriveCoverage = "scratch_paths"
)

// MainDriveFacts is what a pool's runners do with the main drive, over the caller's eligible targets.
type MainDriveFacts struct {
	// Enforcement is the WEAKEST word across the targets; unknown when any target's is unknown (offline,
	// never reported, or no target at all).
	Enforcement MainDriveEnforcement `json:"enforcement"`
	// Basis is substrate (a remote-hosted runner) or runner_asserted (a self-hosted runner's own report).
	Basis types.RunEvidenceSource `json:"basis"`
	// Coverage is absent when enforcement is none or unknown.
	Coverage MainDriveCoverage `json:"coverage,omitempty"`
	// Keep is what happens to an Interactive run's sandbox at its end time.
	Keep MainDriveKeep `json:"keep"`
	// DriveMounts: the pool's runners can mount drives at all (false for a user pool).
	DriveMounts bool `json:"drive_mounts"`
}

// MainDriveKeep: every target keeps a stopped sandbox and the deployment's ended-run grace is above zero.
type MainDriveKeep struct {
	Supported bool `json:"supported"`
	GraceSec  int  `json:"grace_sec,omitempty"` // set only when Supported
}

// Where a pool's run types come from: its own limits, or none, which takes both.
const (
	RunTypesSourcePool = "pool"
	RunTypesSourceNone = "none"
)

// BarrierOption is one barrier as a pool offers it to the caller (runnerpool.BarrierOptions).
type BarrierOption = runnerpool.BarrierOption

// RunnerPoolCatalogueEntry is one row of GET /runner-pools. A pool the caller may
// use carries its run types, the effective limits of each (Limits, one per run
// type, or only the ?run_type= one) and its three barriers. A pool the caller may
// only manage (reason runner_pool_not_found) carries none of them: nothing is
// computed for a pool the caller may not use.
type RunnerPoolCatalogueEntry struct {
	RunnerPoolChoice
	RunTypes []RunnerPoolRunType `json:"run_types"`
	// RunTypesSource is RunTypesSourcePool or RunTypesSourceNone.
	RunTypesSource string          `json:"run_types_source,omitempty"`
	BarrierOptions []BarrierOption `json:"barrier_options"`
	// Slots is how busy the pool is; absent on a row the caller may only manage.
	Slots *PoolSlots `json:"slots,omitempty"`
	// Capacity is its runners' limits and usage added up; absent on a row the caller may only manage.
	Capacity *PoolCapacity `json:"capacity,omitempty"`
	// Owner is a user pool's owner: the caller on their own pools, and the
	// person each other pool belongs to on an administrator's oversight rows.
	Owner string `json:"owner,omitempty"`
	// State, Revision and PoolLimits are the pool's own record, as GET /runner-pools/{id} reads it
	// (PoolLimits is that record's raw limits, not the effective ones in Limits), on every row,
	// including one the caller may only manage, so a list needs no read of each pool.
	State      RunnerPoolState   `json:"state,omitempty"`
	Revision   int64             `json:"revision,omitempty"`
	PoolLimits *RunnerPoolLimits `json:"pool_limits,omitempty"`
	// MacOSVM is what the pool's runners offer a macOS VM run now; absent on a row the caller may only
	// manage, and on every row while macOS VMs are switched off.
	MacOSVM *PoolMacOSVM `json:"macos_vm,omitempty"`
}

// The Verdict of PoolSlots: advisory, since the launch decides.
const (
	SlotsStartsNow = "starts_now"
	SlotsWaits     = "waits"
)

// PoolSlots is a pool's slot counts, everyone's and never saying whose. On the pool list MaxWaitSec
// is set only when ?run_type= is asked; on preflight and the policy preview it is the run's own.
type PoolSlots struct {
	// Used is the runs holding one of the pool's slots; Waiting the runs queued for one.
	Used    int `json:"used"`
	Waiting int `json:"waiting"`
	// Max is the pool's max_concurrent_runs; absent means no pool limit.
	Max *int `json:"max,omitempty"`
	// Verdict is SlotsWaits when the pool has a limit and is at it or has runs waiting, else SlotsStartsNow.
	Verdict string `json:"verdict"`
	// MaxWaitSec is how long a run of that type waits by default: 86400 Background, 3600 Interactive.
	MaxWaitSec int `json:"max_wait_sec,omitempty"`
}

// PoolCapacity is a pool's runners added up, numbers only and never saying whose runs they are. Total
// and InUse add every member that declares limits; Available adds only those that are online, and is
// zero for a pool that is switched off. LargestPerRun is the biggest run any such member takes. Runners
// counts the members, RunnersOnline those that can take a run now.
type PoolCapacity struct {
	Total         types.RunnerTally   `json:"total"`
	InUse         types.RunnerTally   `json:"in_use"`
	Available     types.RunnerTally   `json:"available"`
	LargestPerRun types.RunnerAmounts `json:"largest_per_run"`
	Runners       int                 `json:"runners"`
	RunnersOnline int                 `json:"runners_online"`
}

// PoolMacOSVM is what a pool offers a macOS VM run, by the rule placement holds a pooled one to: the run
// lands on any of the pool's eligible runners, so it is Offered only when every one of them offers it.
// Offered, GuestOS is the guest build they all hold (absent when they differ), MinCPUs and MinMemoryMiB
// the largest minimum any of them asks, and Harnesses the harness ids all of them serve. Refusals names
// each eligible runner that cannot take one now; a pool with no eligible runner of its own carries none.
// Runner names the runner when the pool has exactly one eligible. CreatedAt is Standard's oldest prepare among
// the Macs (RFC 3339), for the console to show; it is never compared with the clock. StandardNotAllowed is
// the caller's own answer: their governance does not let them pick Standard (MAC-B05); never the list itself.
type PoolMacOSVM struct {
	Offered      bool                 `json:"offered"`
	GuestOS      string               `json:"guest_os,omitempty"`
	MinCPUs      int                  `json:"min_cpus,omitempty"`
	MinMemoryMiB int                  `json:"min_memory_mib,omitempty"`
	Harnesses    []string             `json:"harnesses,omitempty"`
	Runner       string               `json:"runner,omitempty"`
	Refusals     []PoolMacOSVMRefusal `json:"refusals,omitempty"`
	// Bases is the Macs' other macOS bases (besides Standard), by name; Offered only.
	Bases              []PoolMacOSBase `json:"bases,omitempty"`
	CreatedAt          string          `json:"created_at,omitempty"`
	StandardNotAllowed bool            `json:"standard_not_allowed,omitempty"`
}

// PoolMacOSBase is one of the other macOS bases a pool's Macs hold, as a run picking it finds them. State is
// MacOSBase*: ready on every eligible Mac; rebuilding from Standard on at least one, Progress the least done;
// missing on at least one, or its rebuild there failed. Ready, GuestOS is the build every copy holds (absent
// when they differ), Harnesses those every copy serves and CreatedAt the oldest copy's (RFC 3339): a derived
// base keeps the prepare time of the Standard it was derived from. NotAllowed is the caller's own answer:
// their governance does not let them pick it (MAC-B05), whatever its State.
type PoolMacOSBase struct {
	Name       string   `json:"name"`
	State      string   `json:"state"`
	Progress   int      `json:"progress,omitempty"`
	GuestOS    string   `json:"guest_os,omitempty"`
	Harnesses  []string `json:"harnesses,omitempty"`
	CreatedAt  string   `json:"created_at,omitempty"`
	NotAllowed bool     `json:"not_allowed,omitempty"`
}

// PoolMacOSBase.State values.
const (
	MacOSBaseReady      = "ready"
	MacOSBaseRebuilding = "rebuilding"
	MacOSBaseMissing    = "missing"
)

// PoolMacOSVMRefusal is why one runner of a pool cannot take a macOS VM now. Why is MacOSVMWhy*;
// Progress is set for preparing and Error for no_base when the runner said one. RunnerID is set on
// not_managed for a security operator only, who marks the Mac with it. Detail is the org's sentence.
// Reason is set on runner_refused (MacOSVMRefused*), with Have and Need on a size below the base's
// minimum: what the runner's per-run limit gives and what the base needs, in GB of memory or in CPUs.
// On base_too_old, Have and Need are the base's age and the maximum, in days.
type PoolMacOSVMRefusal struct {
	Runner   string `json:"runner"`
	RunnerID string `json:"runner_id,omitempty"`
	Why      string `json:"why"`
	Progress int    `json:"progress,omitempty"`
	Error    string `json:"error,omitempty"`
	Detail   string `json:"detail"`
	Reason   string `json:"reason,omitempty"`
	Have     int    `json:"have,omitempty"`
	Need     int    `json:"need,omitempty"`
}

// PoolMacOSVMRefusal.Why values.
const (
	MacOSVMWhyNotOffered = "not_offered"
	MacOSVMWhyPreparing  = "preparing"
	MacOSVMWhyAtLimit    = "at_limit"
	MacOSVMWhyNoRoom     = "no_room"
	MacOSVMWhyNotManaged = "not_managed"
	MacOSVMWhyNoPosture  = "no_posture"
	MacOSVMWhyNoBase     = "no_base"
	// MacOSVMWhyBaseTooOld: the organisation sets a maximum base age and this Mac's base is past it, or its
	// runner reports no age. Have is the base's age in days (0: not reported) and Need the maximum.
	MacOSVMWhyBaseTooOld = "base_too_old"
	// MacOSVMWhyRunnerRefused: the runner sent caps that refuse macOS VMs itself. Its own text never
	// reaches the console; Reason says why, as the organisation reads it.
	MacOSVMWhyRunnerRefused = "runner_refused"
)

// PoolMacOSVMRefusal.Reason values, on runner_refused.
const (
	MacOSVMRefusedBelowMinMemory = "below_min_memory"
	MacOSVMRefusedBelowMinCPU    = "below_min_cpu"
	MacOSVMRefusedOther          = "other"
)

// PoolRunner is one of the caller's own self-hosted runners in a user pool.
type PoolRunner struct {
	ID     uuid.UUID `json:"id"`
	Name   string    `json:"name"`
	Online bool      `json:"online"`
}

// RunnerPoolList is the caller's pool catalogue, their allowance and the pool an
// untouched run resolves to.
type RunnerPoolList struct {
	Pools []RunnerPoolCatalogueEntry `json:"pools"`
	// Allowance is absent for a caller whose runs stand outside governance.
	Allowance *PersonAllowance `json:"allowance,omitempty"`
	// Default is absent when no default applies.
	Default *PoolDefault `json:"default,omitempty"`
}

// PersonAllowance is the caller's own concurrent runs against their governance
// limit: counts only.
type PersonAllowance struct {
	// Active is every non-terminal run the caller created, in any pool.
	Active int `json:"active"`
	// Max is the profile's max_concurrent_runs; absent means no personal limit.
	Max      *int   `json:"max,omitempty"`
	UnitName string `json:"unit_name,omitempty"`
}

// PoolDefault is the pool a run that names none resolves to (runnerpool.Resolve),
// or, with Reason runner_pool_default_unavailable, the default that no longer
// applies and whose it was.
type PoolDefault struct {
	PoolID    *uuid.UUID          `json:"pool_id,omitempty"`
	Selection RunnerPoolSelection `json:"selection,omitempty"`
	Reason    RunnerPoolReason    `json:"reason,omitempty"`
}

// CreateRunnerPoolRequest names a new organization pool (admin). Limits are
// validated (RunnerPoolLimits.Validate); a pool created without them adds no
// bound of its own.
type CreateRunnerPoolRequest struct {
	Name   string            `json:"name"`
	Limits *RunnerPoolLimits `json:"limits,omitempty"`
	// Recording is whether the pool requires its runs recorded: preferred (empty) or required.
	Recording types.RecordingRequirement `json:"recording,omitempty"`
}

// Validate refuses a bad name and limits a pool cannot keep.
func (r CreateRunnerPoolRequest) Validate() error {
	if err := types.ValidateRunnerPoolName(r.Name); err != nil {
		return err
	}
	if !r.Recording.Valid() {
		return fmt.Errorf("recording %q is not preferred or required", r.Recording)
	}
	if r.Limits != nil {
		return r.Limits.Validate()
	}
	return nil
}

// CreateMyRunnerPoolRequest names a new user pool of the caller's own. Limits
// are as CreateRunnerPoolRequest's; every run is still bounded by the caller's
// governance profile.
type CreateMyRunnerPoolRequest struct {
	Name      string                     `json:"name"`
	Limits    *RunnerPoolLimits          `json:"limits,omitempty"`
	Recording types.RecordingRequirement `json:"recording,omitempty"`
}

// Validate refuses a bad name and limits a pool cannot keep.
func (r CreateMyRunnerPoolRequest) Validate() error {
	return CreateRunnerPoolRequest(r).Validate()
}

// RunnerPoolSwitch is the state an update may put a pool in: active or disabled.
// Deleting a pool is DeleteRunnerPool alone, so it has one audit action.
type RunnerPoolSwitch string

const (
	RunnerPoolSwitchActive   RunnerPoolSwitch = "active"
	RunnerPoolSwitchDisabled RunnerPoolSwitch = "disabled"
)

// UpdateRunnerPoolRequest renames, switches off/on or re-limits one pool.
// Revision is the revision the caller read: a stale one is refused with
// runner_pool_stale. A present Limits replaces the pool's limits as a WHOLE
// block, so a client sends back the block it read with its change in it (an
// omitted max_concurrent_runs removes the cap); an absent Limits leaves the
// stored block unchanged.
type UpdateRunnerPoolRequest struct {
	Revision int64             `json:"revision"`
	Name     *string           `json:"name,omitempty"`
	State    *RunnerPoolSwitch `json:"state,omitempty"`
	Limits   *RunnerPoolLimits `json:"limits,omitempty"`
	// Recording, when set, replaces the pool's recording requirement.
	Recording *types.RecordingRequirement `json:"recording,omitempty"`
}

// Validate refuses an update that changes nothing, a revision that was never
// read, a bad name, limits a pool cannot keep, and any state but active or
// disabled (never deleted).
func (r UpdateRunnerPoolRequest) Validate() error {
	switch {
	case r.Revision < 1:
		return errors.New("revision is the revision you read")
	case r.Name == nil && r.State == nil && r.Limits == nil && r.Recording == nil:
		return errors.New("change the name, the state, the limits or the recording requirement")
	case r.Recording != nil && (*r.Recording == "" || !r.Recording.Valid()):
		return errors.New("recording is preferred or required")
	case r.State != nil && *r.State != RunnerPoolSwitchActive && *r.State != RunnerPoolSwitchDisabled:
		return errors.New("state is active or disabled; delete a pool with DELETE")
	}
	var nameErr, limitsErr error
	if r.Name != nil {
		nameErr = types.ValidateRunnerPoolName(*r.Name)
	}
	if r.Limits != nil {
		limitsErr = r.Limits.Validate()
	}
	return errors.Join(nameErr, limitsErr)
}

// ListRunnerPools lists the pools the caller may use, judged for every run type each takes.
// Prefer ListRunnerPoolsPage, which also returns the server's truncation signal.
func (c *Client) ListRunnerPools(ctx context.Context) (RunnerPoolList, error) {
	return c.ListRunnerPoolsFor(ctx, "")
}

// ListRunnerPoolsPage is ListRunnerPools with the server's truncation signal: an administrator's
// list, which carries the oversight rows of everyone's user pools, stops at a ceiling and says so.
func (c *Client) ListRunnerPoolsPage(ctx context.Context) (list RunnerPoolList, truncated bool, err error) {
	list, truncated, _, err = c.ListRunnerPoolsAfter(ctx, "")
	return list, truncated, err
}

// ListRunnerPoolsAfter is one page of ListRunnerPools: cursor "" is the first page, and next is the
// cursor the server gave for the page after it, "" when there is none. Pass next back as cursor to
// read on.
func (c *Client) ListRunnerPoolsAfter(ctx context.Context, cursor string) (list RunnerPoolList, truncated bool, next string, err error) {
	path := "/api/v1/runner-pools"
	if cursor != "" {
		path += "?cursor=" + url.QueryEscape(cursor)
	}
	var hdr http.Header
	err = c.do(ctx, http.MethodGet, path, nil, &list, &hdr)
	return list, hdr.Get("X-Wardyn-Truncated") == "true", hdr.Get("X-Wardyn-Next-Cursor"), err
}

// ListRunnerPoolsFor lists the pools judged for one run type: a pool that refuses it is unavailable
// with runner_pool_run_type_not_allowed, and each pool's limits hold only that type. "" is every type;
// a value other than background or interactive is a 400 runner_pool_invalid.
func (c *Client) ListRunnerPoolsFor(ctx context.Context, runType RunnerPoolRunType) (RunnerPoolList, error) {
	return c.listPools(ctx, "/api/v1/runner-pools", runType)
}

// ListMyRunnerPools is ListRunnerPoolsFor over only the pools the caller may use: an administrator's
// list here omits the oversight rows of other people's user pools, so a user-scope row is the caller's own.
func (c *Client) ListMyRunnerPools(ctx context.Context, runType RunnerPoolRunType) (RunnerPoolList, error) {
	return c.listPools(ctx, "/api/v1/me/runner-pools", runType)
}

func (c *Client) listPools(ctx context.Context, path string, runType RunnerPoolRunType) (RunnerPoolList, error) {
	if runType != "" {
		path += "?run_type=" + url.QueryEscape(string(runType))
	}
	var out RunnerPoolList
	err := c.do(ctx, http.MethodGet, path, nil, &out)
	return out, err
}

// GetRunnerPool reads one pool the caller may use; a pool they may not use is a 404.
func (c *Client) GetRunnerPool(ctx context.Context, id uuid.UUID) (RunnerPool, error) {
	var out RunnerPool
	err := c.do(ctx, http.MethodGet, "/api/v1/runner-pools/"+id.String(), nil, &out)
	return out, err
}

// CreateRunnerPool adds an organization pool to the catalogue (admin).
func (c *Client) CreateRunnerPool(ctx context.Context, req CreateRunnerPoolRequest) (RunnerPool, error) {
	var out RunnerPool
	err := c.do(ctx, http.MethodPost, "/api/v1/runner-pools", req, &out)
	return out, err
}

// UpdateRunnerPool renames, switches or re-limits an organization pool (admin).
func (c *Client) UpdateRunnerPool(ctx context.Context, id uuid.UUID, req UpdateRunnerPoolRequest) (RunnerPool, error) {
	var out RunnerPool
	err := c.do(ctx, http.MethodPut, "/api/v1/runner-pools/"+id.String(), req, &out)
	return out, err
}

// DeleteRunnerPool tombstones an organization pool (admin). Runs bound to it keep their history.
func (c *Client) DeleteRunnerPool(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/runner-pools/"+id.String(), nil, nil)
}

// CreateMyRunnerPool creates a user pool of the caller's own.
func (c *Client) CreateMyRunnerPool(ctx context.Context, req CreateMyRunnerPoolRequest) (RunnerPool, error) {
	var out RunnerPool
	err := c.do(ctx, http.MethodPost, "/api/v1/me/runner-pools", req, &out)
	return out, err
}

// OwnRunnerPool is the caller's user pool named name (in any case), made when they have none, and
// whether it was just made. It reads only the pools the caller may use (GET /me/runner-pools), where a
// user-scope row is their own; an organization pool of the same name is not theirs to put a self-hosted
// runner in, so it is passed over.
func (c *Client) OwnRunnerPool(ctx context.Context, name string) (pool RunnerPool, created bool, err error) {
	list, err := c.ListMyRunnerPools(ctx, "")
	if err != nil {
		return pool, false, err
	}
	var ids []uuid.UUID
	for _, p := range list.Pools {
		if p.Scope == RunnerPoolUser && strings.EqualFold(p.Name, name) {
			ids = append(ids, p.ID)
		}
	}
	switch len(ids) {
	case 0:
		req := CreateMyRunnerPoolRequest{Name: name}
		if err = req.Validate(); err != nil {
			return pool, false, err
		}
		pool, err = c.CreateMyRunnerPool(ctx, req)
		return pool, err == nil, err
	case 1:
		pool, err = c.GetRunnerPool(ctx, ids[0])
		return pool, false, err
	}
	return pool, false, fmt.Errorf("%d of your pools are named %q; name it by id with `wardyn runner claim --pool <id>`", len(ids), name)
}

// UpdateMyRunnerPool renames, switches or re-limits one of the caller's own
// user pools; anyone else's answers as an unknown id does.
func (c *Client) UpdateMyRunnerPool(ctx context.Context, id uuid.UUID, req UpdateRunnerPoolRequest) (RunnerPool, error) {
	var out RunnerPool
	err := c.do(ctx, http.MethodPut, "/api/v1/me/runner-pools/"+id.String(), req, &out)
	return out, err
}

// DeleteMyRunnerPool tombstones one of the caller's own user pools.
func (c *Client) DeleteMyRunnerPool(ctx context.Context, id uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/runner-pools/"+id.String(), nil, nil)
}

// AddMyRunnerToPool puts the caller's own claimed self-hosted runner into one of
// their own user pools. Nobody adds a runner on another person's behalf.
func (c *Client) AddMyRunnerToPool(ctx context.Context, poolID, runnerID uuid.UUID) (RunnerPoolMember, error) {
	var out RunnerPoolMember
	err := c.do(ctx, http.MethodPut, "/api/v1/me/runner-pools/"+poolID.String()+"/runners/"+runnerID.String(), nil, &out)
	return out, err
}

// RemoveMyRunnerFromPool takes the caller's own runner out of a pool.
func (c *Client) RemoveMyRunnerFromPool(ctx context.Context, poolID, runnerID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/runner-pools/"+poolID.String()+"/runners/"+runnerID.String(), nil, nil)
}

// AddRunnerPoolRunner puts a claimed organisation runner into an organisation pool (admin), serving the
// Kubernetes namespace runsNamespace ("" for the runner's default). A runner serves each namespace for one
// pool only; one already serving it for another pool is refused with the server's sentence.
func (c *Client) AddRunnerPoolRunner(ctx context.Context, poolID, runnerID uuid.UUID, runsNamespace string) (RunnerPoolMember, error) {
	var out RunnerPoolMember
	var body any
	if runsNamespace != "" {
		body = struct {
			RunsNamespace string `json:"runs_namespace"`
		}{runsNamespace}
	}
	err := c.do(ctx, http.MethodPut, "/api/v1/runner-pools/"+poolID.String()+"/runners/"+runnerID.String(), body, &out)
	return out, err
}

// RemoveRunnerPoolRunner takes an organisation runner, in any state, out of an organisation pool (admin).
func (c *Client) RemoveRunnerPoolRunner(ctx context.Context, poolID, runnerID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/runner-pools/"+poolID.String()+"/runners/"+runnerID.String(), nil, nil)
}

// GetOrgRunnerPoolDefaults reads the organisation's default pool and barrier.
func (c *Client) GetOrgRunnerPoolDefaults(ctx context.Context) (RunnerPoolDefaults, error) {
	var out RunnerPoolDefaults
	err := c.do(ctx, http.MethodGet, "/api/v1/runner-pool-defaults", nil, &out)
	return out, err
}

// SetOrgRunnerPoolDefaults replaces the whole organisation document (admin), its default barrier
// included: a d without Barrier clears it, so read the document first to keep what you do not change.
// It never rewrites a person's own.
func (c *Client) SetOrgRunnerPoolDefaults(ctx context.Context, d RunnerPoolDefaults) (RunnerPoolDefaults, error) {
	var out RunnerPoolDefaults
	err := c.do(ctx, http.MethodPut, "/api/v1/runner-pool-defaults", d, &out)
	return out, err
}

// GetMyRunnerPoolDefaults reads the caller's own default pool; with none, a run
// that names no pool uses the organisation's.
func (c *Client) GetMyRunnerPoolDefaults(ctx context.Context) (RunnerPoolDefaults, error) {
	var out RunnerPoolDefaults
	err := c.do(ctx, http.MethodGet, "/api/v1/me/runner-pool-defaults", nil, &out)
	return out, err
}

// SetMyRunnerPoolDefaults sets the caller's own default pool, one they may use.
// A default only seeds a choice: it never grants a pool the caller could not choose.
func (c *Client) SetMyRunnerPoolDefaults(ctx context.Context, d RunnerPoolDefaults) (RunnerPoolDefaults, error) {
	var out RunnerPoolDefaults
	err := c.do(ctx, http.MethodPut, "/api/v1/me/runner-pool-defaults", d, &out)
	return out, err
}

// ClearMyRunnerPoolDefaults removes the caller's own default pool, so the
// organisation's applies again.
func (c *Client) ClearMyRunnerPoolDefaults(ctx context.Context) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/runner-pool-defaults", nil, nil)
}

// AddRunnerPoolRemoteRunner puts a remote-hosted runner this server is set up with into an
// organization pool (admin). It is held for a second human when another pool holds that runner under a
// use policy.
func (c *Client) AddRunnerPoolRemoteRunner(ctx context.Context, poolID uuid.UUID, remoteRunnerID string) (RunnerPoolMember, error) {
	var out RunnerPoolMember
	err := c.do(ctx, http.MethodPut, "/api/v1/runner-pools/"+poolID.String()+"/remote-runners/"+url.PathEscape(remoteRunnerID), nil, &out)
	return out, err
}

// RemoveRunnerPoolRemoteRunner takes a remote-hosted runner out of an organization pool (admin).
func (c *Client) RemoveRunnerPoolRemoteRunner(ctx context.Context, poolID uuid.UUID, remoteRunnerID string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/runner-pools/"+poolID.String()+"/remote-runners/"+url.PathEscape(remoteRunnerID), nil, nil)
}

// AddMyPoolRemoteRunner puts a remote-hosted runner into one of the caller's own user pools: one
// whose "Available to people's pools" policy admits the caller (ListMyRemoteRunners).
func (c *Client) AddMyPoolRemoteRunner(ctx context.Context, poolID uuid.UUID, remoteRunnerID string) (RunnerPoolMember, error) {
	var out RunnerPoolMember
	err := c.do(ctx, http.MethodPut, "/api/v1/me/runner-pools/"+poolID.String()+"/remote-runners/"+url.PathEscape(remoteRunnerID), nil, &out)
	return out, err
}

// RemoveMyPoolRemoteRunner takes a remote-hosted runner out of one of the caller's own user pools.
func (c *Client) RemoveMyPoolRemoteRunner(ctx context.Context, poolID uuid.UUID, remoteRunnerID string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/me/runner-pools/"+poolID.String()+"/remote-runners/"+url.PathEscape(remoteRunnerID), nil, nil)
}

// ListRunnerPoolMembers lists a pool's runners, both kinds, to whoever may read the pool: a user pool's
// owner, anyone who may use an organization pool, and an administrator or security admin (any pool).
// Another person's user pool is the unknown-id 404.
func (c *Client) ListRunnerPoolMembers(ctx context.Context, poolID uuid.UUID) ([]RunnerPoolMemberView, error) {
	var out []RunnerPoolMemberView
	err := c.do(ctx, http.MethodGet, "/api/v1/runner-pools/"+poolID.String()+"/members", nil, &out)
	return out, err
}

// RunnerPoolUsePolicyRequest sets who may use an organization pool. Revision, when given, is the pool
// revision the caller read: a pool changed since then is refused as stale.
type RunnerPoolUsePolicyRequest struct {
	Revision *int64              `json:"revision,omitempty"`
	Subjects []RunnerPoolSubject `json:"subjects"`
}

// GetRunnerPoolUsePolicy reads an organization pool's use policy (admin or security admin). A pool with
// no policy answers with no subjects and a zero UpdatedAt; Revision is the pool's current revision, the
// one a set names. A user pool has none and is refused.
func (c *Client) GetRunnerPoolUsePolicy(ctx context.Context, poolID uuid.UUID) (RunnerPoolUsePolicy, error) {
	var out RunnerPoolUsePolicy
	err := c.do(ctx, http.MethodGet, "/api/v1/runner-pools/"+poolID.String()+"/use-policy", nil, &out)
	return out, err
}

// SetRunnerPoolUsePolicy replaces who may use an organization pool (admin or security admin). A held
// write returns a *PendingApprovalError naming the change.
func (c *Client) SetRunnerPoolUsePolicy(ctx context.Context, poolID uuid.UUID, req RunnerPoolUsePolicyRequest) (RunnerPoolUsePolicy, error) {
	var out RunnerPoolUsePolicy
	err := c.do(ctx, http.MethodPut, "/api/v1/runner-pools/"+poolID.String()+"/use-policy", req, &out)
	return out, err
}

// ClearRunnerPoolUsePolicy removes the use policy, so everyone who may launch on organization pools may
// use the pool again. Held like a set.
func (c *Client) ClearRunnerPoolUsePolicy(ctx context.Context, poolID uuid.UUID) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/runner-pools/"+poolID.String()+"/use-policy", nil, nil)
}
