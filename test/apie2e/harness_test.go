// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package apie2e is a black-box, end-to-end test of the Wardyn control plane's
// PUBLIC surface. Unlike internal/api's white-box tests (which reach into the
// Server struct and drive httptest.NewRecorder directly), every test here boots
// the REAL server over a real httptest.NewServer and drives it through the
// public Go SDK (pkg/client) pointed at the test server's URL. The only
// non-fakes that must be faked are the things that need real external systems:
//
//   - the sandbox runner (CreateSandbox/Exec/Wait) — a deterministic in-package
//     fakeRunner drives the run lifecycle so a run can reach COMPLETED;
//   - the at-rest secret store — an in-process memSecrets so api_key
//     injection-resolve works without a real KMS/age key;
//   - the GitHub installation-token minter — broker.FakeGitHubMinter so an
//     approval-gated github_token grant can actually mint.
//
// EVERYTHING ELSE is the real production code: the real broker
// (broker.New over broker.NewPgxStore), the real approval FSM service (the
// adapter copied verbatim from cmd/wardynd/adapters.go — that package is `main`
// and cannot be imported), the real embedded identity provider, the real chi
// router + middleware, and a live Postgres (db.Connect + db.Migrate).
//
// Substrate: live Postgres. Guarded by WARDYN_TEST_PG; skipped cleanly when unset
// and PASSES when set. Run:
//
//	WARDYN_TEST_PG="postgres://wardyn:wardyn@localhost:55432/wardyn_apie2e?sslmode=disable" \
//	  go test ./test/apie2e/...
package apie2e

