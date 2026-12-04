// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A console edit of the host lists, held for review over a stored require, keeps require when approved, and so does a
// change held before the field existed (its payload names no tls_post_quantum); an explicit report, held and approved
// under the same review, lowers it.
func TestPG_EgressBaselineHeldEditKeepsPostQuantumRequire(t *testing.T) {
	e := newGovEnv(t)
	ctx := context.Background()
	if _, err := e.pg.PutSiteConfig(ctx, withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})); err != nil {
		t.Fatal(err)
	}
	posture := func() string {
		sc, err := e.pg.GetSiteConfig(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return sc.EgressPostQuantum()
	}
	const console = `{"baseline_hosts":["llm.corp.example"],"internal_host_suffixes":[]}`
	e.approve(e.pending(e.call(e.alice, http.MethodPut, egressBaselinePath, console)).ID)
	if got := posture(); got != proxy.PostQuantumRequire {
		t.Fatalf("an approved console edit stored %q, want require kept", got)
	}

	held := e.pending(e.call(e.alice, http.MethodPut, egressBaselinePath, `{"baseline_hosts":["b.corp.example"],"internal_host_suffixes":[]}`))
	if _, err := e.pool.Exec(ctx, `UPDATE governance_changes SET payload = $1::jsonb WHERE id = $2`,
		`{"baseline_hosts":["b.corp.example"],"internal_host_suffixes":[]}`, held.ID); err != nil {
		t.Fatal(err)
	}
	e.approve(held.ID)
	if got := posture(); got != proxy.PostQuantumRequire {
		t.Fatalf("a change held before the field existed stored %q, want require kept", got)
	}

	e.approve(e.pending(e.call(e.alice, http.MethodPut, egressBaselinePath, `{"baseline_hosts":["b.corp.example"],"internal_host_suffixes":[],"tls_post_quantum":"report"}`)).ID)
	if got := posture(); got != "" {
		t.Fatalf("an approved explicit report stored %q, want it lowered", got)
	}
}
