// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/imageadmit"
	"github.com/cjohnstoniv/wardyn/internal/releasesig/releasesigtest"
)

// repoRegistry answers each read from the fake that holds the repository the read names.
type repoRegistry map[string]*fakeRegistry

func (r repoRegistry) at(ref imageadmit.Ref) *fakeRegistry { return r[ref.Registry+"/"+ref.Repo] }

func (r repoRegistry) Manifest(ctx context.Context, ref imageadmit.Ref) (*imageadmit.Manifest, error) {
	return r.at(ref).Manifest(ctx, ref)
}

func (r repoRegistry) Referrers(ctx context.Context, ref imageadmit.Ref, subject, at string) ([]imageadmit.Descriptor, error) {
	return r.at(ref).Referrers(ctx, ref, subject, at)
}

func (r repoRegistry) LegacyTag(ctx context.Context, ref imageadmit.Ref, subject, suffix string) (*imageadmit.Manifest, error) {
	return r.at(ref).LegacyTag(ctx, ref, subject, suffix)
}

func (r repoRegistry) Blob(ctx context.Context, ref imageadmit.Ref, d imageadmit.Descriptor) ([]byte, error) {
	return r.at(ref).Blob(ctx, ref, d)
}

const (
	signedRepo   = "registry.corp.example/team/app:1.4"
	unsignedRepo = "registry.corp.example/team/mirror:1.4"
)

// twoRepos holds one image digest in two repositories the corp signer covers; only team/app has its signature.
func twoRepos(t *testing.T) (*releasesigtest.Signer, repoRegistry, *imageadmit.Admitter) {
	t.Helper()
	s := releasesigtest.New(t)
	signed, unsigned := newFake(), newFake()
	signed.image("1.4", digest)
	signed.bundle(s.SignDSSE(statement(t, imageadmit.PredicateCosignSign, imageHex), ciOpts()))
	unsigned.image("1.4", digest)
	reg := repoRegistry{"registry.corp.example/team/app": signed, "registry.corp.example/team/mirror": unsigned}
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	return s, reg, imageadmit.NewAdmitter(reg, imageadmit.AdmitterOptions{Now: c.Now})
}

// A refusal is about the evidence one repository holds: it is not served for the same digest in another.
func TestAdmitRefusalIsKeptPerRepository(t *testing.T) {
	s, reg, a := twoRepos(t)
	p := compile(t, s, corpCI())
	v, _ := admit(t, a, p, unsignedRepo)
	wantReason(t, v, imageadmit.SignatureMissing)
	if v, _ := admit(t, a, p, unsignedRepo); !v.Cached || v.Reason != imageadmit.SignatureMissing {
		t.Fatalf("the same repository again = %+v, want its cached refusal", v)
	}
	v, err := admit(t, a, p, signedRepo)
	if err != nil {
		t.Fatal(err)
	}
	wantReason(t, v, "")
	if v.Cached || reg["registry.corp.example/team/app"].n("Referrers") == 0 {
		t.Fatalf("the signed repository = %+v, want a read of its own evidence", v)
	}
}

// An admission is about the digest's signature, which holds wherever the digest is pulled.
func TestAdmitAdmissionIsReusedAcrossRepositories(t *testing.T) {
	s, reg, a := twoRepos(t)
	p := compile(t, s, corpCI())
	if v, _ := admit(t, a, p, signedRepo); !v.Admitted() {
		t.Fatalf("signed = %+v", v)
	}
	v, _ := admit(t, a, p, unsignedRepo)
	if !v.Admitted() || !v.Cached {
		t.Fatalf("the other repository = %+v, want the cached admission", v)
	}
	if n := reg["registry.corp.example/team/mirror"].n("Referrers"); n != 0 {
		t.Fatalf("the other repository's referrers were read %d times, want 0 for a cached admission", n)
	}
}

// Concurrent checks of one digest in two repositories each read their own evidence.
func TestAdmitConcurrentChecksDoNotShareAFlightAcrossRepositories(t *testing.T) {
	s, reg, a := twoRepos(t)
	p := compile(t, s, corpCI())
	gate := make(chan struct{})
	for _, f := range reg {
		f.gate = gate
	}
	var wg sync.WaitGroup
	var signedV, unsignedV imageadmit.Verdict
	for _, c := range []struct {
		ref string
		out *imageadmit.Verdict
	}{{signedRepo, &signedV}, {unsignedRepo, &unsignedV}} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			*c.out, _ = admit(t, a, p, c.ref)
		}()
	}
	deadline := time.Now().Add(10 * time.Second)
	for reg["registry.corp.example/team/app"].n("Referrers") == 0 || reg["registry.corp.example/team/mirror"].n("Referrers") == 0 {
		if time.Now().After(deadline) {
			close(gate)
			t.Fatal("the two repositories' checks did not both read their own evidence: one flight served both")
		}
		time.Sleep(time.Millisecond) // both checks are in flight, each reading its own repository
	}
	close(gate)
	wg.Wait()
	// Which verdict the second repository sees depends on which check ended first; the signed one is admitted
	// and the unsigned one is a refusal or, after the admission was kept, the admission.
	if !signedV.Admitted() {
		t.Fatalf("signed repository = %+v", signedV)
	}
	if !unsignedV.Admitted() && unsignedV.Reason != imageadmit.SignatureMissing {
		t.Fatalf("unsigned repository = %+v", unsignedV)
	}
}
