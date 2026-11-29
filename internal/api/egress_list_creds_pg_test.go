// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// lsFailGetSecrets fails every Get while *fail holds.
type lsFailGetSecrets struct {
	*memSecrets
	fail *bool
}

func (s lsFailGetSecrets) For(owner string) secretstore.Store {
	return lsFailGetSecrets{memSecrets: s.memSecrets.For(owner).(*memSecrets), fail: s.fail}
}

func (s lsFailGetSecrets) Get(ctx context.Context, name string) ([]byte, error) {
	if *s.fail {
		return nil, secretstore.ErrUnavailable
	}
	return s.memSecrets.Get(ctx, name)
}

// A process that never held a retired version's value and cannot read it does not record the version's mask as
// retired, so its next pass reads the value and masks it through the grace.
func TestListSourceCredRetiredMaskRetriedAfterFailedRead(t *testing.T) {
	e := newLSADOEnv(t, false)
	ctx := context.Background()
	a := e.stage(e.alice, lsTokenA)
	e.putSource(a, lsUnit(e.unit.ID))
	if w := e.activate(e.stage(e.alice, lsTokenB)); w.Code != http.StatusOK {
		t.Fatalf("activate = %d %s", w.Code, w.Body)
	}
	fail := true
	reg := secretmask.NewRegistry()
	restarted := e.otherServer(func(c *Config) {
		c.MaskRegistry = reg
		c.Secrets = secretstore.Audited(lsFailGetSecrets{memSecrets: e.mem, fail: &fail}, e.reads)
	})
	masked := func(v string) bool {
		return !strings.Contains(string(reg.JSONVariantMasker(uuid.Nil).Mask([]byte("x "+v+" y"))), v)
	}
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	name := listCredSecretPrefix + a.String()
	if masked(lsTokenA) {
		t.Fatal("A is masked although its read failed")
	}
	if restarted.listCreds.evictedName(name) {
		t.Fatal("A's mask is recorded as retired although its value was never loaded")
	}
	fail = false
	if err := restarted.MaskListSourceCredentials(ctx); err != nil {
		t.Fatal(err)
	}
	if !masked(lsTokenA) || !masked(lsTokenB) {
		t.Fatalf("after the store recovered: A masked %v, B masked %v; want both", masked(lsTokenA), masked(lsTokenB))
	}
	if !restarted.listCreds.evictedName(name) {
		t.Fatal("A's mask is not retired once its value was loaded")
	}
}