import (
	"bytes"
	"context"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/identity/embedded"
	"github.com/cjohnstoniv/wardyn/internal/identity/identitytest"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// adminToken is the bearer token the harness configures on the real server and
// the SDK presents on every admin call.
const adminToken = "apie2e-admin-token"

// trustDomain matches the canonical pg harness in internal/api.
const trustDomain = "wardyn.local"

// internalAudience is the audience run tokens are minted/verified against. It
// must match internal/api's unexported constant ("wardyn-internal"); the harness
// mints its own run tokens for the run-token-gated internal endpoints so it
// re-declares the value here (kept in lockstep with internal/api/server.go).
const internalAudience = "wardyn-internal"

// in-process secret store

// memSecrets is a minimal secretstore.Store backed by an in-memory map. It
// mirrors the fake in internal/api/injection_test.go so api_key injection-
// resolve works without a real at-rest secret backend (age/KMS). Values are
// write-only from the API's perspective; this map is the at-rest store the
// broker resolves against.
// m is the OPERATOR namespace (owner == "") — every existing literal in this
// package keeps behaving exactly as before For existed. owned holds every
// non-"" owner's rows, lazily allocated by For so every view derived from the
// same root shares it.
type memSecrets struct {
	owner string
	m     map[string][]byte
	owned map[string]map[string][]byte
}

func newMemSecrets() *memSecrets { return &memSecrets{m: map[string][]byte{}} }

func (s *memSecrets) Name() string { return "mem" }
func (s *memSecrets) Put(_ context.Context, name string, v []byte) error {
	if s.owner == "" {
		s.m[name] = v
		return nil
	}
	if s.owned[s.owner] == nil {
		s.owned[s.owner] = map[string][]byte{}
	}
	s.owned[s.owner][name] = v
	return nil
}
func (s *memSecrets) Get(_ context.Context, name string) ([]byte, error) {
	if s.owner != "" {
		if v, ok := s.owned[s.owner][name]; ok {
			return v, nil
		}
		// Fall through to the operator row below — the owner-view fallback.
	}
	v, ok := s.m[name]
	if !ok {
		return nil, os.ErrNotExist
	}
	return v, nil
}
func (s *memSecrets) Delete(_ context.Context, name string) error {
	if s.owner == "" {
		delete(s.m, name)
		return nil
	}
	delete(s.owned[s.owner], name)
	return nil
}
func (s *memSecrets) List(_ context.Context) ([]string, error) {
	src := s.m
	if s.owner != "" {
		src = s.owned[s.owner]
	}
	out := make([]string, 0, len(src))
	for k := range src {
		out = append(out, k)
	}
	return out, nil
}

func (s *memSecrets) DeleteEverywhere(_ context.Context, names []string) (int, error) {
	n := 0
	for _, rows := range append([]map[string][]byte{s.m}, slices.Collect(maps.Values(s.owned))...) {
		for _, name := range names {
			if _, ok := rows[name]; ok {
				delete(rows, name)
				n++
			}
		}
	}
	return n, nil
}

func (s *memSecrets) Holders(context.Context, []string) (map[string][]string, error) {
	return nil, nil
}

// For returns an owner-scoped view sharing the same backing maps as s — see
// secretstore.Store.For's doc comment for the fallback/isolation contract
// this mirrors.
func (s *memSecrets) For(owner string) secretstore.Store {
	if s.owned == nil {
		s.owned = map[string]map[string][]byte{}
	}
	return &memSecrets{owner: owner, m: s.m, owned: s.owned}
}

// approval service adapter (copied from cmd/wardynd/adapters.go)
//
// cmd/wardynd is package `main`, so its approvalStore and approvalService
// cannot be imported. They are copied here verbatim, including every optional
// capability the api handlers type-assert for (the pagers, the counts, the
// escalation readers), so the e2e server runs the SAME approval service the
// daemon runs and a handler that gains a capability branch is exercised, not
// silently taken down its fallback path. Keep the two in step.

// approvalStore satisfies the narrow approval.Store interface: the embedded
// store.PG carries the four CRUD methods verbatim, and only Record is adapted.
//
// FIX #5: rec is an audit.Recorder (the masked + SIEM-fanout recorder, maskedRec),
// NOT a plain store.Recorder. The approval FSM used to record decide/expire events
// straight to Postgres via store.Recorder, bypassing masking and the file/webhook/
// syslog sinks. Holding the interface here lets main.go inject maskedRec so those
// events fan out to SIEM exactly like idp/broker events. (store.PG has no Record
// method, so this one can never be shadowed back to the plain store recorder.)
type approvalStore struct {
	store.PG
	rec audit.Recorder
}

func (a approvalStore) Record(ctx context.Context, ev types.AuditEvent) error {
	return a.rec.Record(ctx, ev)
}

// RecordBatch hands a batch to the recorder in one call, as the daemon's approvalStore does.
func (a approvalStore) RecordBatch(ctx context.Context, evs []types.AuditEvent) error {
	return audit.RecordBatch(ctx, a.rec, evs)
}

var _ approval.Store = approvalStore{}

// approvalService implements api.ApprovalService over the approval FSM package.
// FIX #5: st.rec is the masked+fanout audit.Recorder (maskedRec), so decide
// events recorded by the FSM reach SIEM sinks, not just Postgres.
type approvalService struct {
	st approvalStore
}

func (s *approvalService) Request(ctx context.Context, req types.ApprovalRequest) (types.ApprovalRequest, error) {
	return approval.RequestApproval(ctx, s.st, req)
}
func (s *approvalService) Rejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	return approval.Rejoin(ctx, s.st, id, runID, kind)
}
func (s *approvalService) Decide(ctx context.Context, id uuid.UUID, decidedByType types.ActorType, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	return approval.Decide(ctx, s.st, id, decidedByType, decision)
}
func (s *approvalService) ApprovalPolicyStamp(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return s.st.ApprovalPolicyStamp(ctx, runID, kind)
}
func (s *approvalService) ReconcilePolicyStale(ctx context.Context, ap types.ApprovalRequest) (types.ApprovalRequest, error) {
	return approval.ReconcilePolicyStale(ctx, s.st, ap)
}
func (s *approvalService) ClosePolicyStaleForRun(ctx context.Context, runID uuid.UUID, gen int) (int, <-chan struct{}, error) {
	return approval.ClosePolicyStaleForRun(ctx, s.st, runID, gen)
}
func (s *approvalService) CloseStale(ctx context.Context, id uuid.UUID, byType types.ActorType, by, reason string) (types.ApprovalRequest, error) {
	return approval.CloseStale(ctx, s.st, id, byType, by, reason)
}
func (s *approvalService) Get(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	return s.st.GetApproval(ctx, id)
}
func (s *approvalService) List(ctx context.Context, state types.ApprovalState) ([]types.ApprovalRequest, error) {
	return s.st.ListApprovals(ctx, state)
}
func (s *approvalService) CancelForRun(ctx context.Context, runID uuid.UUID, reason string) (map[string]int, error) {
	return approval.CancelForRun(ctx, s.st, runID, reason)
}
func (s *approvalService) ExpireOne(ctx context.Context, id uuid.UUID, actor, reason string) error {
	return approval.ExpireOne(ctx, s.st, id, actor, reason)
}
func (s *approvalService) CountForRun(ctx context.Context, runID uuid.UUID) (int, error) {
	return s.st.CountApprovalsForRun(ctx, runID)
}
func (s *approvalService) CountForMCPSandbox(ctx context.Context, runID uuid.UUID, key string) (int, error) {
	return s.st.CountMCPSandboxApprovals(ctx, runID, key)
}
func (s *approvalService) TakeOver(ctx context.Context, id uuid.UUID, holder string) (types.ApprovalRequest, string, error) {
	return s.st.TakeOverApproval(ctx, id, holder)
}
func (s *approvalService) HandBack(ctx context.Context, id uuid.UUID, holder string, at time.Time) (types.ApprovalRequest, error) {
	return s.st.HandBackApproval(ctx, id, holder, at)
}

