// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestCapAuditTarget is the unit half — the rule, without a database.
//
// The audit `target` is `r.URL.Path` on the authz.denied / auth.fail lanes,
// and chi matches a path of any length up to MaxHeaderBytes+4096 (~1 MiB).
// The AUTHENTICATED lane has no limiter, so a member looping
// `PUT /policies/<1 MiB>` writes megabyte rows into an append-only table an
// operator cannot delete. The cap runs at the recorders, not at
// Server.auditEvent, because internal/approval builds AuditEvent values
// directly and would bypass an api-layer cap entirely.
func TestCapAuditTarget(t *testing.T) {
	long := strings.Repeat("a", 64*1024)
	got := store.CapAuditTarget(long)
	if len(got) > store.MaxAuditTargetLen+len(store.AuditTargetTruncatedMarker) {
		t.Fatalf("capped target is %d bytes, want <= %d",
			len(got), store.MaxAuditTargetLen+len(store.AuditTargetTruncatedMarker))
	}
	if !strings.HasSuffix(got, store.AuditTargetTruncatedMarker) {
		t.Errorf("a truncated target must SAY it was truncated, or the row reads as a real path: %q", got[len(got)-40:])
	}

	// NEGATIVE CONTROL: an ordinary target is byte-identical. Every audit query
	// an operator writes matches on this column exactly.
	for _, ok := range []string{
		"/api/v1/runs/" + uuid.NewString(),
		"", "registry.npmjs.org", strings.Repeat("b", store.MaxAuditTargetLen),
	} {
		if store.CapAuditTarget(ok) != ok {
			t.Errorf("CapAuditTarget(%q) rewrote a target that is already within the cap", ok)
		}
	}
}

// A multi-byte rune straddling the cap, and a bare invalid byte, both left text
// Postgres refuses (22021) and the spool replays forever. The capped target must be
// valid UTF-8 and still carry the marker; a valid target is untouched.
// Capping is idempotent: a target that was cut and given the marker is left as it is by a second cap, which is what a
// replay of a stored or refused row does. The case that broke it: the cut falls back to a rune boundary, so the cut
// target plus the marker is longer than the cap and used to be cut again.
func TestCapAuditTarget_Idempotent(t *testing.T) {
	edge := strings.Repeat("a", 506) + "\x00" + "\U0001F600" + "a" // 514 bytes once the NUL is U+FFFD
	for name, target := range map[string]string{
		"rune straddles the cut": strings.Repeat("a", 506) + "\uFFFD" + "\U0001F600" + "a",
		"edge after replacement": strings.ReplaceAll(edge, "\x00", "\uFFFD"),
		"ascii":                  strings.Repeat("a", 3000),
		"two byte runes":         strings.Repeat("é", 400),
	} {
		once := store.CapAuditTarget(target)
		if twice := store.CapAuditTarget(once); twice != once {
			t.Errorf("%s: the second cap changed %d bytes to %d: %q", name, len(once), len(twice), twice[max(0, len(twice)-30):])
		}
		if !strings.HasSuffix(once, store.AuditTargetTruncatedMarker) || strings.Count(once, store.AuditTargetTruncatedMarker) != 1 {
			t.Errorf("%s: %q, want exactly one marker at the end", name, once[max(0, len(once)-30):])
		}
	}
}

