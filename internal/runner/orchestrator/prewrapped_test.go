// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// plainCheckingSubstrate checks images but is not fenced: it has no namespace, no keep-policy check and no reaper.
type plainCheckingSubstrate struct {
	*fakeSubstrate
	checked int
}

func (p *plainCheckingSubstrate) PrewrappedCheckUnavailable() string { return "" }

func (p *plainCheckingSubstrate) CheckPrewrappedImage(context.Context, uuid.UUID, string) []runner.ImageArchVerdict {
	p.checked++
	return []runner.ImageArchVerdict{{Arch: "amd64", Code: runner.ImageCheckPassed}}
}

// fencedCheckingSubstrate is the fenced kind, recording what it was called with.
type fencedCheckingSubstrate struct {
	*plainCheckingSubstrate
	ns          string
	kept        []runner.ImageArchVerdict
	containErr  error
	reapErr     error
	calls       []string
	gotAttempts []uuid.UUID
	gotNS       []string
	gotRef      string
}

func (f *fencedCheckingSubstrate) PrewrappedCheckNamespace() string { return f.ns }

func (f *fencedCheckingSubstrate) CheckPrewrappedImageKeepingPolicy(_ context.Context, attempt uuid.UUID, ref string) []runner.ImageArchVerdict {
	f.calls = append(f.calls, "keep")
	f.gotAttempts = append(f.gotAttempts, attempt)
	f.gotRef = ref
	return f.kept
}

func (f *fencedCheckingSubstrate) ContainPrewrappedImageCheck(_ context.Context, attempt uuid.UUID, ns string) error {
	f.calls = append(f.calls, "contain")
	f.gotAttempts = append(f.gotAttempts, attempt)
	f.gotNS = append(f.gotNS, ns)
	return f.containErr
}

func (f *fencedCheckingSubstrate) ReapPrewrappedImageCheck(_ context.Context, attempt uuid.UUID, ns string) error {
	f.calls = append(f.calls, "reap")
	f.gotAttempts = append(f.gotAttempts, attempt)
	f.gotNS = append(f.gotNS, ns)
	return f.reapErr
}

var _ runner.FencedPrewrappedImageChecker = (*fencedCheckingSubstrate)(nil)

func TestOrchestrator_FencedPrewrappedImageChecker(t *testing.T) {
	ctx := context.Background()
	attempt := uuid.New()
	const ref = "registry.example/team/agent@sha256:0123456789abcdef"

	assertUnfenced := func(t *testing.T, o *Orchestrator) {
		t.Helper()
		if got := o.PrewrappedCheckNamespace(); got != "" {
			t.Errorf("PrewrappedCheckNamespace = %q, want \"\"", got)
		}
		if got := o.CheckPrewrappedImageKeepingPolicy(ctx, attempt, ref); got != nil {
			t.Errorf("CheckPrewrappedImageKeepingPolicy = %+v, want no verdict", got)
		}
		if err := o.ContainPrewrappedImageCheck(ctx, attempt, "a"); !errors.Is(err, runner.ErrNoPrewrappedReaper) {
			t.Errorf("ContainPrewrappedImageCheck = %v, want runner.ErrNoPrewrappedReaper", err)
		}
		if err := o.ReapPrewrappedImageCheck(ctx, attempt, "a"); !errors.Is(err, runner.ErrNoPrewrappedReaper) {
			t.Errorf("ReapPrewrappedImageCheck = %v, want runner.ErrNoPrewrappedReaper", err)
		}
	}
	t.Run("no local substrate", func(t *testing.T) {
		assertUnfenced(t, New())
	})

	t.Run("a substrate that checks but is not fenced", func(t *testing.T) {
		plain := &plainCheckingSubstrate{fakeSubstrate: &fakeSubstrate{name: "plain", classes: []types.ConfinementClass{types.CC3}}}
		assertUnfenced(t, New(plain))
		if plain.checked != 0 {
			t.Errorf("the plain checker ran %d time(s) for a keep-policy check, want 0", plain.checked)
		}
	})

	t.Run("a fenced substrate", func(t *testing.T) {
		want := []runner.ImageArchVerdict{
			{Arch: "amd64", Code: runner.ImageCheckPassed},
			{Arch: "arm64", Code: runner.ImageCheckFailed, Detail: "no such file"},
		}
		containErr, reapErr := errors.New("contain refused"), errors.New("reap refused")
		f := &fencedCheckingSubstrate{
			plainCheckingSubstrate: &plainCheckingSubstrate{fakeSubstrate: &fakeSubstrate{name: "k8s", classes: []types.ConfinementClass{types.CC3}}},
			ns:                     "wardyn-checks",
			kept:                   want,
			containErr:             containErr,
			reapErr:                reapErr,
		}
		o := New(f)

		if got := o.PrewrappedCheckNamespace(); got != "wardyn-checks" {
			t.Errorf("PrewrappedCheckNamespace = %q, want wardyn-checks", got)
		}
		if got := o.CheckPrewrappedImageKeepingPolicy(ctx, attempt, ref); !slices.Equal(got, want) {
			t.Errorf("CheckPrewrappedImageKeepingPolicy = %+v, want %+v", got, want)
		}
		if f.gotRef != ref {
			t.Errorf("the substrate saw ref %q, want %q", f.gotRef, ref)
		}
		if err := o.ContainPrewrappedImageCheck(ctx, attempt, "other-ns"); err != containErr {
			t.Errorf("ContainPrewrappedImageCheck = %v, want the substrate's own error unchanged", err)
		}
		if err := o.ReapPrewrappedImageCheck(ctx, attempt, "third-ns"); err != reapErr {
			t.Errorf("ReapPrewrappedImageCheck = %v, want the substrate's own error unchanged", err)
		}
		if !slices.Equal(f.calls, []string{"keep", "contain", "reap"}) {
			t.Errorf("substrate calls = %v, want keep, contain, reap once each", f.calls)
		}
		for _, a := range f.gotAttempts {
			if a != attempt {
				t.Errorf("the substrate saw attempt %s, want %s", a, attempt)
			}
		}
		if !slices.Equal(f.gotNS, []string{"other-ns", "third-ns"}) {
			t.Errorf("namespaces forwarded = %v, want the caller's, not the substrate's own", f.gotNS)
		}
		if f.checked != 0 {
			t.Errorf("the plain check ran %d time(s), want 0", f.checked)
		}
	})
}
