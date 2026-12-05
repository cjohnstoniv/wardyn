// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"

	"github.com/google/uuid"
)

// RunAgentConfigLoad is one drive's entry in GET /api/v1/runs/{id}'s agent_config_load: a drive the run asked to
// take agent config from (its attachment's agent_config), in the run's drive order, and what the sandbox reported it
// installed from it. Path is the drive's path in the sandbox, the same as that RunAttachment's Target (the guest's on
// a macOS VM). The counts are the sandbox's own report, never proof of an install.
type RunAgentConfigLoad struct {
	Path string `json:"path"`
	// State is pending (not read yet), the installer's outcome (loaded, partial, refused or none: the drive holds no
	// agent config), or not_reported (the run ended with no report that decodes; one that leaves a drive out does not).
	State string `json:"state"`
	// Reason is why: on refused the installer's reason (path, link, limit, deadline, changed, unreadable or stage); on
	// not_reported what the last read found (missing, invalid, unreachable, or not_read when the run ended first).
	Reason string `json:"reason,omitempty"`
	// Installed entries were put in place; Kept were already there; Skipped lost to a same-named entry of the image,
	// the repository or an earlier drive; Failed were validated and not installed, entries whose name the installer
	// cannot read for certain included.
	Installed int `json:"installed"`
	Kept      int `json:"kept"`
	Skipped   int `json:"skipped"`
	Failed    int `json:"failed"`
}

// GetRunAgentConfigLoad reads GET /api/v1/runs/{id}'s agent_config_load: nil for a run that asked for no drive's
// agent config.
func (c *Client) GetRunAgentConfigLoad(ctx context.Context, id uuid.UUID) ([]RunAgentConfigLoad, error) {
	var out struct {
		AgentConfigLoad []RunAgentConfigLoad `json:"agent_config_load"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+id.String(), nil, &out); err != nil {
		return nil, err
	}
	return out.AgentConfigLoad, nil
}
