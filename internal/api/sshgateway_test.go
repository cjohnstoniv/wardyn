// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// In-process integration test for the SSH gateway (C2): a real x/crypto/ssh
// CLIENT dials a real net.Listener wired to this package's own
// ServeSSHGateway, against a fake Runner (fake ExecStream/Attach) and an
// in-memory Store. No daemons, no docker, no real sandbox — the gateway
// protocol logic (auth/authz, channel dispatch, the exec/sftp/forward
// bridges) is the thing under test, per the C5-later-lane gate.
package api

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// fakes

// sshMemStore is a minimal in-memory store.Store for this test: only the
// methods the gateway's auth/channel path touches are implemented; every
// other Store method panics via the embedded nil store.Store — the
// grantsStore/notFoundStore convention (sshkey_test.go, groundtruth_test.go).
type sshMemStore struct {
	store.Store
	mu   sync.Mutex
	runs map[uuid.UUID]types.AgentRun
	keys map[string]types.SSHPublicKey // by fingerprint
	// profiles answers ListGovernanceUnits: the limits of the profile a
	// run was created under (governance_run_doors_test.go).
	profiles []types.GovernanceUnit
	// profilesErr, when set, is ListGovernanceUnits' answer instead.
	profilesErr error
	// policy is the run policy QueryAuditEvents answers as the run's recorded envelope (the zero value has no
	// data_out rule); policyErr fails the read, and noPolicy answers no envelope at all (data_out_test.go).
	policy    types.RunPolicySpec
	policyErr error
	noPolicy  bool
}

// QueryAuditEvents answers the run's run.policy.resolve envelope, which the gateway reads for its data_out rule.
func (s *sshMemStore) QueryAuditEvents(_ context.Context, runID uuid.UUID, _ int) ([]types.AuditEvent, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.policyErr != nil || s.noPolicy {
		return nil, s.policyErr
	}
	data, _ := json.Marshal(s.policy)
	return []types.AuditEvent{{ID: uuid.New(), RunID: &runID, Action: "run.policy.resolve", Outcome: "success", Data: data}}, nil
}

func newSSHMemStore() *sshMemStore {
	return &sshMemStore{runs: map[uuid.UUID]types.AgentRun{}, keys: map[string]types.SSHPublicKey{}}
}

func (s *sshMemStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return types.AgentRun{}, store.ErrNotFound
	}
	return r, nil
}

func (s *sshMemStore) TouchRun(context.Context, uuid.UUID) error { return nil }

func (s *sshMemStore) GetSSHKeyByFingerprint(_ context.Context, fp string) (types.SSHPublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[fp]
	if !ok {
		return types.SSHPublicKey{}, store.ErrNotFound
	}
	return k, nil
}

func (s *sshMemStore) putRun(r types.AgentRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.runs[r.ID] = r
}

func (s *sshMemStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}

func (s *sshMemStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.profilesErr != nil {
		return nil, s.profilesErr
	}
	return slices.Clone(s.profiles), nil
}

func (s *sshMemStore) putKey(k types.SSHPublicKey) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.keys[k.Fingerprint] = k
}

// AddSSHKey/ListSSHKeysByPrincipal/DeleteSSHKey complete sshMemStore's
// store.Store surface for the REST-layer tests (sshkeys_test.go), mirroring
// store_sshkeys.go's PG semantics: fingerprint-PK conflict, principal-scoped
// list, owner-scoped delete (ErrNotFound on someone else's key — no
// existence leak).
func (s *sshMemStore) AddSSHKey(_ context.Context, k types.SSHPublicKey) (types.SSHPublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.keys[k.Fingerprint]; exists {
		return types.SSHPublicKey{}, store.ErrConflict
	}
	s.keys[k.Fingerprint] = k
	return k, nil
}

func (s *sshMemStore) ListSSHKeysByPrincipal(_ context.Context, principal string) ([]types.SSHPublicKey, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []types.SSHPublicKey{}
	for _, k := range s.keys {
		if k.Principal == principal {
			out = append(out, k)
		}
	}
	return out, nil
}

func (s *sshMemStore) DeleteSSHKey(_ context.Context, fingerprint, principal string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k, ok := s.keys[fingerprint]
	if !ok || k.Principal != principal {
		return store.ErrNotFound
	}
	delete(s.keys, fingerprint)
	return nil
}

// sshMemStore: a paused run's resume re-checks the owner's capabilities (extendRefusal), with no grant rows and every kind off.
func (*sshMemStore) ListCapabilityGrants(context.Context) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (*sshMemStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return nil, nil
}

// GetCapabilityEnforcement and ListCapabilityGrantsFor are the two reads
// handleAddSSHKey's capFeature gate makes (denyUserCapability ->
// capSeamAllowed). No enforcement row and no grants: capFeature is a
// narrowing kind, so this test's door stays open exactly as before the gate
// was added.
func (s *sshMemStore) GetCapabilityEnforcement(context.Context) (map[string]bool, error) {
	return map[string]bool{}, nil
}

func (s *sshMemStore) ListCapabilityGrantsFor(context.Context, []string, []string, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}

func (s *sshMemStore) ListGroupDenyGrants(context.Context, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}

// No "Available to" restriction (#612): capFeature is restrictable, so the
// resolver reads the set before it decides.
func (s *sshMemStore) ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error) {
	return map[string]map[string]bool{}, nil
}

// sshFakeRunner is Attach/ExecStream-capable (the brief's explicit "fake
// ExecStream/Attach" ask); the rest of runner.Runner is unused by this test
// and errors loudly if reached. execFn/attachFn are set per (sub)test to
// exactly the behavior that test needs — a pluggable factory rather than a
// pile of mode fields.
type sshFakeRunner struct {
	mu       sync.Mutex
	attachFn func() (runner.Session, error)
	execFn   func(spec runner.ExecSpec) (*runner.ExecSession, error)
	lastArgv []string
	lastEnv  []string
	// diskEnforcement lets a (sub)test model a substrate that actually binds
	// disk_mib (run_resources_test.go's RL-13 cases). The zero value ("")
	// reads as StorageEnforcementNone, unchanged from every test written before
	// this field existed.
	diskEnforcement types.StorageEnforcement
}

func (f *sshFakeRunner) Name() string { return "ssh-fake" }
func (f *sshFakeRunner) Capabilities(context.Context) (runner.Capabilities, error) {
	return runner.Capabilities{Driver: "ssh-fake", EphemeralDiskEnforcement: f.diskEnforcement}, nil
}
func (f *sshFakeRunner) CreateSandbox(context.Context, runner.SandboxSpec) (runner.Sandbox, error) {
	return runner.Sandbox{}, errors.New("not used by this test")
}
func (f *sshFakeRunner) Exec(context.Context, string, []string) (string, error) {
	return "", errors.New("not used by this test")
}
func (f *sshFakeRunner) Wait(context.Context, string) (int, error) {
	return 0, errors.New("not used by this test")
}
func (f *sshFakeRunner) Status(context.Context, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (f *sshFakeRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return runner.Status{State: types.RunRunning}, nil
}
func (f *sshFakeRunner) StopSandbox(context.Context, string) error { return nil }
func (f *sshFakeRunner) KillSandbox(context.Context, string) error { return nil }

func (f *sshFakeRunner) Attach(context.Context, string, runner.AttachOptions) (runner.Session, error) {
	f.mu.Lock()
	fn := f.attachFn
	f.mu.Unlock()
	if fn == nil {
		return newFakeShellSession(), nil
	}
	return fn()
}

func (f *sshFakeRunner) ExecStream(_ context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	f.mu.Lock()
	f.lastArgv = spec.Argv
	f.lastEnv = spec.Env
	fn := f.execFn
	f.mu.Unlock()
	if fn == nil {
		return nil, runner.ErrExecStreamUnsupported
	}
	return fn(spec)
}

func (f *sshFakeRunner) lastCall() ([]string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastArgv, f.lastEnv
}

var _ runner.Runner = (*sshFakeRunner)(nil)

// fakeExecSession backs ExecStream with UNBUFFERED io.Pipes, mirroring the
// real docker driver's demux (runner/docker/session.go) — so a gateway
// bridge that forgot to drain Stderr BEFORE reading Stdout would genuinely
// deadlock a caller of this fake, exactly the HARD CONTRACT the brief calls
// out (this is what TestSSHGateway_StderrDrainedBeforeStdout pins). stderrMsg
// is written BEFORE any Stdout byte, matching sftp-server's own error-path
// ordering.
func fakeExecSession(stdoutMsg, stderrMsg string, exitCode int) *runner.ExecSession {
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	go func() {
		if stderrMsg != "" {
			_, _ = io.WriteString(stderrW, stderrMsg)
		}
		if stdoutMsg != "" {
			_, _ = io.WriteString(stdoutW, stdoutMsg)
		}
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}()
	return &runner.ExecSession{
		Stdout: stdoutR,
		Stderr: stderrR,
		Wait:   func() (int, error) { return exitCode, nil },
	}
}

// fakeEchoExecSession copies Stdin verbatim to Stdout — the "subsystem
// plumbing" / direct-tcpip tests' proof that bytes the client sends reach
// ExecStream's Stdin and whatever ExecStream writes to Stdout reaches the
// client, with neither side protocol-aware (no real sftp-server/socat).
func fakeEchoExecSession() *runner.ExecSession {
	stdinR, stdinW := io.Pipe()
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	go func() {
		_, _ = io.Copy(stdoutW, stdinR)
		_ = stdoutW.Close()
		_ = stderrW.Close()
	}()
	return &runner.ExecSession{
		Stdin:  stdinW,
		Stdout: stdoutR,
		Stderr: stderrR,
		Wait:   func() (int, error) { return 0, nil },
		// Close ends the relay, as every substrate's does: a bridge whose client closed the channel before its EOF
		// reached Stdin would otherwise park on Stdout.
		Close: func() error { _ = stdinR.Close(); _ = stdoutR.Close(); _ = stderrR.Close(); return nil },
	}
}

// fakeBlockingExecSession backs a direct-tcpip forward whose Stdout produces
// nothing until the caller closes the returned writer — giving a test full
// control over exactly when sshBridgeExecSession's blocking
// io.Copy(channel, sess.Stdout) unblocks and the bridge proceeds to its
// trailing recordAudit call. TestSSHGateway_ForwardAuditSurvivesKill uses
// this to construct the connection-teardown race deterministically instead
// of hoping to win a timing race.
func fakeBlockingExecSession() (sess *runner.ExecSession, stdoutW *io.PipeWriter) {
	stdoutR, w := io.Pipe()
	return &runner.ExecSession{
		Stdout: stdoutR,
		Wait:   func() (int, error) { return 0, nil },
	}, w
}

// fakeShellSession is a trivial runner.Session for the "shell" (Attach)
// path: it echoes whatever is written back on Read, so the PTY pump can be
// exercised with no real sandbox.
type fakeShellSession struct {
	r *io.PipeReader
	w *io.PipeWriter
}

func newFakeShellSession() *fakeShellSession {
	r, w := io.Pipe()
	return &fakeShellSession{r: r, w: w}
}

func (s *fakeShellSession) Read(p []byte) (int, error)                   { return s.r.Read(p) }
func (s *fakeShellSession) Write(p []byte) (int, error)                  { return s.w.Write(p) }
func (s *fakeShellSession) Resize(context.Context, uint16, uint16) error { return nil }
func (s *fakeShellSession) Close() error                                 { _ = s.w.Close(); return s.r.Close() }

var _ runner.Session = (*fakeShellSession)(nil)

// harness

// sshTestHarness starts a real SSH gateway (ServeSSHGateway) on a loopback
// port backed by st/fr, and returns everything a test needs to dial it.
type sshTestHarness struct {
	srv     *Server
	addr    string
	hostPub ssh.PublicKey
	audit   *sshTestRecorder
}

// sshTestRecorder is a thread-safe audit.Recorder. Unlike the rest of this
// package's synchronous-call-chain tests (which share the plain, unlocked
// recRecorder safely — a handler records, then returns, then the test reads),
// the gateway's own goroutines (accept loop, channel bridges) record
// concurrently with a test that is actively polling for the result
// (waitForAudit), so a bare slice would race under -race.
type sshTestRecorder struct {
	mu     sync.Mutex
	events []types.AuditEvent
}

// Record mirrors the real store.Recorder/pgx behaviour this package's
// production code depends on: a cancelled ctx fails the write instead of
// silently accepting it (see TestSSHGateway_ForwardAuditSurvivesKill) — a
// call site that races connection teardown against its own audit write is
// caught here, in-process, instead of only on a real Postgres-backed run.
func (r *sshTestRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, ev)
	return nil
}