// Only a target a cut can have produced is left alone by the cap: a valid UTF-8 prefix of 509 to 512 bytes (the cut
// falls back at most three bytes to a rune boundary) and the marker. A marker on a target outside those bounds is cut
// like any over-long target, so the federated row check, which refuses a target the cap would change, refuses it.
func TestCapAuditTarget_OnlyARealCutIsLeftAlone(t *testing.T) {
	marker := store.AuditTargetTruncatedMarker
	for prefixLen := 505; prefixLen <= 516; prefixLen++ {
		target := strings.Repeat("a", prefixLen) + marker
		capped := store.CapAuditTarget(target)
		wantSame := prefixLen >= store.MaxAuditTargetLen-3 && prefixLen <= store.MaxAuditTargetLen
		if (capped == target) != wantSame {
			t.Errorf("prefix %d bytes (%d in all): cap left it alone = %v, want %v", prefixLen, len(target), capped == target, wantSame)
		}
		// Every target here is over the limit, so the federated check accepts exactly what the cap leaves alone.
		if problem := store.FederatedRowProblem(types.FederatedAuditRow{Target: target}); (problem == "") != wantSame {
			t.Errorf("prefix %d bytes (%d in all): federated row problem %q, want accepted = %v", prefixLen, len(target), problem, wantSame)
		}
	}
	// The four lengths a real cut gives: 512 for ASCII, and 511, 510 and 509 where a 4-byte rune straddles the cap.
	for prefixLen := 509; prefixLen <= 512; prefixLen++ {
		raw := strings.Repeat("a", prefixLen) + "\U0001F600" + "a"
		if prefixLen == 512 {
			raw = strings.Repeat("a", 600)
		}
		once := store.CapAuditTarget(raw)
		if want := strings.Repeat("a", prefixLen); !strings.HasPrefix(once, want) || len(once) != prefixLen+len(marker) {
			t.Fatalf("cut of the %d-byte case = %d bytes, want %d", prefixLen, len(once), prefixLen+len(marker))
		}
		if twice := store.CapAuditTarget(once); twice != once {
			t.Errorf("prefix %d: the second cap changed the target", prefixLen)
		}
		if problem := store.FederatedRowProblem(types.FederatedAuditRow{Target: once}); problem != "" {
			t.Errorf("prefix %d: a real cut was refused: %s", prefixLen, problem)
		}
	}
}

func TestCapAuditTarget_StaysValidUTF8(t *testing.T) {
	// 511 ASCII bytes then a 2-byte rune: the cut at byte 512 falls inside it.
	straddle := strings.Repeat("a", store.MaxAuditTargetLen-1) + "é" + strings.Repeat("b", 64)
	for name, in := range map[string]string{
		"rune across the cap": straddle,
		"3-byte rune across":  strings.Repeat("a", store.MaxAuditTargetLen-1) + "€" + "tail",
		"bare invalid byte":   "/api/v1/policies/\xff",
		"invalid and long":    "\xff" + strings.Repeat("a", 2*store.MaxAuditTargetLen),
	} {
		got := store.CapAuditTarget(in)
		if !utf8.ValidString(got) {
			t.Errorf("%s: CapAuditTarget returned invalid UTF-8: %q", name, got)
		}
		if len(got) > store.MaxAuditTargetLen+len(store.AuditTargetTruncatedMarker) {
			t.Errorf("%s: capped target is %d bytes", name, len(got))
		}
		if len(in) > store.MaxAuditTargetLen && !strings.HasSuffix(got, store.AuditTargetTruncatedMarker) {
			t.Errorf("%s: a cut target must say so", name)
		}
	}
	// A valid target within the cap stays byte-identical, multi-byte or not.
	for _, ok := range []string{"/api/v1/é/€", strings.Repeat("é", store.MaxAuditTargetLen/2)} {
		if store.CapAuditTarget(ok) != ok {
			t.Errorf("CapAuditTarget(%q) rewrote a valid target within the cap", ok)
		}
	}
}

// TestPG_InsertAuditEventCapsTheTarget is the durable half: the cap has to hold
// at the write, not merely in a helper nobody calls.
func TestPG_InsertAuditEventCapsTheTarget(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	ev := types.AuditEvent{
		ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorHuman,
		Actor: "sub-member", Action: "authz.denied",
		Target: "/api/v1/policies/" + strings.Repeat("z", 64*1024), Outcome: "denied",
	}
	if err := (store.Recorder{Pool: pool}).Record(ctx, ev); err != nil {
		t.Fatalf("record: %v", err)
	}

	rows, err := store.NewPG(pool).QueryRecentAuditEvents(ctx, 200)
	if err != nil {
		t.Fatalf("query audit: %v", err)
	}
	var found bool
	for _, got := range rows {
		if got.ID != ev.ID {
			continue
		}
		found = true
		if len(got.Target) > store.MaxAuditTargetLen+len(store.AuditTargetTruncatedMarker) {
			t.Fatalf("persisted target is %d bytes — a member can still fill the append-only table "+
				"with rows the operator cannot prune", len(got.Target))
		}
	}
	if !found {
		t.Fatal("the event did not land")
	}
}
