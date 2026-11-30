// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingSink is the audit.Sink WithSIEM fans the committed credential.mint
// event to. It keeps each event with the ctx error Emit saw, because a sink is
// allowed to skip on a done ctx (sinks.SyslogSink.Emit does) — a cancelled ctx
// reaching Emit IS a dropped SIEM event in production.
type recordingSink struct {
	mu      sync.Mutex
	events  []types.AuditEvent
	ctxErrs []error
}

func (s *recordingSink) Name() string { return "recording" }

func (s *recordingSink) Emit(ctx context.Context, ev types.AuditEvent) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, ev)
	s.ctxErrs = append(s.ctxErrs, ctx.Err())
	return nil
}

func (s *recordingSink) snapshot() ([]types.AuditEvent, []error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.events), slices.Clone(s.ctxErrs)
}

// assertSIEMMints asserts the sink saw exactly one credential.mint SUCCESS per
// jti in wantJTIs and nothing else, each on a live ctx, and that no event's Data
// carries the minted token bytes.
func assertSIEMMints(t *testing.T, s *recordingSink, token string, wantJTIs ...string) {
	t.Helper()
	events, ctxErrs := s.snapshot()
	if len(events) != len(wantJTIs) {
		t.Fatalf("SIEM events = %d, want %d (one per winning mint)", len(events), len(wantJTIs))
	}
	var got []string
	for i, ev := range events {
		if ev.Action != "credential.mint" || ev.Outcome != "success" {
			t.Fatalf("SIEM event %d = %s/%s, want credential.mint/success", i, ev.Action, ev.Outcome)
		}
		if ctxErrs[i] != nil {
			t.Fatalf("SIEM event %d emitted on a done ctx (%v): a sink may drop it", i, ctxErrs[i])
		}
		if token != "" && strings.Contains(string(ev.Data), token) {
			t.Fatalf("SIEM event %d Data carries the minted token: %s", i, ev.Data)
		}
		got = append(got, jtiOf(t, ev))
	}
	slices.Sort(got)
	want := slices.Sorted(slices.Values(wantJTIs))
	if !slices.Equal(got, want) {
		t.Fatalf("SIEM event jtis = %v, want %v", got, want)
	}
}

func jtiOf(t *testing.T, ev types.AuditEvent) string {
	t.Helper()
	var d struct {
		JTI string `json:"jti"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatalf("SIEM event Data: %v", err)
	}
	return d.JTI
}

// TestMint_SIEMEmitSurvivesCallerHangupAfterCommit: the mint is committed and
// the credential is already the caller's when the client hangs up. The SIEM copy
// of the committed credential.mint must still go out — a sink that honours the
// request ctx (sinks.SyslogSink) would otherwise drop a compliance record of a
// credential that exists.
func TestMint_SIEMEmitSurvivesCallerHangupAfterCommit(t *testing.T) {
	b, db, _, _ := newTestBroker(t)
	sink := &recordingSink{}
	b.WithSIEM(sink)
	runID := uuid.New()
	spec := githubGrantSpec(t, true)
	gid := seedGrant(db, runID, spec)
	seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)

	ctx, cancel := context.WithCancel(gateCtx(runID))
	defer cancel()
	db.onCommit = cancel

	minted, err := b.MintForGrant(ctx, callerFor(runID), gid)
	if err != nil {
		t.Fatalf("MintForGrant: %v", err)
	}
	if ctx.Err() == nil {
		t.Fatal("onCommit did not cancel the request ctx; the test proves nothing")
	}
	assertSIEMMints(t, sink, minted.Token, minted.JTI)
}

// TestMint_MCPServerMintRowsNameTheServer: a mint an MCP server's proxy asked for names the server on its
// in-transaction success row, on that row's SIEM copy and on a refused mint's row, so no reader of the agent's
// trail takes the server's credential for the agent's. The agent's own mints name no server.
func TestMint_MCPServerMintRowsNameTheServer(t *testing.T) {
	for name, key := range map[string]string{"an MCP server's proxy": "files", "the agent": ""} {
		t.Run(name, func(t *testing.T) {
			b, db, au, _ := newTestBroker(t)
			sink := &recordingSink{}
			b.WithSIEM(sink)
			runID := uuid.New()
			ctx := gateCtx(runID)
			if key != "" {
				ctx = audit.WithMCPSandbox(ctx, key)
			}
			spec := githubGrantSpec(t, true)
			gid := seedGrant(db, runID, spec)
			ok := seedApproval(db, runID, gid, spec.Scope, types.ApprovalApproved)
			refused := seedGrant(db, runID, spec)
			if key != "" { // the server's sandbox row holds both grants, and its approvals are stamped as its own
				db.mcp[key] = []fakeMCPRow{{state: "ready", digest: "mcp-d1", jti: fakeRunJTI, grants: []uuid.UUID{gid, refused}}}
				mcpStamped(db.approvals[ok], key)
			}
			if _, err := b.MintForGrant(ctx, callerFor(runID), gid); err != nil {
				t.Fatalf("MintForGrant: %v", err)
			}
			// A second grant whose approval widened its scope is refused through the recorder.
			widened, _ := json.Marshal(githubScope{Repos: []string{"acme/widgets", "acme/secrets"}, Permissions: map[string]string{"contents": "write"}})
			widenedID := seedApproval(db, runID, refused, widened, types.ApprovalApproved)
			if key != "" {
				mcpStamped(db.approvals[widenedID], key)
			}
			if _, err := b.MintForGrant(ctx, callerFor(runID), refused); !errors.Is(err, ErrScopeMismatch) {
				t.Fatalf("the widened mint = %v, want ErrScopeMismatch", err)
			}

			rows, denied := db.mintAudits(), au.byAction("credential.mint")
			forwarded, _ := sink.snapshot()
			if len(rows) != 1 || len(forwarded) != 1 || len(denied) != 1 || denied[0].Outcome != "denied" {
				t.Fatalf("in-tx rows %+v, SIEM copies %+v, recorded %+v: want one success row, its copy and one denied row", rows, forwarded, denied)
			}
			for what, data := range map[string]json.RawMessage{
				"the in-transaction success row": json.RawMessage(rows[0].data),
				"its SIEM copy":                  forwarded[0].Data,
				"the refused mint's row":         denied[0].Data,
			} {
				if got := audit.MCPSandboxOfData(data); got != key {
					t.Errorf("%s: mcp_sandbox = %q, want %q (data %s)", what, got, key, data)
				}
			}
		})
	}
}