// ListApprovalsPage is the OPTIONAL paged lister the api handler type-asserts
// for (same pattern as store.Pager): the console polls four single-state lists
// every 10s and decided approvals are never deleted, so the unpaged read grew
// with deployment age. Promoted from the embedded store.PG; pure delegation,
// like List — the approval FSM owns decisions, not reads.
func (s *approvalService) ListApprovalsPage(ctx context.Context, state types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error) {
	return s.st.ListApprovalsPage(ctx, state, p)
}

// ListApprovalsPageByRunCreator is item 2 / M2's ownership-scoped analogue of
// ListApprovalsPage above — the api handler type-asserts for it (same
// optional-capability pattern as store.Pager) to serve a member's unscoped
// GET /approvals fail-closed rather than fail-open. Pure delegation, promoted
// from the embedded store.PG exactly like ListApprovalsPage.
func (s *approvalService) ListApprovalsPageByRunCreator(ctx context.Context, createdBy string, state types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error) {
	return s.st.ListApprovalsPageByRunCreator(ctx, createdBy, state, p)
}

var _ store.ApprovalsByRunCreatorPager = (*approvalService)(nil)

// ListApprovalsPageByRun is the ?run_id= analogue — the shape the CLI and the
// console's run detail page poll. Without this delegation the handler's
// type-assert misses and a run-scoped list falls back to reading EVERY approval
// row in the deployment and filtering in Go (F072). Pure delegation, promoted
// from the embedded store.PG exactly like ListApprovalsPage.
func (s *approvalService) ListApprovalsPageByRun(ctx context.Context, runID uuid.UUID, state types.ApprovalState, p store.Page) ([]types.ApprovalRequest, error) {
	return s.st.ListApprovalsPageByRun(ctx, runID, state, p)
}

var _ store.ApprovalsByRunPager = (*approvalService)(nil)

// ListPendingApprovalsForRuns is #1197's attention-projection read: the api
// handler type-asserts for it on s.cfg.Approvals (not s.cfg.Store — see that
// lane's own finding on where this capability belongs), the same
// optional-capability pattern as the two pagers above. Pure delegation,
// promoted from the embedded store.PG.
func (s *approvalService) ListPendingApprovalsForRuns(ctx context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	return s.st.ListPendingApprovalsForRuns(ctx, runIDs)
}

// CountPendingApprovals / CountPendingApprovalsByRunCreator back
// GET /me/attention's pending_approvals count in each view — counted in the
// database rather than listed, the same fix CountApprovalsForRun's own doc
// argues for. Pure delegation, promoted from the embedded store.PG.
func (s *approvalService) CountPendingApprovals(ctx context.Context) (int, error) {
	return s.st.CountPendingApprovals(ctx)
}

func (s *approvalService) CountPendingApprovalsByRunCreator(ctx context.Context, createdBy string) (int, error) {
	return s.st.CountPendingApprovalsByRunCreator(ctx, createdBy)
}

var _ store.ApprovalsForRunsPager = (*approvalService)(nil)

// ListDecidedAlwaysEgressPage is the leader-term heal's narrow, keyset-paged
// read of decided `always` egress verdicts; the api heal type-asserts for it on
// s.cfg.Approvals and errors without it. Pure delegation, promoted from the
// embedded store.PG.
func (s *approvalService) ListDecidedAlwaysEgressPage(ctx context.Context, state types.ApprovalState, afterRequestedAt time.Time, afterID uuid.UUID, limit int) ([]types.ApprovalRequest, error) {
	return s.st.ListDecidedAlwaysEgressPage(ctx, state, afterRequestedAt, afterID, limit)
}

var _ store.DecidedAlwaysEgressPager = (*approvalService)(nil)