func (r *sshTestRecorder) snapshot() []types.AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]types.AuditEvent(nil), r.events...)
}

func newSSHTestHarness(t *testing.T, st store.Store, fr *sshFakeRunner, configure ...func(*Config)) *sshTestHarness {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("host signer: %v", err)
	}

	// The harness binds port 0 itself and serves the gateway on that listener, so the port is never free
	// for another process to take between a pick and the gateway's bind.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	addr := ln.Addr().String()

	audit := &sshTestRecorder{}
	cfg := Config{
		Store:         st,
		Identity:      mustIDP(t),
		Approvals:     newFakeApprovals(),
		Broker:        &fakeBroker{},
		Audit:         audit,
		Runner:        fr,
		BaseCtx:       testBaseCtx(t),
		AdminToken:    adminToken,
		TrustDomain:   "wardyn.local",
		DefaultPolicy: types.RunPolicySpec{MinConfinementClass: types.CC2},

		SSHListenAddr:    addr,
		SSHAdvertiseAddr: addr,
		SSHHostKey:       hostPriv,
	}
	for _, fn := range configure {
		fn(&cfg)
	}
	srv := New(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	go func() {
		if err := srv.ServeSSHGatewayOn(ctx, ln); err != nil {
			t.Logf("ssh gateway stopped: %v", err)
		}
	}()

	return &sshTestHarness{srv: srv, addr: addr, hostPub: signer.PublicKey(), audit: audit}
}

// waitForAudit polls audit for a matching event for up to a second. A
// completed client-side call (Session.Run returning, a forwarded conn
// closing) only proves the CHANNEL closed — the server goroutine's own
// recordAudit call is one more line after that same close, on the SAME
// goroutine but observed via a separate network event on the client side, so
// asserting immediately is a genuine (if narrow) race, not a test bug to
// paper over silently.
func waitForAudit(t *testing.T, audit *sshTestRecorder, runID uuid.UUID, action, outcome string) *types.AuditEvent {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		if ev := findAudit(audit.snapshot(), runID, action, outcome); ev != nil {
			return ev
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// mustSSHKeypair generates an ed25519 keypair and wraps the public half as
// ssh.PublicKey (what gets registered / offered for auth).
func mustSSHKeypair(t *testing.T) (ed25519.PrivateKey, ssh.PublicKey) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate keypair: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("wrap public key: %v", err)
	}
	return priv, sshPub
}

// offerOnlySigner implements ssh.Signer with a genuine public key but a Sign
// that always fails — modeling an attacker who KNOWS a victim's public key
// (public keys are not secret) but does not hold the matching private key.
// Dialing with this signer still sends the real SSH_MSG_USERAUTH_REQUEST
// "query" (RFC 4252 §7, HasSig=false) for the offered key — the same message
// that reaches PublicKeyCallback/sshAuth for ANY pubkey attempt, signed or
// not — but can never produce the signed follow-up VerifiedPublicKeyCallback
// gates success on (golang.org/x/crypto/ssh's client wraps a plain Signer's
// Sign via algorithmSignerWrapper regardless of signature-algorithm
// negotiation, so this Sign is what ultimately gets called).
type offerOnlySigner struct {
	pub ssh.PublicKey
}

func (s offerOnlySigner) PublicKey() ssh.PublicKey { return s.pub }
func (s offerOnlySigner) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	return nil, errors.New("offer-only: no private key (simulated attacker)")
}

// sshDial authenticates as username with clientPriv against h, pinning the
// gateway's own host key (verify-on-first-connect, exactly what a real
// client does against the fingerprint the run-detail pane shows).
func sshDial(t *testing.T, h *sshTestHarness, username string, clientPriv ed25519.PrivateKey) (*ssh.Client, error) {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatalf("client signer: %v", err)
	}
	return ssh.Dial("tcp", h.addr, &ssh.ClientConfig{
		User:            username,
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(h.hostPub),
		Timeout:         3 * time.Second,
	})
}

// tests

// TestSSHGateway_FreshRunRefusesAKeptRun: sshFreshRun re-checks the run on
// every channel open; a run the lease ended is RUNNING with a live sandbox
// ref but nothing to attach to, so it must be refused the same as the two
// attach gates (TestAttach_RefusesAKeptRun) rather than accepting a channel
// that dies on its first ExecStream.
func TestSSHGateway_FreshRunRefusesAKeptRun(t *testing.T) {
	st := newSSHMemStore()
	runID := uuid.New()
	endedAt := time.Now()
	st.putRun(types.AgentRun{
		ID: runID, CreatedBy: "alice", State: types.RunRunning, SandboxRef: "sbx-1",
		LostAt: &endedAt, LostReason: types.LostEnded,
	})
	srv := New(Config{BaseCtx: testBaseCtx(t), Store: st, Runner: &sshFakeRunner{}})

	if run, msg := srv.sshFreshRun(context.Background(), runID, "alice"); msg == "" || !strings.Contains(msg, "run has ended") {
		t.Fatalf("kept run: run=%+v msg=%q, want a \"run has ended\" refusal", run, msg)
	}
}

// TestSSHGateway_AuthRejectAccept covers auth reject/accept: an unregistered
// key is rejected, a registered key authenticating for a run it does NOT own
// is rejected (owner-only), and the owner's registered key is accepted —
// each rejection/acceptance is audited under ssh.authenticate.
func TestSSHGateway_AuthRejectAccept(t *testing.T) {
	st := newSSHMemStore()
	ownRun := uuid.New()
	otherRun := uuid.New()
	st.putRun(types.AgentRun{ID: ownRun, CreatedBy: "alice@example.com", State: types.RunRunning, SandboxRef: "sbx-1"})
	st.putRun(types.AgentRun{ID: otherRun, CreatedBy: "bob@example.com", State: types.RunRunning, SandboxRef: "sbx-2"})

	alicePriv, alicePub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint: ssh.FingerprintSHA256(alicePub),
		Principal:   "alice@example.com",
		PublicKey:   string(ssh.MarshalAuthorizedKey(alicePub)),
	})

	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	t.Run("unregistered key rejected", func(t *testing.T) {
		strangerPriv, _ := mustSSHKeypair(t)
		_, err := sshDial(t, h, ownRun.String(), strangerPriv)
		if err == nil {
			t.Fatal("dial with an unregistered key succeeded, want rejected")
		}
	})

	t.Run("registered key for a run it does not own is rejected", func(t *testing.T) {
		_, err := sshDial(t, h, otherRun.String(), alicePriv)
		if err == nil {
			t.Fatal("dial for a non-owned run succeeded, want owner-only rejection")
		}
		// The key itself is genuine (alice's), just not authorized for
		// bob's run — the audit trail must name alice, not "unknown", and
		// must carry the caller's source IP.
		ev := waitForAudit(t, h.audit, otherRun, "ssh.authenticate", "failure")
		if ev == nil {
			t.Fatalf("no failed ssh.authenticate event for the owner-mismatch case; events=%s", auditDump(h.audit.snapshot(), otherRun))
		}
		if ev.Actor != "alice@example.com" {
			t.Errorf("ssh.authenticate failure actor = %q, want alice@example.com (a real, known principal — not \"unknown\")", ev.Actor)
		}
		if ev.SourceIP == "" {
			t.Error("ssh.authenticate failure has no SourceIP recorded")
		}
	})

	t.Run("malformed username (not a run id) is rejected", func(t *testing.T) {
		_, err := sshDial(t, h, "not-a-uuid", alicePriv)
		if err == nil {
			t.Fatal("dial with a non-UUID username succeeded, want rejected")
		}
	})

	t.Run("owner's registered key is accepted", func(t *testing.T) {
		client, err := sshDial(t, h, ownRun.String(), alicePriv)
		if err != nil {
			t.Fatalf("owner dial failed: %v", err)
		}
		defer client.Close()

		ev := waitForAudit(t, h.audit, ownRun, "ssh.authenticate", "success")
		if ev == nil {
			t.Fatalf("no successful ssh.authenticate event; events=%s", auditDump(h.audit.snapshot(), ownRun))
		}
		if ev.SourceIP == "" {
			t.Error("ssh.authenticate success has no SourceIP recorded")
		}
	})

	// Every case above left a trail: at least one failure and one success.
	var failures, successes int
	for _, ev := range h.audit.snapshot() {
		if ev.Action != "ssh.authenticate" {
			continue
		}
		if ev.Outcome == "success" {
			successes++
		} else {
			failures++
		}
	}
	if successes == 0 || failures == 0 {
		t.Errorf("ssh.authenticate audit trail = %d success, %d failure; want at least one of each", successes, failures)
	}
}

// TestSSHGateway_AdminKeyOverride covers F1's admin override (migration 0043):
// a key whose STORED role is admin reaches a run it does not own, and the
// ssh.authenticate success that results carries override:true; a key stored with the
// member role is still refused for the same run; and an ordinary owner login
// carries NO override datum (its absence is what makes the datum greppable).
func TestSSHGateway_AdminKeyOverride(t *testing.T) {
	st := newSSHMemStore()
	bobRun := uuid.New()
	adminRun := uuid.New()
	serviceRun := uuid.New()
	st.putRun(types.AgentRun{ID: bobRun, CreatedBy: "bob@example.com", State: types.RunRunning, SandboxRef: "sbx-bob"})
	st.putRun(types.AgentRun{ID: adminRun, CreatedBy: "root@example.com", State: types.RunRunning, SandboxRef: "sbx-root"})
	st.putRun(types.AgentRun{ID: serviceRun, CreatedBy: "admin-token", OperatorOwned: true, State: types.RunRunning, SandboxRef: "sbx-svc"})

	now := time.Now()
	adminPriv, adminPub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint:   ssh.FingerprintSHA256(adminPub),
		Principal:     "root@example.com",
		PublicKey:     string(ssh.MarshalAuthorizedKey(adminPub)),
		Role:          oidc.RoleAdmin,
		RoleCheckedAt: &now, // fresh — this test is about role/ownership, not staleness (see TestSSHGateway_OverrideRoleIsBoundedStale)
	})
	memberPriv, memberPub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint:   ssh.FingerprintSHA256(memberPub),
		Principal:     "mallory@example.com",
		PublicKey:     string(ssh.MarshalAuthorizedKey(memberPub)),
		Role:          oidc.RoleUser,
		RoleCheckedAt: &now,
	})

	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	t.Run("a fresh admin key is refused on a person's run, audited as run_owner_only", func(t *testing.T) {
		if _, err := sshDial(t, h, bobRun.String(), adminPriv); err == nil {
			t.Fatal("admin key opened a shell in another person's run, want refused (#1476)")
		}
		ev := waitForAudit(t, h.audit, bobRun, "ssh.authenticate", "failure")
		if ev == nil || ev.Actor != "root@example.com" || !strings.Contains(string(ev.Data), "run_owner_only") {
			t.Fatalf("failure row = %+v, want the admin named with reason run_owner_only; events=%s", ev, auditDump(h.audit.snapshot(), bobRun))
		}
	})

	t.Run("admin key reaches a run with no personal owner, audited as an override", func(t *testing.T) {
		client, err := sshDial(t, h, serviceRun.String(), adminPriv)
		if err != nil {
			t.Fatalf("admin dial for an operator-owned run failed: %v", err)
		}
		defer client.Close()

		ev := waitForAudit(t, h.audit, serviceRun, "ssh.authenticate", "success")
		if ev == nil {
			t.Fatalf("no successful ssh.authenticate event for the admin override; events=%s", auditDump(h.audit.snapshot(), serviceRun))
		}
		if ev.Actor != "root@example.com" {
			t.Errorf("ssh.authenticate success actor = %q, want root@example.com (the admin, not the run's owner)", ev.Actor)
		}
		var data struct {
			Override bool `json:"override"`
		}
		if err := json.Unmarshal(ev.Data, &data); err != nil {
			t.Fatalf("decode ssh.authenticate data %q: %v", string(ev.Data), err)
		}
		if !data.Override {
			t.Errorf("ssh.authenticate success data = %q, want override:true", string(ev.Data))
		}
	})

	t.Run("member key is still refused for a run it does not own", func(t *testing.T) {
		if _, err := sshDial(t, h, bobRun.String(), memberPriv); err == nil {
			t.Fatal("dial with a member-role key for another human's run succeeded, want refused")
		}
		ev := waitForAudit(t, h.audit, bobRun, "ssh.authenticate", "failure")
		if ev == nil {
			t.Fatalf("no failed ssh.authenticate event for the member key; events=%s", auditDump(h.audit.snapshot(), bobRun))
		}
		if ev.Actor != "mallory@example.com" {
			t.Errorf("ssh.authenticate failure actor = %q, want mallory@example.com", ev.Actor)
		}
	})

	t.Run("an admin reaching their OWN run is not an override", func(t *testing.T) {
		client, err := sshDial(t, h, adminRun.String(), adminPriv)
		if err != nil {
			t.Fatalf("admin dial for own run failed: %v", err)
		}
		defer client.Close()

		ev := waitForAudit(t, h.audit, adminRun, "ssh.authenticate", "success")
		if ev == nil {
			t.Fatalf("no successful ssh.authenticate event; events=%s", auditDump(h.audit.snapshot(), adminRun))
		}
		if len(ev.Data) != 0 {
			t.Errorf("owner ssh.authenticate success data = %q, want no datum at all (override marks the exception, not the rule)", string(ev.Data))
		}
	})
}

