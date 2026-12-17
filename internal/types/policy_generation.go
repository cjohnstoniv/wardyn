// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"slices"
	"strings"
)

// Policy generations. Dispatch records a run's policy once (generation 1, agent_runs.policy_digest). A
// revive rebuilds the run's proxy under the owner's current limits, so the run then enforces a new
// policy: generation 2, and so on. Each generation keeps the run tokens its proxy held, so a row the
// proxy sent is stamped with the generation of the token it presented, even when it arrives after the
// next revive. The token is the carrier: the proxy's config gains no key, so a proxy of any release
// starts as before. An in-place edit also starts a generation but keeps the proxy and its tokens, so a
// token of a proxy that enforced more than one generation names none of them, and its rows are unknown.

// PolicyDigestUnknown is the policy_digest of a row from a run's proxy that no token ties to one of the
// run's policies, once the run has had more than one. It is never the first policy's digest.
const PolicyDigestUnknown = "unknown"

// PolicyGeneration is one policy a run's proxy enforced, as agent_runs.policy_generations stores it.
type PolicyGeneration struct {
	Generation int    `json:"generation"`
	Digest     string `json:"digest"`
	// TokenIDs are the ids of the run tokens this generation's proxy held: the one it started with, and
	// the last renewal's two when the next revive cut its lineage.
	TokenIDs []string `json:"token_ids,omitempty"`
	// Abandoned is a revive that never replaced the old proxy: the generation before it is current again.
	Abandoned bool `json:"abandoned,omitempty"`
}

// RunPolicyState is what a run's row holds about its policies.
type RunPolicyState struct {
	// Digest is the current generation's digest (agent_runs.policy_digest).
	Digest string
	// Generations is empty until the first revive, which records generation 1 beside its own.
	Generations []PolicyGeneration
	// LiveTokenIDs are the current lineage's last renewal, its token and the one it presented.
	LiveTokenIDs []string
}

// PolicyStamp is what one audit row is stamped with. The zero value stamps nothing.
type PolicyStamp struct {
	Digest     string
	Generation int
}

// current is the stamp of the newest generation not abandoned, or generation 1 before any revive.
func (s RunPolicyState) current() PolicyStamp {
	for i := len(s.Generations) - 1; i >= 0; i-- {
		if g := s.Generations[i]; !g.Abandoned {
			return g.stamp()
		}
	}
	return PolicyGeneration{Generation: 1, Digest: s.Digest}.stamp()
}

// CurrentGeneration is the number of the generation the run's proxy enforces: the newest one not
// abandoned, or 1 before any revive and once every revive's generation was abandoned. Unlike current,
// it keeps the number when generation 1 has no digest.
func (s RunPolicyState) CurrentGeneration() int {
	for i := len(s.Generations) - 1; i >= 0; i-- {
		if g := s.Generations[i]; !g.Abandoned {
			return g.Generation
		}
	}
	return 1
}

func (g PolicyGeneration) stamp() PolicyStamp {
	if g.Digest == "" {
		return PolicyStamp{} // dispatched before the digest was recorded
	}
	return PolicyStamp{Digest: g.Digest, Generation: g.Generation}
}

// Stamp returns the stamp for one of the run's rows. fromProxy says the run's proxy sent it, under the
// run token whose id is token ("" when unknown); a row the control plane writes itself is under the
// current generation. A run with one policy needs no token. Once it has had more, a proxy row is the
// generation its token belongs to, the current one for the live lineage, and unknown otherwise. It is
// unknown too when the token's proxy enforced more than one generation (sharesProxy): the token does not
// say on which side of an in-place edit the row was made.
func (s RunPolicyState) Stamp(fromProxy bool, token string) PolicyStamp {
	if !fromProxy || len(s.Generations) < 2 {
		return s.current()
	}
	if token != "" {
		if i := slices.IndexFunc(s.Generations, func(g PolicyGeneration) bool { return slices.Contains(g.TokenIDs, token) }); i >= 0 {
			if s.sharesProxy(i) {
				return PolicyStamp{Digest: PolicyDigestUnknown}
			}
			return s.Generations[i].stamp()
		}
		live := len(s.Generations) - 1 // the current generation: the newest not abandoned
		for live > 0 && s.Generations[live].Abandoned {
			live--
		}
		if slices.Contains(s.LiveTokenIDs, token) && !s.sharesProxy(live) {
			return s.current()
		}
	}
	return PolicyStamp{Digest: PolicyDigestUnknown}
}

// sharesProxy reports whether generation i was in force on a proxy that also enforced another generation.
// A proxy starts at dispatch (generation 1) or a revive, and every in-place edit after it, up to the next
// revive, runs on that same proxy. Abandoned generations were never in force, and one names only itself.
func (s RunPolicyState) sharesProxy(i int) bool {
	if s.Generations[i].Abandoned {
		return false
	}
	start := i
	for start > 0 && (s.Generations[start].Abandoned || s.Generations[start].hasEditMarker()) {
		start--
	}
	inForce := 0
	for j, g := range s.Generations[start:] {
		if j > 0 && !g.Abandoned && !g.hasEditMarker() {
			break // a revive replaced the proxy
		}
		if !g.Abandoned {
			inForce++
		}
	}
	return inForce > 1
}

