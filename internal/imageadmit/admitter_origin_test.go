// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package imageadmit_test

import (
	"context"
	"errors"
	"fmt"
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

// An admission verified for the digest and policy answers before a refusal kept for the repository asked about.
func TestAdmitAdmissionBeatsAKeptRefusalForTheSameDigest(t *testing.T) {
	s, _, a := twoRepos(t)
	p := compile(t, s, corpCI())
	v, _ := admit(t, a, p, unsignedRepo)
	wantReason(t, v, imageadmit.SignatureMissing)
	if v, _ := admit(t, a, p, signedRepo); !v.Admitted() {
		t.Fatalf("signed = %+v", v)
	}
	v, _ = admit(t, a, p, unsignedRepo)
	if !v.Admitted() || !v.Cached {
		t.Fatalf("the refused repository after an admission = %+v, want the cached admission", v)
	}
}

// incompleteRegistry lists what the fake holds and says the listing was not read to its end.
type incompleteRegistry struct{ *fakeRegistry }

func (r incompleteRegistry) Referrers(ctx context.Context, ref imageadmit.Ref, subject, at string) ([]imageadmit.Descriptor, error) {
	ds, err := r.fakeRegistry.Referrers(ctx, ref, subject, at)
	if err != nil {
		return nil, err
	}
	return ds, fmt.Errorf("%w: page 2", imageadmit.ErrIncomplete)
}

// The referrers read before a page failed still verify, so a signature on page 1 with a bad page 2 admits.
func TestAdmitIncompleteListingStillAdmitsWhatVerifies(t *testing.T) {
	s, f, _, c := signedImage(t)
	a := imageadmit.NewAdmitter(incompleteRegistry{f}, imageadmit.AdmitterOptions{Now: c.Now})
	v, err := admit(t, a, compile(t, s, corpCI()), ref)
	if err != nil || !v.Admitted() {
		t.Fatalf("verdict = %+v, %v; want an admission", v, err)
	}
}

// A listing that was not read to its end, with no satisfying signature among what was read, is a check that could
// not be made: the same class as an unavailable registry, answered now and never kept.
func TestAdmitIncompleteListingIsAnUncachedUnavailableVerdict(t *testing.T) {
	s := releasesigtest.New(t)
	f := newFake()
	f.image("1.4", digest) // no signature among what was read
	c := &clock{now: time.Unix(1_800_000_000, 0)}
	a := imageadmit.NewAdmitter(incompleteRegistry{f}, imageadmit.AdmitterOptions{Now: c.Now})
	p := compile(t, s, corpCI())
	v, err := admit(t, a, p, ref)
	wantReason(t, v, imageadmit.AdmissionUnavailable)
	if !errors.Is(err, imageadmit.ErrIncomplete) || v.Detail == "" || v.Cached {
		t.Fatalf("verdict = %+v, err = %v; want an unavailable verdict with a sentence and ErrIncomplete", v, err)
	}
	if imageadmit.LogCause(err) != "incomplete" {
		t.Errorf("LogCause = %q, want incomplete", imageadmit.LogCause(err))
	}
	reads := f.n("Referrers")
	v, _ = admit(t, a, p, ref)
	if v.Cached || f.n("Referrers") == reads {
		t.Fatalf("the second check = %+v after %d more referrer reads, want a fresh read, not a cached verdict", v, f.n("Referrers")-reads)
	}
}