// TestSSHGateway_OverrideRoleIsBoundedStale pins the migration-0046 ceiling:
// the override reads the key's STORED role, stamped at registration and
// refreshed at every OIDC login, but sshAuth never re-derives it live at
// connect time — EXCEPT that it now also refuses the override once
// role_checked_at is older than WARDYN_SSH_ROLE_TTL (default 24h in the test
// harness, since none of these keys override it), or was never stamped at
// all (nil — a pre-0046 row). A principal whose live role has since changed —
// in EITHER direction — is governed by the stamp (bounded by the TTL) until
// the key is deleted, re-registered, or its owner logs in again.
func TestSSHGateway_OverrideRoleIsBoundedStale(t *testing.T) {
	st := newSSHMemStore()
	run := uuid.New()
	// Operator-owned: WARDYN_SSH_ROLE_TTL now bounds only the no-personal-owner
	// carve-out, the one run an admin key may still enter (#1476).
	st.putRun(types.AgentRun{ID: run, CreatedBy: "bob@example.com", OperatorOwned: true, State: types.RunRunning, SandboxRef: "sbx-bob"})

	fresh := time.Now()
	stale := time.Now().Add(-48 * time.Hour) // past the 24h default TTL

	// A key stamped admin RECENTLY (registration, or a login within the TTL)
	// whose principal is a DEMOTED admin: nothing about them is admin any
	// more, and the gateway has no live check able to notice — the stamp
	// still opens bob's run, because it is still within the TTL window.
	demotedFreshPriv, demotedFreshPub := mustSSHKeypair(t)
	demotedFreshFP := ssh.FingerprintSHA256(demotedFreshPub)
	st.putKey(types.SSHPublicKey{
		Fingerprint:   demotedFreshFP,
		Principal:     "exadmin@example.com",
		PublicKey:     string(ssh.MarshalAuthorizedKey(demotedFreshPub)),
		Role:          oidc.RoleAdmin,
		RoleCheckedAt: &fresh,
	})
	// The SAME shape, but the stamp is older than WARDYN_SSH_ROLE_TTL: the TTL
	// bites even though role still reads "admin" — this is the bound migration
	// 0046 adds, catching a demotion the demoted human never logs in again to
	// self-correct.
	demotedStalePriv, demotedStalePub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint:   ssh.FingerprintSHA256(demotedStalePub),
		Principal:     "exadmin2@example.com",
		PublicKey:     string(ssh.MarshalAuthorizedKey(demotedStalePub)),
		Role:          oidc.RoleAdmin,
		RoleCheckedAt: &stale,
	})
	// role=admin but role_checked_at is nil — a pre-0046 row that has never
	// been through a login refresh. Treated as infinitely stale, same as the
	// TTL-exceeded case, not as an exemption from the check.
	neverCheckedPriv, neverCheckedPub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint: ssh.FingerprintSHA256(neverCheckedPub),
		Principal:   "exadmin3@example.com",
		PublicKey:   string(ssh.MarshalAuthorizedKey(neverCheckedPub)),
		Role:        oidc.RoleAdmin,
		// RoleCheckedAt intentionally left nil.
	})
	// A key stamped member at registration whose principal has since been
	// PROMOTED. The stamp is stale in the other direction, so no override
	// applies regardless of role_checked_at — role itself must read admin.
	promotedPriv, promotedPub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{
		Fingerprint:   ssh.FingerprintSHA256(promotedPub),
		Principal:     "newadmin@example.com",
		PublicKey:     string(ssh.MarshalAuthorizedKey(promotedPub)),
		Role:          oidc.RoleUser,
		RoleCheckedAt: &fresh,
	})

	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	client, err := sshDial(t, h, run.String(), demotedFreshPriv)
	if err != nil {
		t.Fatalf("a key stamped admin within the TTL must keep its override, got: %v", err)
	}
	client.Close()

	if _, err := sshDial(t, h, run.String(), demotedStalePriv); err == nil {
		t.Fatal("a key stamped admin but role_checked_at past WARDYN_SSH_ROLE_TTL reached another human's run; the TTL must refuse it")
	}

	if _, err := sshDial(t, h, run.String(), neverCheckedPriv); err == nil {
		t.Fatal("a key stamped admin with a nil role_checked_at (pre-0046 row) reached another human's run; nil must read as infinitely stale")
	}

	if _, err := sshDial(t, h, run.String(), promotedPriv); err == nil {
		t.Fatal("a key stamped member reached another human's run after its principal was promoted; the stamp, not the live role, must govern")
	}

	// The remediation the docs promise: delete the fresh-but-demoted key and
	// the override goes with it (re-registering, or logging in again, would
	// re-stamp from the then-current role).
	if err := st.DeleteSSHKey(context.Background(), demotedFreshFP, "exadmin@example.com"); err != nil {
		t.Fatalf("delete demoted admin key: %v", err)
	}
	if _, err := sshDial(t, h, run.String(), demotedFreshPriv); err == nil {
		t.Fatal("a deleted key still authenticated; deletion is the documented remediation for a stale stamp")
	}
}

// TestSSHGateway_OfferWithoutSignatureNeverAudited pins W25.4-1: PublicKeyCallback
// (sshAuth) fires on the UNSIGNED "query" every pubkey auth attempt opens
// with (RFC 4252 §7) — before the client ever proves it holds the matching
// private key. Auditing "ssh.authenticate success" there (the pre-fix behavior) let
// an attacker who merely KNOWS a victim's public key — never the private key
// — mint a forged success row attributed to that victim. The offered key
// here is genuinely registered and owned (sshAuth's own checks all pass, so
// the query itself is accepted server-side) — but offerOnlySigner can never
// sign, so the connection ultimately fails and VerifiedPublicKeyCallback
// (where success is audited post-fix, and only after a real Verify) never
// runs.
func TestSSHGateway_OfferWithoutSignatureNeverAudited(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	_, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	_, err := ssh.Dial("tcp", h.addr, &ssh.ClientConfig{
		User:            run.ID.String(),
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(offerOnlySigner{pub: pub})},
		HostKeyCallback: ssh.FixedHostKey(h.hostPub),
		Timeout:         3 * time.Second,
	})
	if err == nil {
		t.Fatal("dial with an unsigned (offer-only) key succeeded, want a signing failure")
	}

	// We want the ABSENCE of an event, so a bounded sleep-out is the right
	// shape here (giving the server-side query handling — and any forged
	// success write — a moment to run), not waitForAudit's
	// poll-until-found, which would just time out either way.
	time.Sleep(200 * time.Millisecond)
	if ev := findAudit(h.audit.snapshot(), run.ID, "ssh.authenticate", "success"); ev != nil {
		t.Fatalf("ssh.authenticate success recorded for an offer that was never signed: %+v; events=%s", ev, auditDump(h.audit.snapshot(), run.ID))
	}
}

// TestSSHGateway_ExecExitCode covers the exec channel: the command reaches
// ExecStream as sshExecArgv's `/bin/sh -c` from $HOME (no protocol
// reimplementation), the real exit code round-trips to the client, and the
// env allowlist forwards TERM but drops an arbitrary variable.
func TestSSHGateway_ExecExitCode(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})

	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) {
		return fakeExecSession("", "", 7), nil
	}}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	_ = sess.Setenv("TERM", "xterm-256color")
	_ = sess.Setenv("SECRET_LEAK", "should-not-forward")

	err = sess.Run("do the thing")
	var exitErr *ssh.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("Run error = %v (%T), want *ssh.ExitError", err, err)
	}
	if exitErr.ExitStatus() != 7 {
		t.Errorf("exit status = %d, want 7", exitErr.ExitStatus())
	}

	argv, env := fr.lastCall()
	if !slices.Equal(argv, sshExecArgv("do the thing")) {
		t.Errorf("argv = %v, want the command last, under sshExecFromHome (no protocol reimplementation)", argv)
	}
	if !containsEnv(env, "TERM=xterm-256color") {
		t.Errorf("env = %v, want TERM forwarded", env)
	}
	if containsPrefix(env, "SECRET_LEAK=") {
		t.Errorf("env = %v, want SECRET_LEAK dropped (allowlist is TERM/LANG/LC_* only)", env)
	}

	// The audit trail names the argv and the exit code (ssh.exec{argv,exit}).
	// Session.Run() unblocking (above) races the server goroutine's own
	// recordAudit call slightly (both follow the same channel-close network
	// event, on different sides) — poll briefly rather than asserting
	// immediately.
	if ev := waitForAudit(t, h.audit, run.ID, "ssh.exec", "success"); ev == nil {
		t.Errorf("no successful ssh.exec audit event; events=%s", auditDump(h.audit.snapshot(), run.ID))
	}
}

// TestSSHGateway_ExecExitZero guards the success path (exit 0 -> nil error),
// so the exit-status assertion above isn't vacuously true for "any nonzero".
func TestSSHGateway_ExecExitZero(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) { return fakeExecSession("ok\n", "", 0), nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	out, err := sess.Output("echo ok")
	if err != nil {
		t.Fatalf("Output() = %v, want nil (exit 0)", err)
	}
	if string(out) != "ok\n" {
		t.Errorf("stdout = %q, want %q", out, "ok\n")
	}
}

// TestSSHGateway_StderrDrainedBeforeStdout pins the HARD CONTRACT from the
// A0+C1 review: ExecSession's Stdout/Stderr are unbuffered io.Pipes, so a
// consumer that reads Stdout before draining Stderr deadlocks the instant the
// far side writes a stderr byte before any stdout — sftp-server's own
// error-path ordering. fakeExecSession writes stderr FIRST; if the gateway's
// drain didn't start before its Stdout copy, this test would hang (and fail
// on the suite's timeout) instead of completing.
func TestSSHGateway_StderrDrainedBeforeStdout(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) {
		return fakeExecSession("stdout-after-stderr\n", "stderr-first\n", 0), nil
	}}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	out, err := sess.CombinedOutput("cmd")
	if err != nil {
		t.Fatalf("CombinedOutput() = %v, want nil", err)
	}
	if len(out) == 0 {
		t.Fatal("no output observed — the stderr-first write may have wedged the stream")
	}
}

// eventChannel is the part of ssh.Channel the exec bridge touches, recording
// the order of what the bridge does to it: each stderr write, the exit-status
// request and the Close.
type eventChannel struct {
	ssh.Channel
	mu     sync.Mutex
	events []string
	closed chan struct{}
	once   sync.Once
}

