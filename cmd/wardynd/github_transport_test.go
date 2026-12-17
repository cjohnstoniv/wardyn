// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type fakeGuardStore struct {
	denied []string
	err    error
}

func (f *fakeGuardStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, f.err
}

func (f *fakeGuardStore) GetBoundary(context.Context) (types.Boundary, error) {
	b := types.Boundary{}
	b.Spec.DeniedDomains = &f.denied
	return b, nil
}

func (f *fakeGuardStore) PutBoundary(context.Context, types.BoundaryWrite, string) (types.Boundary, error) {
	return types.Boundary{}, errors.New("not used")
}

// The GitHub minter's requests go through the list fetch's guard: a host the boundary denies is refused with the
// list fetch's class, before any lookup or dial.
func TestGuardedGitHubTransportRefusesADeniedHost(t *testing.T) {
	tr := newGuardedGitHubTransport(&fakeGuardStore{denied: []string{"api.github.com"}})
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "https://api.github.com/app", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := tr.RoundTrip(req)
	if resp != nil {
		_ = resp.Body.Close()
	}
	if got := egresslist.Classify(err); got.Class != egresslist.ClassFetchDeniedHost {
		t.Fatalf("a denied host answered %v (class %q), want %q", err, got.Class, egresslist.ClassFetchDeniedHost)
	}
}

// The guard is read at each request: it is kept while the boundary's denied domains stay the same and rebuilt when
// they change, and a store error is an error, never an unguarded request.
func TestGuardedGitHubTransportFollowsTheBoundary(t *testing.T) {
	st := &fakeGuardStore{denied: []string{"a.example.test"}}
	tr := newGuardedGitHubTransport(st)
	ctx := context.Background()
	first, err := tr.current(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := tr.current(ctx); again != first {
		t.Error("an unchanged guard was rebuilt")
	}
	st.denied = []string{"b.example.test"}
	if changed, _ := tr.current(ctx); changed == first {
		t.Error("a changed denied list did not rebuild the guard")
	}
	st.err = errors.New("store down")
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.github.com/app", nil)
	if resp, err := tr.RoundTrip(req); err == nil {
		_ = resp.Body.Close()
		t.Error("a request went out although the guard's configuration could not be read")
	}
}

// appSecrets answers the two App credential reads and nothing else.
type appSecrets struct {
	secretstore.Store
	pem []byte
}

func (a appSecrets) Get(_ context.Context, name string) ([]byte, error) {
	if name == secretGitHubAppID {
		return []byte("12345"), nil
	}
	return a.pem, nil
}

// TestBuildGitHubMintersGuardsOnlyTheListReader: the egress list reader has a minter of its own on the guarded transport and leaves the
// shared one on the default transport: with the boundary denying api.github.com, the reader's first request is
// refused as fetch_denied_host, and the two are different minters.
func TestBuildGitHubMintersGuardsOnlyTheListReader(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	secrets := appSecrets{pem: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})}
	shared, reader := buildGitHubMinters(secrets, &fakeGuardStore{denied: []string{"api.github.com"}})
	if shared == nil || reader == nil {
		t.Fatalf("minters = %v, %v; want both", shared, reader)
	}
	if any(shared) == any(reader) {
		t.Fatal("the list reader is the shared minter")
	}
	_, err = reader.ReadFile(context.Background(), "acme/lists", "", "lists/allow.txt", 1024)
	if got := egresslist.Classify(err); got.Class != egresslist.ClassFetchDeniedHost {
		t.Fatalf("the list reader answered %v (class %q), want %q", err, got.Class, egresslist.ClassFetchDeniedHost)
	}
}
