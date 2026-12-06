// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
)

var _ runner.UsageSampler = (*Orchestrator)(nil)

// notAsked is the answer for a ref no substrate was asked about: it is ErrActivityUnavailable and, through Unwrap, its
// cause (ErrRunnerOffline, errRefUntracked). It is one error with one chain, so a caller that drops "cannot report"
// answers drops all of it.
type notAsked struct {
	ref string
	err error
}

func (e *notAsked) Error() string {
	return fmt.Sprintf("no substrate answered for %q: %v", e.ref, e.err)
}
func (e *notAsked) Unwrap() error        { return e.err }
func (e *notAsked) Is(target error) bool { return target == runner.ErrActivityUnavailable }

// usageRunnerChunk is the most refs one call to a remote runner names (runnerwire.UsageMaxRefs).
const usageRunnerChunk = 256

// SampleUsage implements runner.UsageSampler. Each ref is routed to the substrate that owns it (a runner's ref to its
// runner by name, the others through subForRef) and each substrate is asked once, in parallel; a runner's refs go in
// chunks of 256, one call after another. A reply is accepted only if every key is one of the refs sent in that call, and
// for a runner each key also names that runner: one stray key drops that call's whole reply. Accepted readings are
// stamped with the substrate's name. A ref no substrate owns has no reading; errors are joined and the others'
// readings are kept.
func (o *Orchestrator) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	type group struct {
		sub  substrate.Substrate
		refs []string
	}
	var groups []*group
	byName := map[string]*group{}
	noSampler := false
	var errs []error
	for _, ref := range refs {
		s, err := o.subForRef(ctx, ref)
		if err != nil {
			// A ref no substrate answers for was not asked: it is not an empty answer. A runner that is offline or not
			// registered, or a ref nothing tracks, is said as "cannot report" (a single error that is both that and its
			// cause), so the tick, which skips that, does not fail on it and a teardown does not read it as "could
			// report and found nothing". A failed lookup is an error of its own and is kept as one.
			if errors.Is(err, runner.ErrRunnerOffline) || errors.Is(err, errRefUntracked) {
				errs = append(errs, &notAsked{ref: ref, err: err})
			} else {
				errs = append(errs, err)
			}
			continue
		}
		if _, ok := s.(runner.UsageSampler); !ok {
			noSampler = true
			continue
		}
		g := byName[s.Name()]
		if g == nil {
			g = &group{sub: s}
			byName[s.Name()] = g
			groups = append(groups, g)
		}
		g.refs = append(g.refs, ref)
	}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[string]runner.SandboxUsage{}
	)
	for _, g := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			smp := g.sub.(runner.UsageSampler)
			size := len(g.refs)
			if substrate.IsRemote(g.sub) {
				size = usageRunnerChunk
			}
			for chunk := range slices.Chunk(g.refs, size) {
				got, err := smp.SampleUsage(ctx, chunk)
				accepted := acceptUsage(g.sub, chunk, got)
				mu.Lock()
				for ref, u := range accepted {
					out[ref] = u
				}
				if err != nil {
					errs = append(errs, err)
				}
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		// An interrupted or timed-out call is not an answer for a ref that has no reading, whatever a sampler returned
		// when it was cut off. It is said per missing ref in the "cannot report" form, so a tick that skips that is not
		// failed by a group that ran past its bound after returning readings, and a teardown reads it as unknown.
		for _, ref := range refs {
			if _, ok := out[ref]; !ok {
				errs = append(errs, &notAsked{ref: ref, err: err})
			}
		}
	}
	if len(groups) == 0 && noSampler {
		// Every ref sits on a substrate that cannot sample: say so, so a caller never reads it as "could report and
		// found nothing". A call that reached some sampler says nothing about the others' refs.
		errs = append(errs, runner.ErrActivityUnavailable)
	}
	return out, errors.Join(errs...)
}

// acceptUsage returns got when every key is in sent (and, for a runner, names that runner), stamped with the
// substrate's name; otherwise nothing.
func acceptUsage(s substrate.Substrate, sent []string, got map[string]runner.SandboxUsage) map[string]runner.SandboxUsage {
	for ref := range got {
		name, remote := remoteNameOfRef(ref)
		if !slices.Contains(sent, ref) || (substrate.IsRemote(s) && (!remote || name != s.Name())) {
			slog.Warn("usage reply dropped: it names a ref that was not asked of this substrate", "substrate", s.Name(), "error", fmt.Sprintf("%d refs asked, %d returned", len(sent), len(got)))
			return nil
		}
	}
	out := make(map[string]runner.SandboxUsage, len(got))
	for ref, u := range got {
		u.Origin = s.Name()
		out[ref] = u
	}
	return out
}