func newEventChannel() *eventChannel { return &eventChannel{closed: make(chan struct{})} }

func (c *eventChannel) record(e string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

func (c *eventChannel) Write(p []byte) (int, error) { return len(p), nil }
func (c *eventChannel) Stderr() io.ReadWriter       { return eventChannelErr{c} }
func (c *eventChannel) SendRequest(name string, _ bool, _ []byte) (bool, error) {
	c.record(name)
	return true, nil
}
func (c *eventChannel) Close() error {
	c.once.Do(func() { c.record("close"); close(c.closed) })
	return nil
}

// recorded returns a copy of the events so far, taken under the lock.
func (c *eventChannel) recorded() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.events)
}

// saw reports whether an event named e was recorded.
func (c *eventChannel) saw(e string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Contains(c.events, e)
}

// stderrBefore returns the stderr written before the first event named stop,
// or all of it when stop never happened.
func (c *eventChannel) stderrBefore(stop string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var b strings.Builder
	for _, e := range c.events {
		if e == stop {
			break
		}
		if rest, ok := strings.CutPrefix(e, "stderr:"); ok {
			b.WriteString(rest)
		}
	}
	return b.String()
}

type eventChannelErr struct{ c *eventChannel }

func (e eventChannelErr) Write(p []byte) (int, error) {
	e.c.record("stderr:" + string(p))
	return len(p), nil
}
func (e eventChannelErr) Read([]byte) (int, error) { return 0, io.EOF }

// TestSSHGateway_ExecStderrTailBeforeExitStatus pins that a command's last
// stderr bytes reach the channel before the exit status and the Close: stdout
// ends first, stderr's tail lands later, and Wait is already done. The old
// order sent exit-status and closed the channel as soon as stdout ended, so
// the tail was lost.
func TestSSHGateway_ExecStderrTailBeforeExitStatus(t *testing.T) {
	for _, sendExit := range []bool{true, false} {
		t.Run("sendExit="+map[bool]string{true: "true", false: "false"}[sendExit], func(t *testing.T) {
			srv, _, _, run := newWiredPauseServer(t)
			stdoutR, stdoutW := io.Pipe()
			stderrR, stderrW := io.Pipe()
			_ = stdoutW.Close()
			go func() {
				time.Sleep(50 * time.Millisecond)
				_, _ = io.WriteString(stderrW, "tail line")
				_ = stderrW.Close()
			}()
			sess := &runner.ExecSession{Stdout: stdoutR, Stderr: stderrR, Wait: func() (int, error) { return 1, nil }}
			ch := newEventChannel()
			srv.sshBridgeExecSession(context.Background(), run.ID, holderOwner, ch, sess, sendExit)

			if !ch.saw("close") || (sendExit && !ch.saw("exit-status")) {
				t.Fatalf("events = %q, want a close, and an exit-status when sendExit", ch.recorded())
			}
			if got := ch.stderrBefore("close"); got != "tail line" {
				t.Errorf("stderr before Close = %q, want %q", got, "tail line")
			}
			if sendExit {
				if got := ch.stderrBefore("exit-status"); got != "tail line" {
					t.Errorf("stderr before exit-status = %q, want %q", got, "tail line")
				}
			}
		})
	}
}

// TestSSHGateway_ExecStderrNeverEndingDoesNotHoldTheChannel pins the bound on
// that wait: a stderr that never ends must not keep the bridge, and so the
// run's channel slot, past execStderrTailGraceNS.
func TestSSHGateway_ExecStderrNeverEndingDoesNotHoldTheChannel(t *testing.T) {
	old := execStderrTailGraceNS.Swap(int64(50 * time.Millisecond))
	t.Cleanup(func() { execStderrTailGraceNS.Store(old) })

	srv, _, _, run := newWiredPauseServer(t)
	stdoutR, stdoutW := io.Pipe()
	stderrR, stderrW := io.Pipe()
	_ = stdoutW.Close()
	t.Cleanup(func() { _ = stderrW.Close() })
	sess := &runner.ExecSession{Stdout: stdoutR, Stderr: stderrR, Wait: func() (int, error) { return 0, nil }}
	ch := newEventChannel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.sshBridgeExecSession(context.Background(), run.ID, holderOwner, ch, sess, true)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the bridge never returned with a stderr that never ends")
	}
	select {
	case <-ch.closed:
	default:
		t.Error("the channel was not closed")
	}
}

// refusingChannel is an eventChannel whose stdout writes fail, as a forwarded channel's do once the
// client closed it while the connection stayed up.
type refusingChannel struct{ *eventChannel }

func (refusingChannel) Write([]byte) (int, error) { return 0, errors.New("channel closed") }

// TestSSHGateway_ExecStderrNotAwaitedAfterAChannelWriteFails pins that a channel that refused stdout
// cannot carry stderr either, so the bridge does not wait out execStderrTailGraceNS for it; and that a
// stdout READ error still waits, as the last stderr line is then the reason.
func TestSSHGateway_ExecStderrNotAwaitedAfterAChannelWriteFails(t *testing.T) {
	t.Run("a channel write error", func(t *testing.T) {
		srv, _, _, run := newWiredPauseServer(t)
		stdoutR, stdoutW := io.Pipe()
		stderrR, stderrW := io.Pipe()
		t.Cleanup(func() { _ = stdoutW.Close(); _ = stderrW.Close() })
		go func() { _, _ = stdoutW.Write([]byte("x")) }()
		sess := &runner.ExecSession{Stdout: stdoutR, Stderr: stderrR, Wait: func() (int, error) { return 0, nil }}
		ch := newEventChannel()
		done := make(chan struct{})
		go func() {
			defer close(done)
			srv.sshBridgeExecSession(context.Background(), run.ID, holderOwner, refusingChannel{ch}, sess, true)
		}()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("the bridge waited for a stderr that never ends after its channel refused a write")
		}
		select {
		case <-ch.closed:
		default:
			t.Error("the channel was not closed")
		}
	})
	t.Run("a stdout read error", func(t *testing.T) {
		srv, _, _, run := newWiredPauseServer(t)
		stdoutR, stdoutW := io.Pipe()
		stderrR, stderrW := io.Pipe()
		_ = stdoutW.CloseWithError(errors.New("read failed"))
		go func() {
			time.Sleep(50 * time.Millisecond)
			_, _ = io.WriteString(stderrW, "tail line")
			_ = stderrW.Close()
		}()
		sess := &runner.ExecSession{Stdout: stdoutR, Stderr: stderrR, Wait: func() (int, error) { return 1, nil }}
		ch := newEventChannel()
		srv.sshBridgeExecSession(context.Background(), run.ID, holderOwner, ch, sess, true)
		if got := ch.stderrBefore("close"); got != "tail line" {
			t.Errorf("stderr before Close = %q, want %q", got, "tail line")
		}
	})
}

// stdinRecorder is an exec's stdin that records its half-close and, like a
// process that exits at the end of its input, ends its stdout then.
type stdinRecorder struct {
	closed  atomic.Bool
	stdoutW *io.PipeWriter
}

func (r *stdinRecorder) Write(p []byte) (int, error) { return len(p), nil }
func (r *stdinRecorder) Close() error {
	r.closed.Store(true)
	return r.stdoutW.Close()
}

// TestSSHGateway_ExecStdinNotHalfClosedOnACut pins that the bridge half-closes
// a process's stdin when the client's input ends, but not once its context
// ended (a cut): the cut's own Close ends the process's input, and a half-close
// first could let it end cleanly, so a cut transfer would read as a success.
func TestSSHGateway_ExecStdinNotHalfClosedOnACut(t *testing.T) {
	for name, cut := range map[string]bool{"input ended": false, "cut": true} {
		t.Run(name, func(t *testing.T) {
			srv, _, _, run := newWiredPauseServer(t)
			stdoutR, stdoutW := io.Pipe()
			stdin := &stdinRecorder{stdoutW: stdoutW}
			sess := &runner.ExecSession{Stdin: stdin, Stdout: stdoutR, Wait: func() (int, error) { return 0, nil },
				Close: func() error { return stdoutW.Close() }}
			ch := newFakeSSHChannel()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if cut {
				cancel()
			}
			_ = ch.inW.Close() // the client's input ends
			// Without a cut the bridge returns only after the half-close (it ends stdout).
			srv.sshBridgeExecSession(ctx, run.ID, holderOwner, ch, sess, true)
			time.Sleep(100 * time.Millisecond) // on a cut, the stdin goroutine has seen the input's end by now
			if got := stdin.closed.Load(); got == cut {
				t.Errorf("stdin half-closed = %v on %s, want %v", got, name, !cut)
			}
		})
	}
}

// TestSSHGateway_ExecStreamUnsupportedIsCleanError pins the post-brief
// context: runner.ErrExecStreamUnsupported maps to a clean channel error
// (nonzero exit + a message), never a hang.
func TestSSHGateway_ExecStreamUnsupportedIsCleanError(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) { return nil, runner.ErrExecStreamUnsupported }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	out, runErr := sess.CombinedOutput("cmd")
	if runErr == nil {
		t.Fatal("exec on an ExecStream-unsupported substrate succeeded, want a clean nonzero error")
	}
	if !strings.Contains(string(out), "does not support") {
		t.Errorf("output = %q, want it to name the unsupported-substrate reason", out)
	}
}

// TestSSHGateway_SubsystemPlumbing covers subsystem plumbing: the sftp
// subsystem's backing exec is bidirectionally bridged (bytes written by the
// client reach ExecStream's Stdin and come back via Stdout), and a
// subsystem name other than "sftp" is refused.
func TestSSHGateway_SubsystemPlumbing(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) { return fakeEchoExecSession(), nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Run("sftp subsystem bridges stdin<->stdout", func(t *testing.T) {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatalf("new session: %v", err)
		}
		defer sess.Close()
		in, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("stdin pipe: %v", err)
		}
		out, err := sess.StdoutPipe()
		if err != nil {
			t.Fatalf("stdout pipe: %v", err)
		}
		if err := sess.RequestSubsystem("sftp"); err != nil {
			t.Fatalf("request sftp subsystem: %v", err)
		}
		payload := []byte("sftp-init-packet")
		if _, err := in.Write(payload); err != nil {
			t.Fatalf("write stdin: %v", err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(out, buf); err != nil {
			t.Fatalf("read stdout: %v", err)
		}
		if string(buf) != string(payload) {
			t.Errorf("echoed = %q, want %q (subsystem's exec is not bridged)", buf, payload)
		}
		argv, _ := fr.lastCall()
		if !slices.Equal(argv, []string{sftpServerPath, "-e", "-d", "%d"}) {
			t.Errorf("argv = %v, want [%s -e -d %%d]", argv, sftpServerPath)
		}
	})

	t.Run("a non-sftp subsystem is refused", func(t *testing.T) {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatalf("new session: %v", err)
		}
		defer sess.Close()
		if err := sess.RequestSubsystem("not-sftp"); err == nil {
			t.Error("non-sftp subsystem was accepted, want refused")
		}
	})
}

