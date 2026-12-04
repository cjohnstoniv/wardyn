// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/doctor"
	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// postQuantumStages is doctor's Post-quantum section: one line per Wardyn link, from the organisation's
// GET /post-quantum/posture, giving what the link is configured to do, where its key-exchange group is
// observed and what authenticates it. A link whose certificate or signature is classical says so on its
// line. Every line is ok: a classical certificate is a fact to read, not a fault of this computer, so this
// section never fails doctor. It reads the security tier's route, so a person without that tier gets one
// skip line, as does a server too old to have the route or a connection that already failed.
func postQuantumStages(ctx context.Context, c *sdk.Client, connected bool) []doctor.Stage {
	if !connected {
		return []doctor.Stage{doctor.SkipStage("post-quantum", "not read: an earlier stage failed to reach the organisation")}
	}
	p, err := c.PostQuantumPosture(ctx)
	if err != nil {
		var ae *sdk.APIError
		switch {
		case errors.As(err, &ae) && (ae.Status == http.StatusForbidden || ae.Status == http.StatusUnauthorized):
			return []doctor.Stage{doctor.SkipStage("post-quantum", "the posture of each link is read by an administrator or security administrator, and this sign-in is neither")}
		case errors.As(err, &ae) && ae.Status == http.StatusNotFound:
			return []doctor.Stage{doctor.SkipStage("post-quantum", "this organisation's server is older than the post-quantum posture route")}
		}
		return []doctor.Stage{doctor.SkipStage("post-quantum", "could not read the posture from the organisation: "+err.Error())}
	}
	seen := map[string]string{}
	for _, o := range p.Observed {
		seen[o.Link] = o.Group
	}
	out := make([]doctor.Stage, 0, len(p.Links))
	for _, l := range p.Links {
		observed := l.Observed
		if g, ok := seen[l.ID]; ok {
			observed = fmt.Sprintf("%s (this replica saw %s)", observed, g)
		}
		out = append(out, doctor.OKStage("pq-"+l.ID, fmt.Sprintf("%s: configured: %s; observed: %s; cert-auth: %s (%s)", l.Link, l.Configured, observed, l.CertAuth, algorithmClass(l))))
	}
	return out
}

// algorithmClass says plainly what class the link's certificate or signature algorithm is.
func algorithmClass(l types.PostQuantumLink) string {
	switch {
	case l.Disabled:
		return "disabled"
	case l.HybridCapable:
		return "hybrid-capable"
	case l.Classical == nil:
		return "not visible to Wardyn"
	case *l.Classical:
		return "classical"
	}
	return "hybrid post-quantum"
}
