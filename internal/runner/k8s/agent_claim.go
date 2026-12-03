// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// annotationAgentClaim, on the run's EndpointSlice, names the last call that claimed the run's agent: a revive
// ("revive <gen> <stamp>"), in its first slice write before it starts the new proxy, or a lost run's stop
// ("stop <gen> <stamp>"), before it deletes the agent. A revive leaves the agent pod and its Sandbox as they are, so
// their UID and resourceVersion cannot tell a revived agent from the one a stop read; the slice is what both write, with
// the verbs the server's Role already has. Each claim is written over the slice as read, under its resourceVersion,
// so of a revive and a stop racing for one agent only one claim lands: a stop deletes the agent only while the claim is
// the one it read when it began, and a revive never takes an agent a stop has claimed.
const annotationAgentClaim = "wardyn.dev/agent-claim"

const (
	agentClaimRevive = "revive"
	agentClaimStop   = "stop"
)

// agentClaim is a parsed annotationAgentClaim. raw is the annotation as written ("" for none); kind is "" for none or
// for a value Wardyn did not write. slice is the UID of the EndpointSlice a revive wrote its claim to, set by that write
// (fencedSliceWrite), so the revive's last write can refuse a slice made again since.
type agentClaim struct {
	raw   string
	kind  string
	gen   int
	slice types.UID
}

func parseAgentClaim(raw string) agentClaim {
	c := agentClaim{raw: raw}
	f := strings.Fields(raw)
	if len(f) != 3 || (f[0] != agentClaimRevive && f[0] != agentClaimStop) {
		return c
	}
	if g, err := strconv.Atoi(f[1]); err == nil && g >= 0 {
		c.kind, c.gen = f[0], g
	}
	return c
}

// newAgentClaim is a claim of kind for policy generation gen, unique to the call that makes it.
func newAgentClaim(kind string, gen int) agentClaim {
	if gen < 0 {
		gen = 0
	}
	return parseAgentClaim(fmt.Sprintf("%s %d %s", kind, gen, strconv.FormatInt(time.Now().UnixNano(), 36)))
}

// sliceClaim is the agent claim slice carries; a nil slice carries none.
func sliceClaim(slice *discoveryv1.EndpointSlice) agentClaim {
	if slice == nil {
		return agentClaim{}
	}
	return parseAgentClaim(slice.Annotations[annotationAgentClaim])
}

// refusesRevive is why a revive acting for policy generation gen may not take an agent claimed by c: a stop has claimed
// it to delete it (runner.ErrReviveUnsupported), or, with gen > 0, a revive for a newer generation has
// (runner.ErrProxyGenerationNewer). nil lets it.
func (c agentClaim) refusesRevive(gen int) error {
	switch {
	case c.kind == agentClaimStop:
		return fmt.Errorf("%w: a lost run's stop has claimed its agent to delete it", runner.ErrReviveUnsupported)
	case gen > 0 && c.kind == agentClaimRevive && c.gen > gen:
		return fmt.Errorf("%w: its agent was claimed for generation %d, this call is for %d", runner.ErrProxyGenerationNewer, c.gen, gen)
	}
	return nil
}

// readAgentClaim reads the run's EndpointSlice (nil when it is not there) and the agent claim it carries.
func (d *Driver) readAgentClaim(ctx context.Context, ns string, runID uuid.UUID) (*discoveryv1.EndpointSlice, agentClaim, error) {
	slice, err := d.clientset.DiscoveryV1().EndpointSlices(ns).Get(ctx, keepServiceName(runID), metav1.GetOptions{})
	if isNotFound(err) {
		return nil, agentClaim{}, nil
	}
	if err != nil {
		return nil, agentClaim{}, fmt.Errorf("k8s: read the run's EndpointSlice: %w", err)
	}
	return slice, sliceClaim(slice), nil
}

// claimAgentForStop claims the run's agent for a lost run's stop acting for policy generation gen, before it deletes
// the agent, and only while the claim the slice carries is still first, the one the stop read when it began: an agent a
// revive claimed since is left, and the answer is a plain error. The claim is written over the slice as read, under its
// resourceVersion, or, for a slice that is not there, by a create of it with no endpoint, so a revive's claim written
// since the read fails it with a conflict, or with AlreadyExists.
func (d *Driver) claimAgentForStop(ctx context.Context, ns string, runID uuid.UUID, svc *corev1.Service, first agentClaim, gen int) error {
	slice, now, err := d.readAgentClaim(ctx, ns, runID)
	if err != nil {
		return err
	}
	if now.raw != first.raw {
		return fmt.Errorf("k8s: stop a lost run's agent: it was claimed since the stop began (%q, then %q), so it is left", first.raw, now.raw)
	}
	claim := newAgentClaim(agentClaimStop, gen)
	eps := d.clientset.DiscoveryV1().EndpointSlices(ns)
	if slice == nil {
		made := newKeepSlice(ns, runID, svc, "")
		made.Annotations = map[string]string{annotationAgentClaim: claim.raw}
		if _, err := eps.Create(ctx, made, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("k8s: stop a lost run's agent: claim it: %w", err)
		}
		return nil
	}
	slice = slice.DeepCopy()
	if slice.Annotations == nil {
		slice.Annotations = map[string]string{}
	}
	slice.Annotations[annotationAgentClaim] = claim.raw
	if _, err := eps.Update(ctx, slice, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("k8s: stop a lost run's agent: claim it: %w", err)
	}
	return nil
}
