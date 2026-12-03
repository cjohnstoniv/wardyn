// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordedGets records the name of every value read that reaches the store.
type recordedGets struct {
	secretstore.Store
	names *[]string
}

func (g recordedGets) Get(ctx context.Context, name string) ([]byte, error) {
	*g.names = append(*g.names, name)
	return g.Store.Get(ctx, name)
}

func (g recordedGets) For(owner string) secretstore.Store {
	return recordedGets{g.Store.For(owner), g.names}
}

// residentReservedFixture is a server whose operator namespace holds an egress
// list credential and one ordinary secret, op-key, and records every read, with
// a local operator-owned run on a runner.
func residentReservedFixture(t *testing.T) (s *Server, run types.AgentRun, listCred string, reads *[]string) {
	t.Helper()
	listCred = types.EgressListCredentialSecretName(uuid.New())
	mem := &memSecrets{}
	for _, n := range []string{listCred, "op-key"} {
		if err := mem.Put(t.Context(), n, []byte("the stored value of "+n)); err != nil {
			t.Fatal(err)
		}
	}
	reads = new([]string)
	runnerID := uuid.New()
	run = types.AgentRun{ID: uuid.New(), RunnerID: &runnerID, Placement: types.PlacementLocal, OperatorOwned: true}
	return &Server{cfg: Config{Secrets: recordedGets{mem, reads}, Now: time.Now}}, run, listCred, reads
}

// A stored runner_resident grant of any class naming an egress list credential
// is refused before the store is read; an ordinary name still reads.
func TestReadResidentValue_ReservedNameIsNeverRead(t *testing.T) {
	s, run, listCred, reads := residentReservedFixture(t)
	scopes := map[types.GrantKind]string{
		types.GrantEnvSecret:  `{"name":"RES_TOKEN","secret_name":"%s","host":"api.corp.test"}`,
		types.GrantFileSecret: `{"file":"res.key","secret_name":"%s","host":"api.corp.test"}`,
		types.GrantSSHKey:     `{"host":"git.corp.test","key_secret_ref":"%s"}`,
		types.GrantGitPAT:     `{"host":"git.corp.test","secret_name":"%s"}`,
	}
	grant := func(kind types.GrantKind, name string) types.CredentialGrant {
		return types.CredentialGrant{ID: uuid.New(), RunID: run.ID, Delivery: types.GrantDeliveryResident,
			Spec: types.GrantSpec{Kind: kind, Scope: json.RawMessage(fmt.Sprintf(scopes[kind], name))}}
	}
	for kind := range scopes {
		if v, err := s.readResidentValue(t.Context(), run, grant(kind, listCred), listCred); err == nil || v.value != nil {
			t.Errorf("%s naming %s: err %v, value %q; want a refusal and no value", kind, listCred, err, v.value)
		}
	}
	if len(*reads) != 0 {
		t.Fatalf("the store was read for %q; want no read of a reserved name", *reads)
	}
	if v, err := s.readResidentValue(t.Context(), run, grant(types.GrantEnvSecret, "op-key"), "op-key"); err != nil || len(v.value) == 0 {
		t.Fatalf("an ordinary name: err %v, value %q; want it read", err, v.value)
	}
	if !slices.Equal(*reads, []string{"op-key"}) {
		t.Fatalf("store reads %q, want only op-key", *reads)
	}
}