// TestSSHGateway_DirectTCPIPLoopbackRestriction covers `-L` forwarding: a
// non-loopback destination is refused before any ExecStream call, and a
// loopback destination is bridged through `socat` (fakeEchoExecSession
// proves the bidirectional plumbing, same as the sftp case).
func TestSSHGateway_DirectTCPIPLoopbackRestriction(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) { return fakeEchoExecSession(), nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	t.Run("non-loopback destination refused", func(t *testing.T) {
		if _, err := client.Dial("tcp", "10.0.0.5:8080"); err == nil {
			t.Error("forward to a non-loopback destination succeeded, want refused")
		}
	})

	t.Run("loopback destination bridges via socat", func(t *testing.T) {
		conn, err := client.Dial("tcp", "127.0.0.1:9999")
		if err != nil {
			t.Fatalf("forward to sandbox loopback: %v", err)
		}
		payload := []byte("forwarded-bytes")
		if _, err := conn.Write(payload); err != nil {
			t.Fatalf("write: %v", err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(buf) != string(payload) {
			t.Errorf("echoed = %q, want %q", buf, payload)
		}
		argv, _ := fr.lastCall()
		if len(argv) != 3 || argv[0] != "socat" || argv[2] != "TCP:127.0.0.1:9999" {
			t.Errorf("argv = %v, want [socat - TCP:127.0.0.1:9999]", argv)
		}
		// Close explicitly (not deferred): the server-side bridge only
		// finishes — and records ssh.forward — once it observes EOF, which
		// for direct-tcpip happens on OUR close, not the fake's.
		_ = conn.Close()
	})

	// The server-side audit write races this goroutine's return from Dial's
	// Close above; poll briefly rather than asserting immediately.
	if ev := waitForAudit(t, h.audit, run.ID, "ssh.forward", "success"); ev == nil {
		t.Errorf("no successful ssh.forward audit event; events=%s", auditDump(h.audit.snapshot(), run.ID))
	}
}

// TestSSHGateway_ForwardAuditSurvivesKill pins an audit race: killing the
// whole SSH session (not just the forwarded conn) races handleSSHConn's
// connCtx cancellation — deferred, fires the instant the connection tears
// down — against handleSSHDirectTCPIP's own trailing recordAudit call for
// ssh.forward. On connCtx that write would be attempted on an
// already-cancelled context whenever the cancellation lands first, and
// silently dropped (sshTestRecorder.Record mirrors the real store/pgx
// behaviour here: it errors on a cancelled ctx instead of writing). The
// trailing write runs on s.cfg.BaseCtx instead — see bridgeSSHExec's comment
// in sshgateway_channels.go. scripts/run-e2e-ssh.sh's -L forward step
// exercises the same race live.
//
// Deterministic, not timing-dependent: the fake ExecSession's Stdout blocks
// until this test itself closes it, so "the connection is already dead" is
// guaranteed true (a bounded wait lets handleSSHConn's teardown actually
// finish) BEFORE the bridge's tail — and its recordAudit call — is ever
// allowed to run. With the trailing write on connCtx this test fails (the
// event never appears within waitForAudit's deadline); on BaseCtx, which the
// kill never cancels, the row lands regardless.
func TestSSHGateway_ForwardAuditSurvivesKill(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})

	sess, stdoutW := fakeBlockingExecSession()
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) { return sess, nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}

	conn, err := client.Dial("tcp", "127.0.0.1:9999")
	if err != nil {
		t.Fatalf("forward to sandbox loopback: %v", err)
	}
	defer conn.Close()

	// Kill the WHOLE session — the exact shape scripts/run-e2e-ssh.sh's step
	// 5 describes (`kill $FWD_PID`), not merely closing this one forward.
	if err := client.Close(); err != nil {
		t.Fatalf("close client: %v", err)
	}
	// Let handleSSHConn's own teardown (its channel-accept loop exiting once
	// the connection dies, then its deferred connCtx cancel) actually finish
	// BEFORE the bridge below is allowed to proceed — this is what makes the
	// race deterministic instead of a coin flip.
	time.Sleep(200 * time.Millisecond)

	// NOW let the bridge's blocked io.Copy(channel, sess.Stdout) see EOF and
	// run its tail (Wait + the trailing recordAudit), with connCtx already
	// cancelled per the wait above.
	_ = stdoutW.Close()

	if ev := waitForAudit(t, h.audit, run.ID, "ssh.forward", "success"); ev == nil {
		t.Errorf("no ssh.forward audit event survived connection teardown; events=%s", auditDump(h.audit.snapshot(), run.ID))
	}
}

// TestSSHGateway_RemoteForwardRejected covers "-R": the gateway serves no
// global requests, so a "tcpip-forward" request (remote/reverse port
// forwarding) is refused rather than silently ignored or hung.
func TestSSHGateway_RemoteForwardRejected(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	h := newSSHTestHarness(t, st, &sshFakeRunner{})
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	if _, err := client.Listen("tcp", "127.0.0.1:0"); err == nil {
		t.Error("remote forward (-R / tcpip-forward) succeeded, want refused")
	}
}

// TestSSHGateway_ShellChannelDrivesFakeSession drives an actual "shell"
// channel through fakeShellSession end to end: the client's bytes reach
// Runner.Attach's returned Session and echo back, and the bridge goes
// through the SAME recorder call path as the browser terminal
// (newSessionRecorder — a nil RecordingStore here makes it a documented
// no-op, but the call itself, and the session.attach{transport:ssh} audit
// it wraps, are exercised exactly as they would be in production).
func TestSSHGateway_ShellChannelDrivesFakeSession(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{attachFn: func() (runner.Session, error) { return newFakeShellSession(), nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	in, err := sess.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	out, err := sess.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatalf("shell: %v", err)
	}

	payload := []byte("echo hi\n")
	if _, err := in.Write(payload); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(payload))
	if _, err := io.ReadFull(out, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(buf) != string(payload) {
		t.Errorf("echoed = %q, want %q (fakeShellSession echoes verbatim)", buf, payload)
	}

	ev := waitForAudit(t, h.audit, run.ID, "session.attach", "success")
	if ev == nil {
		t.Fatalf("no successful session.attach audit event; events=%s", auditDump(h.audit.snapshot(), run.ID))
	}
	if !strings.Contains(string(ev.Data), `"transport":"ssh"`) {
		t.Errorf("session.attach data = %s, want transport:ssh", ev.Data)
	}
}

// TestSSHGateway_MaxSessionsPerRunEnforced pins the per-run channel cap
// (defaultSSHSessionsPerRun): the run's owner may hold that many concurrent
// "session" channels open, and the NEXT one is refused: at channel open when
// the wardyn-sync slots are full too, otherwise at its shell request (see
// sshSessionRefused).
func TestSSHGateway_MaxSessionsPerRunEnforced(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{attachFn: func() (runner.Session, error) { return newFakeShellSession(), nil }}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	var sessions []*ssh.Session
	defer func() {
		for _, s := range sessions {
			_ = s.Close()
		}
	}()
	for i := 0; i < defaultSSHSessionsPerRun; i++ {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		// A real (never-written, never-closed) StdinPipe — NOT a bare
		// Shell() with no Stdin configured. Session.Shell wires an EMPTY
		// bytes.Buffer as Stdin when none is set, and the client's own
		// background copy goroutine hits that buffer's immediate EOF and
		// sends channel EOF right back — which tears the session down
		// server-side (and frees its cap slot) before this loop even reaches
		// its next iteration, so EVERY session "succeeds" and the cap looks
		// unenforced. StdinPipe keeps the channel genuinely open.
		if _, err := sess.StdinPipe(); err != nil {
			t.Fatalf("session %d stdin pipe: %v", i, err)
		}
		if err := sess.Shell(); err != nil {
			t.Fatalf("session %d shell: %v", i, err)
		}
		sessions = append(sessions, sess)
	}

	if !sshSessionRefused(t, client) {
		t.Errorf("session over defaultSSHSessionsPerRun=%d succeeded, want rejected", defaultSSHSessionsPerRun)
	}
	// The cap is shared by every way a session channel starts, not just the shell.
	if !sshSessionRefusedBy(t, client, func(s *ssh.Session) error { return s.Start("true") }) {
		t.Errorf("exec over defaultSSHSessionsPerRun=%d succeeded, want rejected", defaultSSHSessionsPerRun)
	}
	if !sshSessionRefusedBy(t, client, func(s *ssh.Session) error { return s.RequestSubsystem("sftp") }) {
		t.Errorf("sftp over defaultSSHSessionsPerRun=%d succeeded, want rejected", defaultSSHSessionsPerRun)
	}
}

// sshSessionRefused reports whether one more shell on client is refused: the
// channel open (shared cap full, no sync slot) or, because a session channel
// over the shared cap is admitted for a possible wardyn-sync, its shell request.
func sshSessionRefused(t *testing.T, client *ssh.Client) bool {
	t.Helper()
	return sshSessionRefusedBy(t, client, (*ssh.Session).Shell)
}

// sshSessionRefusedBy is sshSessionRefused for any first request on the channel
// (shell, exec, a subsystem): it reports whether the open or that request is refused.
func sshSessionRefusedBy(t *testing.T, client *ssh.Client, start func(*ssh.Session) error) bool {
	t.Helper()
	sess, err := client.NewSession()
	if err != nil {
		return true
	}
	defer sess.Close()
	if _, err := sess.StdinPipe(); err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	return start(sess) != nil
}

// TestSSHGateway_MaxConnectionsEnforced pins the concurrent-handshake cap
// (DefaultSSHMaxHandshakes): a connection accepted over the cap is closed
// immediately, before any handshake byte is exchanged — checked at the raw
// TCP level (no auth needed to observe it; the cap bites before
// NewServerConn is even called).
func TestSSHGateway_MaxConnectionsEnforced(t *testing.T) {
	h := newSSHTestHarness(t, newSSHMemStore(), &sshFakeRunner{}, func(c *Config) { c.SSHMaxHandshakesPerSource = DefaultSSHMaxHandshakes + 1 })

	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < DefaultSSHMaxHandshakes; i++ {
		c, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		conns = append(conns, c)
	}

	over, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial over cap: %v", err)
	}
	defer over.Close()
	_ = over.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	n, rerr := over.Read(buf)
	if n > 0 || rerr == nil {
		t.Errorf("connection over DefaultSSHMaxHandshakes got a byte / no error (n=%d, err=%v), want the server to close it immediately", n, rerr)
	}
}

// TestSSHGateway_EstablishedSessionsLeaveTheHandshakeBound: an authenticated
// connection is counted against the established ceiling, not
// DefaultSSHMaxHandshakes, so with one session open every handshake slot is still
// free: the last of DefaultSSHMaxHandshakes raw connections still gets the server's
// version banner.
func TestSSHGateway_EstablishedSessionsLeaveTheHandshakeBound(t *testing.T) {
	st := newSSHMemStore()
	runID := uuid.New()
	st.putRun(types.AgentRun{ID: runID, CreatedBy: "alice@example.com", State: types.RunRunning, SandboxRef: "sbx-1"})
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: "alice@example.com", PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	h := newSSHTestHarness(t, st, &sshFakeRunner{}, func(c *Config) { c.SSHMaxHandshakesPerSource = DefaultSSHMaxHandshakes })

	client, err := sshDial(t, h, runID.String(), priv)
	if err != nil {
		t.Fatalf("owner's session: %v", err)
	}
	defer client.Close()

	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < DefaultSSHMaxHandshakes; i++ {
		c, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
		if err != nil {
			t.Fatalf("conn %d: %v", i, err)
		}
		conns = append(conns, c)
	}
	last := conns[len(conns)-1]
	_ = last.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 4)
	if n, err := io.ReadFull(last, buf); n != 4 || string(buf) != "SSH-" {
		t.Fatalf("handshake %d beside one open session got %q (err %v), want the version banner", DefaultSSHMaxHandshakes, buf[:n], err)
	}
}