// ApprovalEscalations / ApprovalNotifyChannelStats back the approvals list's escalation chips and
// GET /approval-notify/status. Pure delegation, promoted from the embedded store.PG.
func (s *approvalService) ApprovalEscalations(ctx context.Context, ids []uuid.UUID, now time.Time) (map[uuid.UUID]types.ApprovalEscalation, error) {
	return s.st.ApprovalEscalations(ctx, ids, now)
}

func (s *approvalService) ApprovalNotifyChannelStats(ctx context.Context, now time.Time) ([]types.ApprovalNotifyChannelStat, error) {
	return s.st.ApprovalNotifyChannelStats(ctx, now)
}

var _ store.ApprovalNotifyReader = (*approvalService)(nil)

// fake runner

// fakeRunner is an in-package runner.Runner that lets the e2e tests drive the
// run lifecycle deterministically. It mirrors the shape of the fake in
// internal/api/interactive_test.go but is tunable per test:
//
//   - CreateSandbox returns a deterministic ref and records the spec.
//   - Exec records the call (the agent process "started").
//   - Wait BLOCKS on a per-test gate until release is signalled, then returns
//     waitExit. A test releases it with releaseWait to make a run reach its
//     terminal state (COMPLETED on exit 0) so the completion watcher fires the
//     end-to-end revokeRunCascade.
//
// All methods are safe for concurrent use (the completion watcher runs Wait on
// a detached goroutine).
type fakeRunner struct {
	// waitExit is the exit code Wait returns once released (0 => COMPLETED). Set
	// before the runner is used; not mutated concurrently.
	waitExit int
	// gate releases a blocked Wait; closed by releaseWait. nil => Wait blocks on
	// ctx only (used where no completion is desired).
	gate chan struct{}

	// mu guards the call counters, which the detached completion-watcher
	// goroutine writes (StopSandbox) while the test reads (race-clean).
	mu          sync.Mutex
	createCalls int
	execCalls   int
	stopCalls   int
	killCalls   int
	// specs is every SandboxSpec CreateSandbox was handed, in order — what
	// dispatch told the sandbox (its env above all).
	specs []runner.SandboxSpec
}

func newFakeRunner() *fakeRunner {
	return &fakeRunner{gate: make(chan struct{})}
}

// releaseWait unblocks the run's completion Wait exactly once so the completion
// watcher can advance the run to its terminal state.
func (f *fakeRunner) releaseWait() { close(f.gate) }

func (f *fakeRunner) Name() string { return "fake" }

// Measure implements runner.Measurer, as the Docker and Kubernetes substrates do: the stand-in says what
// it has, so the boot step proposes its limits. A runner that measures nothing gets none and takes no
// run. The size is the largest whose proposal the limits allow (a thousand runs at once), so runs left
// by earlier tests in a shared database never fill it.
func (f *fakeRunner) Measure(context.Context) (types.RunnerAmounts, error) {
	return types.RunnerAmounts{CPUMillis: 2 * types.RunnerPoolCPUMillisMax, MemoryMiB: 2 * types.RunnerPoolMemoryMiBMax, DiskMiB: 2 * types.RunnerPoolDiskMiBMax}, nil
}

func (f *fakeRunner) Capabilities(context.Context) (runner.Capabilities, error) {
	return runner.Capabilities{
		Driver:             "fake",
		ConfinementClasses: []types.ConfinementClass{types.CC1, types.CC2, types.CC3},
		StructuralEgress:   true,
	}, nil
}

func (f *fakeRunner) CreateSandbox(_ context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	f.mu.Lock()
	f.createCalls++
	f.specs = append(f.specs, spec)
	f.mu.Unlock()
	// A hash, as every driver at the readback release answers; no proxy reports here, so the start
	// recorded against it stays pending and the run runs.
	return runner.Sandbox{Ref: "fake-" + spec.RunID.String(), Driver: "fake", EnforcedClass: spec.ConfinementClass,
		ProxyConfigSHA256: fakeProxyConfigSHA256}, nil
}

// fakeProxyConfigSHA256 is the hash fakeRunner's creates answer.
const fakeProxyConfigSHA256 = "ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff"

func (f *fakeRunner) Exec(context.Context, string, []string) (string, error) {
	f.mu.Lock()
	f.execCalls++
	f.mu.Unlock()
	return "fake-exec-id", nil
}