// Advance returns the state after a revive starts the next generation under digest, its proxy on the
// fresh token. retired are the outgoing proxy's tokens, kept on the generation it enforced. The number
// is one past the last generation, abandoned ones included, so no number names two policies.
func (s RunPolicyState) Advance(digest string, retired []string, fresh string) (RunPolicyState, int) {
	gens := make([]PolicyGeneration, 0, len(s.Generations)+2)
	for _, g := range s.Generations {
		g.TokenIDs = slices.Clone(g.TokenIDs)
		gens = append(gens, g)
	}
	if len(gens) == 0 {
		gens = append(gens, PolicyGeneration{Generation: 1, Digest: s.Digest})
	}
	out := len(gens) - 1
	for out > 0 && gens[out].Abandoned {
		out--
	}
	for _, id := range retired {
		if id != "" && !slices.Contains(gens[out].TokenIDs, id) {
			gens[out].TokenIDs = append(gens[out].TokenIDs, id)
		}
	}
	next := PolicyGeneration{Generation: gens[len(gens)-1].Generation + 1, Digest: digest}
	if fresh != "" {
		next.TokenIDs = []string{fresh}
	}
	gens = append(gens, next)
	return RunPolicyState{Digest: digest, Generations: gens, LiveTokenIDs: s.LiveTokenIDs}, next.Generation
}

// Abandon returns the state after the revive that started generation gen left the old proxy running:
// gen is marked abandoned and the generation before it is current again. Any other gen changes nothing.
func (s RunPolicyState) Abandon(gen int) RunPolicyState {
	n := len(s.Generations)
	if n == 0 || s.Generations[n-1].Generation != gen {
		return s
	}
	gens := slices.Clone(s.Generations)
	gens[n-1].Abandoned = true
	out := RunPolicyState{Generations: gens, LiveTokenIDs: s.LiveTokenIDs}
	out.Digest = out.current().Digest
	return out
}

// InPlaceEditMarkerPrefix starts the id an in-place egress edit records as its generation's token: it names no token.
const InPlaceEditMarkerPrefix = "edit-"

// StampAssignedUnconfirmed is the owner's choice for a bound raise on a start Wardyn cannot confirm: a runner
// or proxy image older than 0.10.0-rc.18, whose start reads unconfirmed, or a run dispatched before starts
// were recorded. It is choice (ii): stamp the one assigned generation; Wardyn did not confirm the proxy loaded
// it. The stamp then proves which configuration Wardyn assigned, not what the proxy loaded. Choice (i)
// refuses those raises, and is this constant false. It applies only to a run with fewer than two generations.
const StampAssignedUnconfirmed = true

// stampAssignedUnconfirmed is the constant as the functions read it. Only tests change it.
var stampAssignedUnconfirmed = StampAssignedUnconfirmed

// InstalledCurrent reports whether the run's current generation is in force on its proxy. cur is the state of that
// generation's own start row, "" when it has none; anyStart is whether the run has any start row.
func (s RunPolicyState) InstalledCurrent(cur ProxyStartState, anyStart bool) bool {
	if cur == ProxyStartEnforced {
		return true
	}
	if len(s.Generations) < 2 && (cur == ProxyStartUnconfirmed || (cur == "" && !anyStart)) {
		return stampAssignedUnconfirmed
	}
	return false
}

// EnforcesCurrent reports whether the proxy presenting run token `token` enforces the run's current generation now:
// InstalledCurrent, and the token is that generation's proxy's.
func (s RunPolicyState) EnforcesCurrent(token string, cur ProxyStartState, anyStart bool) bool {
	if !s.InstalledCurrent(cur, anyStart) {
		return false
	}
	if len(s.Generations) < 2 {
		return true
	}
	if token == "" || strings.HasPrefix(token, InPlaceEditMarkerPrefix) {
		return false
	}
	// The newest generation naming the token: an advance appends the outgoing proxy's tokens to the last
	// generation not abandoned, so one token can sit on two.
	g := -1
	for i := len(s.Generations) - 1; i >= 0; i-- {
		if slices.Contains(s.Generations[i].TokenIDs, token) {
			g = i
			break
		}
	}
	if g >= 0 {
		if s.Generations[g].Abandoned {
			return false
		}
		// The token's proxy is still the current one only if every later generation was an in-place edit,
		// which leaves the proxy running. A revive replaced it, and its lineage is cut.
		for _, later := range s.Generations[g+1:] {
			if !later.Abandoned && !later.hasEditMarker() {
				return false
			}
		}
		return true
	}
	return slices.Contains(s.LiveTokenIDs, token)
}

func (g PolicyGeneration) hasEditMarker() bool {
	return slices.ContainsFunc(g.TokenIDs, func(id string) bool { return strings.HasPrefix(id, InPlaceEditMarkerPrefix) })
}