// TestSSHGateway_HandshakeTimeoutFires pins the pre-auth DoS bound itself: a
// connection that never sends the SSH version string is closed by the
// server on its own within sshHandshakeTimeout, not held open forever —
// ssh.NewServerConn has no default timeout, so this deadline is the only
// thing that bounds it. It shrinks sshHandshakeTimeout instead of waiting out
// the real 15s constant (restored after — see
// TestSSHHandshakeTimeout_ProductionValueUnchanged).
func TestSSHGateway_HandshakeTimeoutFires(t *testing.T) {
	prevTimeout := setSSHHandshakeTimeout(50 * time.Millisecond)
	t.Cleanup(func() { setSSHHandshakeTimeout(prevTimeout) })

	h := newSSHTestHarness(t, newSSHMemStore(), &sshFakeRunner{})

	conn, err := net.DialTimeout("tcp", h.addr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	// Never send a client version string — the handshake can never
	// complete. This is NOT "zero bytes ever arrive": unlike the over-cap
	// case above (closed before ssh.NewServerConn is even called), an
	// under-cap connection DOES reach NewServerConn, which sends the
	// server's OWN version banner immediately as part of the protocol —
	// drain and discard it. What is under test is whether the connection
	// EVER closes on its own: a read deadline well past sshHandshakeTimeout
	// distinguishes "closed by the server's own deadline" (io.Copy reaches
	// EOF/an error before ours fires) from "held open forever" (ours fires
	// first, surfacing as a Timeout() net.Error).
	_ = conn.SetReadDeadline(time.Now().Add(sshHandshakeTimeout() + 5*time.Second))
	_, rerr := io.Copy(io.Discard, conn)
	var netErr net.Error
	if errors.As(rerr, &netErr) && netErr.Timeout() {
		t.Fatalf("connection stayed open past sshHandshakeTimeout+5s margin — the server-side deadline never closed it")
	}
}

// TestSSHHandshakeTimeout_ProductionValueUnchanged pins the production
// default of sshHandshakeTimeout. It does not check that a shrinking test restored it —
// that test's own t.Cleanup does.
func TestSSHHandshakeTimeout_ProductionValueUnchanged(t *testing.T) {
	if got := sshHandshakeTimeout(); got != 15*time.Second {
		t.Fatalf("sshHandshakeTimeout() = %v, want the production 15s default", got)
	}
}

// small helpers

// sshOwnedRunningRun seeds a store with one RUNNING, owned run and returns it
// alongside the principal, for the tests that don't need to exercise auth
// itself.
func sshOwnedRunningRun(t *testing.T) (*sshMemStore, types.AgentRun, string) {
	t.Helper()
	st := newSSHMemStore()
	const principal = "alice@example.com"
	run := types.AgentRun{ID: uuid.New(), CreatedBy: principal, State: types.RunRunning, SandboxRef: "sbx-1"}
	st.putRun(run)
	return st, run, principal
}

func containsEnv(env []string, want string) bool {
	for _, e := range env {
		if e == want {
			return true
		}
	}
	return false
}

func containsPrefix(env []string, prefix string) bool {
	for _, e := range env {
		if strings.HasPrefix(e, prefix) {
			return true
		}
	}
	return false
}

// TestSSHGateway_MixedChannelTypesShareOneCap is B2′.
//
// TestSSHGateway_MaxSessionsPerRunEnforced above exercises "session" channels
// only. This proves that "direct-tcpip" (-L forwards) draws on the same
// per-run counter: Wardyn's cap is per-run and shared across channel types,
// inverting the OpenSSH model, where MaxSessions scopes to session channels
// and a direct-tcpip is dispatched straight to the forward path. That
// inversion is why a client which opens shells and forwards together (VS Code
// Remote-SSH being the motivating case) can exhaust a cap that looks generous
// for shells alone.
//
// It also pins the audit: a refusal must be visible to the deployment.
func TestSSHGateway_MixedChannelTypesShareOneCap(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	fr := &sshFakeRunner{
		attachFn: func() (runner.Session, error) { return newFakeShellSession(), nil },
		execFn:   func(runner.ExecSpec) (*runner.ExecSession, error) { return fakeEchoExecSession(), nil },
	}
	h := newSSHTestHarness(t, st, fr)
	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()

	// Fill the cap with a MIX: one fewer session than the cap, then a forward.
	// If the two types had separate counters, both would fit with room to spare
	// and the assertion below would not fire.
	var sessions []*ssh.Session
	var conns []net.Conn
	defer func() {
		for _, s := range sessions {
			_ = s.Close()
		}
		for _, c := range conns {
			_ = c.Close()
		}
	}()
	for i := 0; i < defaultSSHSessionsPerRun-1; i++ {
		sess, err := client.NewSession()
		if err != nil {
			t.Fatalf("session %d: %v", i, err)
		}
		// StdinPipe, not a bare Shell(): see the sibling test — an empty Stdin
		// buffer EOFs immediately and frees the slot before the next iteration,
		// which makes the cap look unenforced.
		if _, err := sess.StdinPipe(); err != nil {
			t.Fatalf("session %d stdin pipe: %v", i, err)
		}
		if err := sess.Shell(); err != nil {
			t.Fatalf("session %d shell: %v", i, err)
		}
		sessions = append(sessions, sess)
	}
	conn, err := client.Dial("tcp", "127.0.0.1:9999")
	if err != nil {
		t.Fatalf("the forward that fills the cap must succeed: %v", err)
	}
	conns = append(conns, conn)

	// The cap is now full via N-1 sessions PLUS one forward. Both of the next
	// two must be refused, whichever type they are.
	t.Run("a further session is refused", func(t *testing.T) {
		if !sshSessionRefused(t, client) {
			t.Errorf("a session opened past the shared cap of %d — the forward above did not consume a slot, so the counter is NOT shared across channel types", defaultSSHSessionsPerRun)
		}
	})
	t.Run("a further forward is refused", func(t *testing.T) {
		if c, err := client.Dial("tcp", "127.0.0.1:9999"); err == nil {
			_ = c.Close()
			t.Errorf("a forward opened past the shared cap of %d — the sessions above did not consume slots, so the counter is NOT shared across channel types", defaultSSHSessionsPerRun)
		}
	})

	// ...and the refusal is visible to the deployment, not just to the client.
	t.Run("the refusal is audited, naming the channel type", func(t *testing.T) {
		ev := waitForAudit(t, h.audit, run.ID, "ssh.channel.reject", "failure")
		if ev.Action == "" {
			t.Fatalf("a channel-cap refusal emitted no audit event: the client sees ResourceShortage and the deployment sees nothing. events=%s",
				auditDump(h.audit.snapshot(), run.ID))
		}
		var got []types.AuditEvent
		for _, e := range h.audit.snapshot() {
			if e.Action == "ssh.channel.reject" {
				got = append(got, e)
			}
		}
		var sawSession, sawForward bool
		for _, ev := range got {
			if strings.Contains(string(ev.Data), `"session"`) {
				sawSession = true
			}
			if strings.Contains(string(ev.Data), `"direct-tcpip"`) {
				sawForward = true
			}
		}
		if !sawSession || !sawForward {
			t.Errorf("audit must distinguish the refused channel type (session=%v direct-tcpip=%v) — that distinction IS the shared-counter evidence", sawSession, sawForward)
		}
	})
}

// sshHealthzField serves one /healthz through the real router for a Server
// with the gateway on and the given proxy command, and returns its "ssh" object.
func sshHealthzField(t *testing.T, proxyCommand string) map[string]json.RawMessage {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	srv := New(Config{
		SSHListenAddr: ":2222", SSHAdvertiseAddr: "ssh.example.com:2222",
		SSHHostKey: hostPriv, SSHProxyCommand: proxyCommand,
	})
	r := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	r.RemoteAddr = "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(w, r)
	var body struct {
		SSH map[string]json.RawMessage `json:"ssh"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode /healthz (%d): %v", w.Code, err)
	}
	return body.SSH
}

func TestSSHGatewayHealthz_ProxyCommandOnlyWhenSet(t *testing.T) {
	const pc = "openssl s_client -quiet -verify_return_error -verify_hostname %h -connect %h:443 -servername %h"
	set := sshHealthzField(t, pc)
	var got string
	if err := json.Unmarshal(set["proxy_command"], &got); err != nil || got != pc {
		t.Fatalf("proxy_command = %s (%v), want %q", set["proxy_command"], err, pc)
	}

	unset := sshHealthzField(t, "")
	keys := slices.Sorted(maps.Keys(unset))
	if want := []string{"advertise_addr", "channels", "enabled", "host_key_fingerprint"}; !slices.Equal(keys, want) {
		t.Fatalf("ssh keys with the proxy command unset = %v, want exactly %v", keys, want)
	}
}

// sshPeer is the one ConnMetadata method sshAuditAuthFailure reads.
type sshPeer struct{ ssh.ConnMetadata }

func (sshPeer) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.IPv4(203, 0, 113, 9), Port: 4444} }

// TestSSHAuditAuthFailure_IsRateBounded: a refused key writes its ssh.authenticate failure row only
// within the shared auth-failure burst, so a caller with no credential cannot make the trail grow with
// its attempts; the drops are counted in wardyn_auth_failed_suppressed_total.
func TestSSHAuditAuthFailure_IsRateBounded(t *testing.T) {
	audit := &recRecorder{}
	frozen := time.Now()
	srv := New(Config{BaseCtx: testBaseCtx(t), Store: runFilesStore{}, Audit: audit, Now: func() time.Time { return frozen }})
	const attempts = 20
	for range attempts {
		srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "unknown", "SHA256:probe", "unregistered key")
	}
	if got := len(audit.snapshot()); got != int(authFailedBurst) {
		t.Errorf("%d refused keys wrote %d ssh.authenticate rows, want the burst of %d", attempts, got, int(authFailedBurst))
	}
	srv.metrics.mu.Lock()
	suppressed := srv.metrics.authFailedSuppressed
	srv.metrics.mu.Unlock()
	if want := int64(attempts - int(authFailedBurst)); suppressed != want {
		t.Errorf("wardyn_auth_failed_suppressed_total = %d, want %d", suppressed, want)
	}
	// The shared bucket is empty now, and a refusal that names a registered key spends its own: its
	// first rows are still recorded, without moving the suppressed counter.
	before := len(audit.snapshot())
	srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "alice@example.com", "SHA256:alice", "not the run owner")
	evs := audit.snapshot()
	if len(evs) != before+1 || evs[len(evs)-1].Actor != "alice@example.com" {
		t.Errorf("attributed refusal with the shared limiter drained wrote %d rows, want 1 naming the principal", len(evs)-before)
	}
	srv.metrics.mu.Lock()
	defer srv.metrics.mu.Unlock()
	if srv.metrics.authFailedSuppressed != suppressed {
		t.Errorf("an attributed refusal moved the suppressed counter to %d from %d", srv.metrics.authFailedSuppressed, suppressed)
	}
}

func sshLimiterServer(t *testing.T) (*Server, *recRecorder) {
	t.Helper()
	audit := &recRecorder{}
	frozen := time.Now()
	return New(Config{BaseCtx: testBaseCtx(t), Store: runFilesStore{}, Audit: audit, Now: func() time.Time { return frozen }}), audit
}

func (s *Server) suppressedCount() int64 {
	s.metrics.mu.Lock()
	defer s.metrics.mu.Unlock()
	return s.metrics.authFailedSuppressed
}

// A flood of refusals that name ONE registered key writes at most the burst of rows, and each dropped
// row is counted. Such a row is written before any signature is checked, so anyone who knows the public
// key can send it.
func TestSSHAuditAuthFailure_OneKeyIsRateBounded(t *testing.T) {
	srv, audit := sshLimiterServer(t)
	const attempts = 20
	for range attempts {
		srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "alice@example.com", "SHA256:alice", "not the run owner")
	}
	if got := len(audit.snapshot()); got != int(authFailedBurst) {
		t.Errorf("%d refusals naming one key wrote %d rows, want the burst of %d", attempts, got, int(authFailedBurst))
	}
	if want := int64(attempts - int(authFailedBurst)); srv.suppressedCount() != want {
		t.Errorf("wardyn_auth_failed_suppressed_total = %d, want %d", srv.suppressedCount(), want)
	}
	// Another key has its own budget.
	srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "bob@example.com", "SHA256:bob", "not the run owner")
	if got := len(audit.snapshot()); got != int(authFailedBurst)+1 {
		t.Errorf("a second key wrote %d rows in all, want %d", got, int(authFailedBurst)+1)
	}
}

// An unattributed flood does not spend a named key's budget (FR-0149).
func TestSSHAuditAuthFailure_UnattributedFloodLeavesAKeyItsBudget(t *testing.T) {
	srv, audit := sshLimiterServer(t)
	for range 30 {
		srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "unknown", "SHA256:probe", "unregistered key")
	}
	before := len(audit.snapshot())
	for range int(authFailedBurst) {
		srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "alice@example.com", "SHA256:alice", "not the run owner")
	}
	if got := len(audit.snapshot()) - before; got != int(authFailedBurst) {
		t.Errorf("a named key wrote %d of its %d rows after an unattributed flood", got, int(authFailedBurst))
	}
}

// The per-key map is capped. Past the cap a key that is not tracked is charged to the shared limiter
// and the map does not grow; a key whose bucket has gone idle is evicted to make room.
func TestSSHAuditAuthFailure_KeyMapIsCapped(t *testing.T) {
	var k sshKeyLimiters
	k.limit = 3
	now := time.Now()
	for _, fp := range []string{"a", "b", "c"} {
		if admitted, tracked := k.allow(fp, now); !admitted || !tracked {
			t.Fatalf("%s: admitted=%v tracked=%v, want both", fp, admitted, tracked)
		}
	}
	if admitted, tracked := k.allow("d", now); admitted || tracked {
		t.Errorf("a fourth key at the cap: admitted=%v tracked=%v, want neither (the caller uses the shared limiter)", admitted, tracked)
	}
	if len(k.buckets) != 3 {
		t.Errorf("map holds %d keys, want it held at 3", len(k.buckets))
	}
	later := now.Add(time.Duration(authFailedBurst/authFailedRatePerSec) * time.Second)
	if admitted, tracked := k.allow("d", later); !admitted || !tracked {
		t.Errorf("after the others went idle, d: admitted=%v tracked=%v, want both", admitted, tracked)
	}
	if len(k.buckets) != 3 {
		t.Errorf("map holds %d keys after the eviction, want 3", len(k.buckets))
	}
	// Through the audit path: a key the map cannot admit spends the shared bucket.
	srv, audit := sshLimiterServer(t)
	srv.sshKeyLimiters.limit = 1
	srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "alice@example.com", "SHA256:alice", "r")
	for range 20 {
		srv.sshAuditAuthFailure(context.Background(), sshPeer{}, nil, "bob@example.com", "SHA256:bob", "r")
	}
	if got := len(audit.snapshot()); got != 1+int(authFailedBurst) {
		t.Errorf("rows = %d, want alice's 1 plus bob's %d from the shared bucket", got, int(authFailedBurst))
	}
}

// The gateway probes an established connection, and closes one whose client makes no progress for
// three intervals, so a dead SSH shell frees the attach slot it holds; a client that answers is left alone.
func TestSSHGateway_ClosesAConnectionThatStopsAnswering(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	prev := setSSHKeepaliveEvery(100 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ClientConfig{User: run.ID.String(), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(h.hostPub), Timeout: 3 * time.Second}

	// A client that answers every probe stays up well past several intervals.
	live, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer live.Close()

	// A client that reads its requests and never replies is a dead peer.
	nc, err := net.DialTimeout("tcp", h.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	deadConn, chans, _, err := ssh.NewClientConn(nc, h.addr, cfg)
	if err != nil {
		t.Fatalf("dial the silent client: %v", err)
	}
	go func() {
		for ch := range chans {
			_ = ch.Reject(ssh.Prohibited, "test")
		}
	}()
	gone := make(chan error, 1)
	go func() { gone <- deadConn.Wait() }()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway kept a connection whose client never answered its keepalive")
	}

	time.Sleep(350 * time.Millisecond) // three more intervals
	if _, _, err := live.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Errorf("the gateway closed a client that answers its probes: %v", err)
	}
}

// panicConn is an ssh.Conn whose keepalive request panics and which records its Close.
type panicConn struct {
	ssh.Conn
	closed chan struct{}
}

func (panicConn) SendRequest(string, bool, []byte) (bool, []byte, error) { panic("probe panic") }
func (c panicConn) Close() error                                         { close(c.closed); return nil }

// A panic in the keepalive request is contained like any other gateway goroutine: the probe goes on
// and closes the connection as silent once three intervals pass with no answer.
func TestSSHProbeConnContainsAPanickingRequest(t *testing.T) {
	prev := setSSHKeepaliveEvery(20 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	c := panicConn{closed: make(chan struct{})}
	res := probeAsync(context.Background(), c, nil, nil, nil)
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("the connection was not closed after its keepalive request panicked")
	}
	if r := <-res; r.why != "silent" {
		t.Errorf("why = %q, want silent", r.why)
	}
}

// livePeerConn answers every keepalive and records its Close.
type livePeerConn struct {
	ssh.Conn
	closed chan struct{}
}

func (livePeerConn) SendRequest(string, bool, []byte) (bool, []byte, error) { return true, nil, nil }
func (c livePeerConn) Close() error                                         { close(c.closed); return nil }

// The keepalive recheck tells "unknown" from "gone": a failed store read keeps an idle connection for the session
// budget (an hour here), every other reason closes it. One case per arm. The test waits on events, never a time
// window: a closing arm on the close, a keeping arm on keepChecks rechecks having run with the connection still open.
// The liveness is marked on every recheck and an unanswered keepalive never trips, so a loaded runner cannot make the
// liveness checks, which this test does not cover, close the connection.
func TestSSHProbeConnRecheckArms(t *testing.T) {
	const keepChecks = 5
	prev := setSSHKeepaliveEvery(20 * time.Millisecond)
	prevN := sshUnansweredNS.Swap(1000)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev); sshUnansweredNS.Store(prevN) })
	srv := newHarness(t).srv
	for _, tc := range []struct {
		name, reason string
		wantClosed   bool
	}{
		{"key lookup failed", sshReasonKeyLookup, false},
		{"run lookup failed", sshReasonRunLookup, false},
		{"session cutoff lookup failed", sshReasonCutoffLookup, false},
		{"key deleted", "SSH key registration changed", true},
		{"session revoked", "SSH key predates session revocation", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := livePeerConn{closed: make(chan struct{})}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			live := newSSHLiveness()
			var checks atomic.Int32
			enough := make(chan struct{})
			b := testBudget(srv, time.Hour, 5*time.Millisecond)
			go sshProbeConn(ctx, c, b, func() (string, bool) {
				live.mark()
				if checks.Add(1) == keepChecks {
					close(enough)
				}
				return tc.reason, sshRecheckUnread(nil, tc.reason)
			}, live)
			select {
			case <-c.closed:
				if !tc.wantClosed {
					t.Fatalf("%q closed an idle connection", tc.reason)
				}
			case <-enough:
				if tc.wantClosed {
					select {
					case <-c.closed:
					case <-time.After(5 * time.Second):
						t.Fatalf("%q did not close the connection", tc.reason)
					}
					return
				}
				select {
				case <-c.closed:
					t.Fatalf("%q closed an idle connection after %d rechecks", tc.reason, keepChecks)
				default:
				}
			case <-time.After(30 * time.Second):
				t.Fatalf("%q: neither a close nor %d rechecks in 30s", tc.reason, keepChecks)
			}
		})
	}
}

// probeResult is what sshProbeConn returned.
type probeResult struct {
	why   string
	after time.Duration
}

// probeAsync runs sshProbeConn on its own goroutine and hands back what it returned.
func probeAsync(ctx context.Context, c ssh.Conn, b *sessionBudget, recheck func() (string, bool), live *sshLiveness) <-chan probeResult {
	res := make(chan probeResult, 1)
	go func() {
		why, after := sshProbeConn(ctx, c, b, recheck, live)
		res <- probeResult{why, after}
	}()
	return res
}

// markEvery marks live every d until the test ends: a client whose traffic keeps flowing.
func markEvery(t *testing.T, live *sshLiveness, d time.Duration) {
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		tick := time.NewTicker(d)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				live.mark()
			}
		}
	}()
}

// stuckPeerConn is an ssh.Conn whose keepalive request never gets an answer until the test ends. It counts the
// requests and records its Close.
type stuckPeerConn struct {
	ssh.Conn
	calls   atomic.Int32
	release chan struct{}
	closed  chan struct{}
	once    sync.Once
}

func newStuckPeerConn(t *testing.T) *stuckPeerConn {
	c := &stuckPeerConn{release: make(chan struct{}), closed: make(chan struct{})}
	t.Cleanup(func() { close(c.release) })
	return c
}

func (c *stuckPeerConn) SendRequest(string, bool, []byte) (bool, []byte, error) {
	c.calls.Add(1)
	<-c.release
	return false, nil, io.EOF
}

func (c *stuckPeerConn) Close() error { c.once.Do(func() { close(c.closed) }); return nil }

// slowReadConn drains what the gateway sends at a fixed rate, as a person's slow link does: each Read takes at most
// 16 KiB and then waits as long as that many bytes take at rate bytes a second.
type slowReadConn struct {
	net.Conn
	rate int
}

func (c slowReadConn) Read(p []byte) (int, error) {
	if len(p) > 16<<10 {
		p = p[:16<<10]
	}
	n, err := c.Conn.Read(p)
	time.Sleep(time.Duration(n) * time.Second / time.Duration(c.rate))
	return n, err
}

// A forward that sends toward a slow client queues the gateway's keepalive behind its data, so the answer lags many
// intervals. The client's window updates still arrive, so the gateway's channel writes complete and the connection
// stays. The drain rate is set so the window updates (about every 96 KiB the client reads) come well inside the
// silent bound while the answer lags by about a second, ten intervals.
func TestSSHGateway_KeepsABusyConnectionWhoseAnswerLags(t *testing.T) {
	prevEvery := setSSHKeepaliveEvery(100 * time.Millisecond)
	prevN := sshUnansweredNS.Swap(1000)
	t.Cleanup(func() { setSSHKeepaliveEvery(prevEvery); sshUnansweredNS.Store(prevN) })

	// The backend the forward's relay dials writes zeros until its connection closes.
	backend, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	go func() {
		for {
			c, err := backend.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				zeros := make([]byte, 32<<10)
				for {
					if _, err := c.Write(zeros); err != nil {
						return
					}
				}
			}()
		}
	}()
	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) {
		c, err := net.Dial("tcp", backend.Addr().String())
		if err != nil {
			return nil, err
		}
		return &runner.ExecSession{Stdout: c, Wait: func() (int, error) { return 0, nil }, Close: c.Close}, nil
	}}
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	h := newSSHTestHarness(t, st, fr)

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := net.DialTimeout("tcp", h.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	cc, chans, reqs, err := ssh.NewClientConn(slowReadConn{Conn: nc, rate: 2 << 20}, h.addr, &ssh.ClientConfig{User: run.ID.String(),
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(h.hostPub), Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	gone := make(chan struct{})
	go func() { _ = client.Wait(); close(gone) }()

	fwd, err := client.Dial("tcp", "127.0.0.1:9999")
	if err != nil {
		t.Fatalf("forward: %v", err)
	}
	defer fwd.Close()
	buf := make([]byte, 32<<10)
	for start := time.Now(); time.Since(start) < 2*time.Second; {
		if _, err := fwd.Read(buf); err != nil {
			t.Fatalf("the forward ended while its client was reading: %v", err)
		}
	}
	select {
	case <-gone:
		t.Fatal("the gateway closed a busy connection whose keepalive answer lagged behind its data")
	default:
	}
}

// A client that opens no channel and answers each keepalive stays, and the gateway still answers its global
// requests with failure: a keepalive gets false, and so does "tcpip-forward", so -R stays refused.
func TestSSHGateway_KeepsAQuietConnectionThatAnswers(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	prev := setSSHKeepaliveEvery(50 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	client, err := sshDial(t, h, run.ID.String(), priv)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer client.Close()
	if closedWithin(client, time.Second) {
		t.Fatal("the gateway closed a quiet client that answers its keepalives")
	}
	if ok, _, err := client.SendRequest("keepalive@openssh.com", true, nil); err != nil || ok {
		t.Errorf("keepalive = %v, %v; want false, nil", ok, err)
	}
	fwd := ssh.Marshal(struct {
		Addr string
		Port uint32
	}{"127.0.0.1", 0})
	if ok, _, err := client.SendRequest("tcpip-forward", true, fwd); err != nil || ok {
		t.Errorf("tcpip-forward = %v, %v; want false, nil", ok, err)
	}
}

// rawAfterConn lets the ssh client use the connection for its handshake; once raw is set the client's own writes
// are dropped, so only the test's bytes reach the gateway.
type rawAfterConn struct {
	net.Conn
	raw atomic.Bool
}

func (c *rawAfterConn) Write(p []byte) (int, error) {
	if c.raw.Load() {
		return len(p), nil
	}
	return c.Conn.Write(p)
}

// Bytes that never complete an authenticated message are not progress: after the handshake the client starts an
// AES-GCM packet, whose length travels in clear, and trickles its body a byte at a time. The gateway closes the
// connection once three intervals pass with nothing decoded.
func TestSSHGateway_ClosesATransportThatNeverCompletesAMessage(t *testing.T) {
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	prev := setSSHKeepaliveEvery(100 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	h := newSSHTestHarness(t, st, &sshFakeRunner{})

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := net.DialTimeout("tcp", h.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	rc := &rawAfterConn{Conn: nc}
	cfg := &ssh.ClientConfig{User: run.ID.String(), Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(h.hostPub), Timeout: 3 * time.Second}
	cfg.Ciphers = []string{"aes128-gcm@openssh.com"}
	cc, _, _, err := ssh.NewClientConn(rc, h.addr, cfg)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer cc.Close()
	rc.raw.Store(true)
	gone := make(chan struct{})
	go func() { _ = cc.Wait(); close(gone) }()

	start := time.Now()
	var length [4]byte
	binary.BigEndian.PutUint32(length[:], 200000) // under maxPacket, so the gateway waits for the body
	if _, err := nc.Write(length[:]); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case <-tick.C:
				if _, err := nc.Write([]byte{0}); err != nil {
					return
				}
			}
		}
	}()
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Fatal("the gateway kept a connection whose transport never completed a message")
	}
	// Three silent intervals are 300ms from the last mark, which came before start; a byte-counting liveness would
	// keep it open past 2s.
	if took := time.Since(start); took < 150*time.Millisecond || took > 2*time.Second {
		t.Errorf("closed after %v, want between 150ms and 2s", took)
	}
}

// A client whose traffic keeps flowing but which never answers one keepalive is closed once that keepalive has
// waited sshUnansweredNS intervals, and no second keepalive goes out while the first is outstanding.
func TestSSHProbeConnClosesOnTheUnansweredBound(t *testing.T) {
	// 100ms intervals: the marker would have to stall for the whole 300ms silent bound to turn this into "silent".
	prevEvery := setSSHKeepaliveEvery(100 * time.Millisecond)
	prevN := sshUnansweredNS.Swap(5)
	t.Cleanup(func() { setSSHKeepaliveEvery(prevEvery); sshUnansweredNS.Store(prevN) })
	c := newStuckPeerConn(t)
	live := newSSHLiveness()
	markEvery(t, live, 5*time.Millisecond)

	start := time.Now()
	res := probeAsync(context.Background(), c, nil, nil, live)
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a keepalive unanswered past the bound did not close the connection")
	}
	took := time.Since(start)
	r := <-res
	// The keepalive goes out at 100ms and is unanswered after five intervals more, at 600ms.
	if took < 400*time.Millisecond || took > 2*time.Second {
		t.Errorf("closed after %v, want between 400ms and 2s", took)
	}
	if r.why != "unanswered" {
		t.Errorf("why = %q, want unanswered", r.why)
	}
	if n := c.calls.Load(); n != 1 {
		t.Errorf("keepalive requests = %d, want 1", n)
	}
}

// A client with no progress at all is closed after three intervals, with one keepalive sent.
func TestSSHProbeConnClosesAfterThreeQuietIntervals(t *testing.T) {
	prev := setSSHKeepaliveEvery(100 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	c := newStuckPeerConn(t)

	start := time.Now()
	res := probeAsync(context.Background(), c, nil, nil, newSSHLiveness())
	select {
	case <-c.closed:
		t.Fatalf("closed after %v, before one and a half intervals", time.Since(start))
	case <-time.After(150 * time.Millisecond):
	}
	select {
	case <-c.closed:
	case <-time.After(time.Until(start.Add(time.Second))):
		t.Fatal("a silent connection was not closed by 1s")
	}
	r := <-res
	// after is the measured quiet time: three intervals or more, where one late answer used to close at two.
	if r.why != "silent" || r.after < 300*time.Millisecond {
		t.Errorf("why, after = %q, %v; want silent after at least 300ms", r.why, r.after)
	}
	if n := c.calls.Load(); n != 1 {
		t.Errorf("keepalive requests = %d, want 1", n)
	}
}

// fixedChannel is an ssh.Channel whose Read and Write return n and err.
type fixedChannel struct {
	ssh.Channel
	n   int
	err error
}

func (c fixedChannel) Read([]byte) (int, error)  { return c.n, c.err }
func (c fixedChannel) Write([]byte) (int, error) { return c.n, c.err }
func (c fixedChannel) Stderr() io.ReadWriter     { return fixedRW{n: c.n, err: c.err} }

// fixedRW is a stderr stream whose Read and Write return n and err.
type fixedRW struct {
	n   int
	err error
}

func (r fixedRW) Read([]byte) (int, error)  { return r.n, r.err }
func (r fixedRW) Write([]byte) (int, error) { return r.n, r.err }

// fixedNewChannel is an ssh.NewChannel whose Accept returns ch and err.
type fixedNewChannel struct {
	ssh.NewChannel
	ch  ssh.Channel
	err error
}

func (n fixedNewChannel) Accept() (ssh.Channel, <-chan *ssh.Request, error) { return n.ch, nil, n.err }

// A channel marks progress only when a read returned data or a write completed bytes, and every accepted gateway
// channel is wrapped.
func TestSSHLiveChannelMarksOnlyOnData(t *testing.T) {
	live := newSSHLiveness()
	time.Sleep(time.Millisecond)
	buf := make([]byte, 8)
	if _, err := (sshLiveChannel{Channel: fixedChannel{err: io.EOF}, live: live}).Read(buf); err != io.EOF {
		t.Fatalf("read err = %v, want EOF", err)
	}
	if _, err := (sshLiveChannel{Channel: fixedChannel{err: errors.New("channel closed")}, live: live}).Write(buf); err == nil {
		t.Fatal("a failed write returned no error")
	}
	if got := live.last.Load(); got != 0 {
		t.Fatalf("an empty read or a failed write marked progress (last = %d)", got)
	}
	data := sshLiveChannel{Channel: fixedChannel{n: 4}, live: live}
	_, _ = data.Read(buf)
	afterRead := live.last.Load()
	if afterRead == 0 {
		t.Fatal("a read that returned data did not mark progress")
	}
	time.Sleep(time.Millisecond)
	_, _ = data.Write(buf)
	if live.last.Load() <= afterRead {
		t.Fatal("a completed write did not mark progress")
	}

	ch, _, err := sshLiveNewChannel{NewChannel: fixedNewChannel{ch: fixedChannel{n: 1}}, live: live}.Accept()
	if lc, ok := ch.(sshLiveChannel); err != nil || !ok || lc.live != live {
		t.Fatalf("Accept = %T, %v; want an sshLiveChannel on the connection's liveness", ch, err)
	}
	if ch, _, err := (sshLiveNewChannel{NewChannel: fixedNewChannel{err: errors.New("refused")}, live: live}).Accept(); err == nil || ch != nil {
		t.Fatalf("a failed Accept = %v, %v; want nil and its error", ch, err)
	}
}

// Traffic does not defer the access recheck: a key that is gone closes a connection whose client keeps marking at the
// first tick, before any liveness bound.
func TestSSHProbeConnRecheckRunsUnderTraffic(t *testing.T) {
	prev := setSSHKeepaliveEvery(20 * time.Millisecond)
	t.Cleanup(func() { setSSHKeepaliveEvery(prev) })
	srv := newHarness(t).srv
	c := livePeerConn{closed: make(chan struct{})}
	live := newSSHLiveness()
	markEvery(t, live, 5*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var checks atomic.Int32
	const reason = "SSH key registration changed"
	res := probeAsync(ctx, c, testBudget(srv, time.Hour, 5*time.Millisecond), func() (string, bool) {
		checks.Add(1)
		return reason, sshRecheckUnread(nil, reason)
	}, live)
	select {
	case <-c.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("a key that is gone did not close a connection with traffic")
	}
	if r := <-res; r.why != "" {
		t.Errorf("why = %q, want empty: the recheck closed it", r.why)
	}
	if n := checks.Load(); n != 1 {
		t.Errorf("rechecks before the close = %d, want 1: the first tick", n)
	}
}

// A channel's stderr marks progress as its data does, and a mark never moves the last progress back.
func TestSSHLiveChannelStderrMarksAndMarksOnlyMoveForward(t *testing.T) {
	live := newSSHLiveness()
	time.Sleep(time.Millisecond)
	buf := make([]byte, 8)
	if _, err := (sshLiveChannel{Channel: fixedChannel{err: io.EOF}, live: live}).Stderr().Read(buf); err != io.EOF {
		t.Fatalf("stderr read err = %v, want EOF", err)
	}
	if _, err := (sshLiveChannel{Channel: fixedChannel{err: errors.New("channel closed")}, live: live}).Stderr().Write(buf); err == nil {
		t.Fatal("a failed stderr write returned no error")
	}
	if got := live.last.Load(); got != 0 {
		t.Fatalf("an empty stderr read or a failed stderr write marked progress (last = %d)", got)
	}
	stderr := sshLiveChannel{Channel: fixedChannel{n: 4}, live: live}.Stderr()
	_, _ = stderr.Read(buf)
	afterRead := live.last.Load()
	if afterRead == 0 {
		t.Fatal("a stderr read that returned data did not mark progress")
	}
	time.Sleep(time.Millisecond)
	_, _ = stderr.Write(buf)
	if live.last.Load() <= afterRead {
		t.Fatal("a completed stderr write did not mark progress")
	}

	later := int64(time.Hour)
	live.last.Store(later)
	live.mark()
	if got := live.last.Load(); got != later {
		t.Fatalf("a mark moved the last progress back from %d to %d", later, got)
	}
}

// A command that writes only to stderr, toward a slow client, keeps its connection while the keepalive answer waits
// behind that data: the gateway's stderr writes complete as the client's window updates arrive.
func TestSSHGateway_KeepsAStderrOnlyCommandWhoseAnswerLags(t *testing.T) {
	prevEvery := setSSHKeepaliveEvery(100 * time.Millisecond)
	prevN := sshUnansweredNS.Swap(1000)
	t.Cleanup(func() { setSSHKeepaliveEvery(prevEvery); sshUnansweredNS.Store(prevN) })

	fr := &sshFakeRunner{execFn: func(runner.ExecSpec) (*runner.ExecSession, error) {
		stdoutR, stdoutW := io.Pipe() // stdout stays open and silent
		stderrR, stderrW := io.Pipe()
		go func() {
			zeros := make([]byte, 32<<10)
			for {
				if _, err := stderrW.Write(zeros); err != nil {
					return
				}
			}
		}()
		return &runner.ExecSession{Stdout: stdoutR, Stderr: stderrR, Wait: func() (int, error) { return 0, nil },
			Close: func() error { _ = stdoutW.Close(); _ = stderrR.Close(); return nil }}, nil
	}}
	st, run, principal := sshOwnedRunningRun(t)
	priv, pub := mustSSHKeypair(t)
	st.putKey(types.SSHPublicKey{Fingerprint: ssh.FingerprintSHA256(pub), Principal: principal, PublicKey: string(ssh.MarshalAuthorizedKey(pub))})
	h := newSSHTestHarness(t, st, fr)

	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	nc, err := net.DialTimeout("tcp", h.addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nc.Close()
	cc, chans, reqs, err := ssh.NewClientConn(slowReadConn{Conn: nc, rate: 2 << 20}, h.addr, &ssh.ClientConfig{User: run.ID.String(),
		Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)}, HostKeyCallback: ssh.FixedHostKey(h.hostPub), Timeout: 3 * time.Second})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
	gone := make(chan struct{})
	go func() { _ = client.Wait(); close(gone) }()

	sess, err := client.NewSession()
	if err != nil {
		t.Fatalf("new session: %v", err)
	}
	defer sess.Close()
	stderr, err := sess.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.Start("write-to-stderr"); err != nil {
		t.Fatalf("start: %v", err)
	}
	buf := make([]byte, 32<<10)
	for start := time.Now(); time.Since(start) < 2*time.Second; {
		if _, err := stderr.Read(buf); err != nil {
			t.Fatalf("stderr ended while its client was reading: %v", err)
		}
	}
	select {
	case <-gone:
		t.Fatal("the gateway closed a connection whose only traffic was a command's stderr")
	default:
	}
}