// Wait blocks until the per-run gate is released (then returns waitExit) or the
// detached context is cancelled. Honouring ctx prevents a hung goroutine at
// test teardown.
func (f *fakeRunner) Wait(ctx context.Context, _ string) (int, error) {
	if f.gate == nil {
		<-ctx.Done()
		return 0, ctx.Err()
	}
	select {
	case <-f.gate:
		return f.waitExit, nil
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}

func (f *fakeRunner) Attach(context.Context, string, runner.AttachOptions) (runner.Session, error) {
	return nil, context.Canceled
}
func (f *fakeRunner) ExecStream(context.Context, string, runner.ExecSpec) (*runner.ExecSession, error) {
	return nil, runner.ErrExecStreamUnsupported
}
func (f *fakeRunner) Status(context.Context, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (f *fakeRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (f *fakeRunner) StopSandbox(context.Context, string) error {
	f.mu.Lock()
	f.stopCalls++
	f.mu.Unlock()
	return nil
}
func (f *fakeRunner) KillSandbox(context.Context, string) error {
	f.mu.Lock()
	f.killCalls++
	f.mu.Unlock()
	return nil
}

// specFor is the SandboxSpec dispatched for runID, if CreateSandbox saw one.
func (f *fakeRunner) specFor(runID uuid.UUID) (runner.SandboxSpec, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.specs {
		if s.RunID == runID {
			return s, true
		}
	}
	return runner.SandboxSpec{}, false
}

// stopCount returns the StopSandbox call count under the lock (race-clean read
// for the test, which races the detached completion watcher).
func (f *fakeRunner) stopCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stopCalls
}

var _ runner.Runner = (*fakeRunner)(nil)

// harness

// harness is one fully-wired, black-box-testable control plane: the real server
// behind an httptest server, a live pool, the real broker + approval service,
// and the SDK client pointed at the server with the admin token.
type harness struct {
	t       *testing.T
	pool    *pgxpool.Pool
	srv     *httptest.Server
	api     *api.Server
	sdk     *client.Client
	broker  *broker.Broker
	idp     *embedded.Provider
	secrets *memSecrets
	gh      *broker.FakeGitHubMinter
	runner  *fakeRunner
}

// harnessOpts tunes the wiring per flow.
type harnessOpts struct {
	// withRunner wires the fakeRunner so runs are dispatched and the completion
	// watcher runs. nil => headless (runs stay PENDING, no watcher).
	withRunner *fakeRunner
	// defaultPolicy overrides the server's DefaultPolicy. Zero value uses a
	// sensible CC2 default with api.anthropic.com allowed.
	defaultPolicy *types.RunPolicySpec
	// recordingStore, when non-nil, wires the session-recording upload/serve
	// surfaces. nil => those routes are not mounted.
	recordingStore recording.Store
}

// newHarness boots the real control plane end-to-end. Guarded by WARDYN_TEST_PG;
// skips cleanly when unset (the ONLY allowed skip — the substrate is genuinely
// absent). When set the server, broker, approval service and SDK are all real.
func newHarness(t *testing.T, opts harnessOpts) *harness {
	t.Helper()
	dsn := os.Getenv("WARDYN_TEST_PG")
	if dsn == "" {
		t.Skip("WARDYN_TEST_PG not set; skipping apie2e black-box test")
	}
	ctx := context.Background()
	pool, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if err := db.Migrate(ctx, pool); err != nil {
		pool.Close()
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(pool.Close)

	// Real audit recorder: the pg store is the append-only system of record, so
	// control-plane audit events are queryable through GET /api/v1/audit.
	rec := store.Recorder{Pool: pool}

	idp, err := embedded.New(nil, trustDomain, identitytest.NewMemRevocationStore(), rec)
	if err != nil {
		t.Fatalf("embedded.New: %v", err)
	}

	secrets := newMemSecrets()
	gh := &broker.FakeGitHubMinter{Token: "ghs_apie2e"}

	// REAL broker over a real pgx store, real secret store, real audit, real
	// identity, and a fake github minter (the only external dependency).
	brk := broker.New(broker.NewPgxStore(pool), secrets, rec, idp, gh)

	approvals := &approvalService{st: approvalStore{PG: store.NewPG(pool), rec: rec}}

	policy := types.RunPolicySpec{
		AllowedDomains:      []string{"api.anthropic.com"},
		MinConfinementClass: types.CC2,
	}
	if opts.defaultPolicy != nil {
		policy = *opts.defaultPolicy
	}

	cfg := api.Config{
		Store:           store.NewPG(pool),
		Identity:        idp,
		Approvals:       approvals,
		Broker:          brk,
		Audit:           rec,
		AdminToken:      adminToken,
		TrustDomain:     trustDomain,
		DefaultPolicy:   policy,
		Secrets:         secrets,
		ControlPlaneURL: "http://wardynd:8080",
		// BaseCtx must outlive a request so the detached completion watcher is
		// not cancelled the moment a create-run handler returns. Bind it to a
		// context cancelled at test cleanup.
		BaseCtx: newCleanupCtx(t),
	}
	if opts.withRunner != nil {
		cfg.Runner = opts.withRunner
	}
	if opts.recordingStore != nil {
		cfg.RecordingStore = opts.recordingStore
	}

	apiSrv := api.New(cfg)
	// The boot step wardynd runs before it serves: the remote-provided pool of the configured executors.
	if err := apiSrv.BootstrapRunnerPools(ctx); err != nil {
		t.Fatalf("bootstrap runner pools: %v", err)
	}
	ts := httptest.NewServer(apiSrv.Handler())
	t.Cleanup(ts.Close)

	sdk := client.New(ts.URL, adminToken)

	return &harness{
		t:       t,
		pool:    pool,
		srv:     ts,
		api:     apiSrv,
		sdk:     sdk,
		broker:  brk,
		idp:     idp,
		secrets: secrets,
		gh:      gh,
		runner:  opts.withRunner,
	}
}

// securityAdminClient inserts an api_tokens row for a security admin with its own principal and email
// and returns an SDK client that presents that token: a person, not the shared admin token, so the
// server treats its writes as one human's and applies four-eyes rules to them. The row is minted
// through the same store write the per-user token route uses.
func (h *harness) securityAdminClient(principal, email string) *client.Client {
	h.t.Helper()
	raw := "wdn_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	complete := false
	if _, err := store.NewPG(h.pool).CreateAPIToken(context.Background(), types.APIToken{
		ID: uuid.New(), Principal: principal, Email: email, Role: "security_admin", UserType: types.UserTypeStandard,
		Name: "apie2e " + principal, GroupsTruncated: &complete,
	}, raw); err != nil {
		h.t.Fatalf("insert security_admin token for %s: %v", principal, err)
	}
	return client.New(h.srv.URL, raw)
}

// newCleanupCtx returns a context cancelled at test cleanup. The completion
// watcher derives its detached lifetime from this; cancelling it at teardown
// stops any in-flight Wait goroutine so the test does not leak one.
func newCleanupCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	return ctx
}

// mintRunToken mints a real run identity token (internal audience) so the
// harness can drive the run-token-gated INTERNAL endpoints (decisions, mint,
// injection) directly over HTTP — the black-box analogue of a sidecar.
func (h *harness) mintRunToken(runID uuid.UUID) string {
	h.t.Helper()
	id, err := h.idp.MintRunIdentity(context.Background(), runID, "alice@example.com", "", internalAudience, false)
	if err != nil {
		h.t.Fatalf("mint run identity: %v", err)
	}
	return id.Token
}

// callerClaims builds the identity claims for a run, as the broker would see
// them after token verification. Used by the approvals flow test to call the
// REAL broker.MintForGrant in the approval-gated transaction (mint is only
// reachable with run-token claims, never the admin SDK surface).
func (h *harness) callerClaims(runID uuid.UUID) *identity.Claims {
	return &identity.Claims{
		RunID:    runID,
		SPIFFEID: "spiffe://" + trustDomain + "/agent-run/" + runID.String(),
	}
}

// doRaw sends a bearer-authed HTTP request and returns the status + raw body
// string. An empty bearer sends no Authorization header; a nil body sends
// none. Content-Type/Accept are always set to application/json: neither is
// enforced server-side (the recording upload route explicitly ignores
// Content-Type; only an Accept containing "text/event-stream" is special-cased
// elsewhere), so sending them unconditionally is safe for every caller,
// including the raw asciicast upload in putRaw.
func doRaw(t *testing.T, method, url, bearer string, body []byte) (int, string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, r)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return resp.StatusCode, string(raw)
}

// doAdmin is doRaw with the admin token.
func doAdmin(t *testing.T, method, url string, body []byte) (int, []byte) {
	t.Helper()
	status, raw := doRaw(t, method, url, adminToken, body)
	return status, []byte(raw)
}

// waitFor polls fn until it returns true or the deadline elapses. Used to wait
// on the detached completion watcher (which advances run state asynchronously).
func waitFor(t *testing.T, d time.Duration, fn func() bool) bool {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if fn() {
			return true
		}
		time.Sleep(10 * time.Millisecond)
	}
	return fn()
}
